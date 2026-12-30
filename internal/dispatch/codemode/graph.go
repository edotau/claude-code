package codemode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	graphserve "github.com/edotau/claude-code/internal/tools/codegraph/serve"
)

const (
	sliceCacheTTL          = 30 * time.Second
	sliceCacheCap          = 128
	sliceCacheMaxStampFile = 32
	sliceCacheMaxBytes     = 256 << 10
)

type sliceCacheEntry struct {
	Key     string
	Expires time.Time
	Result  graph.Result
}

type sliceCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	cap     int
	entries map[string]sliceCacheEntry
}

var defaultSliceCache = &sliceCache{
	ttl:     sliceCacheTTL,
	cap:     sliceCacheCap,
	entries: make(map[string]sliceCacheEntry, 32),
}

func cloneSliceResult(res graph.Result) graph.Result {
	res.Snapshot.Langs = maps.Clone(res.Snapshot.Langs)
	if res.Snapshot.Langs == nil {
		res.Snapshot.Langs = make(map[graph.Lang]int)
	}
	res.Notes = slices.Clone(res.Notes)
	res.Slices = slices.Clone(res.Slices)
	return res
}

func (c *sliceCache) get(key, path string, now time.Time) (graph.Result, bool) {
	c.mu.Lock()
	entry, ok := c.entries[key]
	if ok && !now.Before(entry.Expires) {
		delete(c.entries, key)
	}
	c.mu.Unlock()
	if ok && now.Before(entry.Expires) {
		return cloneSliceResult(entry.Result), true
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > sliceCacheMaxBytes {
		return graph.Result{}, false
	}
	data, err := readSliceBytes(path, sliceCacheMaxBytes)
	var disk sliceCacheEntry
	if err != nil || len(data) > sliceCacheMaxBytes || json.Unmarshal(data, &disk) != nil ||
		disk.Key != key || !now.Before(disk.Expires) || len(disk.Result.Slices) == 0 {
		return graph.Result{}, false
	}
	if until := now.Add(c.ttl); until.Before(disk.Expires) {
		disk.Expires = until
	}
	c.put(disk)
	return cloneSliceResult(disk.Result), true
}

func (c *sliceCache) put(entry sliceCacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cap <= 0 {
		return
	}
	if len(c.entries) >= c.cap {
		clear(c.entries)
	}
	c.entries[entry.Key] = entry
}

// sliceWrites tracks disk cache writes still in flight; Hub.Close waits for them so a short-lived process keeps them.
var sliceWrites sync.WaitGroup

// save keeps res in memory now and writes the disk copy in the background, off the caller's response path.
func (c *sliceCache) save(key, path string, now time.Time, res graph.Result) {
	entry := sliceCacheEntry{Key: key, Expires: now.Add(24 * time.Hour), Result: cloneSliceResult(res)}
	data, err := json.Marshal(entry)
	if err != nil || len(data) > sliceCacheMaxBytes {
		return
	}
	entry.Expires = now.Add(c.ttl)
	c.put(entry)
	stored := entry.Result
	sliceWrites.Go(func() {
		if !persistableSlice(stored, data) {
			return
		}
		if err := fsx.WriteAtomicNoSync(path, data, 0600); err != nil {
			slog.Debug("graph slice cache write", "error", err)
		}
	})
}

func persistableSlice(res graph.Result, data []byte) bool {
	scrubber := redact.NewScrubber()
	if _, matches := scrubber.Scrub(string(data)); matches != 0 {
		return false
	}
	for _, slice := range res.Slices {
		if _, matches := scrubber.Scrub(slice.Body); matches != 0 {
			return false
		}
	}
	return true
}

// sliceFingerprint covers direct files and the checkout's graph generation; discovery queries have open dependencies.
func sliceFingerprint(stateDir string, q graph.Query) string {
	key, _, _ := sliceKey(stateDir, q)
	return key
}

// graphDBs memoizes each state dir and canonical checkout's graph database path, which is fixed for a process.
var graphDBs sync.Map

func graphDB(stateDir, root string) (string, error) {
	k := stateDir + "\x00" + root
	if db, ok := graphDBs.Load(k); ok {
		return db.(string), nil
	}
	db, _, _, err := paths.GraphDBPath(stateDir, root)
	if err == nil {
		graphDBs.Store(k, db)
	}
	return db, err
}

// sliceKey is the fingerprint, the files it reads and their stat stamps, taken before reading them.
func sliceKey(stateDir string, q graph.Query) (key string, inputs []string, stamps string) {
	if !q.NoCallers || q.Grep != "" || len(q.Targets) > sliceCacheMaxStampFile || !codegraph.IsFileSliceTargets(q.Root, q.Targets) {
		return "", nil, ""
	}
	db, err := graphDB(stateDir, q.Root)
	if err != nil || stateDir == "" {
		return "", nil, ""
	}
	inputs = sliceInputs(db, q)
	stamps = fileStamps(inputs)
	b := appendSliceCacheKey([]byte("slice-v1:"+paths.BuildStamp+"\x00"), stateDir, q)
	for _, path := range []string{db, db + "-wal"} {
		info, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			b = append(b, 0)
		} else if err != nil {
			return "", nil, ""
		} else {
			b = fmt.Appendf(b, "|%s:%d:%d", path, info.ModTime().UnixNano(), info.Size())
		}
	}
	for _, rel := range []string{"layers.toml", "internal/assets/layers.toml"} {
		data, err := readSliceBytes(filepath.Join(q.Root, rel), 2<<20)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", nil, ""
		}
		b = append(b, fsx.SHA256Bytes(data)...)
	}
	for _, target := range q.Targets {
		hash := sliceTargetHash(q.Root, target)
		if hash == "" {
			return "", nil, ""
		}
		b = append(b, hash...)
	}
	return fsx.SHA256Bytes(b), inputs, stamps
}

