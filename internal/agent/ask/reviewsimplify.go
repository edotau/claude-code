package ask

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/review/source"
	"github.com/edotau/claude-code/internal/dev/worktree"
)

// simplifyGateTimeout bounds the simplify stage's build and vet, as worktree's own gate runs are.
const simplifyGateTimeout = 20 * time.Minute

// simplifyOut is the simplify stage: its content delta, the leaf's change lines and its cost.
type simplifyOut struct {
	Nothing bool       `json:"nothing_to_cut,omitempty"`
	Files   int        `json:"files"`
	Added   int        `json:"added"`
	Removed int        `json:"removed"`
	Changes []string   `json:"changes,omitempty"`
	Tokens  int        `json:"tokens"`
	Ms      int64      `json:"duration_ms"`
	usage   wire.Usage // the stage's own tokens, added to the job record once the stage is joined
	gateErr error      // the static gate's failure after the stage; the loop rechecks it once the fix rounds ran
}

// writeSimplify prints the simplify stage: nothing to cut, or its delta, the leaf's change lines and its cost.
func writeSimplify(b *strings.Builder, s *simplifyOut) {
	switch {
	case s == nil:
		return
	case s.Nothing:
		b.WriteString("simplify: nothing to cut\n")
		return
	}
	fmt.Fprintf(b, "simplify: %d file(s) changed, +%d -%d lines\n", s.Files, s.Added, s.Removed)
	for _, c := range s.Changes {
		b.WriteString(c)
		b.WriteByte('\n')
	}
	fmt.Fprintf(b, "simplify stage: fix %d tokens, %s\n", s.Tokens, (time.Duration(s.Ms) * time.Millisecond).Round(time.Second))
}

// simplifyWrote: did the stage change land's patch id? An unread id falls back to the file count.
func simplifyWrote(before, after string, files int) bool {
	if before == "" || after == "" {
		return files > 0
	}
	return before != after
}

// simplifyStage is the simplify detector, one cleanup leaf, then build and vet; it runs in round 1.
type simplifyStage struct {
	root, cwd, base, fixer string
}

// run hands the lane's findings to one leaf working in a copy; only its in-scope hunks reach the lane, then the gate.
func (s simplifyStage) run(ctx context.Context) (*simplifyOut, error) {
	lane, err := laneHunks(ctx, s.root, s.cwd, s.base)
	if err != nil {
		return nil, err
	}
	findings, scope, err := simplifyFindings(s.base, s.root, s.cwd, lane)
	if err != nil {
		return nil, err
	}
	if len(findings) == 0 {
		return &simplifyOut{Nothing: true}, nil
	}
	files, err := diffFiles(ctx, s.cwd, s.base)
	if err != nil {
		return nil, err
	}
	before := contentSnapshot(s.root, files)
	out := &simplifyOut{}
	dropped, leafErr := s.isolated(ctx, scope, func(dir string) error {
		env, err := askLeaf(s.fixer, dir, simplifyPrompt(dir, findings, scopeLines(scope)), wire.HandbackSchema(true))
		if err == nil && env.Error != nil {
			err = fmt.Errorf("leaf %s: %s: %s", s.fixer, env.Error.Kind, env.Error.Message)
		}
		out.usage = derefUsage(env.Usage)
		out.Changes, out.Tokens = simplifyLines(env), usageTokens(out.usage)
		return err
	})
	for _, f := range dropped {
		line := "simplify: reverted out-of-scope edit " + f
		loopLogf("%s", line)
		out.Changes = append(out.Changes, line)
	}
	s.delta(ctx, before, out)
	out.gateErr = s.gate(ctx)
	return out, leafErr
}

// delta counts what the stage changed: the diff's files before it, plus any file the leaf newly touched.
func (s simplifyStage) delta(ctx context.Context, before map[string]string, out *simplifyOut) {
	after, _ := diffFiles(ctx, s.cwd, s.base)
	for _, f := range after {
		if _, ok := before[f]; !ok && filepath.IsLocal(f) { // outside the diff until now: its content was the base's
			before[f], _ = gitReadRaw(ctx, s.root, "show", s.base+":"+f)
		}
	}
	for _, hunks := range changedFiles(ctx, s.root, before) {
		out.Files++
		for _, h := range hunks {
			out.Added, out.Removed = out.Added+h.added, out.Removed+h.removed
		}
	}
}

