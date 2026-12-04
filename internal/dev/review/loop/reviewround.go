package loop

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/quality"
	"github.com/edotau/claude-code/internal/lanes/review"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/schemas"
	"github.com/edotau/claude-code/internal/platform/severity"
	"github.com/edotau/claude-code/internal/routing/providers"
)

const (
	reviewStateVersion = 1
	settleWindow       = 5 // lines either side within which a new finding is the settled one again
	highRepeatRounds   = 3
	// claimOverlapMin is the word overlap two claims need to be one issue: nearby lines alone can hold different bugs.
	claimOverlapMin = 0.3
)

// reviewerRun is one reviewer's part of a round; Status is "completed" or "not run".
type reviewerRun struct {
	Agent   string `json:"agent"`
	ID      string `json:"id,omitempty"` // the instance id when one agent runs twice in a round; finding ids use it
	Model   string `json:"model,omitempty"`
	Status  string `json:"status"`
	Shard   string `json:"shard,omitempty"` // "k/K" when the round sharded a large diff across reviewers
	Retried bool   `json:"retried,omitempty"`
	// SameFamily marks a review by the author's own model family (lower trust).
	SameFamily bool `json:"sameFamily,omitempty"`
	// Partial marks a reviewer cut off mid-answer whose findings lines were kept.
	Partial bool `json:"partial,omitempty"`
}

type fixSpan struct {
	File  string `json:"file"`
	Start int    `json:"start"`
	End   int    `json:"end"`
}

// roundFinding is a finding with its stable id; Severity is never edited after creation.
type roundFinding struct {
	ID         string   `json:"id"`
	Severity   string   `json:"severity"`
	File       string   `json:"file"`
	Line       int      `json:"line"`
	Claim      string   `json:"claim"`
	Resolution string   `json:"resolution,omitempty"` // "", "fix", "contest", "escalate", "techdebt" or "dropped"
	Cite       string   `json:"cite,omitempty"`
	CiteText   string   `json:"cite_text,omitempty"` // the cited line when contested; inheriting needs it unchanged
	Reason     string   `json:"reason,omitempty"`
	FixSpan    *fixSpan `json:"fix_span,omitempty"`
	Reopened   bool     `json:"reopened,omitempty"`
}

// suppressedFinding is a finding dropped as a repeat of a settled one, kept so it can be re-opened by hand.
type suppressedFinding struct {
	Claim     string `json:"claim"`
	File      string `json:"file"`
	Line      int    `json:"line"`
	Severity  string `json:"severity"`
	SettledID string `json:"settled_id"`
}

type reviewRound struct {
	N          int                 `json:"n"`
	Phase      string              `json:"phase,omitempty"`  // review loop --phase: other (empty), self or final
	Family     string              `json:"family,omitempty"` // the reviewers' model families, comma list
	Reviewers  []reviewerRun       `json:"reviewers"`
	Findings   []roundFinding      `json:"findings"`
	Suppressed []suppressedFinding `json:"suppressed,omitempty"`
	// ReviewedSHA is HEAD when the round's diff was built, ReviewedPatchID the patch id of base..HEAD it reviewed.
	ReviewedSHA     string `json:"reviewed_sha,omitempty"`
	ReviewedPatchID string `json:"reviewed_patch_id,omitempty"`
}

// stageTime is one pipeline stage's wall time; Round is 0 outside the rounds (simplify, land-test, recheck, land).
type stageTime struct {
	Stage string `json:"stage"`
	Round int    `json:"round,omitempty"`
	Ms    int64  `json:"ms"`
}

// reviewFile is the resumable review state; Base is the commit the first diff starts from, Head the HEAD at `new`.
type reviewFile struct {
	Schema       int            `json:"schema"`
	ID           string         `json:"id"`
	Head         string         `json:"head"`
	Base         string         `json:"base,omitempty"`          // empty in a ledger written before it: Head stands in
	LaneBase     bool           `json:"lane_base,omitempty"`     // true when Base came from refs/worktree/lane/base
	Repo         string         `json:"repo,omitempty"`          // absolute git common dir, shared by linked worktrees; empty = unchecked
	Reviewed     string         `json:"reviewed,omitempty"`      // patch id of the change the newest diff round saw
	ReviewedTree string         `json:"reviewed_tree,omitempty"` // exact checkout tree reviewed by the newest diff round
	Tree         string         `json:"tree,omitempty"`          // checkout the review was opened in: the lane gate finds a lane's ledger by it
	Dirty        []string       `json:"dirty,omitempty"`
	Bar          fixBar         `json:"bar,omitempty"` // the loop's --fix bar; zero = the default bar
	Cap          int            `json:"cap,omitempty"` // the loop's --rounds; zero = MaxReviewLoopRounds (bare `review --round`)
	Rounds       []reviewRound  `json:"rounds"`
	Settled      []roundFinding `json:"settled,omitempty"`
	Stages       []stageTime    `json:"stages,omitempty"` // the loop's stages in run order, for finding the slow one
	Updated      time.Time      `json:"updated"`
	prior        *reviewFile    // snapshot openReview chose for a final delta; priorRound reuses it (not persisted)
	headSHA      string         // HEAD when the newest round's diff was built (not persisted)
}

