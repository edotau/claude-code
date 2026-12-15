package codemode

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/parallel"
)

const (
	defaultReadMaxBytes = 32 << 10
	defaultGrepLimit    = 50
	defaultGlobLimit    = 200
	maxDetachedFutures  = 16
	futureTTL           = 10 * time.Minute
)

// GoroutineReadSpec performs a zero-fork bounded file or line-range read inside run_goroutines.
type GoroutineReadSpec struct {
	Path      string `json:"path" jsonschema:"File path to read (relative to cwd or absolute)"`
	StartLine int    `json:"start_line,omitempty" jsonschema:"Optional 1-based start line"`
	EndLine   int    `json:"end_line,omitempty" jsonschema:"Optional 1-based inclusive end line"`
	MaxBytes  int    `json:"max_bytes,omitempty" jsonschema:"Byte cap on returned text (default 32768)"`
}

// GoroutineGrepSpec performs a zero-fork in-process regex or literal line scan across files or directories.
type GoroutineGrepSpec struct {
	Pattern      string   `json:"pattern" jsonschema:"Regex or literal search pattern"`
	Paths        []string `json:"paths,omitempty" jsonschema:"Files or directories to scan (default cwd)"`
	FixedStrings bool     `json:"fixed_strings,omitempty" jsonschema:"Match pattern as a literal substring"`
	Limit        int      `json:"limit,omitempty" jsonschema:"Max matched lines returned (default 50)"`
}

// GoroutineGlobSpec performs a zero-fork file glob walk skipping .git, node_modules, and vendor directories.
type GoroutineGlobSpec struct {
	Pattern string `json:"pattern" jsonschema:"Filename or relative path glob pattern (supports **)"`
	Path    string `json:"path,omitempty" jsonschema:"Root directory to walk (default cwd)"`
	Limit   int    `json:"limit,omitempty" jsonschema:"Max matched paths returned (default 200)"`
}

// GoroutineSelectSpec reduces or projects upstream After task outputs in memory without spawning a subprocess.
type GoroutineSelectSpec struct {
	From     string   `json:"from,omitempty" jsonschema:"Optional upstream task key (empty selects all After deps)"`
	Keys     []string `json:"keys,omitempty" jsonschema:"Optional object fields to keep per item"`
	Flatten  bool     `json:"flatten,omitempty" jsonschema:"Flatten nested slices and newline text outputs into items"`
	Unique   bool     `json:"unique,omitempty" jsonschema:"Deduplicate string and scalar items preserving order"`
	NonEmpty bool     `json:"non_empty,omitempty" jsonschema:"Drop empty strings, nil values, and empty slices"`
}

func execGoroutineRead(sp GoroutineReadSpec, item any) (any, error) {
	path := strings.TrimSpace(sp.Path)
	if path == "" || path == "$item" {
		path = scalarItemString(item)
	}
	if path == "" {
		return nil, errors.New("read task requires a non-empty path")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	maxB := sp.MaxBytes
	if maxB <= 0 {
		maxB = defaultReadMaxBytes
	}
	text, totalLines := sliceReadLines(string(raw), sp.StartLine, sp.EndLine)
	truncated := len(text) > maxB
	if truncated {
		for maxB > 0 && !utf8.RuneStart(text[maxB]) {
			maxB--
		}
		text = text[:maxB]
	}
	return map[string]any{
		"path": path, "lines": totalLines, "truncated": truncated, "content": text,
	}, nil
}

func sliceReadLines(body string, startLine, endLine int) (string, int) {
	lines := strings.Split(body, "\n")
	if startLine <= 0 && endLine <= 0 {
		return body, len(lines)
	}
	lo := max(0, startLine-1)
	hi := len(lines)
	if endLine > 0 && endLine < hi {
		hi = endLine
	}
	if lo >= hi {
		return "", len(lines)
	}
	return strings.Join(lines[lo:hi], "\n"), len(lines)
}

func execGoroutineGrep(ctx context.Context, sp GoroutineGrepSpec, item any) (any, error) {
	pat := strings.TrimSpace(sp.Pattern)
	if pat == "" {
		return nil, errors.New("grep task requires a non-empty pattern")
	}
	var re *regexp.Regexp
	if !sp.FixedStrings {
		var err error
		if re, err = regexp.Compile(pat); err != nil {
			return nil, fmt.Errorf("grep pattern: %w", err)
		}
	}
	roots := sp.Paths
	if len(roots) == 0 {
		if s := scalarItemString(item); s != "" {
			roots = []string{s}
		} else {
			roots = []string{"."}
		}
	}
	limit := sp.Limit
	if limit <= 0 {
		limit = defaultGrepLimit
	}
	scanLimit := limit
	if scanLimit < int(^uint(0)>>1) {
		scanLimit++
	}
	matches, err := collectGrepMatches(ctx, roots, pat, re, scanLimit)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"count": min(len(matches), limit)}
	if len(matches) > limit {
		result["truncated"] = true
		matches = matches[:limit]
	}
	result["matches"] = matches
	return result, nil
}

