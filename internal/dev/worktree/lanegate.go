// The lane gate (build + vet + lint + changed-package tests, then a clean ledger) and the head test after a land.

package worktree

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	verifyinspect "github.com/edotau/claude-code/internal/agent/inspect"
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

// changedTests is the uncached go test command over the changed packages only (not importers), "" when none exist.
// -count=1 keeps every ok line timed, so the R21 slow-package check never sees a "(cached)" line.
func changedTests(sc gateScope) string {
	var pkgs []string
	for _, p := range slices.Sorted(maps.Keys(sc.Changed)) {
		if sc.Tested[p] {
			pkgs = append(pkgs, textutil.QuoteSH("./"+p))
		}
	}
	if len(pkgs) == 0 {
		return ""
	}
	return uncachedTest + strings.Join(pkgs, " ")
}

// uncachedTest prefixes the changed-package test command; plainGoTest accepts the flag for stamp reuse.
const uncachedTest = "go test -count=1 "

// laneGate is the gate scopeGate returns for a Go lane: build + vet + lint + tests of the changed packages.
func laneGate(base string, sc gateScope) (gate, source string) {
	changed := slices.Sorted(maps.Keys(sc.Changed))
	gate = laneGoGate(base, slices.DeleteFunc(slices.Clone(changed), func(p string) bool { return !sc.Tested[p] })) // a removed package has no directory to lint
	if t := changedTests(sc); t != "" {
		gate += " && " + t
	}
	return gate, fmt.Sprintf("%s: build + vet + lint + test on %d changed packages; importers are tested at the head", laneGateSource, len(changed))
}

// goReadiness runs build + vet + the changed-package tests in the lane: a detail on success, a hold reason on failure.
func goReadiness(ctx context.Context, lane, target string) (detail, hold string) {
	if !paths.FileExists(filepath.Join(lane, "go.mod")) {
		return "", ""
	}
	if out, err := runGit(ctx, lane, nil, "rev-parse", "--verify", "HEAD"); err != nil || len(out) == 0 {
		return "", ""
	}
	check := "go build ./... && go vet ./..."
	if _, _, _, sc, err := scopedGoGate(ctx, lane, target); err == nil && sc.Scoped {
		if t := changedTests(sc); t != "" {
			check += " && " + t
		}
	}
	var buf strings.Builder
	tally := &testTally{w: &buf}
	err := runVerify(ctx, lane, check, "", tally, tally)
	tally.flush()
	if err != nil {
		return "build+vet+test failed", "build, vet or changed-package tests fail in the lane: " + oneLine(strings.TrimSpace(buf.String()), readinessCap)
	}
	if len(tally.slow) > 0 {
		return "build+vet+test ok", slowTests(tally.slow).Error()
	}
	return "build+vet+test ok", ""
}

