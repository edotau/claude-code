package ctxstore

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/store/sqlite"
)

type resolvedTarget struct {
	worktree string
	path     string
	isDir    bool
	isURL    bool
	isOutput bool // a stored command output, found by its path from any directory
}

// outputPrefixes start the generated path of a stored command output (exec, batch, hook spill).
var outputPrefixes = []string{"exec:", "batch:", "spill:"}

func isOutputPath(p string) bool {
	return slices.ContainsFunc(outputPrefixes, func(pre string) bool { return strings.HasPrefix(p, pre) })
}

type sourceStamp struct {
	mtimeNS int64
	sha256  string
}

type fileCandidate struct {
	absPath   string
	relPath   string
	topSubdir string
	size      int64
	mtimeNS   int64
}

type preparedSource struct {
	worktree  string
	path      string
	label     string
	kind      string
	content   string
	sha256    string
	mtimeNS   int64
	chunks    []memo.CtxChunk
	touchOnly bool
}

func isHTTPURL(s string) bool {
	low := strings.ToLower(strings.TrimSpace(s))
	return strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://")
}

func (s *Store) ensureTargetsIndexed(
	ctx context.Context, targets []string, workdir, sessionID, agent string, depth *int,
) ([]resolvedTarget, []string, int, int64, error) {
	if len(targets) == 0 {
		return nil, nil, 0, 0, nil
	}
	normWT := NormalizeWorktree(workdir)
	cfg := s.config(normWT)
	var resolved []resolvedTarget
	var skippedSet []string
	totalFiles, totalBytes := 0, int64(0)
	for _, raw := range targets {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		res, skipped, nFiles, nBytes, err := s.ensureOneTarget(ctx, t, normWT, sessionID, agent, depth, cfg)
		if err != nil {
			return nil, nil, totalFiles, totalBytes, err
		}
		resolved = append(resolved, res)
		totalFiles += nFiles
		totalBytes += nBytes
		for _, d := range skipped {
			if !slices.Contains(skippedSet, d) {
				skippedSet = append(skippedSet, d)
			}
		}
	}
	return resolved, skippedSet, totalFiles, totalBytes, nil
}

func (s *Store) ensureOneTarget(
	ctx context.Context, target, normWT, sessionID, agent string, depth *int, cfg memo.CtxConfig,
) (resolvedTarget, []string, int, int64, error) {
	if isHTTPURL(target) {
		nFiles, nBytes, err := s.ensureURLIndexed(ctx, target, normWT, sessionID, agent, cfg)
		return resolvedTarget{worktree: normWT, path: target, isURL: true}, nil, nFiles, nBytes, err
	}
	if isOutputPath(target) {
		return resolvedTarget{path: target, isOutput: true}, nil, 0, 0, nil
	}
	absPath := target
	if !filepath.IsAbs(absPath) {
		absPath = filepath.Join(filepath.FromSlash(normWT), absPath)
	}
	absPath = filepath.Clean(absPath)
	relPath, outside := ResolveSourcePath(absPath, normWT)
	srcWT := normWT
	if outside {
		srcWT = ExternalWorktree
	}
	info, err := os.Stat(absPath)
	if err != nil {
		return resolvedTarget{worktree: srcWT, path: relPath, isDir: strings.HasSuffix(target, "/")}, nil, 0, 0, nil
	}
	if !info.IsDir() {
		nFiles, nBytes, err := s.ensureFileIndexed(ctx, absPath, relPath, srcWT, sessionID, agent, info)
		return resolvedTarget{worktree: srcWT, path: relPath}, nil, nFiles, nBytes, err
	}
	effDepth, err := effectiveScanDepth(absPath, normWT, depth, cfg)
	if err != nil {
		return resolvedTarget{}, nil, 0, 0, err
	}
	dirPrefix := relPath
	if dirPrefix != "" && !strings.HasSuffix(dirPrefix, "/") {
		dirPrefix += "/"
	}
	skipped, nFiles, nBytes, err := s.ensureDirIndexed(ctx, absPath, normWT, srcWT, sessionID, agent, effDepth, cfg)
	return resolvedTarget{worktree: srcWT, path: dirPrefix, isDir: true}, skipped, nFiles, nBytes, err
}