// gate builds and vets the Go packages the diff touches; none touched runs nothing (an empty scope is the repo).
func (s simplifyStage) gate(ctx context.Context) error {
	pkgs, err := goPackages(ctx, s.root, s.cwd, s.base)
	if err != nil || len(pkgs) == 0 {
		return err
	}
	gctx, cancel := context.WithTimeout(ctx, simplifyGateTimeout)
	defer cancel()
	run, err := worktree.RunStaticGate(gctx, s.root, pkgs)
	if err != nil {
		return fmt.Errorf("static gate %s: %w", run.Gate, err)
	}
	if run.Exit == nil || *run.Exit == 0 {
		return nil
	}
	var b strings.Builder
	for _, f := range run.Failures {
		fmt.Fprintf(&b, "\n  %s:%d %s", f.File, f.Line, f.Text)
	}
	return fmt.Errorf("static gate `%s` exit %d%s", run.Gate, *run.Exit, b.String())
}

// simplifyScan is the part of `review simplify --json` the stage reads.
type simplifyScan struct {
	Files []struct {
		File       string           `json:"file"`
		Complexity []source.Finding `json:"complexity"`
		Quality    struct {
			Smells []source.Smell `json:"smells"`
		} `json:"quality"`
	} `json:"files"`
}

// simplifyFindings is the detector's findings inside the lane's hunks, plus those hunks for each file that kept one.
func simplifyFindings(base, root, cwd string, lane map[string][]hunk) ([]string, map[string][]hunk, error) {
	var out, errb bytes.Buffer
	// exit 1 = a file not analyzed; with no --fail there is no findings-present code, so non-zero is never clean
	if rc := source.RunSimplify([]string{"--base", base, "--json"}, &out, &errb); rc != 0 {
		return nil, nil, fmt.Errorf("detector exit %d: %s", rc, cmp.Or(strings.TrimSpace(errb.String()), "a file was not analyzed"))
	}
	var scan simplifyScan
	if err := json.Unmarshal(out.Bytes(), &scan); err != nil {
		return nil, nil, fmt.Errorf("detector output: %w", err)
	}
	var lines []string
	kept := map[string][]hunk{}
	for _, f := range scan.Files {
		abs := f.File // repo-relative in the brief, as the lane's scope keys are: the leaf works in a copy
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(cwd, abs)
		}
		rel, _ := filepath.Rel(root, abs)
		add := func(line int, text string) {
			if line > 0 && inRanges(lane[rel], line, line) {
				lines, kept[rel] = append(lines, text), lane[rel]
			}
		}
		for _, c := range f.Complexity {
			add(c.Line, fmt.Sprintf("%s:%d [%s] %s: %s", rel, c.Line, strings.ToUpper(c.Severity), c.Rule, oneLine(c.Message)))
		}
		for _, sm := range f.Quality.Smells {
			var n int
			_, _ = fmt.Sscanf(sm.Location, "line %d", &n)
			add(n, fmt.Sprintf("%s (%s) [%s] %s: %s", rel, sm.Location, strings.ToUpper(sm.Severity), sm.Type, oneLine(sm.Message)))
		}
	}
	return lines, kept, nil
}

// simplifyPrompt is the cleanup leaf's fixed instruction, the detector findings and the lines it may edit.
func simplifyPrompt(root string, findings, scope []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Simplify the change in the working tree at %s, using the detector findings below.\n"+
		"Apply only cuts you can prove safe; before each, state the assumption that makes it safe. "+
		"Prefer reusing an existing helper over a new one and fold duplicates into the original. "+
		"Never remove or weaken a test, an error message or its wrapped cause, or a comment that records a gotcha, "+
		"unit or invariant. No renames, no reformatting, no behaviour change. Check with compile and vet only; "+
		fixerNoTests+" Never git stash, checkout, reset, restore or commit.\n\nFindings:\n", root)
	for _, f := range findings {
		b.WriteString(f)
		b.WriteByte('\n')
	}
	b.WriteString("\nEdit only these files and lines (repo-relative, as the files are now); any other edit is dropped:\n")
	for _, l := range scope {
		b.WriteString(l)
		b.WriteByte('\n')
	}
	return b.String()
}

