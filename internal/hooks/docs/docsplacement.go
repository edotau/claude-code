// `docs-placement` redirects or notes a markdown write to a repo ROOT or an untracked <repo>/docs page; it never blocks.
package docs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/memory"

	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// rootAnchors are the stems of the markdown files tooling requires at the repo root (README.md, README.markdown).
var rootAnchors = map[string]bool{
	"readme": true, "claude": true, "claude.local": true, "agents": true, "agents.override": true, "gemini": true,
	"license": true, "licence": true, "notice": true, "changelog": true,
	"contributing": true, "code_of_conduct": true, "security": true,
}

var placementTools = map[string]bool{"write": true, "edit": true, "multiedit": true, "create": true, "apply_patch": true, "bash": true}

// withStray folds a stray-folder rewrite's command and notes into the result of the checks run on that command.
func withStray(stray, res core.Result) core.Result {
	if res.Decision == core.Block || (stray.UpdatedInput == nil && stray.SystemMessage == "") {
		return res
	}
	if res.UpdatedInput == nil {
		res.UpdatedInput = stray.UpdatedInput
	}
	res.SystemMessage = core.JoinNonEmpty("\n", stray.SystemMessage, res.SystemMessage)
	res.Context = core.JoinNonEmpty("\n", stray.Context, res.Context)
	res.Stderr = core.JoinNonEmpty("\n", stray.Stderr, res.Stderr)
	return res
}

// Placement is docs-placement: the Plan agent's note or redirect, then the plan path rewrite and template gate.
func Placement(in *core.Input) core.Result {
	if res := planAgentWrite(in); res.UpdatedInput == nil {
		return withStray(res, placementRest(in)) // res is empty or a note-only result
	} else if dest, ok := res.UpdatedInput["file_path"].(string); ok {
		return withStray(res, placement(in.WithToolField("file_path", dest))) // the redirected write still meets the plan template gate
	} else {
		return res
	}
}

// placementRest runs the redirects, stray-folder rewrite and placement check of a write the Plan agent check passed.
func placementRest(in *core.Input) core.Result {
	if res, ok := noteRedirect(in); ok {
		return res
	}
	if res, ok := storeNameRedirect(in); ok {
		return res
	}
	stray, ok := strayBash(in)
	if cmd, rewritten := stray.UpdatedInput["command"].(string); ok && rewritten {
		in = in.WithToolField("command", cmd) // the rest of Placement judges the rewritten command
	}
	return withStray(stray, placement(in))
}

// placement is the placement check, plan path rewrite and template gate on one input.
func placement(in *core.Input) core.Result {
	dest, err := planDest(in)
	var placed core.Result
	if dest == "" { // a dated plan dest is rewritten (or blocked) below, never placement-denied
		var b bytes.Buffer
		if placed = core.ExitResult(placeFiles(in, &b), b.String()); placed.Decision == core.Block {
			return strandedRedirect(in, placed)
		}
	}
	if tool := strings.ToLower(in.CanonicalTool()); tool != "write" && tool != "edit" {
		return placed
	}
	gated := planGate(in, dest, err)
	gated.Stderr = core.JoinNonEmpty("\n", placed.Stderr, gated.Stderr)
	return gated
}

// planAgentWrite redirects the Plan subagent's single Write to the plans home, else notes a write outside it.
func planAgentWrite(in *core.Input) core.Result {
	tool := strings.ToLower(in.CanonicalTool())
	if in.Nested("agent_type") != "Plan" || !placementTools[tool] {
		return core.Result{}
	}
	edits := planAgentEdits(in, tool)
	home := plansRoot()
	for _, edit := range edits {
		path := planWritePath(edit.Path, in.CWD)
		if planWriteAllowed(path, home) {
			continue
		}
		if res, ok := redirectWrite(in, planHome(in, in.CWD)); ok && len(edits) == 1 {
			return res
		}
		return core.Result{SystemMessage: assets.HookPlanAgentWrite(home)}
	}
	return core.Result{}
}

// planAgentEdits lists every path the call writes; EditedPaths drops file_path beside a patch key.
func planAgentEdits(in *core.Input, tool string) []textutil.FileEdit {
	edits := in.EditedPaths()
	if tool == "bash" {
		for _, path := range core.WrittenPathsPrecise(core.ExpandLiteralAssignments(in.ToolCommand()), in.CWD) {
			edits = append(edits, textutil.FileEdit{Path: path})
		}
	} else if p := core.ToolPath(in.ToolInput()); p != "" || len(edits) == 0 {
		if !slices.ContainsFunc(edits, func(e textutil.FileEdit) bool { return e.Path == p }) {
			edits = append(edits, textutil.FileEdit{Path: p})
		}
	}
	return edits
}