func collectGrepMatches(ctx context.Context, roots []string, pat string, re *regexp.Regexp, limit int) ([]string, error) {
	var out []string
	buf := make([]byte, 0, 16<<10)
	for _, root := range roots {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if werr != nil {
				return nil
			}
			if d.IsDir() {
				if shouldSkipWalkDir(d.Name(), p != root) {
					return filepath.SkipDir
				}
				return nil
			}
			if len(out) >= limit {
				return fs.SkipAll
			}
			out = scanFileMatches(p, pat, re, limit, out, buf)
			return nil
		})
		if err != nil && !errors.Is(err, fs.SkipAll) {
			return nil, err
		}
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func scanFileMatches(path, pat string, re *regexp.Regexp, limit int, out []string, buf []byte) []string {
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(buf, 16<<20)
	lineNo := 0
	for sc.Scan() && len(out) < limit {
		lineNo++
		line := sc.Text()
		matched := (re != nil && re.MatchString(line)) || (re == nil && strings.Contains(line, pat))
		if matched {
			out = append(out, fmt.Sprintf("%s:%d:%s", filepath.ToSlash(path), lineNo, strings.TrimSpace(line)))
		}
	}
	return out
}

func execGoroutineGlob(ctx context.Context, sp GoroutineGlobSpec) (any, error) {
	pat := strings.TrimSpace(sp.Pattern)
	if pat == "" {
		return nil, errors.New("glob task requires a non-empty pattern")
	}
	root := cmp.Or(strings.TrimSpace(sp.Path), ".")
	limit := sp.Limit
	if limit <= 0 {
		limit = defaultGlobLimit
	}
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if werr != nil {
			return nil
		}
		if d.IsDir() {
			if shouldSkipWalkDir(d.Name(), p != root) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			rel = p
		}
		relSlash := filepath.ToSlash(rel)
		if matchGlobPath(pat, relSlash) {
			files = append(files, filepath.ToSlash(p))
			if len(files) >= limit {
				return fs.SkipAll
			}
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.SkipAll) {
		return nil, err
	}
	slices.Sort(files)
	return map[string]any{"count": len(files), "files": files}, nil
}

func shouldSkipWalkDir(name string, nonRoot bool) bool {
	if !nonRoot {
		return false
	}
	return strings.HasPrefix(name, ".") || name == "node_modules" || name == "vendor"
}

func matchGlobPath(pattern, rel string) bool {
	if !strings.Contains(pattern, "**") {
		ok, _ := filepath.Match(pattern, rel)
		if ok {
			return true
		}
		if !strings.Contains(pattern, "/") {
			ok, _ = filepath.Match(pattern, filepath.Base(rel))
			return ok
		}
		return false
	}
	prefix, suffix, _ := strings.Cut(pattern, "**")
	prefix = strings.TrimSuffix(prefix, "/")
	suffix = strings.TrimPrefix(suffix, "/")
	if prefix != "" && !strings.HasPrefix(rel, prefix+"/") && rel != prefix {
		return false
	}
	if suffix == "" {
		return true
	}
	ok, _ := filepath.Match(suffix, filepath.Base(rel))
	if ok {
		return true
	}
	return rel == suffix || strings.HasSuffix(rel, "/"+suffix)
}

