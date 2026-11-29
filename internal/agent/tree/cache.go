// cache.go keeps each subagent transcript's scan, meta and activity on disk so `agents tree` rereads only what changed.

package tree

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/dev/transcript"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
)

const scanCacheSchema = 3 // Launch was added without a bump: an older file lacks it and refills

var usageKey = []byte(`"usage"`)

// syntheticModel is Claude Code's placeholder model on locally made messages, never a run's real model.
const syntheticModel = "<synthetic>"

// respTokens is one deduplicated API response's counts (In = input + cache creation), keyed by message.id.
type respTokens struct {
	ID        string `json:"i"`
	In        int64  `json:"a"`
	Out       int64  `json:"o"`
	CacheRead int64  `json:"r"`
}

// scanEntry is one transcript's scan up to Offset, a line boundary; Size and MtimeNS stamp the file it covered.
type scanEntry struct {
	Size    int64        `json:"size"`
	MtimeNS int64        `json:"mtime_ns"`
	Offset  int64        `json:"offset"`
	Fixed   Tokens       `json:"fixed"` // responses without a message.id, which never deduplicate
	Resp    []respTokens `json:"resp,omitempty"`
	IDs     []string     `json:"dispatch_ids,omitempty"`
	Model   string       `json:"model,omitempty"` // message.model of the newest usage-bearing response

	Shells  []shellRec `json:"shells,omitempty"`   // main transcripts only: background Bash launches
	TaskDir string     `json:"task_dir,omitempty"` // the dir an observed task output file sits in
	Bash    []bashRec  `json:"bash,omitempty"`     // main transcripts only: foreground Bash calls awaiting a result

	MetaOK    bool         `json:"meta_ok,omitempty"` // Meta and Phase describe the .meta.json stamped below
	MetaSize  int64        `json:"meta_size,omitempty"`
	MetaMtime int64        `json:"meta_mtime_ns,omitempty"`
	Meta      subagentMeta `json:"meta"`
	Phase     string       `json:"phase,omitempty"`

	ActOK  bool      `json:"act_ok,omitempty"` // Act is the tail activity for ActKey at this entry's size and mtime
	ActKey string    `json:"act_key,omitempty"`
	Act    *Activity `json:"act,omitempty"`
}

// cachedDispatch is a settled record's Dispatch (contract note excluded), valid while the file's size and mtime hold.
type cachedDispatch struct {
	Size      int64    `json:"size"`
	MtimeNS   int64    `json:"mtime_ns"`
	D         Dispatch `json:"d"`
	RecType   string   `json:"rec_type,omitempty"`
	CodeMode  bool     `json:"code_mode,omitempty"`
	Carry     bool     `json:"carry,omitempty"`
	Takeover  bool     `json:"takeover,omitempty"`
	RouteKind string   `json:"route_kind,omitempty"`
	Launch    string   `json:"launch,omitempty"`
}

func newCachedDispatch(d Dispatch, size, mtime int64) *cachedDispatch {
	return &cachedDispatch{Size: size, MtimeNS: mtime, D: d, RecType: d.recType, CodeMode: d.codeMode, Carry: d.carry,
		Takeover: d.takeover, RouteKind: d.routeKind, Launch: d.launch}
}

// dispatch restores the unexported fields JSON drops.
func (e *cachedDispatch) dispatch() Dispatch {
	d := e.D
	d.recType, d.codeMode, d.carry, d.takeover, d.routeKind, d.launch = e.RecType, e.CodeMode, e.Carry, e.Takeover, e.RouteKind, e.Launch
	return d
}

// scanCache is state/harness/cache/agents-tree-scan.json: transcript path -> scanEntry, decoded on first lookup.
type scanCache struct {
	Schema  int                        `json:"schema"`
	Files   map[string]json.RawMessage `json:"files"`            // untouched entries are written back verbatim
	Launch  map[string]string          `json:"launch,omitempty"` // dispatch record file name -> launcher session id
	Disp    map[string]*cachedDispatch `json:"disp,omitempty"`   // dispatch record file name -> its settled rendering
	entries map[string]*scanEntry      // looked-up entries, re-encoded into Files on save
	used    map[string]bool
	dirty   bool
	recs    agent.RecordIndex // one dispatch-dir listing shared by every subagent of a build
}