// reviewReport is one reviewer's run, the findings it judged and the tokens its asks used.
type reviewReport struct {
	Run      reviewerRun
	Findings []quality.Finding
	Usage    wire.Usage
}

func reviewDir() string { return filepath.Join(paths.StateDir(), "ask", "reviews") }

var reviewFormat = schemas.Register(schemas.Format{
	Name: "ask-review", Owner: "internal/agent/ask", Kind: schemas.Record, Version: reviewStateVersion,
	Glob: func() string { return filepath.Join(reviewDir(), "*.json") },
	New:  func() any { return new(reviewFile) },
	Keep: "round ledger of `review --round`; kept until the owner deletes it",
})

func newReviewID() string {
	var b [3]byte
	_, _ = rand.Read(b[:]) // a failed read leaves zeros: the stamp alone still names the review
	return fmt.Sprintf("review-%s-%x", time.Now().UTC().Format("20060102T150405.000"), b)
}

func newReviewFile(head, base string, dirty []string) reviewFile {
	return reviewFile{Schema: reviewStateVersion, ID: newReviewID(), Head: head, Base: base, Dirty: slices.Clone(dirty)}
}

// loadReview reads a saved review by id; the id is a file stem, never a path.
func loadReview(id string) (reviewFile, error) {
	var st reviewFile
	if !ask.BatchIDRE().MatchString(id) {
		return st, fmt.Errorf("review %q: not a review id", id)
	}
	b, err := os.ReadFile(filepath.Join(reviewDir(), id+".json"))
	if err != nil {
		return st, fmt.Errorf("review: %w", err)
	}
	if _, err := schemas.Decode(reviewFormat, b, &st); err != nil {
		return st, fmt.Errorf("review %s: %w", id, err)
	}
	return st, nil
}

// save writes the state; an error names the path.
func (st *reviewFile) save() error {
	st.Updated = time.Now().UTC()
	path := filepath.Join(reviewDir(), st.ID+".json")
	b, err := json.Marshal(st)
	if err == nil {
		if err = os.MkdirAll(reviewDir(), 0o700); err == nil {
			err = paths.AtomicWrite(path, b, 0o600)
		}
	}
	if err != nil {
		return fmt.Errorf("review state not saved at %s: %w", path, err)
	}
	return nil
}

// addRound appends a round: ids "<agent>-<round>-<n>", settled matches dropped, matches of an earlier fix Reopened.
func (st *reviewFile) addRound(reports []reviewReport) *reviewRound {
	r := reviewRound{N: len(st.Rounds) + 1, Findings: []roundFinding{}}
	for _, rep := range reports {
		r.Reviewers = append(r.Reviewers, rep.Run)
		n := 0
		for _, q := range rep.Findings {
			f := roundFinding{Severity: q.Severity, File: q.File, Line: q.Line, Claim: q.Text}
			if i := slices.IndexFunc(st.Settled, func(s roundFinding) bool { return sameIssue(s, f) }); i >= 0 {
				r.Suppressed = append(r.Suppressed, suppressedFinding{Claim: f.Claim, File: f.File, Line: f.Line,
					Severity: f.Severity, SettledID: st.Settled[i].ID})
				continue
			}
			n++
			f.ID = fmt.Sprintf("%s-%d-%d", cmp.Or(rep.Run.ID, rep.Run.Agent), r.N, n)
			f.Reopened = st.reopens(f)
			r.Findings = append(r.Findings, f)
		}
	}
	if len(st.Rounds) > 0 {
		carryFindings(&r, st.openFindings())
	}
	st.Rounds = append(st.Rounds, r)
	return &st.Rounds[len(st.Rounds)-1]
}

// inheritSettled seeds a new ledger's settled list from its checkout's other ledgers.
func (st *reviewFile) inheritSettled() {
	if len(st.Rounds) > 0 {
		return
	}
	files, _ := filepath.Glob(filepath.Join(reviewDir(), "*.json"))
	now := patchOf(st.Tree, cmp.Or(st.Base, st.Head)) // the snapshot this ledger will review
	for _, f := range files {
		st.inheritLedgerFile(f, now)
	}
}

func (st *reviewFile) inheritLedgerFile(path, now string) {
	var prev reviewFile
	b, err := os.ReadFile(path)
	if err != nil || decodeTree(b, &prev) == "" || !st.inheritsFrom(prev) || prev.Reviewed == "" || prev.Reviewed != now {
		return // a contest holds only for the snapshot it was reviewed on; otherwise the reviewer revalidates
	}
	for _, s := range prev.Settled {
		if st.canInheritSettled(s) {
			st.Settled = append(st.Settled, s)
		}
	}
}

// inheritsFrom matches a prior ledger's checkout, repository and resolved diff baseline.
func (st *reviewFile) inheritsFrom(prev reviewFile) bool {
	return prev.ID != st.ID && prev.Tree == st.Tree && prev.Repo == st.Repo &&
		cmp.Or(prev.Base, prev.Head) == cmp.Or(st.Base, st.Head)
}