func execGoroutineSelect(sp GoroutineSelectSpec, deps map[string]any) (any, error) {
	items := collectSelectSources(sp.From, deps, sp.Flatten)
	if len(sp.Keys) > 0 {
		items = projectSelectKeys(items, sp.Keys)
	}
	if sp.NonEmpty {
		items = filterNonEmpty(items)
	}
	if sp.Unique {
		items = dedupeSelectItems(items)
	}
	return map[string]any{"count": len(items), "items": items}, nil
}

func collectSelectSources(from string, deps map[string]any, flatten bool) []any {
	if len(deps) == 0 {
		return []any{}
	}
	keys := make([]string, 0, len(deps))
	if f := strings.TrimSpace(from); f != "" {
		if _, ok := deps[f]; ok {
			keys = append(keys, f)
		}
	} else {
		for k := range deps {
			keys = append(keys, k)
		}
		slices.Sort(keys)
	}
	var out []any
	for _, k := range keys {
		val := deps[k]
		if flatten {
			out = append(out, extractItemSlice(val)...)
		} else {
			out = append(out, val)
		}
	}
	return out
}

func projectSelectKeys(items []any, keys []string) []any {
	out := make([]any, 0, len(items))
	for _, it := range items {
		m, ok := it.(map[string]any)
		if !ok {
			out = append(out, it)
			continue
		}
		proj := make(map[string]any, len(keys))
		for _, k := range keys {
			if v, exists := m[k]; exists {
				proj[k] = v
			}
		}
		out = append(out, proj)
	}
	return out
}

func filterNonEmpty(items []any) []any {
	out := make([]any, 0, len(items))
	for _, it := range items {
		switch v := it.(type) {
		case nil:
		case string:
			if strings.TrimSpace(v) != "" {
				out = append(out, v)
			}
		case []any:
			if len(v) > 0 {
				out = append(out, v)
			}
		default:
			out = append(out, v)
		}
	}
	return out
}

func dedupeSelectItems(items []any) []any {
	seen := make(map[string]bool, len(items))
	out := make([]any, 0, len(items))
	for _, it := range items {
		raw, _ := json.Marshal(it)
		key := string(raw)
		if !seen[key] {
			seen[key] = true
			out = append(out, it)
		}
	}
	return out
}

func resolveOverItems(overExpr string, deps map[string]any) ([]any, error) {
	head, field, hasField := strings.Cut(strings.TrimSpace(overExpr), ".")
	val, ok := deps[head]
	if !ok {
		return nil, fmt.Errorf("over target %q not found in upstream after outputs", overExpr)
	}
	if hasField {
		m, isMap := val.(map[string]any)
		if !isMap {
			return nil, fmt.Errorf("over field %q requires object output from %q", field, head)
		}
		val = m[field]
	}
	return extractItemSlice(val), nil
}

func extractItemSlice(val any) []any {
	switch v := val.(type) {
	case nil:
		return nil
	case []any:
		return v
	case []string:
		out := make([]any, len(v))
		for i, s := range v {
			out[i] = s
		}
		return out
	case ScriptResult:
		return splitNonEmptyLines(v.Stdout)
	case string:
		return splitNonEmptyLines(v)
	case map[string]any:
		for _, k := range []string{"items", "files", "matches"} {
			if sub, ok := v[k]; ok {
				return extractItemSlice(sub)
			}
		}
		return []any{v}
	default:
		return []any{v}
	}
}

