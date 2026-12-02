package instruction

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/sqlite"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

const (
	guidanceReadTimeout = 150 * time.Millisecond
	// guidanceRefreshBudget bounds the stale-DB rebuild a lexical Search may run before reading.
	guidanceRefreshBudget = 300 * time.Millisecond
	// GuidanceOpenTag wraps dense retrieved guidance blocks injected into prompts and briefs.
	GuidanceOpenTag  = "<system-guidance>"
	GuidanceCloseTag = "</system-guidance>"
)

// QueryOptions controls a read-only dense lookup against guidance.db.
type QueryOptions struct {
	Root        string
	WorkDir     string
	Query       string
	Paths       []string
	Role        string
	SkipCore    bool
	PathOnly    bool
	BudgetChars int
	MaxSections int
	ExcludeKeys map[string]bool
	SkipNative  bool // drop native sources (Claude Code loads them itself) before ranking and budgeting
}

// Hit is one ranked section returned from guidance.db.
type Hit struct {
	Section
	Reason string  `json:"reason"` // "path", "lexical", or "path+lexical"
	Score  float64 `json:"score"`
}

// Key uniquely identifies a section for per-session dedup.
func (h Hit) Key() string { return h.File + "#" + h.Heading }

// Search queries guidance.db read-only, combining deterministic path globs with weighted FTS5 BM25.
func Search(opts QueryOptions) ([]Hit, error) {
	m, mHash, err := LoadManifest(opts.Root)
	if err != nil || !m.IsEnabled() {
		return nil, err
	}
	return searchLoaded(opts, m, mHash)
}

// searchLoaded is Search with the manifest its caller already loaded, so one call parses it once.
func searchLoaded(opts QueryOptions, m Manifest, mHash string) ([]Hit, error) {
	root, err := filepath.Abs(opts.Root)
	if err != nil {
		return nil, err
	}
	if opts.WorkDir == "" {
		opts.WorkDir, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	db, err := openCurrent(root, opts.PathOnly, m, mHash)
	if err != nil || db == nil {
		return nil, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), guidanceReadTimeout)
	defer cancel()
	return searchDB(ctx, db, root, opts, m)
}

// openCurrent opens guidance.db read-only (nil when absent), first rebuilding it when the sources' stamp has moved.
func openCurrent(root string, pathOnly bool, m Manifest, mHash string) (*sql.DB, error) {
	dbPath := DBPath(root)
	open := func() (*sql.DB, error) {
		if !paths.IsFile(dbPath) {
			return nil, nil
		}
		return sqlite.Open(dbPath, sqlite.Options{ReadOnly: true, Busy: guidanceReadTimeout})
	}
	db, err := open()
	if pathOnly {
		return db, err
	}
	if err == nil && db != nil {
		ctx, cancel := context.WithTimeout(context.Background(), guidanceReadTimeout)
		got, at := metaValue(ctx, db, metaStamp), metaValue(ctx, db, metaStampAt)
		cancel()
		if got != "" && stampFresh(at) { // no stamp or an old check: go straight to the content check
			if want, serr := sourceStamp(root, m, mHash); serr == nil && got == want {
				return db, nil
			}
		}
		_ = db.Close()
	}
	refreshGuidance(root, false)
	return open()
}

// refreshGuidance rebuilds a stale guidance.db within the budget; PathOnly, no DB/manifest, failure or timeout skip it.
func refreshGuidance(root string, pathOnly bool) {
	if pathOnly || (!paths.FileExists(DBPath(root)) && !paths.FileExists(ManifestPath(root))) {
		return
	}
	refreshMu.Lock()
	if done, ok := refreshing[root]; ok { // coalesce: wait on the rebuild already running for this root
		refreshMu.Unlock()
		select {
		case <-done:
		case <-time.After(guidanceRefreshBudget):
		}
		return
	}
	done := make(chan struct{})
	refreshing[root] = done
	refreshMu.Unlock()
	_, _ = parallel.Within(context.Background(), guidanceRefreshBudget, func(ctx context.Context) (BuildStats, error) {
		defer func() {
			refreshMu.Lock()
			delete(refreshing, root)
			refreshMu.Unlock()
			close(done)
		}()
		return RebuildDBContext(ctx, root, false)
	})
}