func (st *reviewFile) canInheritSettled(s roundFinding) bool {
	if s.Resolution == "fix" || (s.Cite != "" && !citeHolds(st.Tree, s)) {
		return false // a fix is not inherited; a contest only while its cited line is still there unchanged
	}
	return !slices.ContainsFunc(st.Settled, func(o roundFinding) bool { return sameIssue(o, s) })
}

func (st *reviewFile) reopens(f roundFinding) bool {
	for _, r := range st.Rounds {
		if slices.ContainsFunc(r.Findings, func(p roundFinding) bool { return wasFixedAt(p, f) }) {
			return true
		}
	}
	return false
}

func (st *reviewFile) find(id string) *roundFinding {
	for i := range st.Rounds {
		for j := range st.Rounds[i].Findings {
			if st.Rounds[i].Findings[j].ID == id {
				return &st.Rounds[i].Findings[j]
			}
		}
	}
	return nil
}

// resolve records how a finding was handled; a contest needs a file:line under root the reviewer could read.
func (st *reviewFile) resolve(root, id, kind, cite string) error {
	f := st.find(id)
	switch {
	case f == nil:
		return fmt.Errorf("review: no finding %q", id)
	case settledRes(*f):
		return fmt.Errorf("review: %q is settled (%s); a settled finding is never re-opened", id, f.Resolution)
	}
	switch kind {
	case "fix":
	case "escalate", resTechdebt:
		if severity.Of(f.Severity) >= severity.High {
			return fmt.Errorf("review: %q is %s: fix it, or contest it with a file:line", id, f.Severity)
		}
	case "contest":
		if err := checkCite(root, cite); err != nil {
			return err
		}
		f.Cite = cite
		f.CiteText = citedLine(root, cite)
	default:
		return fmt.Errorf("review: resolution %q is not fix, contest, escalate or techdebt", kind)
	}
	f.Resolution = dropTestGap(kind, f.Claim)
	if kind != "fix" {
		st.Settled = append(st.Settled, *f)
	}
	return nil
}

// recordFix stores the lines a fix changed, so a later finding landing on them is churn.
func (st *reviewFile) recordFix(id string, span fixSpan) error {
	f := st.find(id)
	if f == nil || f.Resolution != "fix" {
		return fmt.Errorf("review: %q is not a finding resolved as fix", id)
	}
	f.FixSpan = &span
	return nil
}

// churn names a finding of round n that lands inside the fix span of a fix applied in round n-1, and that fix.
func (st *reviewFile) churn(n int) (findingID, fixID string, ok bool) {
	if n < 2 || n > len(st.Rounds) {
		return "", "", false
	}
	for _, f := range st.Rounds[n-1].Findings {
		if severity.Of(f.Severity) < severity.Medium {
			continue
		}
		for _, p := range st.Rounds[n-2].Findings {
			if p.FixSpan != nil && wasFixedAt(p, f) {
				return f.ID, p.ID, true
			}
		}
	}
	return "", "", false
}

func settledRes(f roundFinding) bool {
	return f.Resolution == "contest" || f.Resolution == "escalate" || f.Resolution == resTechdebt || f.Resolution == resDropped
}

func (r reviewRound) notRun() int {
	n := 0
	for _, v := range r.Reviewers {
		if v.Status == "not run" {
			n++
		}
	}
	return n
}

// ran is how many reviewers produced a result; 0 means the round's findings are empty because nobody reviewed.
func (r reviewRound) ran() int { return len(r.Reviewers) - r.notRun() }

func (r reviewRound) clean(bar fixBar) bool {
	return r.notRun() == 0 && !r.owes(bar)
}

// owes is true when a finding at the bar is still open.
func (r reviewRound) owes(bar fixBar) bool {
	return slices.ContainsFunc(r.Findings, func(f roundFinding) bool { return f.serious(bar) && !settledRes(f) })
}

// seriousDirs is the package directories of the round's findings the bar owes fixed.
func (r reviewRound) seriousDirs(bar fixBar) []string {
	var dirs []string
	for _, f := range r.Findings {
		if f.serious(bar) && !slices.Contains(dirs, filepath.Dir(f.File)) {
			dirs = append(dirs, filepath.Dir(f.File))
		}
	}
	return dirs
}

// highRepeat is true when the same package keeps owing fixes at the loop bar (MEDIUM+ by default) across rounds.
func (st *reviewFile) highRepeat() bool {
	if len(st.Rounds) < highRepeatRounds {
		return false
	}
	last := st.Rounds[len(st.Rounds)-highRepeatRounds:]
	common := last[0].seriousDirs(st.Bar)
	for _, r := range last[1:] {
		d := r.seriousDirs(st.Bar)
		common = slices.DeleteFunc(common, func(x string) bool { return !slices.Contains(d, x) })
	}
	return len(common) > 0
}

