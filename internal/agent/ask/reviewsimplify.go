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
	"github.com/edotau/claude-code/internal/platform/proc"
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

// run captures the detector's findings, hands them to one leaf and gates the result (gateErr, not the error); nothing
// is ever reverted.
func (s simplifyStage) run(ctx context.Context) (*simplifyOut, error) {
	findings, err := simplifyFindings(s.base, s.cwd)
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
	env, leafErr := askLeaf(s.fixer, s.root, simplifyPrompt(s.root, findings), wire.HandbackSchema(true))
	if leafErr == nil && env.Error != nil {
		leafErr = fmt.Errorf("leaf %s: %s: %s", s.fixer, env.Error.Kind, env.Error.Message)
	}
	usage := derefUsage(env.Usage)
	out := &simplifyOut{Changes: simplifyLines(env), Tokens: usageTokens(usage), usage: usage}
	s.delta(ctx, before, out)
	out.gateErr = s.gate(ctx)
	return out, leafErr
}

// delta counts what the stage changed: the diff's files before it, plus any file the leaf newly touched.
func (s simplifyStage) delta(ctx context.Context, before map[string]string, out *simplifyOut) {
	after, _ := diffFiles(ctx, s.cwd, s.base)
	for _, f := range after {
		if _, ok := before[f]; !ok && filepath.IsLocal(f) { // outside the diff until now: its content was the base's
			before[f], _ = proc.RunGitRaw(ctx, s.root, "show", s.base+":"+f)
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

// simplifyFindings runs the `review simplify` detector in process over the files changed since base, one line each.
func simplifyFindings(base, cwd string) ([]string, error) {
	var out, errb bytes.Buffer
	// exit 1 = a file not analyzed; with no --fail there is no findings-present code, so non-zero is never clean
	if rc := source.RunSimplify([]string{"--base", base, "--json"}, &out, &errb); rc != 0 {
		return nil, fmt.Errorf("detector exit %d: %s", rc, cmp.Or(strings.TrimSpace(errb.String()), "a file was not analyzed"))
	}
	var scan simplifyScan
	if err := json.Unmarshal(out.Bytes(), &scan); err != nil {
		return nil, fmt.Errorf("detector output: %w", err)
	}
	var lines []string
	for _, f := range scan.Files {
		p := f.File
		if !filepath.IsAbs(p) {
			p = filepath.Join(cwd, p)
		}
		for _, c := range f.Complexity {
			lines = append(lines, fmt.Sprintf("%s:%d [%s] %s: %s", p, c.Line, strings.ToUpper(c.Severity), c.Rule, oneLine(c.Message)))
		}
		for _, sm := range f.Quality.Smells {
			lines = append(lines, fmt.Sprintf("%s (%s) [%s] %s: %s", p, sm.Location, strings.ToUpper(sm.Severity), sm.Type,
				oneLine(sm.Message)))
		}
	}
	return lines, nil
}

// simplifyPrompt is the cleanup leaf's fixed instruction plus the detector findings.
func simplifyPrompt(root string, findings []string) string {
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