// simplifyLines renders the leaf's typed changes and UNFIXED line; the text parse is only for a missing handback.
func simplifyLines(env wire.Envelope) []string {
	if env.Handback == nil {
		return changeLines(env.Answer)
	}
	var items []string
	for _, s := range env.Handback.Unfixed {
		if s = oneLine(s); s != "" && !strings.EqualFold(s, "none") {
			items = append(items, s)
		}
	}
	out := make([]string, 0, len(env.Handback.Changes)+1)
	for _, c := range env.Handback.Changes {
		out = append(out, c.String())
	}
	unfixed := strings.Join(items, "; ")
	if unfixed == "" {
		unfixed = env.Handback.Status
		if unfixed == "DONE" {
			unfixed = "none"
		}
	}
	return append(out, "UNFIXED: "+unfixed)
}

// changeLineRE is a cleanup leaf's report line: "file:line — what — assumption" or the final "UNFIXED:" line.
var changeLineRE = regexp.MustCompile(`^(?:[-*]\s+)?(\S+:\d+\s+—\s.*|UNFIXED:.*)$`)

// changeLines keeps legacy answers readable when the cleanup leaf has no typed handback.
func changeLines(answer string) []string {
	var out []string
	for l := range strings.Lines(answer) {
		if m := changeLineRE.FindStringSubmatch(strings.TrimSpace(strings.ReplaceAll(l, "`", ""))); m != nil {
			out = append(out, m[1])
		}
	}
	return out
}

func (d *reviewLoop) simplify(ctx context.Context) error {
	if d.o.Commit != "" && !commitIsHead(ctx, d.root, d.o.Commit) { // base X^ would let the leaf edit every file changed since X
		loopLogf("simplify skipped: --commit %s is not HEAD", d.o.Commit)
		return nil
	}
	base, err := d.baseRef(ctx)
	if err != nil {
		loopLogf("simplify skipped: %v", err)
		return nil
	}
	setReviewProgress(d.job, "round 1: simplify")
	s := simplifyStage{root: d.root, cwd: d.cwd, base: base, fixer: d.fixer}
	before := patchOf(d.root, base)
	dirty, dirtyErr := dirtyPaths(ctx, d.root)
	start := time.Now()
	out, err := s.run(ctx)
	commitErr := d.commitSimplify(ctx, dirty, dirtyErr, base)
	return d.finishSimplify(base, before, start, out, err, commitErr)
}

func (d *reviewLoop) finishSimplify(base, before string, start time.Time, out *simplifyOut, err, commitErr error) error {
	files := 0
	if out != nil {
		out.Ms = time.Since(start).Milliseconds()
		addReviewUsage(d.job, out.usage)
		files = out.Files
		if out.gateErr != nil && commitErr == nil {
			loopLogf("simplify: %v; rechecked on the final tree", out.gateErr)
		}
	}
	d.simp = out
	if err != nil {
		loopLogf("simplify: %v", err)
		d.simpFailed = true
	}
	if commitErr != nil {
		d.simpFailed = true
		return commitErr
	}
	if simplifyWrote(before, patchOf(d.root, base), files) {
		loopLogf("simplify changed the tree; round 1 reviews the simplified tree")
	}
	return nil
}

func commitIsHead(ctx context.Context, root, commit string) bool {
	c, err := gitRead(ctx, root, "rev-parse", "--verify", "--end-of-options", commit+"^{commit}")
	h, herr := headOf(ctx, root)
	return err == nil && herr == nil && strings.TrimSpace(c) == h
}

// commitSimplify commits the stage's edits in a linked lane, so round 1's base..<sha> diff holds them.
func (d *reviewLoop) commitSimplify(ctx context.Context, before map[string]struct{}, beforeErr error, base string) error {
	if d.o.Uncommitted || (cmp.Or(d.o.Base, d.o.Commit) == "" && (beforeErr != nil || len(before) > 0)) {
		return nil // working-tree scopes keep simplify edits uncommitted for round 1's HEAD diff
	}
	n, err := d.commitDirtied(ctx, before, beforeErr, "simplify edits", "refactor(review): simplify before round 1")
	if err != nil {
		return err
	}
	if n > 0 {
		loopLogf("committed %d simplified file(s)", n)
		if d.o.Commit != "" || (d.o.Base != "" && d.o.Base != "main") { // HEAD moved: pin non-lane scopes to captured base
			d.o.Base, d.o.Commit = base, ""
		}
	}
	return nil
}