// planWriteAllowed: inside the plans home, or a markdown file in the memory store.
func planWriteAllowed(path, home string) bool {
	return filepath.IsAbs(path) && (paths.InsideDir(path, home) ||
		isMarkdownPath(path) && paths.InsideDir(path, paths.Real(paths.MemoryStoreDir())))
}

// strandedRedirect turns a placement block into the write's home: a native Write is rewritten, else it proceeds noted.
func strandedRedirect(in *core.Input, placed core.Result) core.Result {
	if res, ok := redirectWrite(in, paths.MemorySubDir("reports")); ok {
		return res
	}
	return core.Result{SystemMessage: placed.Reason, Stderr: placed.Stderr}
}

// redirectWrite sends a Claude Write of a new markdown file to its dated home (fallbackDir if the name picks none).
func redirectWrite(in *core.Input, fallbackDir string) (core.Result, bool) {
	if tool := strings.ToLower(in.CanonicalTool()); (tool != "write" && tool != "create") || in.Agent() != core.AgentClaude {
		return core.Result{}, false
	}
	from := core.ToolPath(in.ToolInput())
	abs := paths.AnchorPath(from, in.CWD)
	if _, err := os.Stat(abs); !errors.Is(err, fs.ErrNotExist) || !isMarkdownPath(abs) {
		return core.Result{}, false
	}
	base := filepath.Base(abs)
	dest := exactDest(base, planHome(in, in.CWD))
	if dest == "" {
		stem := strings.TrimSuffix(base, filepath.Ext(base))
		dest, _ = freeDated(filepath.Join(fallbackDir, time.Now().Format("2006-01-02")+"-"+paths.Slug(stem, "-", 60, "doc")))
	}
	updated := in.CloneToolInput()
	if dest == "" || updated == nil {
		return core.Result{}, false
	}
	delete(updated, "filePath")
	updated["file_path"] = dest
	msg := fmt.Sprintf("docs-placement: %s is not a home for this file; written to %s instead.", from, dest)
	return core.Result{UpdatedInput: updated, SystemMessage: msg, Context: msg}, true
}

// Resolve existing prefixes before joining the next component, so a symlink's following .. uses its real parent.
func planWritePath(path, cwd string) string {
	path = paths.ExpandHome(path)
	if path != "" && !filepath.IsAbs(path) && cwd != "" {
		path = cwd + string(filepath.Separator) + path
	}
	if !filepath.IsAbs(path) {
		return path
	}
	volume := filepath.VolumeName(path)
	real := volume + string(filepath.Separator)
	for part := range strings.SplitSeq(filepath.ToSlash(strings.TrimPrefix(path, volume)), "/") {
		real = paths.Real(filepath.Join(real, part))
	}
	return real
}

// noteRedirect rewrites a top-level native note in the memory store into feedback/ or notes/, never denying.
func noteRedirect(in *core.Input) (core.Result, bool) {
	switch strings.ToLower(in.ToolName) {
	case "write", "edit", "multiedit", "read":
	default:
		return core.Result{}, false
	}
	from := in.Nested("tool_input", "file_path")
	if from == "" {
		return core.Result{}, false
	}
	folder := memory.NoteFolder(filepath.Base(from))
	if folder == "" {
		return core.Result{}, false
	}
	abs := paths.AnchorPath(from, in.CWD)
	base := filepath.Base(abs)
	if !paths.SameFile(filepath.Dir(abs), paths.MemoryStoreDir()) {
		return core.Result{}, false
	}
	updated := in.CloneToolInput()
	if updated == nil {
		return core.Result{}, false
	}
	dest := filepath.Join(paths.MemoryStoreDir(), folder, base)
	updated["file_path"] = dest
	return core.Result{UpdatedInput: updated, SystemMessage: assets.HookMemoryNotePath(from, dest)}, true
}