// LaneReadiness is lane-land's check, build + vet + changed-package tests and the ledger: detail is the gate result.
func LaneReadiness(ctx context.Context, lane, target string) (detail, hold string) {
	var parts []string
	d, hold := goReadiness(ctx, lane, target)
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

// HeadTestResult is the head test a land (or a drain) queued; the worker runs it and the audit lines report it.
type HeadTestResult struct {
	Queued int // packages of the queued test row; 0 when none was queued
	Err    error
}

// queueHeadTest queues one go test row over span.Base..span.SHA (Session: the lander); a failure never reverts.
func queueHeadTest(ctx context.Context, repo *Repo, req LandRequest, span AuditItem) *HeadTestResult {
	from, to, session := span.Base, span.SHA, span.Session
	if _, err := runGit(ctx, repo.Main, nil, "cat-file", "-e", to+":go.mod"); from == to || err != nil || auditCommand == "" {
		return nil // not the dirty live tree, or the audit command is swapped off
	}
	// a pinned checkout of the landed head: the live tree holds uncommitted edits and merge markers the head must not see
	held := req.headGate
	if held == nil {
		held = HoldGate(ctx, repo.Main, to, req.Name, req.Out, nil)
		defer held.Release()
	}
	if held == nil {
		err := errors.New("no isolated checkout of the landed head for the test run")
		fmt.Fprintf(req.Err, "head test: not run: %v; run `go test` on a clean checkout of %s\n", err, ShortOID(to))
		return &HeadTestResult{Err: err}
	}
	_, pkgs, _, sc, err := scopedGoGate(ctx, held.Where(repo.Main), from)
	if err != nil {
		fmt.Fprintf(req.Err, "head test: not run: %v; run `go test ./...` on a clean checkout of %s\n", err, ShortOID(to))
		return &HeadTestResult{Err: err}
	}
	patterns, n := "./...", 0
	if sc.Scoped {
		pkgs = unstampedHeadPackages(held.Where(repo.Main), pkgs, sc)
		if len(pkgs) == 0 {
			fmt.Fprintln(req.Out, "head test: skipped (all packages stamped by lane gate)")
			return &HeadTestResult{Queued: 0}
		}
		patterns, n = strings.Join(mapStrings(pkgs, func(p string) string { return "./" + p }), " "), len(pkgs)
	}
	return spoolHeadTest(req, AuditItem{Repo: repo.Main, Base: from, SHA: to, Queued: time.Now().UnixNano(), Kind: AuditKindTest, Pkgs: patterns, Lane: req.Name, Session: session}, n)
}

// unstampedHeadPackages keeps importers and changed packages without a passing proof for this exact tree.
func unstampedHeadPackages(dir string, pkgs []string, sc gateScope) []string {
	key, err := verifyinspect.StampKeyer(dir, verifyinspect.GoStampGates)
	if err != nil {
		return pkgs
	}
	return slices.DeleteFunc(slices.Clone(pkgs), func(p string) bool {
		return sc.Changed[p] && verifyinspect.FreshPackageStamps([]string{"./" + p}, key)
	})
}

// spoolHeadTest queues the test row (n packages, 0 = all) and prints the one line the land shows.
func spoolHeadTest(req LandRequest, item AuditItem, n int) *HeadTestResult {
	running, err := queueAudit(item, false)
	switch {
	case err != nil:
		fmt.Fprintf(req.Err, "head test: not queued: %v; run `go test %s` on a clean checkout of %s\n", err, item.Pkgs, ShortOID(item.SHA))
		return &HeadTestResult{Err: err}
	case running:
		ensureWorker()
		fmt.Fprintf(req.Out, "head test: already queued on %s\n", ShortOID(item.SHA))
		return &HeadTestResult{}
	}
	_ = auditSpawn() // an unspawned worker leaves the row spooled for the next land's worker
	if n == 0 {
		fmt.Fprintln(req.Out, "head test: queued (all packages)")
	} else {
		fmt.Fprintf(req.Out, "head test: queued (%d packages)\n", n)
	}
	return &HeadTestResult{Queued: n}
}

// newTestLimit is R21's runtime budget: only tests added by the landed diff must finish within five seconds.
const newTestLimit = 5 * time.Second

// headTestName identifies a top-level test within a repo-relative package directory (then an import path).
type headTestName struct{ pkg, name string }

// HeadTestCommand runs Go tests once, preserving their JSON report and failing added tests whose elapsed exceeds R21.
func HeadTestCommand(ctx context.Context, dir string, items []AuditItem, patterns []string) string {
	args := mapStrings(patterns, textutil.QuoteSH)
	command := "go test -json " + strings.Join(args, " ")
	added, err := addedHeadTests(ctx, dir, items)
	if err != nil {
		note := "head test: not timed (cannot identify added tests: " + err.Error() + ")"
		return "printf '%s\\n' " + textutil.QuoteSH(note) + "; " + command
	}
	// pipefail keeps build/test failures even when timing passes.
	return "set -o pipefail; " + command + " | awk " + textutil.QuoteSH(headTimingFilter(added))
}

// addedHeadTests unions each landing's new declarations, not base..HEAD (which could charge unrelated landings).
func addedHeadTests(ctx context.Context, dir string, items []AuditItem) (map[headTestName]string, error) {
	added := map[headTestName]string{}
	for _, it := range items {
		before, after, err := changedHeadTests(ctx, it)
		if err != nil {
			return nil, err
		}
		for id, file := range after {
			if _, existed := before[id]; !existed {
				added[id] = file
			}
		}
	}
	if len(added) == 0 {
		return added, nil
	}
	return resolveHeadTests(ctx, dir, added)
}

// resolveHeadTests uses runner import paths, not suffix matching: packages can have identically named tests.
func resolveHeadTests(ctx context.Context, dir string, added map[headTestName]string) (map[headTestName]string, error) {
	pkgs, err := listPackages(ctx, dir)
	if err != nil {
		return nil, err
	}
	root, err := filepath.Abs(dir)
	if err == nil {
		root, err = filepath.EvalSymlinks(root)
	}
	if err != nil {
		return nil, err
	}
	imports := map[string]string{}
	for _, p := range pkgs {
		rel, err := filepath.Rel(root, p.Dir)
		if err != nil {
			return nil, err
		}
		imports[filepath.ToSlash(rel)] = p.ImportPath
	}
	resolved := map[headTestName]string{}
	for id, file := range added {
		pkg := imports[id.pkg]
		if pkg == "" {
			pkg = "(unresolved package " + id.pkg + ")" // keep it for the not-timed note
		}
		resolved[headTestName{pkg, id.name}] = file
	}
	return resolved, nil
}

// changedHeadTests compares declarations: signature edits and moves within a package do not add tests.
func changedHeadTests(ctx context.Context, it AuditItem) (before, after map[headTestName]string, err error) {
	before, after = map[headTestName]string{}, map[headTestName]string{}
	raw, err := runGit(ctx, it.Repo, nil, "diff", "--name-status", "-z", "--no-renames", "--no-ext-diff",
		"--no-textconv", it.Base, it.SHA, "--", "*_test.go")
	if err != nil {
		return nil, nil, err
	}
	fields := textutil.SplitNUL(string(raw))
	for i := 0; i+1 < len(fields); i += 2 {
		status, file := fields[i], fields[i+1]
		if status != "A" {
			if err = readHeadTests(ctx, it, it.Base, file, before); err != nil {
				return nil, nil, err
			}
		}
		if status != "D" {
			if err = readHeadTests(ctx, it, it.SHA, file, after); err != nil {
				return nil, nil, err
			}
		}
	}
	return before, after, nil
}

// readHeadTests reads committed source only; dirty files at the live head never define which tests are new.
func readHeadTests(ctx context.Context, it AuditItem, rev, file string, into map[headTestName]string) error {
	src, err := runGit(ctx, it.Repo, nil, "show", rev+":"+file)
	if err != nil {
		return err
	}
	// Parsing avoids mistaking +func in a comment or raw-string fixture for a new test.
	f, err := parser.ParseFile(token.NewFileSet(), file, src, parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") && fn.Name.Name != "TestMain" {
			into[headTestName{filepath.ToSlash(filepath.Dir(file)), fn.Name.Name}] = file
		}
	}
	return nil
}

