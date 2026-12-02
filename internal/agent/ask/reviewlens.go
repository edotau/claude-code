package ask

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/hooks/quality"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/severity"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// lens is one row of the embedded lens table (internal/assets/brief/lenses.json).
type lens struct {
	ID        string   `json:"id"`
	Title     string   `json:"title"`
	Objective string   `json:"objective"`
	Questions []string `json:"questions"`
	Extra     string   `json:"extra"`
	AnyFile   bool     `json:"any_file"` // runs on any Markdown file: outside --lens all and the concept heading gate
}

var lensTable = sync.OnceValue(func() []lens {
	var ls []lens
	if err := json.Unmarshal(assets.LensTable(), &ls); err != nil {
		panic("review: lens table: " + err.Error()) // an embedded file: a build defect, never user input
	}
	return ls
})

// conceptHeadings are the sections a concept file must hold before any lens runs.
var conceptHeadings = []string{"Problem", "Consumer", "Constraints", "Out of scope", "Today", "Success"}

// ReviewConceptHelp prints the concept contract from the same headings and lens table used to validate reviews.
func ReviewConceptHelp(w io.Writer) {
	var ids, anyFile []string
	for _, l := range lensTable() {
		ids = append(ids, l.ID)
		if l.AnyFile {
			anyFile = append(anyFile, l.ID)
		}
	}
	page := helptext.Page{
		Usage: "claude-code <agent> review --concept <file> [--lens <ids|all>] [--format text|json|plan]",
		About: "Review a Markdown concept file through lenses.\n" +
			"Required headings: " + strings.Join(conceptHeadings, ", ") + ".\n" +
			"Lens ids: " + strings.Join(ids, ", ") + ".\n" +
			"--lens accepts a comma list of ids, or all (the default).\n" +
			"Any-file lenses: " + strings.Join(anyFile, ", ") + "; select these explicitly. They are excluded from all and do not require the concept headings.",
		Hint: "claude-code review --concept -h prints this reference without choosing an agent.",
	}
	page.Fprint(w)
}

// parseLenses resolves --lens: "all" or a comma list of ids from the closed table, in table order.
func parseLenses(spec string) ([]lens, error) {
	table := lensTable()
	if spec == "all" {
		return slices.DeleteFunc(slices.Clone(table), func(l lens) bool { return l.AnyFile }), nil
	}
	var picked []lens
	for id := range strings.SplitSeq(spec, ",") {
		i := slices.IndexFunc(table, func(l lens) bool { return l.ID == strings.TrimSpace(id) })
		if i < 0 {
			ids := make([]string, len(table))
			for j, l := range table {
				ids[j] = l.ID
			}
			return nil, fmt.Errorf("--lens %q: not a lens; valid ids: %s, or all", id, strings.Join(ids, ", "))
		}
		if !slices.ContainsFunc(picked, func(l lens) bool { return l.ID == table[i].ID }) {
			picked = append(picked, table[i])
		}
	}
	slices.SortFunc(picked, func(a, b lens) int {
		return slices.IndexFunc(table, func(l lens) bool { return l.ID == a.ID }) -
			slices.IndexFunc(table, func(l lens) bool { return l.ID == b.ID })
	})
	return picked, nil
}

// headingText is a Markdown heading line's lower-cased text (any level), ok false for any other line.
func headingText(line string) (string, bool) {
	t := strings.TrimLeft(line, " ")
	rest := strings.TrimLeft(t, "#")
	if n := len(t) - len(rest); n < 1 || n > 6 || !strings.HasPrefix(rest, " ") {
		return "", false
	}
	return strings.ToLower(strings.Trim(strings.TrimSpace(rest), "#*: ")), true
}

// conceptSections maps each heading outside a code fence (lower-cased) to the one-line text under it.
func conceptSections(text string) map[string]string {
	secs := map[string]string{}
	var cur string
	var body []string
	flush := func() {
		if cur != "" {
			secs[cur] = oneLine(strings.Join(body, " "))
		}
		body = nil
	}
	fenced := false
	for line := range strings.SplitSeq(text, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			fenced = !fenced
		}
		if h, ok := headingText(line); ok && !fenced {
			flush()
			cur = h
			continue
		}
		body = append(body, line)
	}
	flush()
	return secs
}

// missingHeadings names the required headings the concept lacks.
func missingHeadings(secs map[string]string) []string {
	var miss []string
	for _, h := range conceptHeadings {
		if _, ok := secs[strings.ToLower(h)]; !ok {
			miss = append(miss, h)
		}
	}
	return miss
}