func effectiveScanDepth(absDir, normWT string, depth *int, cfg memo.CtxConfig) (int, error) {
	if depth == nil {
		return cfg.DefaultScanDepth, nil
	}
	d := *depth
	if d < 0 {
		return 0, fmt.Errorf("ctxstore: invalid scan depth %d", d)
	}
	normDir := NormalizeWorktree(absDir)
	isRoot := normDir == normWT || normDir == "/" || (len(normDir) == 3 && normDir[1] == ':' && normDir[2] == '/')
	if isRoot && d > cfg.DefaultScanDepth {
		return 0, fmt.Errorf("ctxstore: root scan depth %d exceeds %d; pass narrower subdirectories", d, cfg.DefaultScanDepth)
	}
	if d > cfg.MaxSubdirScanDepth {
		return 0, fmt.Errorf("ctxstore: scan depth %d exceeds max_subdir_scan_depth (%d)", d, cfg.MaxSubdirScanDepth)
	}
	return d, nil
}

func (s *Store) ensureURLIndexed(
	ctx context.Context, rawURL, normWT, sessionID, agent string, cfg memo.CtxConfig,
) (int, int64, error) {
	if s.readOnly {
		return 0, 0, nil
	}
	var exists int
	if s.db.QueryRowContext(ctx, `SELECT 1 FROM sources WHERE worktree = ? AND path = ?`, normWT, rawURL).Scan(&exists) == nil {
		return 0, 0, nil
	}
	if s.fetchURL == nil {
		return 0, 0, fmt.Errorf("ctxstore: fetch %s: this caller has no URL fetcher", rawURL)
	}
	body, err := s.fetchURL(ctx, rawURL, max(cfg.MaxAutoIndexBytes, 2<<20))
	if err != nil {
		return 0, 0, fmt.Errorf("ctxstore: fetch %s: %w", rawURL, err)
	}
	res, err := s.Index(ctx, memo.CtxIndexRequest{
		Schema: memo.CtxSchema, SessionID: sessionID, Worktree: normWT, Agent: agent,
		Kind: "web", Label: rawURL, Path: rawURL, Content: body,
	})
	if err != nil {
		return 0, 0, err
	}
	return 1, int64(res.BytesTotal), nil
}

func (s *Store) ensureFileIndexed(
	ctx context.Context, absPath, relPath, srcWT, sessionID, agent string, info fs.FileInfo,
) (int, int64, error) {
	if s.readOnly || !info.Mode().IsRegular() || IsBinaryFile(absPath) {
		return 0, 0, nil
	}
	mtimeNS := info.ModTime().UnixNano()
	var curMtime int64
	var curHash string
	err := s.db.QueryRowContext(ctx,
		`SELECT mtime_ns, sha256 FROM sources WHERE worktree = ? AND path = ?`, srcWT, relPath,
	).Scan(&curMtime, &curHash)
	if err == nil && curMtime == mtimeNS { // not the size: bytes_total is the scrubbed length
		_, _ = s.db.ExecContext(ctx, `UPDATE sources SET accessed_ts = ? WHERE worktree = ? AND path = ?`,
			time.Now().UnixMilli(), srcWT, relPath)
		return 0, 0, nil
	}
	raw, err := os.ReadFile(absPath)
	if err != nil || isBinarySample(raw[:min(len(raw), 512)]) {
		return 0, 0, nil
	}
	scrubbed := s.scrub(string(raw))
	hash := fsx.SHA256Bytes([]byte(scrubbed))
	if curHash != "" && curHash == hash {
		_, _ = s.db.ExecContext(ctx, `UPDATE sources SET mtime_ns = ?, accessed_ts = ? WHERE worktree = ? AND path = ?`,
			mtimeNS, time.Now().UnixMilli(), srcWT, relPath)
		return 0, 0, nil
	}
	prep := preparedSource{
		worktree: srcWT, path: relPath, label: relPath, kind: "file",
		content: scrubbed, sha256: hash, mtimeNS: mtimeNS,
		chunks: ChunkContent(scrubbed, relPath, "file"),
	}
	if err := s.commitPreparedSources(ctx, []preparedSource{prep}, sessionID, agent, srcWT); err != nil {
		return 0, 0, err
	}
	return 1, int64(len(scrubbed)), nil
}

