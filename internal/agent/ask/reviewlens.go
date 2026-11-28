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
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/hooks/quality"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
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
	scope := []bool{o.Uncommitted, o.PR, o.Base != "", o.Commit != ""}
	solo := []bool{o.Background, o.Adversarial, o.Rubric != ""}
	switch {
	case o.Concept == "":
		return errors.New("--lens goes with --concept")
	case slices.Contains(scope, true):
		return errors.New("--concept reviews a file, not a diff: drop --uncommitted, --base, --commit and --pr")
	case slices.Contains(solo, true):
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

// reviewEarly runs what needs no diff: a refused format, the cloud lane or a concept review; done says it answered.
func reviewEarly(name string, o ReviewOptions) (rc int, done bool) {
	if err := reviewFormatError(o); err != nil {
		return helptext.FailUsage("%s review: %v", name, err), true
	}
	if err := writesUsageError(o.Writes, o.Concept); err != nil {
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
	writes    string // the --writes gate: refuse, warn or allow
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
	o.Lens, o.Round = cmp.Or(o.Lens, "all"), cmp.Or(o.Round, "new")
	ctx, cancel := context.WithTimeout(context.Background(), reviewDiffTimeout)
	defer cancel()
	in, err := prepareLens(ctx, o)
	if err != nil {
		return helptext.FailUsage("%s review: %v", name, err)
	}
	st, err := openLensLedger(ctx, in.root, in.cwd, o.Round)
	if err != nil {
		if o.Round != "new" {
			return helptext.FailUsage("%s review: %v", name, err)
		}
		return helptext.Fail("%s review: %v", name, err)
	}
	if o, err = reviewModelOptions(name, o); err != nil {
		return helptext.Fail("%s review: %v", name, err)
	}
	in.writes = cmp.Or(o.Writes, writesRefuse)
	if err := checkWrites(in.writes); err != nil {
		return helptext.FailUsage("%s review: %v", name, err)
	}
	if st, _, err = lensRound(ctx, name, in, st, o); err != nil && !errors.Is(err, errLensWrote) {
		return helptext.Fail("%s review: %v", name, err)
	}
	r := &st.Rounds[len(st.Rounds)-1] // an invalidated round is all "not run": never clean, so the exit is non-zero
	if o.Format != "plan" {
		return printRound(&st, r, o.Format)
	}
	return printLensPlan(os.Stdout, &st, r, in.secs)
}

// Lens write gates (--writes): lenses hold tools to search the repo but are read-only unless allowed.
const (
	writesRefuse = "refuse"
	writesWarn   = "warn"
	writesAllow  = "allow"
)

// errLensWrote marks a lens round recorded as not run because the tree changed under --writes refuse.
var errLensWrote = errors.New("the working tree changed during the lens run; round invalidated")

// writesUsageError refuses a bad --writes value, and a non-default one without --concept (it gates lens runs only).
func writesUsageError(v, concept string) error {
	v = cmp.Or(v, writesRefuse)
	if err := checkWrites(v); err != nil {
		return err
	}
	if concept == "" && v != writesRefuse {
		return errors.New("--writes goes with --concept")
	}
	return nil
}

// checkWrites refuses a --writes value outside the closed set.
func checkWrites(v string) error {
	if slices.Contains([]string{writesRefuse, writesWarn, writesAllow}, v) {
		return nil
	}
	return fmt.Errorf("--writes %q: want refuse, warn or allow", v)
}

// lensRound runs every lens once and records the merged reports as one ledger round; usage sums the lenses' tokens.
func lensRound(ctx context.Context, name string, in lensInput, st reviewFile, o ReviewOptions) (reviewFile, wire.Usage, error) {
	var reports []reviewReport
	wrote := guardWrites(ctx, name+" review", in.root, "", in.writes, "lens run", func() {
		reports = runLenses(name, in.lenses, in.concept, o, roundInput{files: in.files, settled: settledBlock(st.Settled)})
	})
	var usage wire.Usage
	for _, rep := range reports {
		usage = sumReviewUsage(usage, rep.Usage)
	}
	if wrote {
		for i, rep := range reports { // findings stay out of the ledger; nothing is reverted
			reports[i] = reviewReport{Run: reviewerRun{Agent: rep.Run.Agent, Model: rep.Run.Model, Status: "not run"}}
		}
	} else if n := mergeLensDuplicates(reports); n > 0 {
		fmt.Fprintf(os.Stderr, "review: merged %d duplicate findings across lenses\n", n)
	}
	st, err := updateReview(st.ID, func(s *reviewFile) error { s.addRound(reports); return nil })
	if err == nil && wrote {
		err = errLensWrote
	}
	return st, usage, err
}

// guardWrites is a backstop for edits to files git lists (the read-only tool gate prevents them): refuse returns true.
func guardWrites(ctx context.Context, who, root, skip, writes, what string, fn func()) (refused bool) {
	if writes == writesAllow {
		fn()
		return false
	}
	before, err := treeState(ctx, root, skip)
	fn()
	after, aerr := treeState(context.WithoutCancel(ctx), root, skip)
	if err = cmp.Or(err, aerr); err == nil && before == after {
		return false
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s: %s: %v (--writes %s)\n", who, what, err, writes)
	} else {
		fmt.Fprintf(os.Stderr, "%s: the working tree changed during the %s (--writes %s)\n", who, what, writes)
	}
	if writes != writesRefuse {
		return false
	}
	for _, p := range changedEntries(before, after) {
		fmt.Fprintln(os.Stderr, "  "+p)
	}
	return true
}

// treeSnap is root's porcelain entries (NUL-joined) and one hash over the content of the files they list.
type treeSnap struct{ status, hash string }

// treeState snapshots `git status` and the listed files' content but skip; equal snaps mean no change.
func treeState(ctx context.Context, root, skip string) (treeSnap, error) {
	out, err := proc.RunGitRaw(ctx, root, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return treeSnap{}, fmt.Errorf("tree snapshot: %w", err)
	}
	var b strings.Builder
	h := sha256.New()
	for _, e := range proc.StatusEntries(out) { // a rename's source is its own NUL field, never a "XY path" entry
		if e.Path == skip {
			continue
		}
		b.WriteString(e.Code + " " + e.Path)
		if e.From != "" {
			b.WriteString(" (from " + e.From + ")")
		}
		b.WriteString("\x00")
		if data, err := os.ReadFile(filepath.Join(root, e.Path)); err == nil {
			fmt.Fprintf(h, "%d\x00", len(data)) // bytes moved from one file's end to the next file's start still differ
			h.Write(data)
		}
	}
	return treeSnap{b.String(), hex.EncodeToString(h.Sum(nil))}, nil
}

// changedEntries is the sorted paths whose porcelain entry is in one snap and not the other.
func changedEntries(a, b treeSnap) []string {
	var out []string
	for _, x := range [][2]string{{a.status, b.status}, {b.status, a.status}} {
		other := strings.Split(x[1], "\x00")
		for e := range strings.SplitSeq(x[0], "\x00") {
			if len(e) > 3 && !slices.Contains(other, e) && !slices.Contains(out, e[3:]) {
				out = append(out, e[3:])
			}
		}
	}
	slices.Sort(out)
	if len(out) == 0 && a != b {
		return []string{"file content changed"}
	}
	return out
}

// openLensLedger starts a ledger for a new concept review, or reopens the one named by round.
func openLensLedger(ctx context.Context, root, cwd, round string) (reviewFile, error) {
	if round == "new" {
		return startReview(ctx, root, cwd, diffScope{Kind: "uncommitted"})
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

var lensSeverities = []string{"CRITICAL", "HIGH", "MEDIUM", "LOW"}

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
		if lensRank(lensFinding(reports, g).Severity) < lensRank(lensFinding(reports, keep).Severity) {
			keep = g
		}
	}
	var also []string
	for _, g := range group {
		if g != keep {
			dropped[g] = true
			also = append(also, lensOfRun(reports[g.r].Run.Agent))
		}
	}
	reports[keep.r].Findings[keep.f].Text += " (also: " + strings.Join(also, ", ") + ")"
}

func lensFinding(reports []reviewReport, d lensDup) quality.Finding {
	return reports[d.r].Findings[d.f]
}

// lensGroup is a plus later findings of other lenses: same file, lines within settleWindow, claimOverlapMin claims.
func lensGroup(reports []reviewReport, a lensDup, later []lensDup, dropped map[lensDup]bool) []lensDup {
	group := []lensDup{a}
	x := lensFinding(reports, a)
	for _, b := range later {
		y := lensFinding(reports, b)
		if !dropped[b] && b.r != a.r && x.File == y.File && max(x.Line-y.Line, y.Line-x.Line) <= settleWindow &&
			claimOverlap(x.Text, y.Text) >= claimOverlapMin {
			group = append(group, b)
		}
	}
	return group
}

// lensRank orders severities most serious first; an unknown one sorts last.
func lensRank(sev string) int {
	if i := slices.Index(lensSeverities, sev); i >= 0 {
		return i
	}
	return len(lensSeverities)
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

// lensAttempt runs one lens ask with the concept and context files attached; tools stay on to search the repo.
func lensAttempt(name, prompt, concept string, o ReviewOptions, files []string) askTry {
	// a lens is read-heavy: ask for code mode; an agent that cannot give it runs without and says so
	args := []string{"--agent", name, "--fallback", route.FallbackAgents, "--codemode", "on"}
	for _, f := range append([]string{concept}, files...) {
		args = append(args, "--attach", f)
	}
	if o.Model != "" {
		args = append(args, "--model", o.Model)
	}
	o.Format = helptext.JSON
	ans, usage, rc := reviewPartAnswer(name, append(args, prompt), o)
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
	fmt.Fprintf(&b, "## Decisions\n\n%s", planDecisions(r))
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

// planDecisions is one open item per HIGH or CRITICAL finding.
func planDecisions(r *reviewRound) string {
	var b strings.Builder
	n := 0
	for _, f := range r.Findings {
		if serious(f) {
			n++
			fmt.Fprintf(&b, "- [ ] D%d — %s (%s %s, %s:%d)\n", n, oneLine(f.Claim), f.ID, f.Severity, f.File, f.Line)
		}
	}
	return cmp.Or(b.String(), "- (no HIGH or CRITICAL findings)\n")
}