var scanCacheFormat = schemas.Register(schemas.Format{
	Name: "agents-tree-scan", Owner: "internal/agent/tree", Kind: schemas.Cache,
	Glob:    scanCachePath,
	New:     func() any { return &scanCache{} },
	Version: scanCacheSchema, Keep: "rebuildable cache; a corrupt or newer file is a miss",
})

func scanCachePath() string { return filepath.Join(paths.StateDir(), "cache", "agents-tree-scan.json") }

// loadScanCache reads the cache file; a missing, corrupt or newer one yields an empty cache.
func loadScanCache() *scanCache {
	c := &scanCache{}
	if raw, err := os.ReadFile(scanCachePath()); err != nil || !schemas.DecodeOK(scanCacheFormat, raw, c) {
		c = &scanCache{}
	}
	if c.Files == nil {
		c.Files = map[string]json.RawMessage{}
	}
	c.Schema, c.entries, c.used = scanCacheSchema, map[string]*scanEntry{}, map[string]bool{}
	c.recs.Launchers = c.Launch
	if c.Disp == nil {
		c.Disp = map[string]*cachedDispatch{}
	}
	return c
}

// lookup returns path's entry, decoding it on first use; a missing or undecodable entry is nil.
func (c *scanCache) lookup(path string) *scanEntry {
	if e, ok := c.entries[path]; ok {
		return e
	}
	raw, ok := c.Files[path]
	if !ok {
		return nil
	}
	e := &scanEntry{}
	if json.Unmarshal(raw, e) != nil {
		e = nil
	}
	c.entries[path] = e
	return e
}

// saveScanCache drops entries whose transcript is gone, then writes the file when anything changed; best effort.
func saveScanCache(c *scanCache) {
	c.syncLaunchers()
	for p := range c.Files {
		if c.used[p] {
			continue
		}
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			delete(c.Files, p)
			delete(c.entries, p)
			c.dirty = true
		}
	}
	if !c.dirty {
		return
	}
	for p, e := range c.entries {
		if e == nil {
			continue
		}
		if raw, err := json.Marshal(e); err == nil {
			c.Files[p] = raw
		}
	}
	if data, err := json.Marshal(c); err == nil && os.MkdirAll(filepath.Dir(scanCachePath()), 0o700) == nil {
		_ = paths.AtomicWriteNoSync(scanCachePath(), data, 0o600) // rebuilt on the next scan if torn
	}
	c.dirty = false
}

// syncLaunchers adopts the launcher map LaunchedNames filled, marking the cache for a rewrite when it changed.
func (c *scanCache) syncLaunchers() {
	c.Launch = c.recs.Launchers
	c.dirty = c.dirty || c.recs.LaunchersGrew
	if c.Launch == nil {
		return
	}
	for name := range c.Disp { // a rendering outlives its record only until the next save
		if _, ok := c.Launch[name]; !ok {
			delete(c.Disp, name)
			c.dirty = true
		}
	}
}

// next readies a cache kept across watch ticks: the dispatch-dir listing and the used set are per build.
func (c *scanCache) next() {
	clear(c.used)
	c.recs = agent.RecordIndex{Launchers: c.Launch}
}

// records loads ids through the build's index, first dropping a gone full built-in id so it never lists the dir.
func (c *scanCache) records(ids []string) []agent.Record {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		if !fullBuiltinID(id) {
			return false
		}
		_, err := os.Stat(filepath.Join(paths.DispatchDir(), id+".json"))
		return errors.Is(err, fs.ErrNotExist)
	})
	return c.recs.Load(ids)
}