// stop says whether the review is over: clean, handover (MEDIUM+ open at the round cap), churn or high-repeat.
func (st *reviewFile) stop() (reason string, done bool) {
	if len(st.Rounds) == 0 {
		return "", false
	}
	if last := st.Rounds[len(st.Rounds)-1]; last.Phase == phaseSelf { // a self phase stops early only when clean; the round cap hands over
		return "clean", last.clean(st.Bar)
	}
	if last := st.Rounds[len(st.Rounds)-1]; last.Phase == phaseFinal && !last.clean(st.Bar) { // the final round runs once
		return stopFinal, true
	}
	_, _, churned := st.churn(len(st.Rounds))
	switch {
	case st.Rounds[len(st.Rounds)-1].clean(st.Bar):
		return "clean", true
	case len(st.Rounds) >= cmp.Or(st.Cap, MaxReviewLoopRounds) && st.Rounds[len(st.Rounds)-1].owes(st.Bar):
		return stopHandover, true
	case churned:
		return "churn", true
	case st.highRepeat():
		return "high-repeat", true
	}
	return "", false
}

// status is one line per round plus the stop reason.
func (st *reviewFile) status() string {
	var b strings.Builder
	for _, r := range st.Rounds {
		open, settled := 0, 0
		for _, f := range r.Findings {
			if settledRes(f) {
				settled++
			} else {
				open++
			}
		}
		fmt.Fprintf(&b, "round %d: %s, open %d, settled %d, not run %d, suppressed %d\n",
			r.N, r.countsLine(), open, settled, r.notRun(), len(r.Suppressed))
	}
	if line := stagesLine(st.Stages); line != "" {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if reason, done := st.stop(); done {
		fmt.Fprintf(&b, "stop: %s\n", reason)
	} else {
		b.WriteString("stop: none, continue\n")
	}
	return b.String()
}

// stagesLine is "stages: simplify 12.3s, review 1 98.0s, ...", "" when the ledger has no stage times.
func stagesLine(stages []stageTime) string {
	parts := make([]string, len(stages))
	for i, t := range stages {
		parts[i] = t.Stage
		if t.Round > 0 {
			parts[i] += " " + strconv.Itoa(t.Round)
		}
		parts[i] += fmt.Sprintf(" %.1fs", float64(t.Ms)/1000)
	}
	if len(parts) == 0 {
		return ""
	}
	return "stages: " + strings.Join(parts, ", ")
}

// settledHead opens the settled rows; the assets' prompts say what the block means.
const settledHead = "Settled, do not raise again:"

// settledBlock is the prompt tail listing settled findings, "" when none.
func settledBlock(settled []roundFinding) string {
	if len(settled) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("\n\n" + settledHead + "\n")
	for _, f := range settled {
		how := cmp.Or(map[string]string{"escalate": "escalated", resTechdebt: "filed as techdebt", resDropped: "dropped under R39"}[f.Resolution], "contest: "+f.Cite)
		fmt.Fprintf(&b, "%s:%d %s %s (%s)\n", f.File, f.Line, f.Severity, oneLine(f.Claim), how)
	}
	return b.String()
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// roundInput is what a round adds to the review: attached context files and the settled rows.
type roundInput struct {
	files   []string
	settled string
	open    string
}

// roundOutput is `review --round --format json`: the round just run and the stop reason ("" = continue).
type roundOutput struct {
	Ledger string       `json:"ledger"`
	Round  *reviewRound `json:"round"`
	Stop   string       `json:"stop"`
}

// runRoundReview runs one round of a ledgered review, records it and prints the round and stop decision.
func runRoundReview(name, cwd string, o ReviewOptions) int {
	ctx, cancel := context.WithTimeout(context.Background(), reviewDiffTimeout)
	defer cancel()
	root := paths.GitTop(ctx, cwd)
	if root == "" {
		return helptext.FailUsage("%s review: --round needs a git repository", name)
	}
	files, err := roundContext(root, cwd, o.Context)
	if err != nil {
		return helptext.FailUsage("%s review: %v", name, err)
	}
	if o.Spec != "" {
		if o.Spec, err = resolveSpecFile(cwd, o.Spec); err != nil {
			return helptext.FailUsage("%s review: %v", name, err)
		}
	}
	st, diff, snap, err := openReview(ctx, root, cwd, o)
	if err != nil {
		if o.Round != "new" {
			return helptext.FailUsage("%s review: %v", name, err)
		}
		return helptext.Fail("%s review: %v", name, err)
	}
	st, _, err = recordDiffRound(ctx, []Reviewer{{Agent: name, Model: o.Model}}, st, diff, snap, files, o)
	if err != nil {
		return helptext.Fail("%s review: %v", name, err)
	}
	return printRound(&st, &st.Rounds[len(st.Rounds)-1], o.Format)
}

// priorRound finds the compatible prior ledger only for a new final round.
func priorRound(st reviewFile, final bool) reviewFile {
	if len(st.Rounds) == 0 && final {
		if st.prior != nil {
			return *st.prior
		}
		if prior, ok := st.previousReview(); ok {
			return prior
		}
	}
	return st
}

// recordDiffRound reviews diff with every reviewer at once and records the merged result as st's next round.
func recordDiffRound(ctx context.Context, rs []Reviewer, st reviewFile, diff []byte, snap string, files []string, o ReviewOptions) (reviewFile, wire.Usage, error) {
	reviewed := snap // the patch id of the checkout the diff was built from (openReview), "" when it moved meanwhile
	previous := priorRound(st, o.NoShard)
	cursor := reviewedTree(st, reviewed)
	reports, usage := collectDiffReports(ctx, rs, st, previous, diff, files, o)
	if reviewed != "" && reviewedPatch(st) != reviewed {
		reviewed = "" // the checkout changed while the reviewer ran: that review covers no known change
	}
	cursor = verifiedTree(st, reviewed, cursor, reports)
	// the reviewer ran without the lock: reload so a `review resolve` or another round meanwhile is kept
	tree, sha := st.Tree, st.headSHA
	roundPatch := reviewed
	if sha != "" && roundPatch == "" {
		roundPatch = patchOfRange(tree, cmp.Or(st.Base, st.Head), sha)
	}
	st, err := updateReview(st.ID, func(s *reviewFile) error {
		r := s.addRound(reports)
		if err := carryPriorFindings(r, s.ID, previous); err != nil {
			return err
		}
		if sha != "" && roundPatch != "" {
			r.ReviewedSHA, r.ReviewedPatchID = sha, roundPatch
		}
		s.Reviewed, s.ReviewedTree, s.Tree = reviewed, cursor, cmp.Or(s.Tree, tree)
		return nil
	})
	return st, usage, err
}

func collectDiffReports(ctx context.Context, rs []Reviewer, st, previous reviewFile, diff []byte, files []string, o ReviewOptions) ([]reviewReport, wire.Usage) {
	reports := diffReports(ctx, rs, st, previous, diff, files, o)
	var usage wire.Usage
	for i, rep := range reports {
		usage = sumReviewUsage(usage, rep.Usage)
		if slices.ContainsFunc(reports[:i], func(p reviewReport) bool { return p.Run.Agent == rep.Run.Agent }) {
			reports[i].Run.ID = rep.Run.Agent + "+" + strconv.Itoa(i+1) // two hops of one agent keep distinct finding ids
		}
	}
	if n := mergeLensDuplicates(reports); n > 0 {
		fmt.Fprintf(os.Stderr, "review: merged %d duplicate findings across reviewers\n", n)
	}
	return reports, usage
}

// reviewedPatch is the patch id of what the checkout holds now against the ledger's base, "" when it cannot be read.
func reviewedPatch(st reviewFile) string {
	if st.Tree == "" {
		return ""
	}
	return patchOf(st.Tree, cmp.Or(st.Base, st.Head))
}

// patchOf is the patch id of tree's content against base, "" when it cannot be read.
func patchOf(tree, base string) string {
	return patchOfRange(tree, base, "HEAD")
}

// patchOfRange is the patch id of base..tip in tree, "" when it cannot be read.
func patchOfRange(tree, base, tip string) string {
	ctx, cancel := context.WithTimeout(context.Background(), reviewedPatchWait)
	defer cancel()
	id, _ := review.NewStore(tree).PatchID(ctx, base, tip)
	return id
}

// reviewedPatchWait bounds the patch-id read after a round.
const reviewedPatchWait = 30 * time.Second

// updateReview runs fn on ledger id's freshly loaded state under the ledger's file lock and saves the result.
func updateReview(id string, fn func(*reviewFile) error) (reviewFile, error) {
	var st reviewFile
	if !ask.BatchIDRE().MatchString(id) {
		return st, fmt.Errorf("review %q: not a review id", id)
	}
	err := paths.WithFileLock(filepath.Join(reviewDir(), id+".json"), func() (err error) {
		if st, err = loadReview(id); err != nil {
			return err
		}
		if err = fn(&st); err != nil {
			return err
		}
		return st.save()
	})
	return st, err
}

// openReview loads the ledger and its diff from the recorded base; "new" builds the scope's diff and saves a ledger.
func openReview(ctx context.Context, root, cwd string, o ReviewOptions) (reviewFile, []byte, string, error) {
	if o.Round != "new" {
		return resumeReview(ctx, root, cwd, o.Round)
	}
	scope, err := parseScope(o.Uncommitted, o.Base, o.Commit, o.PR)
	if err != nil {
		return reviewFile{}, nil, "", err
	}
	scope, usedLaneBase := laneScopeUsed(ctx, root, scope, o.Uncommitted)
	head, err := headOf(ctx, root) // the round is pinned to this commit
	if err != nil {
		return reviewFile{}, nil, "", fmt.Errorf("baseline HEAD: %w", err)
	}
	base, err := scopeBase(ctx, cwd, scope, head)
	if err != nil {
		return reviewFile{}, nil, "", fmt.Errorf("baseline of the scope: %w", err)
	}
	patch, snap, pinned, err := openScopeDiff(ctx, root, cwd, o, scope, base, head)
	if err != nil {
		return reviewFile{}, nil, "", err
	}
	st, err := startNewReview(ctx, root, head, base, usedLaneBase, pinned)
	if err == nil && o.NoShard {
		patch = st.applyFinalDelta(ctx, root, patch)
	}
	return st, patch, snap, err
}

func startNewReview(ctx context.Context, root, head, base string, usedLaneBase, pinned bool) (reviewFile, error) {
	st, err := startReview(ctx, root, head, base)
	if err == nil && usedLaneBase {
		st.LaneBase = true
		err = st.save()
	}
	if pinned {
		st.headSHA = head
	}
	return st, err
}

func (st *reviewFile) applyFinalDelta(ctx context.Context, root string, patch []byte) []byte {
	prev, ok := st.previousReview()
	if ok {
		st.prior = &prev
	}
	return finalDelta(ctx, root, prev, ok, st.headSHA, patch)
}

// openScopeDiff builds scope's diff and verifies the checkout snapshot against base..head for base scopes.
func openScopeDiff(ctx context.Context, root, cwd string, o ReviewOptions, scope diffScope, base, head string) ([]byte, string, bool, error) {
	var patch []byte
	pinned := false
	build := func() (err error) {
		if scope.Kind == "base" {
			if out, ok := pinnedDiff(ctx, root, base, head); ok {
				patch, pinned = []byte(out), true
				return nil
			}
		}
		patch, err = diff(ctx, cwd, scope)
		return err
	}
	if o.Commit != "" || o.PR { // those review one commit or a PR, not the whole checkout the fingerprint covers
		err := build()
		return patch, "", false, err
	}
	snap, err := snapshotAround(root, base, build)
	if err == nil && scope.Kind == "base" && snap != "" && patchOfRange(root, base, head) != snap {
		snap = ""
	}
	return patch, snap, pinned, err
}

// resumeReview loads ledger id and diffs the checkout from its base; a ledger with no Tree is bound to this checkout.
func resumeReview(ctx context.Context, root, cwd, id string) (reviewFile, []byte, string, error) {
	st, err := loadReview(id)
	if err == nil {
		err = st.sameRepo(ctx, root)
	}
	if err != nil {
		return st, nil, "", err
	}
	st.Tree = cmp.Or(st.Tree, paths.CanonDeep(root))
	if st, err = reconcileLaneBase(ctx, root, st); err != nil {
		return st, nil, "", err
	}
	head, _ := headOf(ctx, root)
	patch, snap, pinned, err := resumeDiff(ctx, root, cwd, st, head)
	if pinned {
		st.headSHA = head
	}
	if err == nil {
		patch = deltaReviewAt(ctx, root, st.ReviewedTree, st.headSHA, patch)
	}
	return st, patch, snap, err
}

func resumeDiff(ctx context.Context, root, cwd string, st reviewFile, head string) ([]byte, string, bool, error) {
	var patch []byte
	pinned := false
	base := cmp.Or(st.Base, st.Head)
	snap, err := snapshotAround(root, base, func() error { // a ledger from before Base holds its start in Head
		if st.Base != st.Head { // an uncommitted-scope ledger (Base is Head) keeps the working-tree diff
			if out, ok := pinnedDiff(ctx, root, st.Base, head); ok {
				patch, pinned = []byte(out), true
				return nil
			}
		}
		out, err := diffSince(ctx, cwd, base)
		patch = []byte(out)
		return err
	})
	if err == nil && pinned && snap != "" && patchOfRange(root, base, head) != snap {
		snap = ""
	}
	return patch, snap, pinned, err
}

// repoIdentity names the repository a checkout belongs to; linked worktrees of one repo share it.
func repoIdentity(ctx context.Context, root string) (string, error) {
	out, err := gitRead(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	return strings.TrimSpace(out), err
}

// sameRepo refuses a ledger opened from another repository: its diff and citations would be that checkout's.
func (st *reviewFile) sameRepo(ctx context.Context, root string) error {
	if st.Repo == "" {
		return nil
	}
	if got, err := repoIdentity(ctx, root); err != nil || got != st.Repo {
		return fmt.Errorf("review %s belongs to the repository at %s, not this one", st.ID, st.Repo)
	}
	return nil
}

// startReview saves a new ledger recording the caller's head, the scope's start commit and the dirty files.
func startReview(ctx context.Context, root, head, base string) (reviewFile, error) {
	out, err := gitReadRaw(ctx, root, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return reviewFile{}, fmt.Errorf("baseline dirty files: %w", err)
	}
	var dirty []string
	for _, e := range proc.StatusEntries(out) {
		dirty = append(dirty, e.Path)
	}
	st := newReviewFile(head, base, dirty)
	st.Tree = paths.CanonDeep(root)
	if st.Repo, err = repoIdentity(ctx, root); err != nil {
		return st, fmt.Errorf("baseline repository: %w", err)
	}
	st.inheritSettled()
	if err := st.save(); err != nil {
		return st, err
	}
	fmt.Fprintf(os.Stderr, "review: round ledger %s\n", st.ID)
	return st, nil
}

// roundContext resolves --context's comma list; each must be a regular file inside root.
func roundContext(root, cwd, list string) ([]string, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return nil, err
	}
	var out []string
	for p := range strings.SplitSeq(list, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		abs := p
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(cwd, p)
		}
		real, err := filepath.EvalSymlinks(abs)
		if err != nil {
			return nil, fmt.Errorf("--context %s: no such file", p)
		}
		if fi, err := os.Stat(real); err != nil || !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("--context %s: not a regular file", p)
		}
		if rel, err := filepath.Rel(realRoot, real); err != nil || !filepath.IsLocal(rel) {
			return nil, fmt.Errorf("--context %s: outside the repo %s", p, realRoot)
		}
		out = append(out, real)
	}
	return out, nil
}