func (s *Store) ensureDirIndexed(
	ctx context.Context, absDir, normWT, srcWT, sessionID, agent string, maxDepth int, cfg memo.CtxConfig,
) ([]string, int, int64, error) {
	if s.readOnly {
		return nil, 0, 0, nil
	}
	cands, skipped := scanDirCandidates(absDir, normWT, maxDepth, cfg)
	if len(cands) == 0 {
		return skipped, 0, 0, nil
	}
	stamps, err := s.loadWorktreeStamps(ctx, srcWT)
	if err != nil {
		return skipped, 0, 0, err
	}
	pending, freshPaths, pendingBytes := diffCandidates(cands, stamps)
	if cfg.MaxScanBytes > 0 && pendingBytes > cfg.MaxScanBytes {
		return skipped, 0, 0, fmt.Errorf(
			"ctxstore: %d unindexed files under %s total %s, exceeding max_scan_bytes (%s); pass narrower paths",
			len(pending), absDir, FormatBytes(pendingBytes), FormatBytes(cfg.MaxScanBytes),
		)
	}
	s.touchFreshSources(ctx, srcWT, freshPaths)
	if len(pending) == 0 {
		return skipped, 0, 0, nil
	}
	prepared, indexedFiles, indexedBytes := s.prepareCandidatesParallel(ctx, pending, srcWT)
	if err := s.commitPreparedSources(ctx, prepared, sessionID, agent, normWT); err != nil {
		return skipped, 0, 0, err
	}
	return skipped, indexedFiles, indexedBytes, nil
}

func (s *Store) loadWorktreeStamps(ctx context.Context, srcWT string) (map[string]sourceStamp, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, mtime_ns, sha256 FROM sources WHERE worktree = ?`, srcWT)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := make(map[string]sourceStamp, 64)
	for rows.Next() {
		var p string
		var st sourceStamp
		if err := rows.Scan(&p, &st.mtimeNS, &st.sha256); err != nil {
			return nil, err
		}
		out[p] = st
	}
	return out, rows.Err()
}

func diffCandidates(cands []fileCandidate, stamps map[string]sourceStamp) ([]fileCandidate, []string, int64) {
	var pending []fileCandidate
	var fresh []string
	var pendingBytes int64
	for _, c := range cands {
		if st, ok := stamps[c.relPath]; ok && st.mtimeNS == c.mtimeNS {
			fresh = append(fresh, c.relPath)
			continue
		}
		pending = append(pending, c)
		pendingBytes += c.size
	}
	return pending, fresh, pendingBytes
}

func (s *Store) touchFreshSources(ctx context.Context, srcWT string, paths []string) {
	if len(paths) == 0 {
		return
	}
	nowMS := time.Now().UnixMilli()
	_ = sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, `UPDATE sources SET accessed_ts = ? WHERE worktree = ? AND path = ?`)
		if err != nil {
			return err
		}
		defer func() { _ = stmt.Close() }()
		for _, p := range paths {
			_, _ = stmt.ExecContext(ctx, nowMS, srcWT, p)
		}
		return nil
	})
}

func (s *Store) prepareCandidatesParallel(
	ctx context.Context, pending []fileCandidate, srcWT string,
) ([]preparedSource, int, int64) {
	stamps, _ := s.loadWorktreeStamps(ctx, srcWT)
	workers := min(len(pending), 8)
	items, _ := parallel.Map(ctx, workers, pending, func(_ context.Context, c fileCandidate) (preparedSource, error) {
		raw, err := os.ReadFile(c.absPath)
		if err != nil || isBinarySample(raw[:min(len(raw), 512)]) {
			return preparedSource{}, nil
		}
		scrubbed := s.scrub(string(raw))
		hash := fsx.SHA256Bytes([]byte(scrubbed))
		if st, ok := stamps[c.relPath]; ok && st.sha256 != "" && st.sha256 == hash {
			return preparedSource{worktree: srcWT, path: c.relPath, mtimeNS: c.mtimeNS, touchOnly: true}, nil
		}
		return preparedSource{
			worktree: srcWT, path: c.relPath, label: c.relPath, kind: "file",
			content: scrubbed, sha256: hash, mtimeNS: c.mtimeNS,
			chunks: ChunkContent(scrubbed, c.relPath, "file"),
		}, nil
	})
	var out []preparedSource
	files, bytesTotal := 0, int64(0)
	for _, it := range items {
		if it.path == "" {
			continue
		}
		out = append(out, it)
		if !it.touchOnly {
			files++
			bytesTotal += int64(len(it.content))
		}
	}
	return out, files, bytesTotal
}

func (s *Store) commitPreparedSources(
	ctx context.Context, items []preparedSource, sessionID, agent, workdir string,
) error {
	if len(items) == 0 {
		return nil
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		sid = FallbackSessionID(workdir)
	}
	ag := fallbackLabel(strings.TrimSpace(agent), "harness")
	now := time.Now().UTC()
	nowMS, iso := now.UnixMilli(), now.Format(time.RFC3339)
	err := sqlite.WithTx(ctx, s.db, func(tx *sql.Tx) error {
		for _, it := range items {
			if err := upsertPreparedSource(ctx, tx, it, sid, ag, nowMS, iso); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return s.enforceSizeCeiling(ctx, int64(s.config(workdir).MaxDatabaseMB)<<20)
}

func upsertPreparedSource(
	ctx context.Context, tx *sql.Tx, it preparedSource, sid, ag string, nowMS int64, iso string,
) error {
	if it.touchOnly {
		_, err := tx.ExecContext(ctx, `UPDATE sources SET mtime_ns = ?, accessed_ts = ? WHERE worktree = ? AND path = ?`,
			it.mtimeNS, nowMS, it.worktree, it.path)
		return err
	}
	var srcID int64
	err := tx.QueryRowContext(ctx, `
		INSERT INTO sources (
			worktree, path, session_id, agent, kind, label, bytes_total, chunk_count, mtime_ns, sha256, created_ts, created_at, accessed_ts
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(worktree, path) DO UPDATE SET
			session_id = excluded.session_id,
			agent = excluded.agent,
			kind = excluded.kind,
			label = excluded.label,
			bytes_total = excluded.bytes_total,
			chunk_count = excluded.chunk_count,
			mtime_ns = excluded.mtime_ns,
			sha256 = excluded.sha256,
			accessed_ts = excluded.accessed_ts
		RETURNING id
	`, it.worktree, it.path, sid, ag, it.kind, it.label, len(it.content), len(it.chunks), it.mtimeNS, it.sha256, nowMS, iso, nowMS,
	).Scan(&srcID)
	if err != nil {
		return err
	}
	return replaceSourceChunks(ctx, tx, srcID, it.label, it.chunks)
}

func replaceSourceChunks(ctx context.Context, tx *sql.Tx, srcID int64, label string, chunks []memo.CtxChunk) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM chunks_doc WHERE source_id = ?`, srcID); err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO chunks_doc (source_id, ord, start_line, end_line, context, title, body)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()
	for i, ch := range chunks {
		title := label
		if ch.Context != "" && ch.Context != label {
			title = label + " > " + ch.Context
		}
		if _, err := stmt.ExecContext(ctx, srcID, i, max(1, ch.StartLine), max(1, ch.EndLine), ch.Context, title, ch.Text); err != nil {
			return err
		}
	}
	return nil
}