// lensUsageError is the refusal of a flag combination a lens review cannot honour, nil when fine.
func lensUsageError(o ReviewOptions) error {
	switch {
	case o.Concept == "":
		return errors.New("--lens goes with --concept")
	case o.Uncommitted || o.PR || o.Base != "" || o.Commit != "":
		return errors.New("--concept reviews a file, not a diff: drop --uncommitted, --base, --commit and --pr")
	case o.Background || o.Adversarial || o.Rubric != "":
		return errors.New("--concept runs in the foreground and takes no --background, --adversarial or --rubric")
	}
	return nil
}

// reviewFormatError refuses a --format the review cannot print; plan belongs to a concept review.
func reviewFormatError(o ReviewOptions) error {
	switch o.Format {
	case "", helptext.Text, helptext.JSON:
		return nil
	case "plan":
		if o.Concept != "" {
			return nil
		}
		return errors.New("--format plan goes with --concept")
	}
	return fmt.Errorf("--format %q: want text or json (plan with --concept)", o.Format)
}

// specUsageError refuses flag combinations that conflict with --spec.
func specUsageError(o ReviewOptions) error {
	switch {
	case o.Spec == "":
		return nil
	case o.Concept != "" || o.Lens != "":
		return errors.New("--spec reviews a diff against a spec file: drop --concept and --lens")
	case o.Adversarial:
		return errors.New("--spec uses spec compliance review: drop --adversarial")
	}
	return nil
}

// reviewEarly handles help, invalid formats, cloud and concept reviews without a diff; done says it answered.
func reviewEarly(name string, o ReviewOptions) (rc int, done bool) {
	// The agent flag parser consumes -h after --concept as its file argument.
	if helptext.WantsHelp([]string{o.Concept}) {
		ReviewConceptHelp(os.Stdout)
		return 0, true
	}
	if err := reviewFormatError(o); err != nil {
		return helptext.FailUsage("%s review: %v", name, err), true
	}
	if err := specUsageError(o); err != nil {
		return helptext.FailUsage("%s review: %v", name, err), true
	}
	if o.Lens != "" || o.Concept != "" {
		if err := lensUsageError(o); err != nil {
			return helptext.FailUsage("%s review: %v", name, err), true
		}
	}
	if rc, done := reviewLane(name, o); done {
		return rc, true
	}
	if o.Concept != "" || o.Lens != "" {
		return lensReview(name, o), true
	}
	return 0, false
}

// readConcept reads the concept file and returns its absolute path and text.
func readConcept(cwd, path string) (string, string, error) {
	abs := path
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(cwd, path)
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return "", "", fmt.Errorf("--concept %s: %w", path, err)
	}
	return abs, string(b), nil
}

// lensInput is everything a lens review checks before any model call.
type lensInput struct {
	lenses    []lens
	concept   string
	secs      map[string]string
	files     []string
	root, cwd string
}

// prepareLens validates flags, lens ids, the concept file and its headings; every error here is a usage error.
func prepareLens(ctx context.Context, o ReviewOptions) (lensInput, error) {
	in := lensInput{}
	lenses, err := parseLenses(o.Lens)
	if err == nil {
		err = lensUsageError(o)
	}
	if err != nil {
		return in, err
	}
	in.lenses = lenses
	if in.cwd, err = os.Getwd(); err != nil {
		return in, err
	}
	var text string
	if in.concept, text, err = readConcept(in.cwd, o.Concept); err != nil {
		return in, err
	}
	in.secs = conceptSections(text)
	needHeadings := slices.ContainsFunc(lenses, func(l lens) bool { return !l.AnyFile })
	if miss := missingHeadings(in.secs); needHeadings && len(miss) > 0 {
		return in, fmt.Errorf("--concept %s lacks the headings: %s", o.Concept, strings.Join(miss, ", "))
	}
	if in.root = paths.GitTop(ctx, in.cwd); in.root == "" {
		return in, errors.New("--concept needs a git repository for its round ledger")
	}
	in.files, err = roundContext(in.root, in.cwd, o.Context)
	return in, err
}

