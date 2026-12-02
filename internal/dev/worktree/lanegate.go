// The lane gate: build + vet + lint, one test of changed and importing packages before the fast-forward, a clean ledger.

package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/severity"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

// laneGateSource prefixes the source of the gate a Go lane runs: build, vet, lint and changed-package tests.
const laneGateSource = scopedGateSource + ", lane gate"

// readinessCap bounds the build or vet output quoted in a hold reason.
const readinessCap = 200

// ReviewVerdict is the newest review ledger opened in a lane: its stop state and the findings still open.
type ReviewVerdict struct {
	ID       string
	Reviewed string         // patch id of the change the last round reviewed; the lane must carry the same one
	Repo     string         // git common dir the review opened in; "" in an older ledger
	Stop     string         // clean, churn, high-repeat or open
	Found    bool           // a ledger exists for the lane
	Open     map[string]int // unresolved findings of the last round by severity
	Phase    string         // review loop --phase of the last round: other ("" too), self or final
}

// LaneReviewReader reads the lane's newest review ledger; internal/agent/ask sets it (it imports this package).
var LaneReviewReader func(tree string) (ReviewVerdict, error)

// Problem is why the ledger does not clear the lane ("" = clean stop, nothing open at the default fix bar).
func (v ReviewVerdict) Problem() string {
	switch {
	case !v.Found:
		return "not reviewed: no review ledger for this lane"
	case v.Stop != "clean" && !v.finalRound():
		return fmt.Sprintf("review %s did not stop clean (stop: %s)", v.ID, v.Stop)
	case severity.DefaultBar.Owes(severity.Counts(v.Open)):
		return fmt.Sprintf("review %s has open findings at %s: %s", v.ID, severity.DefaultBar, owedLine(severity.DefaultBar, severity.Counts(v.Open)))
	}
	return ""
}

// owedLine lists the open counts the bar requires fixed, most severe first.
func owedLine(bar severity.Bar, counts map[severity.Level]int) string {
	var parts []string
	for _, l := range severity.Levels() {
		if counts[l] > 0 && bar.Serious(l) {
			parts = append(parts, fmt.Sprintf("%s %d", l, counts[l]))
		}
	}
	return strings.Join(parts, ", ")
}

// covers reports that the ledger was opened in this lane's repository and reviewed the very change the lane has now.
func (v ReviewVerdict) covers(ctx context.Context, tree, target string) bool {
	if v.Repo != "" {
		if out, err := runGit(ctx, tree, nil, "rev-parse", "--path-format=absolute", "--git-common-dir"); err != nil || strings.TrimSpace(string(out)) != v.Repo {
			return false
		}
	}
	base, err := runGit(ctx, tree, nil, "merge-base", "HEAD", target)
	if err != nil || v.Reviewed == "" {
		return false
	}
	got, err := PatchID(ctx, tree, strings.TrimSpace(string(base)))
	return err == nil && got == v.Reviewed
}

// PatchID hashes the verbatim patch identity of all changes against base, preserving whitespace; "" for none.
func PatchID(ctx context.Context, dir, base string) (string, error) {
	f, err := os.CreateTemp("", "patchid-index-")
	if err != nil {
		return "", err
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name) // git writes a fresh index there
	defer func() { _ = os.Remove(name) }()
	env := []string{"GIT_INDEX_FILE=" + name}
	for _, args := range [][]string{{"read-tree", "HEAD"}, {"add", "-A"}} {
		if _, err := runGit(ctx, dir, env, args...); err != nil {
			return "", fmt.Errorf("git %s: %w", args[0], err)
		}
	}
	patch, err := runGit(ctx, dir, env, "diff", "--cached", "--binary", "--no-ext-diff", "--no-textconv", base)
	if err != nil || len(bytes.TrimSpace(patch)) == 0 {
		return "", err
	}
	return verbatimPatchID(ctx, dir, patch)
}

// verbatimPatchID ignores blob IDs and hunk offsets; empty patch-id output falls back to the full binary diff.
func verbatimPatchID(ctx context.Context, dir string, patch []byte) (string, error) {
	cmd := gitCmd(ctx, "patch-id", "--verbatim")
	cmd.Dir, cmd.Stdin = dir, bytes.NewReader(patch)
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("git patch-id: %w", err)
	}
	if fields := bytes.Fields(out); len(fields) > 0 {
		patch = fields[0]
	}
	sum := sha256.Sum256(patch)
	return hex.EncodeToString(sum[:]), nil
}