var (
	refreshMu  sync.Mutex
	refreshing = map[string]chan struct{}{}
)

func searchDB(ctx context.Context, db *sql.DB, root string, opts QueryOptions, m Manifest) ([]Hit, error) {
	allowHarness := isHarnessDir(root, opts.WorkDir)
	hits := map[string]Hit{}
	if len(opts.Paths) > 0 {
		if err := collectPathHits(ctx, db, opts, allowHarness, hits); err != nil {
			return nil, err
		}
	}
	if !opts.PathOnly {
		// One read transaction: the term lookups, the ranked query and the body read see the same index, even mid-rebuild.
		tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return nil, err
		}
		terms := pickTerms(ctx, tx, opts.Query, opts.Role, m.RoleTopics)
		err = collectLexicalHits(ctx, tx, terms, opts, m, allowHarness, hits)
		if err = errors.Join(err, tx.Rollback()); err != nil {
			return nil, err
		}
	}
	if opts.SkipNative {
		maps.DeleteFunc(hits, func(_ string, h Hit) bool { return m.Native(h.File) })
	}
	return rankAndPack(hits, opts, m.Budgets), nil
}

func collectPathHits(ctx context.Context, db *sql.DB, opts QueryOptions, allowHarness bool, out map[string]Hit) error {
	rows, err := db.QueryContext(ctx, `SELECT file, heading, title, tier, scope, paths_json, tags, when_text, body, chars, priority
		FROM sections WHERE paths_json != 'null' AND paths_json != '[]'`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		sec, err := scanSection(rows)
		if err != nil {
			return err
		}
		if skipSection(sec, opts, allowHarness) {
			continue
		}
		if g := matchedGlob(sec.Globs, opts.Paths, opts.WorkDir); g != "" {
			key := sec.File + "#" + sec.Heading
			out[key] = Hit{Section: sec, Reason: "path", Score: 1000 + float64(sec.Priority) + globSpecificity(g)}
		}
	}
	return rows.Err()
}

// globSpecificity is a tie-break below 1.0: literal chars before the first wildcard, saturating at 99 chars.
func globSpecificity(glob string) float64 {
	lit := len(glob)
	if i := strings.IndexAny(glob, "*?[{"); i >= 0 {
		lit = i
	}
	return float64(min(lit, 99)) / 100
}

// queryer is the read surface *sql.DB and *sql.Tx share.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// lexicalFloor drops a lexical hit scoring under this share of the best one: the tail matches words, not the topic.
const lexicalFloor = 0.5