// lensReview is `review --concept --lens`: one ledger round holding one report per lens, printed as text, json or plan.
func lensReview(name string, o ReviewOptions) int {
	if cwd, err := os.Getwd(); err == nil {
		if dir := conceptDirPath(cwd, o.Concept); dir != "" {
			return driftDirReview(name, o, dir)
		}
	}
	o.Lens, o.Round = cmp.Or(o.Lens, "all"), cmp.Or(o.Round, "new")
	ctx, cancel := context.WithTimeout(context.Background(), reviewDiffTimeout)
	defer cancel()
	in, err := prepareLens(ctx, o)
	if err != nil {
		return helptext.FailUsage("%s review: %v", name, err)
	}
	st, err := openLensLedger(ctx, in.root, o.Round)
	if err != nil {
		if o.Round != "new" {
			return helptext.FailUsage("%s review: %v", name, err)
		}
		return helptext.Fail("%s review: %v", name, err)
	}
	if o, err = reviewModelOptions(name, o); err != nil {
		return helptext.Fail("%s review: %v", name, err)
	}
	if st, _, err = lensRound(name, in, st, o); err != nil {
		return helptext.Fail("%s review: %v", name, err)
	}
	r := &st.Rounds[len(st.Rounds)-1]
	if o.Format != "plan" {
		return printRound(&st, r, o.Format)
	}
	return printLensPlan(os.Stdout, &st, r, in.secs)
}

// lensRound runs every lens once and records the merged reports as one ledger round; usage sums the lenses' tokens.
func lensRound(name string, in lensInput, st reviewFile, o ReviewOptions) (reviewFile, wire.Usage, error) {
	reports := runLenses(name, in.lenses, in.concept, o, roundInput{files: in.files, settled: settledBlock(st.Settled)})
	var usage wire.Usage
	for _, rep := range reports {
		usage = sumReviewUsage(usage, rep.Usage)
	}
	if n := mergeLensDuplicates(reports); n > 0 {
		fmt.Fprintf(os.Stderr, "review: merged %d duplicate findings across lenses\n", n)
	}
	st, err := updateReview(st.ID, func(s *reviewFile) error { s.addRound(reports); return nil })
	return st, usage, err
}

// conceptOnly returns a check that fails if the fixer wrote a git-listed file but the concept; the tool gate cannot.
func (d *reviewLoop) conceptOnly(ctx context.Context) func() error {
	if d.conceptRel == "" { // a diff loop's fixer may edit any file
		return func() error { return nil }
	}
	skip := ""
	if d.conceptDir == d.root { // a concept outside the repo: every repo change counts
		skip = d.conceptRel
	}
	before, berr := treeSum(ctx, d.root, skip)
	return func() error {
		after, aerr := treeSum(context.WithoutCancel(ctx), d.root, skip)
		if err := cmp.Or(berr, aerr); err != nil {
			return err
		}
		if before != after {
			return fmt.Errorf("files other than %s changed during the fix step", d.lens.concept)
		}
		return nil
	}
}