// askTry is one reviewer ask's result; ok is false when it failed or came back unjudged.
type askTry struct {
	fs    []quality.Finding
	model string
	usage wire.Usage
	ok    bool
	// partial: the reviewer was cut off; fs holds only the findings it wrote before that.
	partial bool
}

// attemptReport tries once and, when that fails or comes back unjudged, once more; then the run is "not run".
func attemptReport(name, label, who string, try func() askTry) reviewReport {
	run := reviewerRun{Agent: label, Status: "completed"}
	a := try()
	usage, fs := a.usage, a.fs
	if !a.ok {
		fmt.Fprintf(os.Stderr, "%s review: %s failed or unjudged; retrying once\n", name, who)
		run.Retried = true
		first := a
		a = try()
		usage = sumReviewUsage(usage, a.usage)
		fs = unionFindings(first.fs, a.fs) // a cut-off first attempt's findings survive a failed or clean retry
		a.partial = a.partial || first.partial
	}
	if !a.ok {
		run.Status, run.Partial = "not run", a.partial
		return reviewReport{Run: run, Findings: fs, Usage: usage}
	}
	run.Model, run.Partial = a.model, a.partial
	return reviewReport{Run: run, Findings: fs, Usage: usage}
}

// unionFindings is a then the findings of b not already in a.
func unionFindings(a, b []quality.Finding) []quality.Finding {
	out := slices.Clone(a)
	for _, f := range b {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out
}

// roundAttempt reviews every part as JSON; ok is false when any part failed or came back unjudged.
func roundAttempt(ctx context.Context, name string, parts []part, o ReviewOptions, in roundInput) askTry {
	js := make([]judged, 0, len(parts))
	var a askTry
	for i, p := range parts {
		focus := o.Focus
		if len(parts) > 1 {
			focus = strings.TrimSpace(o.Focus + "\n" + p.Header(i+1, len(parts)))
		}
		env, usage, ok := roundPart(ctx, name, p.Diff, focus, o, in)
		a.usage = sumReviewUsage(a.usage, usage)
		if !ok {
			// A cut-off reviewer keeps the findings it wrote but stays incomplete: not ok, so it retries or fails over.
			fs := quality.ParseFindings(env.Answer)
			if len(fs) > 0 {
				js = append(js, judged{Findings: fs, reviewVerdict: reduceFindingsFor(fs, true, o.Spec != "")})
				a.model, a.partial = cmp.Or(env.Model, a.model), true
			}
			a.fs = mergeJudgedFor(js, false, o.Spec != "").Findings
			return a
		}
		j := envJudgedFor(env, o.Spec != "")
		if j.Unjudged {
			return askTry{usage: a.usage}
		}
		js = append(js, j)
		a.model = cmp.Or(env.Model, a.model)
	}
	a.fs, a.ok = mergeJudgedFor(js, false, o.Spec != "").Findings, true
	return a
}

// roundPart runs one part's review ask with the context files attached and the settled rows after the prompt.
func roundPart(ctx context.Context, name string, diff []byte, focus string, o ReviewOptions, in roundInput) (reviewEnvelope, wire.Usage, bool) {
	var env reviewEnvelope
	args, cleanup, err := reviewArgsWithSpec(name, diff, o.Adversarial, false, focus, o.Rubric, o.Model, o.Spec)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s review: %v\n", name, err)
		return env, wire.Usage{}, false
	}
	defer cleanup()
	last := len(args) - 1
	args[last] += in.settled + in.open
	attach := make([]string, 0, 2*len(in.files))
	for _, f := range in.files {
		attach = append(attach, "--attach", f)
	}
	o.Format = helptext.JSON
	ans, usage, rc := reviewPartAnswer(ctx, name, slices.Insert(args, last, attach...), o)
	decodeErr := json.Unmarshal([]byte(ans), &env)
	ok := rc == 0 && decodeErr == nil && env.Error == nil
	if !ok {
		reportReviewerDegraded(name, env)
	}
	return env, usage, ok
}

