package waves

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

type stepResult struct {
	Cmd   string   `json:"cmd"`
	Exit  int      `json:"exit"`
	Saved string   `json:"saved"`
	Tail  []string `json:"tail,omitempty"`
}

func (r *runner) fingerprint(path string) (string, error) {
	return FingerprintTree(r.lanes.dirFor(path, r.o.Dir), path)
}

// FingerprintTree hashes every file under path (a file, directory or glob) inside the checkout dir.
func FingerprintTree(dir, path string) (string, error) {
	var paths []string
	for _, pattern := range inspect.OwnedScope([]string{path}) {
		if _, err := os.Lstat(pattern); err == nil { // a literal path holding [, * or ? is not a pattern
			paths = append(paths, pattern)
			continue
		}
		matches, err := filepath.Glob(pattern)
		if err != nil {
			return "", err
		}
		paths = append(paths, matches...)
	}
	var err error
	var files []string
	for _, p := range paths {
		err = filepath.WalkDir(p, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	slices.Sort(files)
	hash := sha256.New()
	fps, err := fingerprintFiles(dir, files)
	if err != nil {
		return "", err
	}
	for i, p := range files {
		fmt.Fprintf(hash, "%s\x00%s\x00", p, fps[i])
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (r *runner) record(w WaveState, envelopes []Envelope) (WaveState, error) {
	for _, e := range envelopes {
		id := strings.TrimPrefix(e.TaskID, r.slug+"-")
		i := slices.IndexFunc(w.Leaves, func(l LeafState) bool { return l.ID == id })
		if i < 0 {
			return w, fmt.Errorf("unexpected leaf %s", e.TaskID)
		}
		l := w.Leaves[i]
		l.Status, l.DispatchID, l.Saved, l.Verdict, l.Scoped = e.Status, e.DispatchID, e.Report, "pending", e.Scoped
		l.Wrote, l.Blocked, l.SubtreeIndex = relFiles(r.lanes.leafDir(id, r.o.Dir), e.Foreign), e.Blocked, wire.SubtreeIndex{}
		if e.Handback != nil && len(e.Handback.SubtreeIndex.SubtreeIndex) > 0 {
			l.SubtreeIndex = e.Handback.SubtreeIndex
		} else if e.Status != LeafStateOK && len(l.Owns) > 0 {
			l.SubtreeIndex = wire.SubtreeIndex{SubtreeIndex: []wire.SubtreeContract{
				wire.PlaceholderContract(leafPlaceholderRoot(l.Owns[0], r.o.Dir), false),
			}}
		}
		fingerprints, err := FingerprintAll(r.fingerprint, l.Owns)
		if err != nil {
			return w, err
		}
		l.Fingerprints = fingerprints
		w = w.WithLeaf(l)
		if err := r.save(w); err != nil {
			return w, err
		}
	}
	return w, nil
}

func leafPlaceholderRoot(own, dir string) string {
	rel, err := filepath.Rel(dir, own)
	if err != nil || strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(own)
	}
	return filepath.ToSlash(rel)
}

// relFiles is vs with each absolute file made relative to dir.
func relFiles(dir string, vs []CheckViolation) []CheckViolation {
	root := paths.CanonDeep(dir)
	out := slices.Clone(vs)
	for i, v := range out {
		if !filepath.IsAbs(v.File) {
			continue
		}
		if rel, ok := paths.RelWithin(root, filepath.Join(paths.CanonDeep(filepath.Dir(v.File)), filepath.Base(v.File))); ok {
			out[i].File = rel
		}
	}
	return out
}

func (r *runner) verify(ctx context.Context, wave plans.Wave, w WaveState, specs []Spec, launchErr error) (int, error) {
	code := 0
	if launchErr != nil {
		code, w.Reason = 1, launchErr.Error()
	}
	var err error
	w, checked, err := r.checkWave(w)
	if err != nil {
		return 1, err
	}
	if checked != 0 {
		code = checked
	}
	for _, s := range specs {
		var err error
		w, err = r.verifyLeaf(ctx, w, s)
		if err != nil {
			return r.verifyError(ctx, w, err)
		}
		l := w.Leaves[slices.IndexFunc(w.Leaves, func(l LeafState) bool { return l.ID == s.ID })]
		if l.Verify != nil && l.Verify.Exit != 0 {
			code = 1
		}
		if leafFailed(l) && code == 0 {
			code = 1
		}
	}
	return r.complete(ctx, wave, w, code)
}

func (r *runner) complete(ctx context.Context, wave plans.Wave, w WaveState, code int) (int, error) {
	w, gateDir, colCode := collapseWave(ctx, r, w)
	if colCode != 0 && code == 0 {
		code = colCode
	}
	if cmd := r.gate(wave); cmd != "" {
		result, err := r.step(ctx, gateDir, cmd, fmt.Sprintf("wave-%d", w.N), nil)
		w.Verifier = &result
		if err != nil || result.Exit != 0 {
			code, w.Reason = 1, "wave gate failed"
		}
		if err != nil { // the gate never ran to an exit code: the cause is the only evidence
			w.Reason += ": " + err.Error()
		}
	}
	code, w.Status, w.Reason = waveFinalStatus(ctx, code, w.Reason)
	return code, r.finish(w)
}

func waveFinalStatus(ctx context.Context, code int, reason string) (int, string, string) {
	if ctx.Err() != nil {
		return 4, "stopped", "stopped, same command resumes"
	}
	if code == 0 {
		return 0, WaveStatePassed, reason
	}
	return code, WaveStateFailed, reason
}

// collapseWave picks passing un-collapsed lanes from w into r.o.Collapse and repoints their laneSet entries.
func collapseWave(ctx context.Context, r *runner, w WaveState) (WaveState, string, int) {
	if r.o.Collapse == "" || !r.o.Lanes {
		return w, r.o.Dir, 0
	}
	repo, err := worktree.ResolveRepo(r.o.Dir)
	if err != nil {
		w.Reason = collapseReason(w.Reason, err)
		return w, r.o.Dir, 1
	}
	names, byLane := collapsibleLanes(r.slug, w.Leaves)
	colDir := filepath.Join(repo.Root, r.o.Collapse)
	if len(names) == 0 {
		return w, colDir, 0
	}
	o, err := worktree.CollapsePick(ctx, repo, worktree.CollapseRequest{Collector: r.o.Collapse, Lanes: names, Out: r.o.Err})
	colHead := gitHeadTrim(ctx, colDir)
	applyCollapsedPick(r, &w, byLane, colDir, colHead, o)
	if err != nil {
		w.Reason = collapseReason(w.Reason, err)
		return w, colDir, 1
	}
	return w, colDir, 0
}

// collapseReason adds why the collapse failed to the wave's reason, keeping an earlier cause first.
func collapseReason(reason string, err error) string {
	why := "collapse failed: " + err.Error()
	if reason == "" {
		return why
	}
	return reason + "; " + why
}

func collapsibleLanes(slug string, leaves []LeafState) ([]string, map[string]int) {
	var names []string
	byLane := map[string]int{}
	for i, l := range leaves {
		if l.Verdict == LeafStateOK && l.Collapsed == "" {
			name := slug + "-" + l.ID
			names, byLane[name] = append(names, name), i
		}
	}
	return names, byLane
}

func gitHeadTrim(ctx context.Context, dir string) string {
	out, err := proc.RunGit(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func applyCollapsedPick(r *runner, w *WaveState, byLane map[string]int, colDir, colHead string, o worktree.PickOutcome) {
	if r.lanes.byID == nil {
		r.lanes.byID = map[string]lane{}
	}
	for _, picked := range o.Picked {
		if idx, ok := byLane[picked]; ok {
			w.Leaves[idx].Collapsed = cmp.Or(colHead, "picked")
			r.lanes.byID[w.Leaves[idx].ID] = lane{dir: colDir, base: r.state.Base}
		}
	}
	for _, dropped := range o.Dropped {
		laneName, _, _ := strings.Cut(dropped, " ")
		if idx, ok := byLane[laneName]; ok {
			w.Leaves[idx].Verdict = "failed"
		}
	}
}

func (r *runner) verifyLeaf(ctx context.Context, w WaveState, s Spec) (WaveState, error) {
	i := slices.IndexFunc(w.Leaves, func(l LeafState) bool { return l.ID == s.ID })
	l := w.Leaves[i]
	if l.Verdict == LeafStateOK {
		return w, nil
	}
	l.Verdict = "failed"
	if l.Status != LeafStateOK {
		w = w.WithLeaf(l)
		return w, r.save(w)
	}
	if l.DispatchID != "" {
		proof, err := RoutingProof(r.h.check, r.lanes.leafDir(l.ID, r.o.Dir), l.DispatchID)
		if err != nil {
			return w, err
		}
		w.Proof = append(slices.DeleteFunc(slices.Clone(w.Proof), func(p RoutingResult) bool { return p.ID == proof.ID }), proof)
		l.Mismatch, l.ElapsedMs = proof.Mismatch, proof.DurationMs
		if err = r.save(w.WithLeaf(l)); err != nil {
			return w, err
		}
	}
	passed, result, err := r.checkedLeaf(ctx, w, s)
	l.Verify = result
	if err != nil {
		return w, err
	}
	passed = passed && !slices.ContainsFunc(w.Gates, func(g inspect.GateResult) bool { return g.Status == "FAIL" })
	if leafPassed(l, w, passed) {
		if err = r.lanes.commit(ctx, l, r.o.Plan, r.o.Err); err != nil {
			return w, err
		}
		l.Verdict = LeafStateOK
	}
	w = w.WithLeaf(l)
	return w, r.save(w)
}

// checkOnce reuses the verify a release already ran for s, so its output file is written once.
func (r *runner) checkOnce(ctx context.Context, s Spec) (bool, *stepResult, error) {
	if c, ok := r.checked[s.ID]; ok {
		delete(r.checked, s.ID)
		return c.passed, c.result, nil
	}
	return r.taskCheck(ctx, s)
}

func defaultTaskCheck(s Spec) bool {
	return s.Verify == "" || s.Verify == DefaultVerify(s.Owns) || s.Verify == "claude-code agents diff --check"
}

// Only verifyLeaf, after checkWave, may reuse the union pass; dependency release still calls taskCheck directly.
func (r *runner) checkedLeaf(ctx context.Context, w WaveState, s Spec) (bool, *stepResult, error) {
	if defaultTaskCheck(s) && len(w.Gates) > 0 {
		passed := !slices.ContainsFunc(w.Gates, func(g inspect.GateResult) bool { return g.Status == "FAIL" })
		return passed, nil, nil
	}
	return r.checkOnce(ctx, s)
}

func (r *runner) taskCheck(ctx context.Context, s Spec) (bool, *stepResult, error) {
	cmd := s.Verify
	if defaultTaskCheck(s) {
		if r.o.Collapse != "" {
			cmd = StaticVerify(s.Owns) // collector/head runs tests once instead of per-leaf
		} else {
			cmd = DefaultVerify(s.Owns)
		}
	}
	result, err := r.step(ctx, r.lanes.leafDir(s.ID, r.o.Dir), cmd, "verify-"+s.ID, s.Owns)
	return result.Exit == 0, &result, err
}

func (r *runner) step(ctx context.Context, dir, cmd, name string, owns []string) (stepResult, error) {
	result, err := GateRun(ctx, r.h.check, GateInput{Dir: dir, Cmd: cmd, OutPath: filepath.Join(r.dir, name+".txt"),
		Env: []string{"BASE=" + r.state.Base, "OWNED=" + strings.Join(owns, "\n")}})
	return stepResult{Cmd: cmd, Exit: result.Exit, Saved: result.Saved, Tail: result.Tail}, err
}

func (r *runner) checkWave(w WaveState) (WaveState, int, error) {
	code := 0
	var packages []CheckPackage
	for _, l := range w.Leaves {
		packages = append(packages, CheckPackage{ID: l.ID, Dispatch: l.DispatchID, Owns: l.Owns, Scoped: l.Scoped})
	}
	if len(packages) > 0 {
		in := CheckUnionInput{Dir: r.o.Dir, Base: r.state.Base, Launch: r.state.Dirty, Packages: packages}
		check := func() (CheckUnionResult, error) { return CheckUnion(r.h.check, in) }
		if r.o.Lanes {
			check = func() (CheckUnionResult, error) { return r.lanes.check(r.h.check, in) }
		}
		res, err := check()
		if err != nil {
			return w, 1, err
		}
		w.Outside, w.Unattributed, w.Gates, w.Violations = res.Outside, res.Unattributed, res.Gates, res.Violations
		w.Fallback = res.Fallback
		for _, l := range w.Leaves {
			w.Violations = append(w.Violations, l.Wrote...)
			if len(l.Wrote) > 0 && res.Exit == 0 {
				res.Exit = CheckExitOutside
			}
		}
		if res.Exit != 0 {
			code = res.Exit
			w.Reason = "owned-file check failed"
		}
		if err = r.save(w); err != nil {
			return w, 1, err
		}
	}
	return w, code, nil
}

// check checks the packages each against its own lane's fork point; a leaf with none is checked as live.
func (ls laneSet) check(env CheckEnv, live CheckUnionInput) (CheckUnionResult, error) {
	var out CheckUnionResult
	for _, p := range live.Packages {
		in := live
		in.Packages = []CheckPackage{p}
		if l, ok := ls.byID[p.ID]; ok {
			in = CheckUnionInput{Dir: l.dir, Base: l.base, Packages: in.Packages}
		}
		res, err := CheckUnion(env, in)
		if err != nil {
			return CheckUnionResult{}, err
		}
		if out.Exit == 0 {
			out.Exit = res.Exit
		}
		out.Outside = append(out.Outside, res.Outside...)
		out.Violations = append(out.Violations, res.Violations...)
		out.Unattributed = append(out.Unattributed, res.Unattributed...)
		out.Gates = append(out.Gates, res.Gates...)
		out.Fallback = append(out.Fallback, res.Fallback...)
	}
	return out, nil
}

// commit commits a verified leaf's owned files in its lane as `worktree commit --task` would.
func (ls laneSet) commit(ctx context.Context, l LeafState, plan string, out io.Writer) error {
	ln, ok := ls.byID[l.ID]
	if !ok {
		return nil
	}
	req := worktree.CommitRequest{Dir: ln.dir, Type: "feat", Tasks: []string{"Phase " + l.ID}, Plan: plan, Paths: l.Owns, Out: out}
	err := worktree.Commit(ctx, req)
	var ce *worktree.CommitError
	if errors.As(err, &ce) && ce.Code == 2 { // the plan holds no title for the subject
		req.Message = "complete task " + l.ID
		err = worktree.Commit(ctx, req)
	}
	if errors.As(err, &ce) && strings.Contains(ce.Msg, "nothing to commit") {
		return nil // the leaf changed none of its files
	}
	if err != nil {
		return fmt.Errorf("commit task %s in %s: %w", l.ID, ln.dir, err)
	}
	return nil
}

func leafPassed(l LeafState, w WaveState, passed bool) bool {
	violated := slices.ContainsFunc(w.Violations, func(v CheckViolation) bool { return v.Package == l.ID })
	return l.Status == LeafStateOK && !l.Mismatch && passed && !violated && len(w.Outside)+len(w.Unattributed) == 0
}

func (r *runner) verifyError(ctx context.Context, w WaveState, err error) (int, error) {
	if ctx.Err() != nil {
		w.Status, w.Reason = "stopped", "stopped, same command resumes"
		return 4, r.finish(w)
	}
	return 1, err
}

func leafFailed(l LeafState) bool { return l.Status != LeafStateOK || l.Verdict != LeafStateOK }