// headTimingFilter selects native go test -json fields; package totals and subtests never match a top-level key.
func headTimingFilter(added map[headTestName]string) string {
	var setup []string
	// Exact JSON tokens are keys (JSON then awk quoting); escaped Output cannot impersonate field delimiters.
	jsonField := func(field, value string) string {
		b, _ := json.Marshal(value) // strings always encode
		return strconv.Quote(`"` + field + `":` + string(b))
	}
	for id, file := range added {
		setup = append(setup, "labels["+jsonField("Package", id.pkg)+" SUBSEP "+jsonField("Test", id.name)+"] = "+strconv.Quote(id.name+" ("+file+")"))
	}
	slices.Sort(setup)
	return "BEGIN { limit = " + strconv.FormatFloat(newTestLimit.Seconds(), 'f', -1, 64) + "; " + strings.Join(setup, "; ") + " }\n" + `
{
    print
    if (!match($0, /"Action":"(pass|fail|skip)"/)) next
    if (!match($0, /"Package":"([^"\\]|\\.)*"/)) next
    pkg = substr($0, RSTART, RLENGTH)
    if (!match($0, /"Test":"([^"\\]|\\.)*"/)) next
    test = substr($0, RSTART, RLENGTH)
    key = pkg SUBSEP test
    if (!(key in labels)) next
    if (!match($0, /"Elapsed":[0-9.eE+-]+/)) next
    seconds = substr($0, RSTART + 10, RLENGTH - 10) + 0
    timed[key] = 1
    if (seconds > limit) {
        printf "head test: FAILED %s: %.3f s exceeds %.0f s (R21)\n", labels[key], seconds, limit
        failed = 1
    }
}
END {
    for (key in labels)
        if (!(key in timed)) printf "head test: %s: not timed (no per-test elapsed)\n", labels[key]
    print "head test: non-Go toolchains not timed (no per-test timing reader)"
    exit failed
}`
}