// reportReviewerDegraded files one dispatch failure per reviewer agent and class; the log's 30m window dedupes a burst.
func reportReviewerDegraded(name string, env reviewEnvelope) {
	class := cmp.Or(env.Status, "error")
	if env.Error != nil {
		class = cmp.Or(env.Error.Kind, class)
	}
	switch class {
	case "canceled": // the round cancels a spare reviewer once enough completed; not a failure
		return
	case "ok":
		class = "error"
	}
	f := worktree.Failure{Kind: worktree.FailDispatch, Subject: "dispatch_degraded " + name + " " + class,
		Summary: "review reviewer " + name + " ended " + class + "; the round fell back or went without it"}
	if env.DispatchID != "" {
		f.Log = filepath.Join(paths.DispatchDir(), env.DispatchID+".json")
	}
	_, _ = worktree.ReportFailure(worktree.FailuresDir(), f)
}

// printRound prints the round's findings and the ledger status (or the JSON form); exit 0 only on a clean stop.
func printRound(st *reviewFile, r *reviewRound, format string) int {
	reason, _ := st.stop()
	rc := 0
	if reason != "clean" {
		rc = providers.ExitFindings
	}
	if format == helptext.JSON {
		if err := helptext.WriteJSON(os.Stdout, roundOutput{Ledger: st.ID, Round: r, Stop: reason}); err != nil {
			return helptext.Fail("review: %v", err)
		}
		return rc
	}
	var b strings.Builder
	for _, f := range r.Findings {
		fmt.Fprintf(&b, "%s %s %s:%d %s", f.ID, f.Severity, f.File, f.Line, oneLine(f.Claim))
		if f.Reopened {
			b.WriteString(" (reopened)")
		}
		b.WriteByte('\n')
	}
	for _, s := range r.Suppressed {
		fmt.Fprintf(&b, "suppressed %s %s:%d (settled %s) %s\n", s.Severity, s.File, s.Line, s.SettledID, oneLine(s.Claim))
	}
	b.WriteString(st.status())
	if _, err := io.WriteString(os.Stdout, b.String()); err != nil {
		return helptext.Fail("review: %v", err)
	}
	return rc
}