// fullBuiltinID is a whole record id for a roster agent: no other record name starts with it plus ".json".
func fullBuiltinID(id string) bool {
	const stamp = "20060102T150405.000"
	if len(id) < len(stamp)+2 || id[len(stamp)] != '-' || !slices.Contains(agentid.All(), id[len(stamp)+1:]) {
		return false
	}
	_, err := time.Parse(stamp, id[:len(stamp)])
	return err == nil
}

// totals sums the entry's responses into Tokens.
func (e *scanEntry) totals() Tokens {
	t := e.Fixed
	for _, r := range e.Resp {
		t.add(Tokens{In: r.In, Out: r.Out, CacheRead: r.CacheRead})
	}
	return t
}

// usageRecord is the assistant-line subset the token totals read.
type usageRecord struct {
	Type    string `json:"type"`
	Message struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Usage *struct {
			Input         int64 `json:"input_tokens"`
			CacheCreation int64 `json:"cache_creation_input_tokens"`
			CacheRead     int64 `json:"cache_read_input_tokens"`
			Output        int64 `json:"output_tokens"`
		} `json:"usage"`
	} `json:"message"`
}

// folder folds lines into an entry; the last line per message.id wins, like transcript.ResponseAccumulator.
type folder struct {
	e    *scanEntry
	byID map[string]int
	seen map[string]bool

	bash      map[string]bashUse // recent foreground Bash calls by tool_use id (this scan only)
	bashOrder []string
}

func newFolder(e *scanEntry) *folder {
	f := &folder{e: e, byID: make(map[string]int, len(e.Resp)), seen: make(map[string]bool, len(e.IDs))}
	for i, r := range e.Resp {
		f.byID[r.ID] = i
	}
	for _, id := range e.IDs {
		f.seen[id] = true
	}
	for _, r := range e.Bash {
		f.rememberBash(r.ID, bashUse{desc: r.Desc, cmd: r.Cmd, at: r.At})
	}
	return f
}

func (f *folder) add(line []byte) {
	f.e.IDs = transcript.AppendDispatchIDs(f.e.IDs, f.seen, line)
	if !bytes.Contains(line, usageKey) {
		return
	}
	var rec usageRecord
	if json.Unmarshal(line, &rec) != nil || rec.Type != "assistant" || rec.Message.Usage == nil {
		return
	}
	if m := rec.Message.Model; m != "" && m != syntheticModel {
		f.e.Model = m
	}
	u := rec.Message.Usage
	in, out, cr := u.Input+u.CacheCreation, u.Output, u.CacheRead
	if rec.Message.ID == "" {
		f.e.Fixed.add(Tokens{In: in, Out: out, CacheRead: cr})
		return
	}
	r := respTokens{ID: rec.Message.ID, In: in, Out: out, CacheRead: cr}
	if i, ok := f.byID[r.ID]; ok {
		f.e.Resp[i] = r
		return
	}
	f.byID[r.ID] = len(f.e.Resp)
	f.e.Resp = append(f.e.Resp, r)
}

// touch marks the cache for a rewrite; a nil cache (nothing persisted) ignores it.
func (c *scanCache) touch() {
	if c != nil {
		c.dirty = true
	}
}

// scan returns the transcript's entry, resuming at the cached offset; a nil cache or read failure gives a throwaway.
func (c *scanCache) scan(path string) *scanEntry { return c.scanKind(path, false) }

// scanMain is scan for a main session transcript: it folds background shells, not token totals.
func (c *scanCache) scanMain(path string) *scanEntry { return c.scanKind(path, true) }

func (c *scanCache) scanKind(path string, main bool) *scanEntry {
	info, err := os.Stat(path)
	if err != nil {
		return &scanEntry{}
	}
	var e *scanEntry
	if c != nil {
		e = c.lookup(path)
		c.used[path] = true
	}
	if e != nil && e.Size == info.Size() && e.MtimeNS == info.ModTime().UnixNano() {
		return e
	}
	e = e.resumeFrom(info.Size())
	if err := foldFrom(path, e, main); err != nil {
		return &scanEntry{IDs: e.IDs}
	}
	e.Size, e.MtimeNS = info.Size(), info.ModTime().UnixNano()
	if c != nil {
		c.entries[path], c.dirty = e, true
	}
	return e
}