type dirScanner struct {
	absDir   string
	normWT   string
	gitRoot  string
	maxDepth int
	cfg      memo.CtxConfig
	ignored  map[string]bool
	cands    []fileCandidate
	skipped  []string
}

func scanDirCandidates(absDir, normWT string, maxDepth int, cfg memo.CtxConfig) ([]fileCandidate, []string) {
	ignored := make(map[string]bool, len(cfg.IgnoredDirs))
	for _, d := range cfg.IgnoredDirs {
		ignored[strings.ToLower(strings.TrimSpace(d))] = true
	}
	gitRoot := filepath.FromSlash(normWT)
	if _, outside := ResolveSourcePath(absDir, normWT); outside {
		gitRoot = absDir
	}
	var rootRules []gitignoreRule
	if cfg.RespectGitignore {
		rootRules = loadGitignoreRules(filepath.Join(gitRoot, ".gitignore"), "")
		rootRules = ancestorGitignore(rootRules, gitRoot, absDir)
	}
	ds := &dirScanner{
		absDir: absDir, normWT: normWT, gitRoot: gitRoot,
		maxDepth: maxDepth, cfg: cfg, ignored: ignored,
	}
	ds.walk(absDir, 0, rootRules)
	return ds.cands, ds.skipped
}

func (ds *dirScanner) walk(dir string, depth int, rules []gitignoreRule) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	active := extendDirGitignore(dir, ds.gitRoot, ds.cfg.RespectGitignore, rules)
	for _, ent := range entries {
		if ent.Type()&fs.ModeSymlink != 0 {
			continue
		}
		ds.visitEntry(dir, depth, ent, active)
	}
}