// storeNameRedirect renames a NEW file in the store's handoffs/, reports/ or worktrees/ to YYYY-MM-DD-<name>.
func storeNameRedirect(in *core.Input) (core.Result, bool) {
	from := in.Nested("tool_input", "file_path")
	if from == "" || strings.ToLower(in.ToolName) != "write" {
		return core.Result{}, false
	}
	abs := paths.AnchorPath(from, in.CWD)
	dir, base := filepath.Dir(abs), filepath.Base(abs)
	name := memory.DatedName(base, time.Now())
	if name == base { // pure string check first: most writes are already dated or exempt
		return core.Result{}, false
	}
	if !mayBeStoreSubdir(dir) {
		return core.Result{}, false
	}
	if _, err := os.Stat(abs); err == nil {
		return core.Result{}, false
	}
	hit, realDir, store := false, paths.FoldCase(paths.Real(dir)), paths.MemoryStoreDir()
	for _, f := range []string{"handoffs", "reports", "worktrees"} {
		hit = hit || realDir == paths.FoldCase(paths.Real(filepath.Join(store, f)))
	}
	updated := in.CloneToolInput()
	if !hit || updated == nil {
		return core.Result{}, false
	}
	dest := freeName(filepath.Join(dir, name))
	updated["file_path"] = dest
	return core.Result{UpdatedInput: updated, SystemMessage: assets.HookMemoryStoreName(from, dest)}, true
}

func mayBeStoreSubdir(dir string) bool {
	switch strings.ToLower(filepath.Base(dir)) {
	case "handoffs", "reports", "worktrees":
		return true
	}
	fi, err := os.Lstat(dir)
	return err == nil && fi.Mode()&os.ModeSymlink != 0
}

// freeName returns path, or the first free <stem>-2<ext>, -3, … when path exists.
func freeName(path string) string {
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext)
	for n, p := 2, path; ; n, p = n+1, fmt.Sprintf("%s-%d%s", stem, n, ext) {
		if _, err := os.Stat(p); err != nil {
			return p
		}
	}
}

// placeFiles gates markdown writes at a repo root; fails open on anything unclear — never worth wedging on.
func placeFiles(in *core.Input, stderr io.Writer) int {
	tool := strings.ToLower(in.ToolName)
	if tool != "" && !placementTools[tool] {
		return core.ExitProceed
	}
	ctx, cancel := core.HookContext("docs-placement")
	defer cancel()
	if tool == "apply_patch" {
		return docsPlacementPatch(ctx, in, stderr)
	}
	if tool == "bash" {
		return docsPlacementBash(ctx, in, stderr)
	}
	return docsPlacementPath(ctx, in, in.Nested("tool_input", "file_path"), stderr)
}

// docsPlacementBash checks every markdown file a shell command writes (redirect, tee, sed -i, cp, mv).
func docsPlacementBash(ctx context.Context, in *core.Input, stderr io.Writer) int {
	for _, path := range core.WrittenPathsPrecise(in.ToolCommand(), in.CWD) {
		if code := docsPlacementPath(ctx, in, path, stderr); code != core.ExitProceed {
			return code
		}
	}
	return core.ExitProceed
}

// docsPlacementPatch checks every file an apply_patch payload adds, updates or moves to.
func docsPlacementPatch(ctx context.Context, in *core.Input, stderr io.Writer) int {
	for _, e := range in.EditedPaths() {
		if e.Kind == textutil.PatchDelete {
			continue
		}
		if code := docsPlacementPath(ctx, in, e.Path, stderr); code != core.ExitProceed {
			return code
		}
	}
	return core.ExitProceed
}

func docsPlacementPath(ctx context.Context, in *core.Input, path string, stderr io.Writer) int {
	if path == "" || !isMarkdownPath(path) {
		return core.ExitProceed
	}
	path = paths.AnchorPath(path, in.CWD)
	// Canonicalize: a write spelled through a symlink would never equal git's realpath and would pass the gate.
	abs := paths.Real(path)
	dir, base := filepath.Dir(abs), filepath.Base(abs)
	// The harness's own docs/ holds only images, templates and reference; anything else there is a retired home.
	config := paths.Real(paths.ConfigDir())
	if harnessDocs := filepath.Join(config, "docs"); paths.Within(abs, harnessDocs) {
		return harnessDocsPlacement(ctx, in, stderr, config, harnessDocs, abs, base)
	}
	if paths.FoldCase(dir) == paths.FoldCase(paths.Real(paths.MemoryStoreDir())) { // dir is Real already; the store is its own repo, so root notes pass
		return core.ExitProceed
	}
	return repoDocsPlacement(ctx, in, stderr, dir, base, abs)
}

