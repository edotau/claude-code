package ctxstore

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	defaultExecTimeout = 30 * time.Second
	maxExecTimeout     = 10 * time.Minute
	maxBatchWorkers    = 4
)

var execInterpreters = map[string][2]string{
	"bash":       {"bash", "-c"},
	"shell":      {"bash", "-c"},
	"sh":         {"sh", "-c"},
	"python":     {"python3", "-c"},
	"python3":    {"python3", "-c"},
	"py":         {"python3", "-c"},
	"javascript": {"node", "-e"},
	"nodejs":     {"node", "-e"},
	"node":       {"node", "-e"},
	"js":         {"node", "-e"},
}

// Execute runs a script in bash/sh/python/javascript/go, indexes full scrubbed output, and returns a bounded preview.
func (s *Store) Execute(ctx context.Context, req memo.CtxExecRequest) (memo.CtxExecResult, error) {
	lang := strings.ToLower(strings.TrimSpace(cmp.Or(req.Language, "bash")))
	if strings.TrimSpace(req.Code) == "" && strings.TrimSpace(req.File) == "" {
		return memo.CtxExecResult{}, errors.New("ctxstore: code or file is required")
	}
	wt := NormalizeWorktree(cmp.Or(req.Worktree, s.workdir))
	sid := cmp.Or(strings.TrimSpace(req.SessionID), FallbackSessionID(wt))
	previewCap := cmp.Or(req.MaxOutputBytes, s.config(wt).MaxPreviewBytes)
	timeout := resolveExecTimeout(req.TimeoutMS)
	_ = s.Prune(ctx, wt) // retention runs here and in Search and Batch; the hook's spill has no time for it
	started := time.Now()
	procRes, runErr, timedOut, err := s.runLanguage(ctx, lang, req.Code, req.File, req.Args, filepath.FromSlash(wt), timeout)
	if err != nil {
		return memo.CtxExecResult{}, err
	}
	elapsed := time.Since(started).Milliseconds()
	full := s.scrub(joinStreams(procRes.Stdout, procRes.Stderr, runErr, timedOut, timeout))
	outPath := s.indexExecOutput(ctx, req, sid, wt, lang, full, started, elapsed)
	preview, truncated := CompactPreview(full, previewCap, outPath)
	exitCode := normalizeExitCode(procRes.ExitCode, runErr, timedOut)
	ok := exitCode == 0 && !timedOut && runErr == nil
	_ = s.RecordEvent(ctx, memo.CtxEvent{
		SessionID: sid, Worktree: wt, Agent: cmp.Or(req.Agent, "harness"),
		Kind: "execution", Tool: "ctx_execute", Key: lang, Path: cmp.Or(outPath, req.File),
		OK: ok, ExitCode: exitCode, RawBytes: len(full), ReturnedBytes: len(preview), Body: preview,
	})
	return memo.CtxExecResult{
		Schema: memo.CtxSchema, OK: ok, ExitCode: exitCode, DurationMS: elapsed, Language: lang,
		Intent: req.Intent, Path: outPath, RawBytes: len(full), ReturnedBytes: len(preview),
		Truncated: truncated, Output: preview,
	}, nil
}

func (s *Store) indexExecOutput(
	ctx context.Context, req memo.CtxExecRequest, sid, wt, lang, full string, started time.Time, elapsed int64,
) string {
	if len(full) == 0 || s.readOnly {
		return ""
	}
	sourceID := fmt.Sprintf("exec:%s-%d", lang, started.UnixMilli())
	if req.File != "" {
		sourceID = "exec:" + filepath.ToSlash(req.File)
	}
	idxRes, err := s.Index(ctx, memo.CtxIndexRequest{
		Schema: memo.CtxSchema, SessionID: sid, Worktree: wt, Agent: req.Agent,
		Kind: "execution", Label: cmp.Or(req.Intent, fmt.Sprintf("%s (%dms)", lang, elapsed)),
		Path: sourceID, Content: full,
	})
	if err != nil {
		return ""
	}
	return idxRes.Path
}