// finalAccepted: the final round already ran on this ledger and left nothing at MEDIUM+, so land need not rerun it.
func (v ReviewVerdict) finalAccepted() bool {
	return v.finalRound() && !v.owesMain()
}

// finalRound: the ledger's last round was the final phase and stopped final, whatever it left open.
func (v ReviewVerdict) finalRound() bool {
	return v.Found && v.Phase == "final" && v.Stop == "final"
}

// owesMain reports an unresolved finding at MEDIUM or above, which main resolves before the final round.
func (v ReviewVerdict) owesMain() bool {
	return v.Open["CRITICAL"]+v.Open["HIGH"]+v.Open["MEDIUM"] > 0
}

// reviewOf reads the lane's ledger and says why it does not clear the lane ("" = clear, or no reader is set).
func reviewOf(ctx context.Context, tree, target string) (v ReviewVerdict, why string, err error) {
	if LaneReviewReader == nil {
		return v, "", nil
	}
	if v, err = LaneReviewReader(tree); err != nil {
		return v, "", err
	}
	if v.Found && v.Phase == "self" && v.owesMain() {
		return v, "review " + v.ID + ": resolve the self round's open findings first (claude-code review resolve " + v.ID + " <id> fix|contest|techdebt)", nil
	}
	args := roundArgs(ctx, tree, target, v)
	if v, why, err = missingRound(ctx, tree, target, args, v); err != nil || why != "" {
		return v, why, err
	}
	return v, v.Problem(), nil
}

// roundArgs is the review the lander runs itself when the ledger lacks one; nil when none is missing.
func roundArgs(ctx context.Context, tree, target string, v ReviewVerdict) []string {
	switch {
	case !v.Found:
		return []string{"review", "loop", "--base", target}
	case v.owesMain(): // open MEDIUM+ is resolved first, never re-reviewed over
		return nil
	case v.Phase == "self", v.Stop != "clean" && !v.finalAccepted(), !v.covers(ctx, tree, target):
		return []string{"review", "loop", "--phase", "final", "--base", target}
	}
	return nil
}

// runLaneRound runs one lander review in tree; a non-clean round shows in the re-read ledger. Tests stub it.
var runLaneRound = func(ctx context.Context, tree string, args []string) {
	cmd := exec.CommandContext(ctx, "claude-code", args...)
	cmd.Dir, cmd.Stdout, cmd.Stderr = tree, os.Stderr, os.Stderr
	_ = cmd.Run()
}

// missingRound runs the review the ledger lacks (none, a self or redesign stop, a moved head) instead of refusing.
func missingRound(ctx context.Context, tree, target string, args []string, v ReviewVerdict) (ReviewVerdict, string, error) {
	if args == nil {
		return v, "", nil
	}
	runLaneRound(ctx, tree, args)
	v, err := LaneReviewReader(tree)
	if err != nil {
		return v, "", err
	}
	if v.Phase == "self" {
		return v, "review " + v.ID + ": the final review round did not complete", nil
	}
	if v.Problem() == "" && !v.covers(ctx, tree, target) {
		return v, "review " + v.ID + " did not review this lane's current change (commits changed after it, or another lane)", nil
	}
	return v, "", nil
}

// reviewCmd is the exact command that reviews the lane at lane against base.
func reviewCmd(lane, base string) string {
	return "cd " + textutil.ShellQuote(lane) + " && claude-code review loop --base " + textutil.ShellQuote(base)
}

// errReviewNotClean marks a refusal because the review ledger is missing or not clean.
var errReviewNotClean = errors.New("review not clean")

// reviewGate refuses to promote a lane whose review ledger is missing or not clean; --no-verify skips it.
func reviewGate(ctx context.Context, req LandRequest, plan *LandPlan) error {
	if req.NoVerify || req.ReviewChecked || LaneReviewReader == nil {
		return nil
	}
	key := reviewKey(ctx, plan)
	if req.review.matches(plan.WorktreePath, key) {
		return nil
	}
	v, why, err := reviewOf(ctx, plan.WorktreePath, plan.TargetOID)
	if err != nil {
		return fmt.Errorf("read the review ledger: %w", err)
	}
	if why != "" {
		return fmt.Errorf("lane not ready, not promoting: %s; review it first: %s: %w: %w", why, reviewCmd(plan.WorktreePath, plan.TargetOID), errReviewNotClean, ErrLandRefused)
	}
	if req.review != nil {
		req.review.key, req.review.id, req.review.reviewed = key, v.ID, v.Reviewed
	}
	fmt.Fprintf(req.Out, "review: clean (ledger %s)\n", v.ID)
	return nil
}