func collectLexicalHits(ctx context.Context, db queryer, terms promptTerms, opts QueryOptions, m Manifest, allowHarness bool, out map[string]Hit) error {
	if terms.match == "" {
		return nil
	}
	rows, err := db.QueryContext(ctx, `SELECT s.id, s.file, s.heading, s.title, s.tier, s.scope, s.paths_json, s.tags, s.when_text, '', s.chars, s.priority,
		-bm25(sections_fts, 3.0, 2.0, 2.5, 2.0, 1.0) AS score
		FROM sections_fts JOIN sections s ON s.id = sections_fts.rowid
		WHERE sections_fts MATCH ? AND s.tier != ? AND (? = 0 OR s.tier != ?) AND (? = 1 OR s.scope != 'harness')
		ORDER BY score * s.priority DESC`, terms.match, TierPathOnly, boolInt(opts.SkipCore), TierCore, boolInt(allowHarness))
	if err != nil {
		return nil
	} // malformed/empty query degrades cleanly
	defer rows.Close()
	added, best, perFile, off := 0, 0.0, map[string]int{}, map[string]bool{}
	var ids []int64 // the kept word-only hits: their bodies are read afterwards, not for every matching row
	for rows.Next() {
		id, sec, score, err := scanScoredSection(rows)
		if err != nil {
			return err
		}
		if skipSection(sec, opts, allowHarness) || !terms.covers(id) {
			continue
		}
		skip, judged := off[sec.File]
		if !judged { // one verdict per file: its sections share a domain
			skip = m.offDomain(sec.File, opts.Query)
			off[sec.File] = skip
		}
		if skip { // a domain source the prompt never names is not recalled
			continue
		}
		scaled := lexicalScore(sec, score)
		if scaled < best*lexicalFloor || perFile[sec.File] == maxLexicalPerFile {
			continue // capped here, before the 24-hit limit, so one large file cannot crowd the others out
		}
		if best = max(best, scaled); addLexicalHit(sec, scaled, out) {
			added++
			perFile[sec.File]++
			ids = append(ids, id)
		}
		if added == 24 {
			break
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	return fillBodies(ctx, db, ids, out)
}

// fillBodies reads the bodies of the sections ids names into their hits in one query.
func fillBodies(ctx context.Context, db queryer, ids []int64, out map[string]Hit) error {
	if len(ids) == 0 {
		return nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := db.QueryContext(ctx, `SELECT file, heading, body FROM sections WHERE id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var file, heading, body string
		if err := rows.Scan(&file, &heading, &body); err != nil {
			return err
		}
		if h, ok := out[file+"#"+heading]; ok {
			h.Body = body
			out[file+"#"+heading] = h
		}
	}
	return rows.Err()
}

// lexicalScore scales BM25 by priority so a tier step (rules 80, skills 70, 60) moves the rank; SQL orders by it.
func lexicalScore(sec Section, bm25 float64) float64 {
	return bm25 * 10 * float64(sec.Priority) / 80
}

func addLexicalHit(sec Section, adj float64, out map[string]Hit) bool {
	key := sec.File + "#" + sec.Heading
	if cur, exists := out[key]; exists {
		cur.Reason = "path+lexical"
		cur.Score += max(0, min(adj, 5)) / 1000 // tie-break only (<= 0.005): path priority and glob specificity decide first
		out[key] = cur
		return false
	}
	out[key] = Hit{Section: sec, Reason: "lexical", Score: adj}
	return true
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func skipSection(sec Section, opts QueryOptions, allowHarness bool) bool {
	if opts.SkipCore && sec.Tier == TierCore {
		return true
	}
	if sec.Scope == "harness" && !allowHarness {
		return true
	}
	return opts.ExcludeKeys[sec.File+"#"+sec.Heading]
}

func scanSection(rows *sql.Rows) (Section, error) {
	var sec Section
	var pj string
	if err := rows.Scan(&sec.File, &sec.Heading, &sec.Title, &sec.Tier, &sec.Scope, &pj,
		&sec.Tags, &sec.WhenText, &sec.Body, &sec.Chars, &sec.Priority); err != nil {
		return Section{}, err
	}
	_ = json.Unmarshal([]byte(pj), &sec.Globs)
	return sec, nil
}

func scanScoredSection(rows *sql.Rows) (int64, Section, float64, error) {
	var sec Section
	var pj string
	var score float64
	var id int64
	if err := rows.Scan(&id, &sec.File, &sec.Heading, &sec.Title, &sec.Tier, &sec.Scope, &pj,
		&sec.Tags, &sec.WhenText, &sec.Body, &sec.Chars, &sec.Priority, &score); err != nil {
		return 0, Section{}, 0, err
	}
	_ = json.Unmarshal([]byte(pj), &sec.Globs)
	return id, sec, score, nil
}

// minCutChars is the least room worth cutting a section into; below it the section is left out.
const minCutChars = 600

// maxLexicalPerFile bounds the sections of one file a prompt's words alone pull in; path matches are not counted.
const maxLexicalPerFile = 2

func rankAndPack(hits map[string]Hit, opts QueryOptions, def Budgets) []Hit {
	all := make([]Hit, 0, len(hits))
	for _, h := range hits {
		all = append(all, h)
	}
	slices.SortFunc(all, func(a, b Hit) int {
		if c := cmp.Compare(b.Score, a.Score); c != 0 {
			return c
		}
		return cmp.Compare(a.Key(), b.Key())
	})
	maxSec := cmp.Or(opts.MaxSections, def.MaxSections)
	budget := cmp.Or(opts.BudgetChars, def.MainChars)
	var packed []Hit
	used := 0
	for _, h := range all {
		if len(packed) >= maxSec {
			break
		}
		// A section over the room left is cut to it, in rank order: skipping it would promote a weaker, smaller one.
		if room := budget - used; h.Chars+len(h.File)+len(h.Heading)+16 > room {
			if room < minCutChars {
				continue
			}
			h.Body = textutil.CapRunes(h.Body, room-len(h.File)-len(h.Heading)-32, "\n…(run `claude-code index search` for full section)")
			h.Chars = len(h.Body)
		}
		packed = append(packed, h)
		used += h.Chars + len(h.File) + len(h.Heading) + 16
	}
	return packed
}

// QueryPrompt runs dense main-session prompt recall against guidance.db (skips core); workPaths add path hits.
func QueryPrompt(root, workdir, prompt string, workPaths []string, exclude map[string]bool) ([]Hit, error) {
	m, mHash, err := LoadManifest(root)
	if err != nil || !m.IsEnabled() {
		return nil, err
	}
	if len(textutil.Tokenize(prompt)) < 2 {
		return nil, nil
	}
	return searchLoaded(QueryOptions{
		Root: root, WorkDir: workdir, Query: prompt, Paths: workPaths, SkipCore: true,
		BudgetChars: m.Budgets.MainChars, MaxSections: m.Budgets.MaxSections, ExcludeKeys: exclude,
	}, m, mHash)
}

// maxPathSections bounds an edit's path rules by count; path_chars binds first, max_sections is the prompt's.
const maxPathSections = 24

// QueryPath runs deterministic PreToolUse glob matching for edited paths (<2 ms, no FTS).
func QueryPath(root, workdir string, filePaths []string, exclude map[string]bool, skipNative bool) ([]Hit, error) {
	m, mHash, err := LoadManifest(root)
	if err != nil || !m.IsEnabled() || len(filePaths) == 0 {
		return nil, err
	}
	return searchLoaded(QueryOptions{
		Root: root, WorkDir: workdir, Paths: filePaths, SkipCore: true, PathOnly: true,
		BudgetChars: m.Budgets.PathChars, MaxSections: maxPathSections, ExcludeKeys: exclude,
		SkipNative: skipNative,
	}, m, mHash)
}

// QueryCommand returns the unseen sections the manifest's triggers name for a shell command; no trigger, no db work.
func QueryCommand(root, workdir, command string, exclude map[string]bool) ([]Hit, error) {
	m, mHash, err := LoadManifest(root)
	if err != nil || !m.IsEnabled() {
		return nil, err
	}
	keys := m.triggered(command)
	if len(keys) == 0 {
		return nil, nil
	}
	if root, err = filepath.Abs(root); err != nil {
		return nil, err
	}
	db, err := openCurrent(root, true, m, mHash)
	if err != nil || db == nil {
		return nil, err
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), guidanceReadTimeout)
	defer cancel()
	opts := QueryOptions{WorkDir: workdir, ExcludeKeys: exclude, BudgetChars: m.Budgets.PathChars, MaxSections: maxPathSections}
	allowHarness, hits := isHarnessDir(root, workdir), map[string]Hit{}
	for i, key := range keys {
		file, heading, _ := strings.Cut(key, "#")
		rows, err := db.QueryContext(ctx, `SELECT file, heading, title, tier, scope, paths_json, tags, when_text, body, chars, priority
			FROM sections WHERE file = ? AND heading = ? LIMIT 1`, file, heading)
		if err != nil {
			return nil, err
		}
		var sec Section
		found := rows.Next()
		if found {
			sec, err = scanSection(rows)
		}
		if err = errors.Join(err, rows.Err(), rows.Close()); err != nil {
			return nil, err
		}
		if found && !skipSection(sec, opts, allowHarness) {
			hits[key] = Hit{Section: sec, Reason: "command", Score: 2000 - float64(i)} // manifest order
		}
	}
	return rankAndPack(hits, opts, m.Budgets), nil
}

// QueryPathUsed returns the seen sections a path matches, with no budget or section cap, for "used" marks.
func QueryPathUsed(root, workdir string, filePaths []string, seen map[string]bool) ([]Hit, error) {
	m, mHash, err := LoadManifest(root)
	if err != nil || !m.IsEnabled() || len(filePaths) == 0 || len(seen) == 0 {
		return nil, err
	}
	all, err := searchLoaded(QueryOptions{
		Root: root, WorkDir: workdir, Paths: filePaths, SkipCore: true, PathOnly: true,
		BudgetChars: math.MaxInt32, MaxSections: math.MaxInt32,
	}, m, mHash)
	var used []Hit
	for _, h := range all {
		if seen[h.Key()] {
			used = append(used, h)
		}
	}
	return used, err
}

// QueryBrief runs turn-0 Option 1 lookup for a subagent brief using its Owned:, Role:, and Task:.
func QueryBrief(root, workdir, prompt string) ([]Hit, error) {
	m, mHash, err := LoadManifest(root)
	if err != nil || !m.IsEnabled() {
		return nil, err
	}
	if workdir == "" {
		workdir, err = os.Getwd()
		if err != nil {
			return nil, err
		}
	}
	owned := Owned(prompt)
	if len(owned) > 0 {
		if expanded, err := expandOwned(owned, workdir); err == nil {
			owned = expanded
		}
	}
	role := briefHeaderValue(prompt, "Role:")
	task := briefTaskText(prompt)
	if len(owned) == 0 && len(textutil.Tokenize(task)) < 3 {
		return nil, nil
	}
	return searchLoaded(QueryOptions{
		Root: root, WorkDir: workdir, Query: task, Paths: owned, Role: role, SkipCore: true,
		BudgetChars: m.Budgets.BriefChars, MaxSections: m.Budgets.MaxSections,
	}, m, mHash)
}

func briefHeaderValue(prompt, prefix string) string {
	for line := range strings.SplitSeq(prompt, "\n") {
		if v, ok := strings.CutPrefix(line, prefix); ok {
			return strings.TrimSpace(v)
		}
		if line == "Task:" {
			break
		}
	}
	return ""
}

func briefTaskText(prompt string) string {
	if _, task, ok := strings.Cut(prompt, "\nTask:\n"); ok {
		task, _, _ = strings.Cut(task, "\n## Leaf rules")
		return strings.TrimSpace(task)
	}
	return strings.TrimSpace(prompt)
}

// FormatGuidance renders hits as a dense <system-guidance> block; empty when hits is empty.
func FormatGuidance(hits []Hit) string {
	if len(hits) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n" + GuidanceOpenTag + "\n")
	for i, h := range hits {
		if i > 0 {
			b.WriteString("\n---\n")
		}
		fmt.Fprintf(&b, "[%s § %s] (%s)\n%s\n", h.File, h.Heading, h.Reason, h.Body)
	}
	b.WriteString("Deep dive: claude-code index search \"<terms>\" [--path <file>]\n")
	b.WriteString(GuidanceCloseTag + "\n")
	return b.String()
}

// HasGuidance reports whether prompt contains an injected guidance block rather than a prose mention.
func HasGuidance(prompt string) bool {
	return strings.Contains(prompt, "\n\n"+GuidanceOpenTag+"\n") && strings.Contains(prompt, "\n"+GuidanceCloseTag)
}

// GuidanceBlock returns a dense <system-guidance> block for a brief, or "" if already present or empty.
func GuidanceBlock(root, workdir, prompt string) (string, error) {
	if HasGuidance(prompt) {
		return "", nil
	}
	hits, err := QueryBrief(root, workdir, prompt)
	if err != nil || len(hits) == 0 {
		return "", err
	}
	return FormatGuidance(hits), nil
}

// StripGuidance removes a trailing appended <system-guidance> block from prompt for task comparison.
func StripGuidance(prompt string) string {
	trimmed := strings.TrimRight(prompt, "\n")
	if !strings.HasSuffix(trimmed, GuidanceCloseTag) {
		return prompt
	}
	if before, _, ok := strings.CutLast(trimmed, "\n\n"+GuidanceOpenTag+"\n"); ok {
		return before
	}
	return prompt
}

// InjectionLog is the append-only JSONL of injected sections and used marks (no prompt text), beside guidance.db.
func InjectionLog() string { return filepath.Join(paths.StateDir(), "instruction", "injections.jsonl") }

type logRecord struct {
	TS      string  `json:"ts"`
	Event   string  `json:"event"` // "inject" or "used"
	Session string  `json:"session"`
	Key     string  `json:"key"`
	Rank    int     `json:"rank,omitempty"`
	Score   float64 `json:"score,omitempty"`
	Source  string  `json:"source,omitempty"` // hit reason, or the used signal ("path")
}

// rotateLockWait keeps a rotation inside the 2 s guidance hook budget.
const rotateLockWait = 200 * time.Millisecond

// rotateInjectionLog moves an oversize live log to .1 under a lock, re-checking the size so a second writer skips.
func rotateInjectionLog() {
	_ = paths.WithFileLockWithin(InjectionLog()+".rotate", rotateLockWait, func() error {
		if st, err := os.Stat(InjectionLog()); err == nil && st.Size() > injectionLogCap {
			return os.Rename(InjectionLog(), InjectionLog()+".1") // one previous generation kept for the replay
		}
		return nil
	}) // a held lock means another writer is rotating: append to whichever log is live
}

// injectionLogCap is the injection log size at which LogHits rotates it to InjectionLog()+".1".
const injectionLogCap = 8 << 20

// LogHits appends one record per hit; event is "inject" (rank and score kept) or "used". Best-effort.
func LogHits(event, session, source string, hits []Hit) {
	if len(hits) == 0 {
		return
	}
	if os.MkdirAll(filepath.Dir(InjectionLog()), 0o700) != nil {
		return
	}
	f, err := os.OpenFile(InjectionLog(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	if st, err := f.Stat(); err == nil && st.Size() > injectionLogCap {
		_ = f.Close()
		rotateInjectionLog()
		if f, err = os.OpenFile(InjectionLog(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err != nil {
			return
		}
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	ts := time.Now().UTC().Format(time.RFC3339)
	for i, h := range hits {
		rec := logRecord{TS: ts, Event: event, Session: session, Key: h.Key(), Source: cmp.Or(source, h.Reason)}
		if event == "inject" {
			rec.Rank, rec.Score = i+1, h.Score
		}
		_ = enc.Encode(rec)
	}
}

// ReplayStats is the offline replay of the injection log: how many injected sections were later used.
type ReplayStats struct {
	Injected    int     `json:"injected"`
	Used        int     `json:"used"`
	UsedRate    float64 `json:"used_rate"`
	MaxUsedRank int     `json:"max_used_rank"` // lowest rank (largest number) at which a used section was injected
}

// ReplayEval counts an injection as used when a "used" record of its session and key is at or after its TS.
func ReplayEval() (ReplayStats, error) {
	recs, err := readReplayRecords()
	if err != nil {
		return ReplayStats{}, err
	}
	slices.SortStableFunc(recs, func(a, b logRecord) int { // RFC3339 sorts lexically; an inject precedes a use at one TS
		return cmp.Or(cmp.Compare(a.TS, b.TS), cmp.Compare(boolInt(b.Event == "inject"), boolInt(a.Event == "inject")))
	})
	var st ReplayStats
	latest := map[string]int{} // session+key -> rank of the latest injection not yet used
	for _, r := range recs {
		id := r.Session + "\x00" + r.Key
		if r.Event == "inject" {
			st.Injected++
			latest[id] = r.Rank + 1
		} else if rank, ok := latest[id]; ok { // a use matches the latest earlier injection only
			st.Used++
			st.MaxUsedRank = max(st.MaxUsedRank, rank-1)
			delete(latest, id)
		}
	}
	if st.Injected > 0 {
		st.UsedRate = float64(st.Used) / float64(st.Injected)
	}
	return st, nil
}

// readReplayRecords returns the inject and used records of the rotated and current injection logs.
func readReplayRecords() ([]logRecord, error) {
	var recs []logRecord
	for _, path := range []string{InjectionLog() + ".1", InjectionLog()} {
		raw, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue // nothing rotated or injected yet
		}
		if err != nil {
			return nil, err
		}
		for line := range strings.SplitSeq(string(raw), "\n") {
			var r logRecord
			if json.Unmarshal([]byte(line), &r) == nil && (r.Event == "used" || r.Event == "inject") {
				recs = append(recs, r)
			}
		}
	}
	return recs, nil
}