// ResolveFinding is `review resolve`: fix (optional span), contest (cite), escalate, or techdebt (filed to memory).
func ResolveFinding(ledger, finding, kind, cite, span string) error {
	if err := resolveFlags(kind, cite, span); err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	root := paths.GitTop(context.Background(), cwd)
	if root == "" {
		return errors.New("review: resolve runs inside the reviewed repository")
	}
	_, err = updateReview(ledger, func(st *reviewFile) error {
		if err := st.sameRepo(context.Background(), root); err != nil {
			return err
		}
		if err := st.resolve(root, finding, kind, cite); err != nil {
			return err
		}
		if f := st.find(finding); f.Resolution == resDropped {
			fmt.Printf("review: %s is a test gap: dropped under R39, not filed as techdebt\n", finding)
			return nil
		}
		if kind == resTechdebt {
			_, err := fileTechdebt(root, *st.find(finding), st.ID, time.Now())
			return err
		}
		if span == "" {
			return nil
		}
		return st.recordSpan(finding, span)
	})
	return err
}

// resolveFlags checks that --cite comes only with contest and --span only with fix.
func resolveFlags(kind, cite, span string) error {
	switch {
	case kind == "contest" && cite == "":
		return errors.New("review: contest needs --cite path:line")
	case kind != "contest" && cite != "":
		return errors.New("review: --cite goes with contest")
	case kind != "fix" && span != "":
		return errors.New("review: --span goes with fix")
	}
	return nil
}