// resumeFrom copies e to fold growth into (append-only assumed: a rewritten, larger file is missed), else starts over.
func (e *scanEntry) resumeFrom(size int64) *scanEntry {
	if e == nil || size <= e.Size || e.Offset > size {
		return &scanEntry{}
	}
	return &scanEntry{Offset: e.Offset, Fixed: e.Fixed, Resp: slices.Clone(e.Resp), IDs: slices.Clone(e.IDs), Model: e.Model,
		Shells: slices.Clone(e.Shells), TaskDir: e.TaskDir, Bash: slices.Clone(e.Bash)}
}

// foldFrom folds the complete lines after e.Offset into e (shells when main, else tokens) and advances the offset.
func foldFrom(path string, e *scanEntry, main bool) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close() // read-only handle: a close error loses nothing
	if _, err := f.Seek(e.Offset, io.SeekStart); err != nil {
		return err
	}
	fold := newFolder(e)
	add := fold.add
	if main {
		add = fold.addMain
	}
	n, err := textutil.ScanRawLines(f, true, add)
	if main {
		fold.saveBash()
	}
	e.Offset += n
	return err
}

// meta returns the sidecar meta and workflowPhase, re-reading the .meta.json only when its size or mtime moved.
func (c *scanCache) meta(e *scanEntry, transcriptPath string) (subagentMeta, string) {
	info, err := os.Stat(metaPath(transcriptPath))
	if err != nil {
		return subagentMeta{}, ""
	}
	size, mtime := info.Size(), info.ModTime().UnixNano()
	if e.MetaOK && e.MetaSize == size && e.MetaMtime == mtime {
		return e.Meta, e.Phase
	}
	raw, err := os.ReadFile(metaPath(transcriptPath))
	if err != nil {
		return subagentMeta{}, ""
	}
	e.Meta, e.Phase = parseMeta(raw)
	e.MetaOK, e.MetaSize, e.MetaMtime = true, size, mtime
	c.touch()
	return e.Meta, e.Phase
}

// activity returns lastActivity(path, cwd), cached per cwd and home since both shorten the paths it shows.
func (c *scanCache) activity(e *scanEntry, path, cwd string) Activity {
	home, _ := os.UserHomeDir()
	key := cwd + "\x00" + home
	if e.ActOK && e.ActKey == key {
		if e.Act == nil {
			return Activity{}
		}
		return *e.Act
	}
	act := lastActivity(path, cwd)
	e.ActOK, e.ActKey, e.Act = true, key, &act
	c.touch()
	return act
}

// launchedDispatch renders the record file name; a settled record is read once and then served from Disp.
func (c *scanCache) launchedDispatch(name string, now time.Time) (Dispatch, bool) {
	if c.Disp == nil {
		c.Disp = map[string]*cachedDispatch{}
	}
	path := filepath.Join(paths.DispatchDir(), name)
	info, err := os.Stat(path)
	if err != nil {
		return Dispatch{}, false
	}
	size, mtime := info.Size(), info.ModTime().UnixNano()
	if e := c.Disp[name]; e != nil && e.Size == size && e.MtimeNS == mtime {
		d := e.dispatch()
		d.Task = strings.TrimSpace(contractNote(d.ID) + " " + d.Task)
		return d, true
	}
	rec, err := agent.ReadNamed(name)
	if err != nil {
		return Dispatch{}, false
	}
	d := dispatchBase(rec, "", now)
	if rec.Status != statusRunning {
		c.Disp[name] = newCachedDispatch(d, size, mtime)
		c.touch()
	}
	d.Task = strings.TrimSpace(contractNote(rec.ID) + " " + d.Task)
	return applySignal(d, rec, now), true
}