// treeSum is one hash over the status entries and content of the files git lists in root, except skip.
func treeSum(ctx context.Context, root, skip string) (string, error) {
	out, err := proc.RunGitRaw(ctx, root, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return "", fmt.Errorf("tree snapshot: %w", err)
	}
	h := sha256.New()
	for _, e := range proc.StatusEntries(out) {
		if e.Path == skip {
			continue
		}
		fmt.Fprintf(h, "%s %s %s\x00", e.Code, e.Path, e.From)
		if data, err := os.ReadFile(filepath.Join(root, e.Path)); err == nil {
			fmt.Fprintf(h, "%d\x00", len(data)) // bytes moved across a file boundary still change the hash
			h.Write(data)
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// openLensLedger starts a ledger for a new concept review, or reopens the one named by round.
func openLensLedger(ctx context.Context, root, round string) (reviewFile, error) {
	if round == "new" {
		head, err := headOf(ctx, root)
		if err != nil {
			return reviewFile{}, fmt.Errorf("baseline HEAD: %w", err)
		}
		return startReview(ctx, root, head, head) // an uncommitted scope starts at HEAD
	}
	st, err := loadReview(round)
	if err == nil {
		err = st.sameRepo(ctx, root)
	}
	return st, err
}

// runLenses runs every lens as its own ask at once; reports keep the lens order.
func runLenses(name string, ls []lens, concept string, o ReviewOptions, in roundInput) []reviewReport {
	reports := make([]reviewReport, len(ls))
	var wg sync.WaitGroup
	for i, l := range ls {
		wg.Go(func() { reports[i] = runLens(name, l, concept, o, in) })
	}
	wg.Wait()
	return reports
}

// runReviewersSharded runs every reviewer concurrently, assigning shards[i%len(shards)] when sharded.
func runReviewersSharded(ctx context.Context, rs []Reviewer, diff []byte, shards []part, o ReviewOptions, in roundInput) []reviewReport {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // stops the reviewers a met quorum left running
	claims := newReviewerClaims(rs)
	done := make(chan int, len(rs))
	reports := make([]reviewReport, len(rs))
	for i, r := range rs {
		go func() {
			defer func() { done <- i }()
			ro, d := o, diff
			ro.Model = r.Model
			shardLabel := ""
			if len(shards) > 1 {
				idx := i % len(shards)
				d = shards[idx].Diff
				shardLabel = fmt.Sprintf("%d/%d", idx+1, len(shards))
				ro.Focus = strings.TrimSpace(ro.Focus + "\n" + shardFocusNote(shards, idx))
			}
			rep := runReviewer(ctx, r, d, ro, in, claims)
			rep.Run.Shard = shardLabel
			reports[i] = rep
		}()
	}
	quorum := len(rs)
	if o.Quorum > 0 && len(shards) <= 1 { // every shard has its own reviewer: a sharded round waits for all
		quorum = min(o.Quorum, len(rs))
	}
	return awaitQuorum(rs, reports, done, quorum)
}

// awaitQuorum returns every completed report once quorum distinct families completed; short of it, every report.
func awaitQuorum(rs []Reviewer, reports []reviewReport, done <-chan int, quorum int) []reviewReport {
	if quorum == len(rs) {
		for range rs {
			<-done
		}
		return reports
	}
	var out []reviewReport // a finished report is never written again; the unfinished ones are never read
	families := map[string]bool{}
	for received := 1; received <= len(rs); received++ {
		i := <-done
		run := reports[i]
		if run.Run.Status != "completed" {
			continue
		}
		out = append(out, run) // every completed report keeps its findings, whether or not it counts toward quorum
		// a failover to a peer's family is not a second opinion, nor is one onto the author's family unless planned
		if !run.Run.SameFamily || rs[i].SameFamily {
			families[router.ReviewFamily(run.Run.Agent, run.Run.Model)] = true
		}
		if len(families) == quorum {
			if received < len(rs) { // all returned: nothing was left running, even if some reports were dropped
				fmt.Fprintf(os.Stderr, "review: %d of %d reviewers completed; the round goes on without the rest\n", len(out), len(rs))
			}
			return out
		}
	}
	return reports
}

// lensDup is one finding's place in the reports: report (lens) index and finding index.
type lensDup struct{ r, f int }

// mergeLensDuplicates drops findings that another lens raised as the same issue (see lensGroup); returns the count.
func mergeLensDuplicates(reports []reviewReport) int {
	var all []lensDup
	for r := range reports {
		for f := range reports[r].Findings {
			all = append(all, lensDup{r, f})
		}
	}
	dropped := map[lensDup]bool{}
	for i, a := range all {
		if !dropped[a] {
			if group := lensGroup(reports, a, all[i+1:], dropped); len(group) > 1 {
				mergeGroup(reports, group, dropped)
			}
		}
	}
	for r := range reports {
		var kept []quality.Finding
		for f, q := range reports[r].Findings {
			if !dropped[lensDup{r, f}] {
				kept = append(kept, q)
			}
		}
		reports[r].Findings = kept
	}
	return len(dropped)
}

// mergeGroup keeps the group's top-severity finding (first in lens order on a tie), drops the rest and names them.
func mergeGroup(reports []reviewReport, group []lensDup, dropped map[lensDup]bool) {
	keep := group[0]
	for _, g := range group[1:] {
		if severity.Of(reports[g.r].Findings[g.f].Severity) > severity.Of(reports[keep.r].Findings[keep.f].Severity) {
			keep = g
		}
	}
	var also []string
	for _, g := range group {
		if g != keep {
			dropped[g] = true
			also = append(also, cmp.Or(lensOfRun(reports[g.r].Run.Agent), reports[g.r].Run.Agent))
		}
	}
	reports[keep.r].Findings[keep.f].Text += " (also: " + strings.Join(also, ", ") + ")"
}

// lensGroup is a plus later findings of other lenses: same file, lines within settleWindow, claimOverlapMin claims.
func lensGroup(reports []reviewReport, a lensDup, later []lensDup, dropped map[lensDup]bool) []lensDup {
	group := []lensDup{a}
	x := reports[a.r].Findings[a.f]
	for _, b := range later {
		y := reports[b.r].Findings[b.f]
		if !dropped[b] && b.r != a.r && x.File == y.File && max(x.Line-y.Line, y.Line-x.Line) <= settleWindow &&
			claimOverlap(x.Text, y.Text) >= claimOverlapMin {
			group = append(group, b)
		}
	}
	return group
}

// lensOfRun is the lens id of a reviewer label "<agent>/<lens>".
func lensOfRun(label string) string {
	_, id, _ := strings.Cut(label, "/")
	return id
}

// runLens asks once and, when that fails or comes back unjudged, once more; the lens id rides in the reviewer label.
func runLens(name string, l lens, concept string, o ReviewOptions, in roundInput) reviewReport {
	prompt := assets.LensPrompt(l.Title, l.Objective, l.Questions, l.Extra) + in.settled
	return attemptReport(name, name+"/"+l.ID, l.ID+" lens", func() askTry {
		return lensAttempt(name, prompt, concept, o, in.files)
	})
}

// lensInlinePrompt keeps review findings in the final response instead of Pi's report/handback tools.
const lensInlinePrompt = "You are a code and design reviewer. Write all findings directly in your final response as " +
	"[CRITICAL|HIGH|MEDIUM|LOW] file:line — claim lines (or the JSON schema when requested); do not write findings to " +
	"the report tool or collapse them into a handback tool summary."

// lensAttempt runs one lens ask with the concept and context files attached; tools stay on to search the repo.
func lensAttempt(name, prompt, concept string, o ReviewOptions, files []string) askTry {
	// a lens is read-heavy: ask for code mode; an agent that cannot give it runs without and says so
	args := []string{"--agent", name, "--fallback", route.FallbackAgents, "--codemode", "on"}
	if name == "pi" {
		args = append(args, "--system-prompt", lensInlinePrompt)
	} else {
		args = append(args, "--append-system-prompt", lensInlinePrompt)
	}
	for _, f := range append([]string{concept}, files...) {
		args = append(args, "--attach", f)
	}
	if o.Model != "" {
		args = append(args, "--model", o.Model)
	}
	o.Format = helptext.JSON
	ans, usage, rc := reviewPartAnswer(context.Background(), name, append(args, prompt), o)
	var env reviewEnvelope
	if rc != 0 || json.Unmarshal([]byte(ans), &env) != nil || env.Error != nil {
		return askTry{usage: usage}
	}
	j := envJudged(env)
	return askTry{fs: j.Findings, model: env.Model, usage: usage, ok: !j.Unjudged}
}

// lensOf is the lens id of a finding: its id is "<agent>/<lens>-<round>-<n>".
func lensOf(id string) string {
	_, rest, _ := strings.Cut(id, "/")
	rest, _, _ = strings.CutLast(rest, "-")  // drop the finding number
	lens, _, _ := strings.CutLast(rest, "-") // drop the round
	return lens
}

// printLensPlan writes the plan skeleton of a lens round; exit 0 only on a clean stop, like printRound.
func printLensPlan(w io.Writer, st *reviewFile, r *reviewRound, secs map[string]string) int {
	var b strings.Builder
	reason, _ := st.stop()
	fmt.Fprintf(&b, "<!-- ledger: %s, stop: %s; next: --round %s, review resolve %s -->\n\n", st.ID, reason, st.ID, st.ID)
	if secs["problem"] != "" { // a rule or doc file under an any-file lens has no concept headings to quote
		fmt.Fprintf(&b, "## Context\n\n**Goal.** %s Success: %s\n**Out of scope.** %s\n\n**Approaches.**\n\n%s\n",
			secs["problem"], secs["success"], secs["out of scope"], planApproaches(r))
	}
	fmt.Fprintf(&b, "## Decisions\n\n%s", planDecisions(r, st.Bar))
	for _, v := range r.Reviewers {
		if v.Status == "not run" {
			fmt.Fprintf(&b, "\nNot run: %s\n", v.Agent)
		}
	}
	if _, err := io.WriteString(w, b.String()); err != nil {
		return helptext.Fail("review: %v", err)
	}
	if reason != "clean" {
		return providers.ExitFindings
	}
	return 0
}

// planApproaches is one stub per contrarian or inventive finding; the author completes or flips each.
func planApproaches(r *reviewRound) string {
	var b strings.Builder
	for _, f := range r.Findings {
		if kind := map[string]string{"contrarian": "Rejected", "inventive": "DECISION"}[lensOf(f.ID)]; kind != "" {
			fmt.Fprintf(&b, "- %s: [STUB %s, author completes] %s (%s:%d)\n", kind, f.ID, oneLine(f.Claim), f.File, f.Line)
		}
	}
	return cmp.Or(b.String(), "- (no contrarian or inventive findings)\n")
}

// planDecisions is one open item per finding the fix bar owes.
func planDecisions(r *reviewRound, bar severity.Bar) string {
	var b strings.Builder
	n := 0
	for _, f := range r.Findings {
		if f.serious(bar) {
			n++
			fmt.Fprintf(&b, "- [ ] D%d — %s (%s %s, %s:%d)\n", n, oneLine(f.Claim), f.ID, f.Severity, f.File, f.Line)
		}
	}
	return cmp.Or(b.String(), fmt.Sprintf("- (no findings at %s)\n", bar))
}

// checkPhase refuses an unknown --phase, and self or final with a concept, bench mode or a reviewer list.
func (o ReviewLoopOptions) checkPhase() error {
	switch {
	case o.Phase == "" || o.Phase == phaseOther:
		return nil
	case o.Phase != phaseSelf && o.Phase != phaseFinal:
		return fmt.Errorf("--phase %q: want other, self or final", o.Phase)
	case o.Concept != "" || o.Mode == loopModeBench:
		return errors.New("--phase self and final review a diff in --mode review: drop --concept and --mode bench")
	case o.Phase == phaseSelf && strings.Contains(o.Agent, ","):
		return errors.New("--phase self reviews through one agent: drop the comma list from --agent")
	}
	return nil
}

// roundsLine is the dry run's round plan for the phase.
func roundsLine(o ReviewLoopOptions) string {
	switch o.Phase {
	case phaseSelf:
		return fmt.Sprintf("phase self, up to %d rounds, then main resolves; the fixer's family reviews", o.Rounds)
	case phaseFinal:
		return "phase final, 1 round on the current tree, another family than the fixer's, no fix pass"
	}
	return fmt.Sprintf("1..%d, stop at first clean round", o.Rounds)
}

// finalRound is the one other-family review of the current tree: no simplify, no fix pass; findings stop it.
func (d *reviewLoop) finalRound(ctx context.Context, n int) (string, bool, error) {
	start := time.Now()
	stat := loopRoundStat{N: n}
	if err := d.review(ctx, &stat); err != nil {
		return "", false, err
	}
	stat.Ms = time.Since(start).Milliseconds()
	d.stats = append(d.stats, stat)
	if d.st.Rounds[len(d.st.Rounds)-1].clean(d.st.Bar) && !d.owesFixes() {
		return "clean", true, nil
	}
	return stopFinal, true, nil
}

// selfRerun is the `review loop --phase self` line for o's scope, printed when the final round finds something.
func selfRerun(o ReviewLoopOptions) string {
	cmd := "claude-code review loop --phase self"
	switch {
	case o.Commit != "":
		cmd += " --commit " + strconv.Quote(o.Commit)
	case o.Base != "":
		cmd += " --base " + strconv.Quote(o.Base)
	default:
		cmd += " --uncommitted"
	}
	if o.Fixer != "" {
		cmd += " --fixer " + o.Fixer
	}
	return cmd
}

// handoverNext tells main to resolve the open findings of ledger itself, then run the final phase on o's scope.
func handoverNext(o ReviewLoopOptions, ledger string) string {
	final := "claude-code review loop --phase final"
	switch {
	case o.Commit != "":
		final += " --commit " + strconv.Quote(o.Commit)
	case o.Base != "":
		final += " --base " + strconv.Quote(o.Base)
	default:
		final += " --uncommitted"
	}
	if o.Fixer != "" { // the final round's reviewers are picked against this fixer's family
		final += " --fixer " + strconv.Quote(o.Fixer)
	}
	return "resolve the open findings yourself: claude-code review resolve " + ledger + " <id> fix|contest|techdebt; then run " + final
}

// roundFamilies is the distinct model families of a round's reviewers, comma-joined in order.
func roundFamilies(rs []reviewerRun) string {
	var fams []string
	for _, r := range rs {
		if f := router.ReviewFamily(r.Agent, r.Model); f != "" && !slices.Contains(fams, f) {
			fams = append(fams, f)
		}
	}
	return strings.Join(fams, ",")
}

// simplifiesIn is whether round n runs the simplify stage: round 1 of a diff loop, never a self phase.
func simplifiesIn(o ReviewLoopOptions, n int) bool {
	return n == 1 && o.Simplify && o.Concept == "" && o.Phase != phaseSelf
}

// capped is whether round n is the last the cap allows.
func capped(o ReviewLoopOptions, n int) bool { return n == o.Rounds }