func splitNonEmptyLines(s string) []any {
	var out []any
	for line := range strings.SplitSeq(strings.TrimSpace(s), "\n") {
		if t := strings.TrimSpace(line); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func scalarItemString(item any) string {
	switch v := item.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		for _, k := range []string{"path", "file", "key", "value"} {
			if s, ok := v[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func execOverItems(
	ctx context.Context, overExpr string, deps map[string]any, workers int,
	runItem func(context.Context, int, any) (any, error),
) (any, error) {
	items, err := resolveOverItems(overExpr, deps)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return map[string]any{"count": 0, "items": []any{}}, nil
	}
	type indexedItem struct {
		idx int
		val any
	}
	work := make([]indexedItem, len(items))
	for i, it := range items {
		work[i] = indexedItem{idx: i, val: it}
	}
	lim := min(max(1, workers), len(work))
	out, err := parallel.Map(ctx, lim, work, func(c context.Context, it indexedItem) (any, error) {
		return runItem(c, it.idx, it.val)
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"count": len(out), "items": out}, nil
}

func autoDedupeKey(sp GoroutinesTaskSpec) string {
	raw, err := json.Marshal(struct {
		Script string               `json:"script,omitempty"`
		Lang   string               `json:"lang,omitempty"`
		Call   string               `json:"call,omitempty"`
		Args   map[string]any       `json:"args,omitempty"`
		Slice  *mcpGraphSliceArgs   `json:"slice,omitempty"`
		Read   *GoroutineReadSpec   `json:"read,omitempty"`
		Grep   *GoroutineGrepSpec   `json:"grep,omitempty"`
		Glob   *GoroutineGlobSpec   `json:"glob,omitempty"`
		Select *GoroutineSelectSpec `json:"select,omitempty"`
		Prompt string               `json:"prompt,omitempty"`
	}{
		Script: sp.Script, Lang: sp.Language, Call: sp.Call, Args: sp.Args, Slice: sp.Slice,
		Read: sp.Read, Grep: sp.Grep, Glob: sp.Glob, Select: sp.Select, Prompt: sp.Prompt,
	})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return "auto:" + hex.EncodeToString(sum[:8])
}

type goroutineFuture struct {
	id        string
	done      chan struct{}
	res       GoroutinesResult
	err       error
	createdAt time.Time
}

func (h *Hub) startDetachedGoroutines(ctx context.Context, req GoroutinesRequest) (GoroutinesResult, error) {
	req.Detach = false
	bgCtx := context.WithoutCancel(ctx)
	timeout := scriptMaxTimeout
	if req.TimeoutMS > 0 {
		timeout = min(time.Duration(req.TimeoutMS)*time.Millisecond, scriptMaxTimeout)
	}
	h.mu.Lock()
	if h.futures == nil {
		h.futures = make(map[string]*goroutineFuture)
	}
	h.pruneExpiredFuturesLocked(time.Now())
	h.futureSeq++
	id := fmt.Sprintf("fut-%d-%d", time.Now().UnixMilli(), h.futureSeq)
	fut := &goroutineFuture{id: id, done: make(chan struct{}), createdAt: time.Now()}
	h.futures[id] = fut
	h.mu.Unlock()
	go func() {
		runCtx, cancel := context.WithTimeout(bgCtx, timeout)
		defer cancel()
		fut.res, fut.err = h.ExecGoroutines(runCtx, req)
		close(fut.done)
	}()
	return GoroutinesResult{
		Schema: ScriptSchema, Status: status.WorkRunning, FutureID: id, Description: strings.TrimSpace(req.Description),
	}, nil
}

func (h *Hub) awaitDetachedGoroutines(ctx context.Context, id string, timeoutMS int) (GoroutinesResult, error) {
	h.mu.Lock()
	fut := h.futures[strings.TrimSpace(id)]
	h.mu.Unlock()
	if fut == nil {
		return GoroutinesResult{}, fmt.Errorf("unknown or expired future_id %q", id)
	}
	waitCtx := ctx
	if timeoutMS > 0 {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithTimeout(ctx, min(time.Duration(timeoutMS)*time.Millisecond, scriptMaxTimeout))
		defer cancel()
	}
	select {
	case <-fut.done:
		res := fut.res
		res.FutureID = fut.id
		return res, fut.err
	case <-waitCtx.Done():
		return GoroutinesResult{}, waitCtx.Err()
	}
}

// pruneExpiredFuturesLocked drops finished results, the oldest first past the cap; a running one is never dropped.
func (h *Hub) pruneExpiredFuturesLocked(now time.Time) {
	for id, fut := range h.futures {
		select {
		case <-fut.done:
			if now.Sub(fut.createdAt) > futureTTL {
				delete(h.futures, id)
			}
		default:
		}
	}
	for len(h.futures) >= maxDetachedFutures {
		var oldestDoneID string
		var oldestDoneAt time.Time
		for id, fut := range h.futures {
			select {
			case <-fut.done:
				if oldestDoneID == "" || fut.createdAt.Before(oldestDoneAt) {
					oldestDoneID, oldestDoneAt = id, fut.createdAt
				}
			default:
			}
		}
		if oldestDoneID == "" {
			return
		}
		delete(h.futures, oldestDoneID)
	}
}