func (s *Store) runLanguage(
	ctx context.Context, lang, code, file string, args []string, dir string, timeout time.Duration,
) (proc.Result, error, bool, error) {
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	env := append(os.Environ(), "CODEMODE=on")
	if len(s.extraEnv) > 0 {
		env = append(env, s.extraEnv...)
	}
	if lang == "go" || lang == "golang" {
		res, err := runGoSnippet(runCtx, code, file, args, dir, env)
		return res, err, errors.Is(runCtx.Err(), context.DeadlineExceeded), nil
	}
	interp, ok := execInterpreters[lang]
	if !ok {
		return proc.Result{}, nil, false, fmt.Errorf("ctxstore: unsupported language %q (want bash|sh|python|javascript|go)", lang)
	}
	argv, err := buildInterpreterArgs(interp, code, file, args, dir)
	if err != nil {
		return proc.Result{}, nil, false, err
	}
	res, runErr := proc.Run(runCtx, proc.Spec{Name: interp[0], Args: argv, Dir: dir, Env: env})
	return res, runErr, errors.Is(runCtx.Err(), context.DeadlineExceeded), nil
}

func buildInterpreterArgs(interp [2]string, code, file string, args []string, dir string) ([]string, error) {
	if strings.TrimSpace(file) != "" && strings.TrimSpace(code) == "" {
		p := file
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		return append([]string{p}, args...), nil
	}
	if interp[0] == "node" {
		return append([]string{interp[1], code, "--"}, args...), nil
	}
	if interp[0] == "bash" || interp[0] == "sh" {
		return append([]string{interp[1], code, interp[0]}, args...), nil // the word after the code is $0
	}
	return append([]string{interp[1], code}, args...), nil
}