// recordSpan parses span and records it as finding's fix span.
func (st *reviewFile) recordSpan(finding, span string) error {
	s, err := parseSpan(span)
	if err != nil {
		return err
	}
	return st.recordFix(finding, s)
}

// ReviewRoundStatus is `review round`: the ledger's status text, the whole ledger as JSON, or "md": the report file.
func ReviewRoundStatus(id, format string, w io.Writer) error {
	st, err := loadReview(id)
	if err != nil {
		return err
	}
	if format == "md" {
		path, err := writeReviewReport(&st)
		if err == nil {
			_, err = fmt.Fprintln(w, path)
		}
		return err
	}
	if err := helptext.CheckFormat(format); err != nil {
		return err
	}
	if format == helptext.JSON {
		return helptext.WriteJSON(w, st)
	}
	_, err = io.WriteString(w, st.status())
	return err
}

// ReviewLedgerInfo reads a ledger file for `clean`: its updated time and stop state ("open" when no stop applies).
func ReviewLedgerInfo(path string) (updated time.Time, stop string, ok bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, "", false
	}
	var st reviewFile
	if _, err := schemas.Decode(reviewFormat, b, &st); err != nil {
		return time.Time{}, "", false
	}
	stop, done := st.stop()
	if !done {
		stop = "open"
	}
	return st.Updated, stop, true
}

// decodeTree decodes a ledger into st and returns its tree, "" when it is unreadable or names none.
func decodeTree(b []byte, st *reviewFile) string {
	if _, err := schemas.Decode(reviewFormat, b, st); err != nil {
		return ""
	}
	return st.Tree
}