// repoDocsPlacement gates the two shapes: a repo ROOT, and <root>/docs — the rest of the tree is the project's own.
func repoDocsPlacement(ctx context.Context, in *core.Input, stderr io.Writer, dir, base, abs string) int {
	root, _ := paths.CheckoutOf(dir)
	if root == "" {
		return core.ExitProceed
	}
	rel, ok := paths.RelWithin(root, abs)
	if !ok {
		return core.ExitProceed
	}
	rel = filepath.ToSlash(rel)
	atRoot := dir == root
	// anchors are exempt only at the repo root
	if atRoot && rootAnchors[strings.ToLower(strings.TrimSuffix(base, filepath.Ext(base)))] {
		return core.ExitProceed
	}
	inDocs := strings.HasPrefix(paths.FoldCase(rel), "docs/")
	if !atRoot && !inDocs {
		return core.ExitProceed
	}
	if !stranded(ctx, root, rel, abs, inDocs) {
		return core.ExitProceed
	}

	return blockPlacement(stderr, base, assets.HookDocsWhere(dir, inDocs), planHome(in, root))
}

// harnessDocsPlacement gates writes under harness docs/: images, templates, reference and tracked files pass.
func harnessDocsPlacement(ctx context.Context, in *core.Input, stderr io.Writer, config, harnessDocs, abs, base string) int {
	for _, tier := range []string{"images", "templates", "reference"} {
		if paths.Within(abs, filepath.Join(harnessDocs, tier)) {
			return core.ExitProceed
		}
	}
	if tracked, err := isTracked(ctx, config, strings.TrimPrefix(abs, config+string(filepath.Separator))); tracked || err != nil || ctx.Err() != nil {
		return core.ExitProceed
	}
	return blockPlacement(stderr, base, assets.HookDocsRetired(harnessDocs), planHome(in, config))
}

// stranded: a new untracked root file or ignored docs/ page; any existing file is the owner's.
func stranded(ctx context.Context, root, rel, abs string, inDocs bool) bool {
	if _, statErr := os.Stat(abs); statErr == nil {
		return false
	}
	if inDocs {
		ignored, _ := isIgnored(ctx, root, rel) // true only when git answered cleanly
		return ignored && ctx.Err() == nil
	}
	// A git error (e.g. a `.git` git itself rejects) fails open: only a clean ls-files answer blocks a new file.
	tracked, err := isTracked(ctx, root, rel)
	return !tracked && err == nil && ctx.Err() == nil
}

// blockPlacement prints where a stranded markdown write belongs: the one exact path when its name picks a kind.
func blockPlacement(stderr io.Writer, base, where, home string) int {
	_, _ = io.WriteString(stderr, assets.HookDocsPlacement(assets.DocsPlacement{Base: base, Where: where, Dest: exactDest(base, home), Home: home,
		Reports: paths.MemorySub("reports", "YYYY-MM-DD-<name>.md"), Handoffs: paths.MemorySub("handoffs", "YYYY-MM-DD-<topic>.md")}))
	return core.ExitBlock
}

// exactDest is the free dated plan, report or handoff path a kind word in base picks ("" when it picks none).
func exactDest(base, home string) string {
	stem, day := strings.TrimSuffix(base, filepath.Ext(base)), time.Now().Format("2006-01-02")
	var prefix string
	switch {
	case hasNameToken(base, "plan", "plans"):
		prefix = filepath.Join(home, day+"-"+paths.Slug(stem, "-", 60, "plan"))
	case hasNameToken(base, "report", "reports", "audit", "review", "findings"):
		prefix = paths.MemorySub("reports", day+"-"+paths.Slug(stem, "-", 60, "report"))
	case hasNameToken(base, "handoff", "handoffs"):
		prefix = paths.MemorySub("handoffs", day+"-"+paths.Slug(stem, "-", 60, "handoff"))
	default:
		return ""
	}
	dest, err := freeDated(prefix)
	if err != nil {
		return ""
	}
	return dest
}

func isMarkdownPath(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext == ".md" || ext == ".markdown"
}

// isTracked reports whether git lists rel (repo-RELATIVE, slash-separated) at root; err is git's failure.
func isTracked(ctx context.Context, root, rel string) (bool, error) {
	// :(literal) stops a glob-shaped name ("*.md") from matching another tracked file and passing the untracked write.
	out, err := proc.RunGit(ctx, root, "ls-files", "--", ":(literal)"+rel)
	return err == nil && strings.TrimSpace(out) != "", err
}

// isIgnored reports whether rel is ignored AND untracked (check-ignore skips tracked paths); err is git's failure.
func isIgnored(ctx context.Context, root, rel string) (bool, error) {
	_, err := proc.RunGit(ctx, root, "check-ignore", "-q", "--", rel)
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return err == nil, err
}