// sliceInputs are the files a slice fingerprint reads: the graph database, its WAL, layer rules and the targets.
func sliceInputs(db string, q graph.Query) []string {
	files := []string{db, db + "-wal", filepath.Join(q.Root, "layers.toml"), filepath.Join(q.Root, "internal/assets/layers.toml")}
	for _, target := range q.Targets {
		file, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(target), "file:"), "#")
		if base, _, ok := strings.Cut(file, ":"); ok {
			file = base
		}
		files = append(files, filepath.Join(q.Root, file))
	}
	return files
}

// fileStamps is each file's modification time and size, or "-" when it cannot be read, so an edit changes it.
func fileStamps(files []string) string {
	b := make([]byte, 0, 24*len(files))
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			b = append(b, '-', 0)
			continue
		}
		b = strconv.AppendInt(b, info.ModTime().UnixNano(), 10)
		b = append(b, ':')
		b = strconv.AppendInt(b, info.Size(), 10)
		b = append(b, 0)
	}
	return string(b)
}

func sliceTargetHash(root, target string) string {
	file, _, _ := strings.Cut(strings.TrimPrefix(strings.TrimSpace(target), "file:"), "#")
	if base, _, ok := strings.Cut(file, ":"); ok {
		if _, err := os.Stat(filepath.Join(root, file)); !errors.Is(err, os.ErrNotExist) {
			return ""
		}
		file = base
	}
	if !filepath.IsLocal(file) {
		return ""
	}
	path := filepath.Join(root, file)
	canonical, err := fsx.Canonical(path)
	if err != nil || canonical != path {
		return ""
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 2<<20 {
		return ""
	}
	data, err := readSliceBytes(path, 2<<20)
	if err != nil || len(data) > 2<<20 {
		return ""
	}
	return fsx.SHA256Bytes(data)
}

func readSliceBytes(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("slice cache input exceeds %d bytes", limit)
	}
	return data, err
}

type mcpGraphSliceArgs struct {
	Targets      []string `json:"targets,omitempty" jsonschema:"file:line, file:start-end, file#Lline, file#Symbol, file, symbol names, or path scopes with grep"`
	Target       string   `json:"target,omitempty" jsonschema:"Single target shorthand when slicing one symbol or file"`
	Grep         string   `json:"grep,omitempty" jsonschema:"Search pattern whose matching enclosing declarations are sliced in one call"`
	FixedStrings bool     `json:"fixed_strings,omitempty" jsonschema:"Treat grep pattern as a literal string"`
	Root         string   `json:"root,omitempty" jsonschema:"Optional repository root directory (default: current repo)"`
	Callers      int      `json:"callers,omitempty" jsonschema:"Maximum direct callers per symbol (default 5)"`
	NoCallers    bool     `json:"no_callers,omitempty" jsonschema:"Omit direct caller spans"`
	MaxLines     int      `json:"max_lines,omitempty" jsonschema:"Maximum lines per sliced body (default 160, -1 unbounded)"`
	ContextLines int      `json:"context_lines,omitempty" jsonschema:"Fallback context radius for non-declaration lines (default 15)"`
	Tests        bool     `json:"tests,omitempty" jsonschema:"Include test symbols and test callers"`
	Limit        int      `json:"limit,omitempty" jsonschema:"Maximum slices returned (default 200, 12 for grep, -1 unbounded)"`
}