// landReview memoizes a verified PatchID match for a clean lane and ledger identity within one land attempt.
type landReview struct{ key, id, reviewed string }

func (r *landReview) matches(tree, key string) bool {
	if r == nil || key == "" || r.key != key {
		return false
	}
	v, err := LaneReviewReader(tree)
	return err == nil && v.ID == r.id && v.Reviewed == r.reviewed && v.Problem() == "" && !v.owesMain()
}

func reviewKey(ctx context.Context, plan *LandPlan) string {
	out, err := runGit(ctx, plan.WorktreePath, nil, "status", "--porcelain", "--untracked-files=normal")
	if err != nil || len(out) != 0 {
		return ""
	}
	head, err := headOfContext(ctx, plan.WorktreePath)
	if err != nil {
		return ""
	}
	return plan.WorktreePath + "\x00" + plan.TargetOID + "\x00" + head
}

// laneGoGate is build, vet and (when claude-code is installed) `review lint` of pkgs, goanalyze or golangci-lint.
func laneGoGate(base string, pkgs []string) string {
	gate := "go build ./... && go vet ./..."
	if _, err := exec.LookPath("claude-code"); err != nil {
		return gate
	}
	args := mapStrings(pkgs, func(p string) string { return textutil.QuoteSH("./" + p) })
	if len(args) == 0 || slices.Contains(pkgs, ".") { // the root package has no pattern of its own
		args = []string{"./..."}
	}
	return gate + " && claude-code review lint --base " + textutil.QuoteSH(base) + " " + strings.Join(args, " ")
}

// scopeTests is the uncached (timed, for R21) go test command over the changed and directly importing packages.
func scopeTests(sc gateScope) string {
	pkgs := mapStrings(slices.Sorted(maps.Keys(sc.Tested)), func(p string) string { return textutil.QuoteSH("./" + p) })
	if len(pkgs) == 0 {
		return ""
	}
	return uncachedTest + strings.Join(pkgs, " ")
}

// uncachedTest prefixes the land test command; plainGoTest accepts the flag for stamp reuse.
const uncachedTest = "go test -count=1 "

// laneGate is the one land test, before the fast-forward: build + vet + lint + tests of changed and importing packages.
func laneGate(base string, sc gateScope) (gate, source string) {
	changed := slices.Sorted(maps.Keys(sc.Changed))
	gate = laneGoGate(base, slices.DeleteFunc(slices.Clone(changed), func(p string) bool { return !sc.Tested[p] })) // a removed package has no directory to lint
	if t := scopeTests(sc); t != "" {
		gate += " && " + t
	}
	return gate, fmt.Sprintf("%s: build + vet + lint, test on %d changed and %d importing packages", laneGateSource, len(changed), importers(sc))
}

// importers counts the tested packages the lane did not change (a removed package is changed but never tested).
func importers(sc gateScope) (n int) {
	for p := range sc.Tested {
		if !sc.Changed[p] {
			n++
		}
	}
	return n
}

// goReadiness runs build + vet in the lane (tests run once, at land): a detail on success, a hold reason on failure.
func goReadiness(ctx context.Context, lane string) (detail, hold string) {
	if !paths.FileExists(filepath.Join(lane, "go.mod")) {
		return "", ""
	}
	if out, err := runGit(ctx, lane, nil, "rev-parse", "--verify", "HEAD"); err != nil || len(out) == 0 {
		return "", ""
	}
	var buf strings.Builder
	if err := runVerify(ctx, lane, "go build ./... && go vet ./...", "", &buf, &buf); err != nil {
		return "build+vet failed", "build or vet fails in the lane: " + oneLine(strings.TrimSpace(buf.String()), readinessCap)
	}
	return "build+vet ok", ""
}

// LaneReadiness is lane-land's check, build + vet + changed-package tests and the ledger: detail is the gate result.
func LaneReadiness(ctx context.Context, lane, target string) (detail, hold string) {
	var parts []string
	d, hold := goReadiness(ctx, lane)
	if hold != "" {
		return d, hold
	}
	if d != "" {
		parts = append(parts, d)
	}
	if LaneReviewReader == nil {
		return strings.Join(parts, ", "), ""
	}
	v, why, err := reviewOf(ctx, lane, target)
	if err != nil {
		return strings.Join(parts, ", "), "review ledger unreadable: " + err.Error()
	}
	if why != "" {
		return strings.Join(append(parts, why), ", "), why
	}
	return strings.Join(append(parts, "review clean ("+v.ID+")"), ", "), ""
}