func runGoSnippet(ctx context.Context, code, file string, args []string, dir string, env []string) (proc.Result, error) {
	if strings.TrimSpace(file) != "" && strings.TrimSpace(code) == "" {
		p := file
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		return proc.Run(ctx, proc.Spec{Name: "go", Args: append([]string{"run", p}, args...), Dir: dir, Env: env})
	}
	tmpDir, err := os.MkdirTemp("", "ctxstore-go-*")
	if err != nil {
		return proc.Result{}, err
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()
	mainFile := filepath.Join(tmpDir, "main.go")
	if err := fsx.WriteAtomic(mainFile, []byte(wrapGoSnippet(code)), 0o600); err != nil {
		return proc.Result{}, err
	}
	return proc.Run(ctx, proc.Spec{Name: "go", Args: append([]string{"run", mainFile}, args...), Dir: dir, Env: env})
}

func wrapGoSnippet(src string) string {
	if _, err := parser.ParseFile(token.NewFileSet(), "", src, parser.PackageClauseOnly); err == nil {
		return src
	}
	if strings.Contains(src, "func main(") {
		return "package main\n\n" + src + "\n"
	}
	return "package main\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n\nfunc main() {\n" + src + "\n}\n"
}

func resolveExecTimeout(timeoutMS int) time.Duration {
	if timeoutMS <= 0 {
		return defaultExecTimeout
	}
	return min(time.Duration(timeoutMS)*time.Millisecond, maxExecTimeout)
}

func joinStreams(stdout, stderr []byte, runErr error, timedOut bool, timeout time.Duration) string {
	var parts []string
	if out := strings.TrimRight(string(stdout), "\r\n"); out != "" {
		parts = append(parts, out)
	}
	if errStr := strings.TrimRight(string(stderr), "\r\n"); errStr != "" {
		parts = append(parts, "[stderr]\n"+errStr)
	}
	if timedOut {
		parts = append(parts, fmt.Sprintf("[timed out after %s]", timeout))
	} else if runErr != nil && len(stdout) == 0 && len(stderr) == 0 {
		parts = append(parts, "[error] "+runErr.Error())
	}
	return strings.Join(parts, "\n")
}

func normalizeExitCode(code int, runErr error, timedOut bool) int {
	if timedOut {
		return 124
	}
	if code != 0 {
		return code
	}
	if runErr != nil {
		return 1
	}
	return 0
}

type batchCmdOutput struct {
	text   string
	failed bool
}

// Batch runs shell commands concurrently (or serially), indexes combined output, and filters by optional RRF queries.
func (s *Store) Batch(ctx context.Context, req memo.CtxBatchRequest) (memo.CtxBatchResult, error) {
	cmds := cleanStrings(req.Commands)
	if len(cmds) == 0 {
		return memo.CtxBatchResult{}, errors.New("ctxstore: at least one command is required")
	}
	wt := NormalizeWorktree(cmp.Or(req.Worktree, s.workdir))
	sid := cmp.Or(strings.TrimSpace(req.SessionID), FallbackSessionID(wt))
	cfg := s.config(wt)
	previewCap := cmp.Or(req.MaxOutputBytes, cfg.MaxPreviewBytes)
	timeout := resolveExecTimeout(req.TimeoutMS)
	_ = s.Prune(ctx, wt)
	started := time.Now()
	workers := min(len(cmds), maxBatchWorkers)
	if req.Serial {
		workers = 1
	}
	dir := filepath.FromSlash(wt)
	outs, _ := parallel.Map(ctx, workers, cmds, func(cctx context.Context, cmd string) (batchCmdOutput, error) {
		res, runErr, timedOut, _ := s.runLanguage(cctx, "bash", cmd, "", nil, dir, timeout)
		code := normalizeExitCode(res.ExitCode, runErr, timedOut)
		body := s.scrub(joinStreams(res.Stdout, res.Stderr, runErr, timedOut, timeout))
		block := fmt.Sprintf("=== Command: %s (exit %d) ===\n%s\n", s.scrub(cmd), code, body)
		return batchCmdOutput{text: block, failed: code != 0}, nil
	})
	elapsed := time.Since(started).Milliseconds()
	combined, failed := joinBatchOutputs(outs)
	batchPath := fmt.Sprintf("batch:%d", started.UnixMilli())
	if !s.readOnly && len(combined) > 0 {
		if idxRes, err := s.Index(ctx, memo.CtxIndexRequest{
			Schema: memo.CtxSchema, SessionID: sid, Worktree: wt, Agent: req.Agent,
			Kind: "batch", Label: fmt.Sprintf("batch: %d commands", len(cmds)),
			Path: batchPath, Content: combined,
		}); err == nil {
			batchPath = idxRes.Path
		}
	}
	content, truncated := s.renderBatchContent(ctx, combined, batchPath, wt, sid, req.Queries, req.Limit, previewCap)
	_ = s.RecordEvent(ctx, memo.CtxEvent{
		SessionID: sid, Worktree: wt, Agent: cmp.Or(req.Agent, "harness"),
		Kind: "batch", Tool: "ctx_batch", Path: batchPath, OK: failed == 0,
		RawBytes: len(combined), ReturnedBytes: len(content), Body: content,
	})
	return memo.CtxBatchResult{
		Schema: memo.CtxSchema, CommandsRun: len(cmds), Failed: failed, DurationMS: elapsed,
		Path: batchPath, RawBytes: len(combined), ReturnedBytes: len(content),
		Truncated: truncated, Content: content,
	}, nil
}

func joinBatchOutputs(outs []batchCmdOutput) (string, int) {
	parts := make([]string, len(outs))
	failed := 0
	for i, o := range outs {
		parts[i] = o.text
		if o.failed {
			failed++
		}
	}
	return strings.Join(parts, "\n"), failed
}

func (s *Store) renderBatchContent(
	ctx context.Context, combined, batchPath, wt, sid string, queries []string, limit, previewCap int,
) (string, bool) {
	qs := cleanStrings(queries)
	if len(qs) == 0 || s.readOnly {
		return CompactPreview(combined, previewCap, batchPath)
	}
	whereSQL, whereArgs := buildFilterSQL([]resolvedTarget{{worktree: wt, path: batchPath}}, memo.CtxScopeWorktree, sid, wt)
	ranked, err := s.runFusedQueries(ctx, qs, whereSQL, whereArgs, false)
	if err != nil || len(ranked) == 0 {
		return CompactPreview(combined, previewCap, batchPath)
	}
	hitLim := min(max(1, cmp.Or(limit, 8)), maxSearchLimit)
	hits := formatChunkHits(paginateChunks(ranked, 0, hitLim), qs, s.config(wt).MaxSnippetBytes)
	blocks := make([]string, len(hits))
	for i, h := range hits {
		blocks[i] = fmt.Sprintf("[ord %d | L%d-L%d | %s]\n%s", h.Ord, h.StartLine, h.EndLine, h.Context, h.Snippet)
	}
	joined := strings.Join(blocks, "\n\n---\n\n")
	return joined, len(joined) < len(combined)
}