// registerGraphTools mounts direct in-process graph_slice on the harness Meta-MCP server.
func registerGraphTools(s *mcp.Server) {
	tool := &mcp.Tool{
		Name:        graphserve.ToolSlice,
		Description: "Extract complete enclosing Go/Python/TS/Markdown declaration bodies plus direct caller spans in one call.",
		Annotations: ReadOnlyToolAnn("Slice Declarations and Callers"),
	}
	mcp.AddTool(s, tool, func(ctx context.Context, req *mcp.CallToolRequest, in mcpGraphSliceArgs) (*mcp.CallToolResult, graph.Result, error) {
		if strings.TrimSpace(in.Root) == "" {
			in.Root = mcpCallCwd(ctx, req, "")
		}
		res, err := execSlice(ctx, in)
		if err != nil {
			return nil, graph.Result{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: graphserve.Format(res)}},
		}, res, nil
	})
}

func execSlice(ctx context.Context, in mcpGraphSliceArgs) (graph.Result, error) {
	targets := in.Targets
	if len(targets) == 0 && in.Target != "" {
		targets = []string{in.Target}
	}
	root := paths.RepoRootOrDir(in.Root)
	if canonical, err := fsx.Canonical(root); err == nil {
		root = canonical
	}
	stateDir := paths.StateDir()
	q := graph.Query{
		Op:           graph.OpSlice,
		Root:         root,
		Targets:      targets,
		Grep:         in.Grep,
		FixedStrings: in.FixedStrings,
		Callers:      in.Callers,
		NoCallers:    in.NoCallers,
		MaxLines:     in.MaxLines,
		ContextLines: in.ContextLines,
		Tests:        in.Tests,
		Limit:        in.Limit,
		ReadOnlySync: true,
	}
	key, inputs, stamps := sliceKey(stateDir, q)
	if ctx.Err() != nil {
		return graph.Result{}, ctx.Err()
	}
	if key == "" {
		return codegraph.NewService(stateDir).Query(ctx, q)
	}
	path := filepath.Join(stateDir, "graph", "slices", key[:2]+".json")
	now := time.Now()
	if cached, ok := defaultSliceCache.get(key, path, now); ok {
		return cached, nil
	}
	res, err := codegraph.NewService(stateDir).Query(ctx, q)
	if err != nil {
		return res, err
	}
	if len(res.Slices) > 0 && len(res.Unresolved) == 0 && !slices.ContainsFunc(res.Slices, func(s graph.CodeSlice) bool {
		return len(s.Callers) > 0
	}) && stamps == fileStamps(inputs) {
		defaultSliceCache.save(key, path, now, res)
	}
	return res, nil
}

func appendSliceCacheKey(b []byte, stateDir string, q graph.Query) []byte {
	b = append(b, stateDir...)
	b = append(b, 0)
	b = append(b, q.Root...)
	b = append(b, 0)
	b = append(b, q.Grep...)
	for _, t := range q.Targets {
		b = append(b, 0)
		b = append(b, t...)
	}
	b = append(b, 1)
	b = strconv.AppendBool(b, q.FixedStrings)
	b = append(b, ',')
	b = strconv.AppendInt(b, int64(q.Callers), 10)
	b = append(b, ',')
	b = strconv.AppendBool(b, q.NoCallers)
	b = append(b, ',')
	b = strconv.AppendBool(b, q.Tests)
	b = append(b, ',')
	b = strconv.AppendInt(b, int64(q.MaxLines), 10)
	b = append(b, ',')
	b = strconv.AppendInt(b, int64(q.ContextLines), 10)
	b = append(b, ',')
	return strconv.AppendInt(b, int64(q.Limit), 10)
}