func (ds *dirScanner) visitEntry(dir string, depth int, ent fs.DirEntry, rules []gitignoreRule) {
	name := ent.Name()
	full := filepath.Join(dir, name)
	relScan, _ := filepath.Rel(ds.absDir, full)
	relScan = filepath.ToSlash(relScan)
	relGit, _ := filepath.Rel(ds.gitRoot, full)
	relGit = filepath.ToSlash(relGit)
	if ent.IsDir() {
		if (ds.cfg.SkipDotDirs && strings.HasPrefix(name, ".")) || ds.ignored[strings.ToLower(name)] || matchGitignore(rules, relGit, true) {
			return
		}
		if depth >= ds.maxDepth {
			ds.skipped = append(ds.skipped, relScan)
			return
		}
		ds.walk(full, depth+1, rules)
		return
	}
	if (ds.cfg.SkipDotDirs && strings.HasPrefix(name, ".")) || binaryExts[strings.ToLower(filepath.Ext(name))] {
		return
	}
	if name != ".gitignore" && matchGitignore(rules, relGit, false) {
		return
	}
	info, err := ent.Info()
	if err != nil || !info.Mode().IsRegular() || (ds.cfg.MaxAutoIndexBytes > 0 && info.Size() > ds.cfg.MaxAutoIndexBytes) {
		return
	}
	relWT, _ := ResolveSourcePath(full, ds.normWT)
	top := "."
	if idx := strings.IndexByte(relScan, '/'); idx > 0 {
		top = relScan[:idx]
	}
	ds.cands = append(ds.cands, fileCandidate{
		absPath: full, relPath: relWT, topSubdir: top, size: info.Size(), mtimeNS: info.ModTime().UnixNano(),
	})
}

type gitignoreRule struct {
	prefix  string
	pattern string
	negated bool
	dirOnly bool
	rooted  bool
}

func extendDirGitignore(dir, gitRoot string, enabled bool, base []gitignoreRule) []gitignoreRule {
	if !enabled || filepath.Clean(dir) == filepath.Clean(gitRoot) {
		return base
	}
	rel, err := filepath.Rel(gitRoot, dir)
	if err != nil {
		return base
	}
	local := loadGitignoreRules(filepath.Join(dir, ".gitignore"), filepath.ToSlash(rel))
	if len(local) == 0 {
		return base
	}
	out := make([]gitignoreRule, 0, len(base)+len(local))
	out = append(out, base...)
	return append(out, local...)
}

// ancestorGitignore adds the .gitignore of each directory strictly between gitRoot and absDir.
func ancestorGitignore(rules []gitignoreRule, gitRoot, absDir string) []gitignoreRule {
	rel, err := filepath.Rel(gitRoot, filepath.Dir(absDir))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return rules
	}
	dir := gitRoot
	for seg := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		dir = filepath.Join(dir, seg)
		rules = extendDirGitignore(dir, gitRoot, true, rules)
	}
	return rules
}

func loadGitignoreRules(file, baseRel string) []gitignoreRule {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var out []gitignoreRule
	for line := range strings.SplitSeq(string(raw), "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			continue
		}
		r := gitignoreRule{prefix: strings.Trim(baseRel, "/")}
		if strings.HasPrefix(trim, "!") {
			r.negated = true
			trim = strings.TrimSpace(trim[1:])
		}
		if strings.HasSuffix(trim, "/") {
			r.dirOnly = true
			trim = strings.TrimSuffix(trim, "/")
		}
		if strings.HasPrefix(trim, "/") {
			r.rooted = true
			trim = strings.TrimPrefix(trim, "/")
		} else if strings.Contains(trim, "/") {
			r.rooted = true
		}
		if trim != "" {
			r.pattern = trim
			out = append(out, r)
		}
	}
	return out
}

func matchGitignore(rules []gitignoreRule, relPath string, isDir bool) bool {
	relPath = strings.Trim(relPath, "/")
	if relPath == "" || len(rules) == 0 {
		return false
	}
	ignored := false
	for _, r := range rules {
		if r.dirOnly && !isDir && !strings.Contains(relPath, "/") {
			continue
		}
		if ruleMatchesPath(r, relPath) {
			ignored = !r.negated
		}
	}
	return ignored
}

func ruleMatchesPath(r gitignoreRule, relPath string) bool {
	cand := relPath
	if r.prefix != "" {
		if cand != r.prefix && !strings.HasPrefix(cand, r.prefix+"/") {
			return false
		}
		cand = strings.TrimPrefix(strings.TrimPrefix(cand, r.prefix), "/")
	}
	if r.rooted {
		return matchSegs(strings.Split(r.pattern, "/"), strings.Split(cand, "/"))
	}
	for seg := range strings.SplitSeq(cand, "/") {
		if ok, _ := path.Match(r.pattern, seg); ok {
			return true
		}
	}
	return false
}

// matchSegs matches glob segments to leading path segments; ** spans any depth; a matched directory covers its files.
func matchSegs(pat, segs []string) bool {
	if len(pat) == 0 {
		return true
	}
	if pat[0] == "**" {
		for i := range len(segs) + 1 {
			if matchSegs(pat[1:], segs[i:]) {
				return true
			}
		}
		return false
	}
	if len(segs) == 0 {
		return false
	}
	ok, _ := path.Match(pat[0], segs[0])
	return ok && matchSegs(pat[1:], segs[1:])
}
