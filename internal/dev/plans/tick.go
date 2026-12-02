package plans

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/dev/mdlint"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

var boxRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^(\s*[-*] \[)[ xX](\])`) })

// Commit is one landed commit: the sha recorded on ticks and the files it changed.
type Commit struct {
	Sha     string
	Files   []string
	Message string
}

// tickResult is what one commit ticked, the notes about it and the unnamed tasks it covers.
type tickResult struct {
	Sha                      string
	Ticked, Notes, Candidate []string
	IDs                      []string
}

// ErrNotOnTrunk is TickRange's refusal when the commits are not on the primary checkout's trunk branch.
var ErrNotOnTrunk = errors.New("plans: nothing ticked: commits tick only once they are on the trunk branch of the primary checkout")

// tickCommits ticks per commit under one lock the tasks its trailers name; ok narrows only the candidate lines.
func tickCommits(root, planPath string, commits []Commit, dryRun bool, ok func(Task) bool) ([]tickResult, error) {
	return tickCommitsOnly(root, planPath, commits, dryRun, "", ok, nil)
}

// tickCommitsOnly is tickCommits that also ticks only the named tasks only allows (nil: all); a lane marks instead.
func tickCommitsOnly(root, planPath string, commits []Commit, dryRun bool, lane string, ok, only func(Task) bool) (results []tickResult, err error) {
	err = editPlan(planPath, func(text string) (string, error) {
		orig := text
		for _, c := range commits {
			message, readErr := commitMessage(root, c)
			if readErr != nil {
				return "", readErr
			}
			c.Message = message
			r := tickResult{Sha: strings.TrimSpace(c.Sha)}
			if lane == "" { // a lane commit lands nothing yet, so its coverage is no candidate
				r.Candidate = candidates(root, planPath, text, c, ok, dryRun)
			}
			text, r.Ticked, r.Notes, r.IDs = tickText(root, planPath, text, c, dryRun, lane, only)
			if len(r.Ticked)+len(r.Notes)+len(r.Candidate) > 0 {
				results = append(results, r)
			}
		}
		if dryRun {
			return orig, nil
		}
		return text, nil
	})
	return results, err
}

// tickText ticks every open task c's trailers name, noting owned files c did not touch; a lane marks them instead.
func tickText(root, planPath, text string, c Commit, dryRun bool, lane string, only func(Task) bool) (out string, ticked, notes, ids []string) {
	d := ParseDoc(planPath, []byte(text))
	// A sha can add a continuation line; tick from the bottom so earlier spans keep their indexes.
	for _, t := range slices.Backward(d.Tasks) {
		if !tickable(root, planPath, t, c, only) {
			continue
		}
		if lane == "" && t.InProgress { // R1: a dispatched task is DONE only by main's confirmation, never by a trailer
			notes = append([]string{fmt.Sprintf("plans: %s landed in %s, awaiting main's confirmation: `claude-code plan task %s --plan %s --done --sha %s`",
				t.ID, c.Sha, textutil.ShellQuote(t.ID), textutil.ShellQuote(planPath), c.Sha)}, notes...)
			continue
		}
		ticked = append([]string{t.Title}, ticked...)
		ids = append([]string{t.ID}, ids...)
		if lane != "" {
			d.Lines = markLane(d.Lines, t, lane, c.Sha)
			continue
		}
		d.Lines = markDone(d.Lines, t, c.Sha)
		if !dryRun {
			forget(planPath, t.ID)
		}
		if missing := missingOwns(root, t.Owns, c.Files); len(missing) > 0 {
			notes = append([]string{fmt.Sprintf("plans: %s ticked without owns: %s; `%s` if it is unfinished", t.ID, strings.Join(missing, ", "), reopenCmd(planPath, t.ID))}, notes...)
		}
	}
	return d.Render(), ticked, notes, ids
}

// tickable reports whether commit c may tick or mark open task t: it names t, only allows t and postdates a reopen.
func tickable(root, planPath string, t Task, c Commit, only func(Task) bool) bool {
	return open(t) && namesTask(c.Message, planPath, t.ID) && (only == nil || only(t)) && !predatesReopen(root, t, c.Sha)
}

// reopenCmd is the by-hand reopen of task id in plan, naming the plan so a shared id is not ambiguous.
func reopenCmd(plan, id string) string {
	return "claude-code plan task " + textutil.ShellQuote(id) + " --reopen --plan " + textutil.ShellQuote(plan)
}

// missingOwns lists the file entries of owns that files do not touch; directory entries never count.
func missingOwns(root string, owns, files []string) []string {
	var out []string
	entries := ownEntries(owns, files)
	for _, entry := range entries {
		if !isDirOwn(entry) && !touchesEntry(root, entry, strings.TrimSuffix(entry, "/"), files) && !nearbyOwn(root, entry, entries, files) {
			out = append(out, entry)
		}
	}
	return out
}

// nearbyOwn: an entry naming no file counts a committed file of its base name under any row entry's directory.
func nearbyOwn(root, entry string, entries, files []string) bool {
	if path.IsAbs(entry) || strings.ContainsAny(entry, "*?[") {
		return false
	}
	if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(entry))); root != "" && err == nil {
		return false // the file exists, so leaving it untouched is a real miss
	}
	for _, f := range files {
		file := filepath.ToSlash(f)
		if !strings.HasSuffix(file, "/"+path.Base(entry)) {
			continue
		}
		if slices.ContainsFunc(entries, func(e string) bool { return strings.HasPrefix(file, path.Dir(e)+"/") }) {
			return true
		}
	}
	return false
}

// markDone ticks t's box, drops its claim and partial notes and appends sha (when given) as its landing commit.
func markDone(lines []string, t Task, sha string) []string {
	lines = removeNotes(lines, t)
	lines[t.Start] = boxRe().ReplaceAllString(lines[t.Start], "${1}x${2}")
	if sha != "" {
		lines[t.End] = appendSuffix(lines[t.End], " ("+sha+")")
		// Only reflow the final line: preserve the existing first line and other continuations.
		lines = slices.Concat(lines[:t.End], protectTaskContinuations(wrapTaskTail(lines[t.End], t.End > t.Start)), lines[t.End+1:])
	}
	return lines
}

// wrapTaskTail keeps every continuation indented past its checklist item.
func wrapTaskTail(line string, continuation bool) []string {
	if !continuation {
		return mdlint.WrapItem(line)
	}
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	// Use a dummy list prefix the same width as the continuation's indent.
	prefix := strings.Repeat(" ", max(0, len(indent)-2)) + "- "
	wrapped := mdlint.WrapItem(prefix + strings.TrimSpace(line))
	for i := range wrapped {
		if i == 0 {
			wrapped[i] = indent + strings.TrimPrefix(wrapped[i], prefix)
		} else {
			wrapped[i] = indent + strings.TrimPrefix(wrapped[i], strings.Repeat(" ", len(prefix)))
		}
	}
	return wrapped
}

// protectTaskContinuations masks wrapped list markers with an invisible comment stripped by parseTaskText.
func protectTaskContinuations(lines []string) []string {
	for i := 1; i < len(lines); i++ {
		if !listLine().MatchString(lines[i]) {
			continue
		}
		line := lines[i]
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		wrapped := wrapTaskTail(indent+"<!---->"+strings.TrimPrefix(line, indent), true)
		lines = slices.Concat(lines[:i], wrapped, lines[i+1:])
	}
	return lines
}

// removeNotes drops every claim, partly-landed, reopened, lane and IN_PROGRESS mark across t's line span.
func removeNotes(lines []string, t Task) []string {
	for _, re := range []*regexp.Regexp{partialRe(), reopenRe(), laneRe(), progressLead(), progressRe()} { // a claim clear keeps IN_PROGRESS
		lines = dropComments(lines, t, re)
	}
	return removeClaims(lines, t)
}

// dropComments removes every re match across t's line span.
func dropComments(lines []string, t Task, re *regexp.Regexp) []string {
	for i := t.Start; i <= t.End; i++ {
		if re.MatchString(lines[i]) {
			lines[i] = strings.TrimRight(re.ReplaceAllString(lines[i], ""), " \t")
		}
	}
	return lines
}

// predatesReopen: t was reopened at trunk sha t.Reopened and sha is in its history, so sha cannot tick t.
func predatesReopen(root string, t Task, sha string) bool {
	if t.Reopened == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitReadTimeout)
	defer cancel()
	_, err := proc.RunGitInherit(ctx, root, "merge-base", "--is-ancestor", sha, t.Reopened)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 128 { // a foreign or pruned marker sha must not block the task forever
		fmt.Fprintf(os.Stderr, "plans: %s: reopen marker %s is unknown to %s; ignoring it\n", cmp.Or(t.ID, t.Title), t.Reopened, root)
		return false
	}
	return !errors.As(err, &exit) || exit.ExitCode() != 1
}

// trunkSha is the trunk tip of root's repo, "" when root is not a checkout or has no trunk.
func trunkSha(root string) string {
	if root == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitReadTimeout)
	defer cancel()
	trunk, _, _, err := trunkBranch(ctx, root)
	if err != nil {
		return ""
	}
	sha, err := proc.RunGitInherit(ctx, root, "rev-parse", "--verify", "--quiet", "--short=12", "refs/heads/"+trunk)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(sha)
}

// gitReadTimeout bounds each git read of a commit.
const gitReadTimeout = 10 * time.Second

// plansLock is the path of the lock every plan write holds.
func plansLock() string { return filepath.Join(paths.StateDir(), "plans.lock") }

// WriteFile replaces a plan under the plans lock, so a mirror or save never interleaves with a tick or claim.
func WriteFile(dest string, data []byte) error {
	return paths.WithFileLock(plansLock(), func() error {
		mode := os.FileMode(0o600)
		info, err := os.Stat(dest)
		if err == nil {
			mode = info.Mode().Perm()
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return writePlan(dest, data, mode)
	})
}

// removeClaims drops every working:/finished: comment across t's line span.
func removeClaims(lines []string, t Task) []string {
	return dropComments(lines, t, claimRe())
}

// appendSuffix adds suffix to line after trimming its trailing whitespace.
func appendSuffix(line, suffix string) string {
	return strings.TrimRight(line, " \t") + suffix
}

// ErrClaimed is ClaimFree's error when another claim already holds the task.
var ErrClaimed = errors.New("already claimed")

// ClaimFree writes <!-- text --> at a task's last line unless it already carries a claim, decided under the lock.
func ClaimFree(planPath, taskID, text string) error {
	return claimTask(planPath, taskID, text, "")
}

// ClaimInProgress is ClaimFree that also marks the task "— IN_PROGRESS" in the same locked edit (R1, at dispatch).
func ClaimInProgress(planPath, taskID, text string) error {
	return claimTask(planPath, taskID, text, " — IN_PROGRESS")
}

// claimText checks a claim's text: one line, no comment close, starting "working:".
func claimText(text string) error {
	switch {
	case strings.ContainsAny(text, "\r\n"):
		return errors.New("plans: claim text must be a single line")
	case strings.Contains(text, "-->"):
		return fmt.Errorf("plans: claim text must not contain %q", "-->")
	case !strings.HasPrefix(strings.ToLower(text), "working:"):
		return errors.New("plans: claim text must start with \"working:\"")
	}
	return nil
}

// claimTask appends text as the task's claim comment, plus mark when the task does not carry it, in one edit.
func claimTask(planPath, taskID, text, mark string) error {
	text = strings.TrimSpace(text)
	if err := claimText(text); err != nil {
		return err
	}
	lost := false
	err := editTask(planPath, taskID, func(t Task, lines []string) []string {
		if t.Claim != "" {
			lost = t.Claim != text
			return lines
		}
		end := t.End
		if mark != "" && open(t) && !t.InProgress { // a done or struck task is never marked IN_PROGRESS
			n := len(lines)
			lines = markInProgress(lines, t, mark)
			end += len(lines) - n
		}
		lines[end] = appendSuffix(lines[end], " <!-- "+text+" -->")
		return lines
	})
	if err == nil && lost {
		return fmt.Errorf("plans: task %q: %w", taskID, ErrClaimed)
	}
	return err
}

// ClearClaimOwned removes a task's claim only when a non-empty owner appears in its text as whole words, under lock.
func ClearClaimOwned(planPath, taskID, owner string) error {
	return editTask(planPath, taskID, func(t Task, lines []string) []string {
		if !claimedBy(t, owner) {
			return lines
		}
		return removeClaims(lines, t)
	})
}

// CloseClaimOwned ticks an open task and drops its claim in one locked edit, only while owner holds the claim.
func CloseClaimOwned(planPath, taskID, owner string) (wrote bool, err error) {
	err = editTask(planPath, taskID, func(t Task, lines []string) []string {
		if t.Done || t.Dropped || !claimedBy(t, owner) {
			return lines
		}
		wrote = true
		forget(planPath, t.ID)
		return removeClaims(markDone(lines, t, ""), t)
	})
	return wrote && err == nil, err
}

// claimedBy reports whether a non-empty owner appears in t's claim as whole words.
func claimedBy(t Task, owner string) bool {
	words := strings.Join(strings.Fields(owner), " ")
	return words != "" && strings.Contains(" "+strings.Join(strings.Fields(t.Claim), " ")+" ", " "+words+" ")
}

// TickRange ticks plan (default: every plan the range's files match) for each commit in rng; drafts are never ticked.
func TickRange(ctx context.Context, dir, worktree, rng, plan string, drafts []string, dryRun bool, w io.Writer) error {
	commits, err := rangeCommits(ctx, dir, rng)
	if err != nil {
		return err
	}
	targets, allow, done, err := pickPlans(dir, worktree, plan, drafts, commits, w)
	if err != nil || done {
		return err
	}
	landed, err := commitsOnMain(ctx, dir, commits)
	if err != nil {
		return err
	}
	if !landed {
		return ErrNotOnTrunk
	}
	for _, target := range targets {
		results, err := tickCommits(dir, target, commits, dryRun, allow[target]) // a named plan has no allow: every task
		if err != nil {
			return err
		}
		base := strings.TrimSuffix(filepath.Base(target), ".md")
		if err := printTicked(w, results, base, dryRun); err != nil {
			return err
		}
		if len(results) == 0 {
			if _, err = fmt.Fprintf(w, "plans: %d commits, nothing to tick in %s\n", len(commits), base); err != nil {
				return err
			}
		}
	}
	return nil
}

// pickPlans resolves the plans to tick and their allowed tasks; done is true when none was chosen and printed why.
func pickPlans(dir, worktree, plan string, drafts []string, commits []Commit, w io.Writer) ([]string, map[string]func(Task) bool, bool, error) {
	if plan != "" {
		var err error
		plan, err = ResolvePlan(dir, plan)
		if err != nil {
			return nil, nil, false, err
		}
		if abs, err := filepath.Abs(plan); err == nil && slices.Contains(drafts, abs) {
			return nil, nil, false, fmt.Errorf("%s mirrors an unapproved draft; approve it before ticking", plan)
		}
		return []string{plan}, nil, false, nil
	}
	targets, allow := tickTargets(dir, worktree, drafts, commits)
	if len(targets) > 0 {
		return targets, allow, false, nil
	}
	_, err := fmt.Fprintln(w, "plans: no plan owns these files; nothing to tick")
	return nil, nil, true, err
}

// PlanTick is what one commit ticked, noted and covered without naming in one plan.
type PlanTick struct {
	Plan                     string
	Ticked, Notes, Candidate []string
	IDs                      []string
	Lane                     string // the linked worktree the commit sits in: its tasks are marked, not ticked
}

// Lines are the report lines for sha: what ticked, then the notes and candidates of this plan.
func (r PlanTick) Lines(sha string) []string {
	var out []string
	if len(r.Ticked) > 0 {
		names := r.IDs
		if len(names) == 0 {
			names = r.Ticked
		}
		line := "plans: ticked " + strings.Join(names, ", ") + " (" + sha[:min(len(sha), 7)] + ") in " + strings.TrimSuffix(filepath.Base(r.Plan), ".md")
		if r.Lane != "" {
			line = "plans: " + strings.Join(names, ", ") + " marked in lane " + r.Lane + " (" + sha[:min(len(sha), 7)] + ") in " +
				strings.TrimSuffix(filepath.Base(r.Plan), ".md") + "; the main commit that lands it ticks it"
		}
		out = append(out, line)
	}
	return append(append(out, r.Notes...), r.Candidate...)
}

// TieNote is the one line naming plans that own the same file and were all updated; "" when none tied.
func TieNote(tied []string) string {
	if len(tied) == 0 {
		return ""
	}
	return "plans: open tasks of " + baseNames(tied) + " own the same file; all updated"
}

// TickCommit advances the named tasks only allows (nil: all) and reports unnamed coverage without writing it.
func TickCommit(top, sha string, files []string, only func(Task) bool) ([]PlanTick, []string, error) {
	return tickCommitMode(top, sha, files, false, only)
}

// PendingCommit is TickCommit without writing: the tasks sha would tick (IDs filled), its notes and candidates.
func PendingCommit(top, sha string, files []string) ([]PlanTick, []string, error) {
	return tickCommitMode(top, sha, files, true, nil)
}

// tickCommitMode ticks on the main checkout's trunk; in a linked worktree it marks the named tasks as in that lane.
func tickCommitMode(top, sha string, files []string, dryRun bool, only func(Task) bool) (out []PlanTick, tied []string, err error) {
	lane := WorktreeName(top)
	ctx, cancel := context.WithTimeout(context.Background(), gitReadTimeout)
	defer cancel()
	c, err := readCommit(ctx, top, sha)
	if err != nil {
		return nil, nil, err
	}
	if files != nil {
		c.Files = files
	}
	targets, allow := tickTargets(top, lane, MirrorDests(), []Commit{c})
	if len(targets) == 0 {
		return nil, nil, nil
	}
	if lane == "" {
		if landed, err := commitsOnMain(ctx, top, []Commit{c}); err != nil || !landed {
			return nil, nil, err
		}
	}
	var errs []error
	for _, p := range targets {
		results, terr := tickCommitsOnly(top, p, []Commit{c}, dryRun, lane, allow[p], only)
		errs = append(errs, terr)
		for _, r := range results {
			out = append(out, PlanTick{p, r.Ticked, r.Notes, r.Candidate, r.IDs, lane})
		}
	}
	return out, tied, errors.Join(errs...)
}

// TaskPlans lists the non-skipped dated plans in home holding a task matching id for which want is true.
func TaskPlans(home string, skip []string, id string, want func(Task) bool) []string {
	entries, err := os.ReadDir(home)
	if err != nil {
		return nil
	}
	var out []string
	for _, d := range loadPlans(entries, home, skip, nil) {
		if t, ok := findTask(d.plan, id); ok && want(t) {
			out = append(out, d.path)
		}
	}
	return out
}

// MarkDone ticks taskID by hand, appending sha when given; wrote is false when the task was already closed.
func MarkDone(planPath, taskID, sha string) (wrote bool, err error) {
	err = editTask(planPath, taskID, func(t Task, lines []string) []string {
		if t.Done || t.Dropped {
			return lines
		}
		wrote = true
		forget(planPath, t.ID)
		return markDone(lines, t, strings.TrimSpace(sha))
	})
	return wrote && err == nil, err
}

// shaTail matches the landing sha of a ticked task, ahead of any trailing comments.
var shaTail = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?i)(?:\s*\([0-9a-f]{7,40}\)|\s+(?:—|--|-)\s+[0-9a-f]{7,40})((?:\s*<!--.*?-->)*)\s*$`)
})

// struckLine matches one line struckLines wrote (or the older `[ ]` … superseded form): ~~ wrapping and the reason.
var struckLine = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(\s*(?:[-*] \[[ xX]\] )?)~~(.*?)~~(?: — (?:superseded|CANCELED): .*)?$`)
})

// Reopen unticks taskID, drops its sha and marks root's trunk tip so only a later commit re-ticks it; or unstrikes it.
func Reopen(root, planPath, taskID string) error {
	return reopenAt(planPath, taskID, trunkSha(root), nil)
}

// errStale is a guarded reopen that found the task's lines no longer as the caller saw them.
var errStale = errors.New("plans: task lines changed since they were read")

// reopenAt is Reopen marking sha at ("" keeps the line's marker); a non-nil seen must still match its lines.
func reopenAt(planPath, taskID, at string, seen []string) error {
	stale := false
	err := editTask(planPath, taskID, func(t Task, lines []string) []string {
		if seen != nil && !slices.Equal(lines[t.Start:t.End+1], seen) {
			stale = true
			return lines
		}
		if t.Dropped {
			span := slices.DeleteFunc(slices.Clone(lines[t.Start:t.End+1]), func(l string) bool {
				l = strings.TrimSpace(l)
				return strings.HasPrefix(l, "— superseded:") || strings.HasPrefix(l, "— CANCELED:")
			})
			for i, l := range span {
				span[i] = struckLine().ReplaceAllString(l, "${1}${2}")
			}
			span[0] = boxRe().ReplaceAllString(span[0], "${1} ${2}") // an unstruck CANCELED line reopens unticked
			return slices.Concat(lines[:t.Start], span, lines[t.End+1:])
		}
		if !t.Done {
			return lines
		}
		forget(planPath, t.ID)
		lines[t.Start] = boxRe().ReplaceAllString(lines[t.Start], "${1} ${2}")
		lines = stripTaskSha(lines, &t)
		if at != "" {
			lines = dropComments(lines, t, reopenRe())
			lines[t.End] = appendSuffix(lines[t.End], " — reopened "+at)
		}
		return lines
	})
	if err == nil && stale {
		return errStale
	}
	return err
}

// stripTaskSha removes the landing SHA and any continuation made solely to hold it.
func stripTaskSha(lines []string, t *Task) []string {
	lines[t.End] = shaTail().ReplaceAllString(lines[t.End], "$1")
	if t.End > t.Start && strings.TrimSpace(lines[t.End]) == "" {
		lines = slices.Delete(lines, t.End, t.End+1)
		t.End--
	}
	return lines
}

// StrikeReasons are the reasons a strike by id may give.
var StrikeReasons = []string{"superseded", "duplicate", "obsolete", "out_of_scope"}

// StrikeWith strikes taskID with an enum reason and a decision:|commit:|note: cite; wrote is false if already closed.
func StrikeWith(planPath, taskID, reason, evidence string) (bool, error) {
	if err := CheckStrike(reason, evidence); err != nil {
		return false, err
	}
	return strikeWrote(planPath, taskID, reason+" — evidence: "+evidence)
}

// CheckStrike reports why reason or evidence is not valid for StrikeWith; nil means both are.
func CheckStrike(reason, evidence string) error {
	if !slices.Contains(StrikeReasons, reason) {
		return fmt.Errorf("plans: --reason %q is not one of %s", reason, strings.Join(StrikeReasons, ", "))
	}
	m := citeRe().FindStringSubmatch(evidence)
	if m == nil || m[0] != evidence || len(strings.Fields(evidence)) != 1 || m[1] == "commit" && !shaHex().MatchString(m[2]) {
		return fmt.Errorf("plans: --evidence %q is not decision:<id>, commit:<sha> or note:<path>", evidence)
	}
	return nil
}

// CheckOpen reports why taskID cannot be closed in planPath, resolving it as MarkDone and StrikeWith do.
func CheckOpen(planPath, taskID string) error {
	data, err := os.ReadFile(planPath)
	if err != nil {
		return err
	}
	t, ok := findTask(parseBytes(planPath, data), taskID)
	switch {
	case !ok:
		return fmt.Errorf("plans: no task %q in %s", taskID, planPath)
	case t.Done || t.Dropped:
		return fmt.Errorf("plans: task %q in %s is already closed", taskID, planPath)
	}
	return nil
}

// strikeWidth is the column cap of a struck task's lines.
const strikeWidth = 120

// Strike marks taskID CANCELED: `[x]`, its text wrapped in ~~…~~ per line, and " — CANCELED: <reason>".
func Strike(planPath, taskID, reason string) error {
	_, err := strikeWrote(planPath, taskID, reason)
	return err
}

func strikeWrote(planPath, taskID, reason string) (wrote bool, err error) {
	reason = strings.Join(strings.Fields(reason), " ")
	if reason == "" {
		return false, errors.New("plans: a strike needs a reason")
	}
	ticked := false
	err = editTask(planPath, taskID, func(t Task, lines []string) []string {
		if t.Dropped {
			return lines
		}
		if t.Done {
			ticked = true
			return lines
		}
		wrote = true
		lines = removeNotes(lines, t)
		return slices.Concat(lines[:t.Start], struckLines(lines[t.Start:t.End+1], reason), lines[t.End+1:])
	})
	if err == nil && ticked {
		return false, fmt.Errorf("plans: task %q is ticked; reopen it before striking", taskID)
	}
	return wrote && err == nil, err
}

// struckLines re-flows a task's lines into ~~-wrapped lines of at most strikeWidth columns, ending in the reason.
func struckLines(task []string, reason string) []string {
	m := checkLine().FindStringSubmatch(task[0])
	head := m[1] + "- [x] " // CANCELED: ticked and struck (R1)
	if strings.HasPrefix(strings.TrimSpace(task[0]), "*") {
		head = m[1] + "* [x] "
	}
	pad := strings.Repeat(" ", len(m[1])+2)
	words := strings.Fields(m[3])
	for _, l := range task[1:] {
		words = append(words, strings.Fields(l)...)
	}
	var out []string
	prefix, cur := head, []string{}
	flush := func() {
		out = append(out, prefix+"~~"+strings.Join(cur, " ")+"~~")
		prefix, cur = pad, nil
	}
	for _, w := range words {
		if len(cur) > 0 && utf8.RuneCountInString(prefix)+utf8.RuneCountInString(strings.Join(cur, " "))+utf8.RuneCountInString(w)+5 > strikeWidth {
			flush()
		}
		cur = append(cur, w)
	}
	flush()
	tail := " — CANCELED: " + reason
	if last := out[len(out)-1]; utf8.RuneCountInString(last)+utf8.RuneCountInString(tail) <= strikeWidth {
		out[len(out)-1] = last + tail
	} else {
		out = append(out, pad+strings.TrimPrefix(tail, " "))
	}
	return out
}

// printTicked writes each commit's tick line in base, then its notes and candidates; it returns the first write error.
func printTicked(w io.Writer, results []tickResult, base string, dryRun bool) error {
	verb := "ticked"
	if dryRun {
		verb = "would tick"
	}
	for _, r := range results {
		if len(r.Ticked) > 0 {
			if _, err := fmt.Fprintf(w, "plans: %s %s (%s) in %s\n", verb, strings.Join(r.Ticked, "; "), r.Sha, base); err != nil {
				return err
			}
		}
		for _, line := range append(slices.Clone(r.Notes), r.Candidate...) {
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}
	return nil
}

// baseNames joins the plan file names without their extension.
func baseNames(ps []string) string {
	names := make([]string, len(ps))
	for i, p := range ps {
		names[i] = strings.TrimSuffix(filepath.Base(p), ".md")
	}
	return strings.Join(names, ", ")
}

// ScratchDir holds one <draft-basename>.dest record per mirrored draft, pointing at its dated file.
func ScratchDir() string { return filepath.Join(paths.StateDir(), "plans-scratch") }

// DestRecordPath is the .dest record for the draft file with this base name.
func DestRecordPath(draftBase string) string {
	return filepath.Join(ScratchDir(), draftBase+".dest")
}

// ReadRecordedDest returns the dated file a draft was mirrored to; an unreadable, emptied or malformed record is none.
func ReadRecordedDest(draftBase string) (string, bool) {
	dest, err := readDestRecord(draftBase)
	return dest, err == nil && dest != ""
}

// errMalformedDest marks a record that is neither emptied nor one absolute .md path.
var errMalformedDest = errors.New("malformed .dest record")

// readDestRecord is the destination a record names, "" when it is emptied (retired); errMalformedDest otherwise bad.
func readDestRecord(draftBase string) (string, error) {
	data, err := os.ReadFile(DestRecordPath(draftBase))
	if err != nil {
		return "", err
	}
	dest := strings.TrimSpace(string(data))
	if dest == "" {
		return "", nil
	}
	if !filepath.IsAbs(dest) || !strings.HasSuffix(dest, ".md") || strings.ContainsAny(dest, "\r\n") {
		return "", errMalformedDest
	}
	return dest, nil
}

// MirrorDests lists every unapproved draft's dated mirror, so no tick ever lands on a plan still being drafted.
func MirrorDests() []string {
	ents, err := os.ReadDir(ScratchDir()) // not Glob: a metacharacter in the config path must not empty the list
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return allDatedPlans()
	}
	var out []string
	for _, e := range ents {
		base, ok := strings.CutSuffix(e.Name(), ".dest")
		if !ok {
			continue
		}
		dest, err := readDestRecord(base)
		if err != nil {
			return allDatedPlans() // an unreadable or malformed record hides its mirror, so exclude every plan (fail closed)
		}
		if dest != "" { // an emptied record is retired
			out = append(out, dest)
		}
	}
	return out
}

// allDatedPlans lists every plan file under the plans home, the fail-closed exclusion when a record is unreadable.
func allDatedPlans() []string {
	var out []string
	for _, d := range Dirs(true) {
		ents, _ := os.ReadDir(d) // an unreadable dir lists nothing
		for _, e := range ents {
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				out = append(out, filepath.Join(d, e.Name()))
			}
		}
	}
	return out
}

// RecordDest records dest as the dated mirror of the draft with this base name.
func RecordDest(draftBase, dest string) error {
	if err := os.MkdirAll(ScratchDir(), 0o700); err != nil {
		return err
	}
	return paths.AtomicWrite(DestRecordPath(draftBase), []byte(dest), 0o600)
}

// writePlan is the package's one write site (the schemas registry keys on it): atomic replace keeping dest's mode.
func writePlan(dest string, data []byte, mode os.FileMode) error {
	born := planBorn(dest, false) // read before the replace moves the mtime, pinned only once the write lands
	if err := paths.AtomicWrite(dest, data, mode); err != nil {
		return err
	}
	pinBorn(paths.CanonDeep(dest), born)
	return nil
}

func commitMessage(root string, c Commit) (string, error) {
	if c.Message != "" {
		return c.Message, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), gitReadTimeout)
	defer cancel()
	return proc.RunGitInherit(ctx, root, "show", "-s", "--format=%B", c.Sha, "--")
}

// trailerRe is a git trailer line: an alphanumeric token at column zero and a colon; the value may be empty or folded.
var trailerRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9-]+[ \t]*:`) })

// trailerBlock is message's last paragraph, never the first, if all of it is trailers; Go, not git, to save a spawn.
func trailerBlock(message string) []string {
	lines := strings.Split(strings.TrimRight(strings.ReplaceAll(message, "\r\n", "\n"), " \t\n"), "\n")
	last := len(lines) - 1
	for last >= 0 && strings.TrimSpace(lines[last]) != "" {
		last--
	}
	block := lines[last+1:]
	if last < 1 || len(block) == 0 {
		return nil
	}
	var unfolded []string
	for i, line := range block {
		if i > 0 && (line[0] == ' ' || line[0] == '\t') {
			unfolded[len(unfolded)-1] += " " + strings.TrimSpace(line)
		} else if trailerRe().MatchString(line) {
			unfolded = append(unfolded, strings.TrimSpace(line))
		} else {
			return nil
		}
	}
	return unfolded
}

func taskTrailerValues(message string) []string {
	var values []string
	for _, line := range trailerBlock(message) {
		key, value, _ := strings.Cut(line, ":")
		if strings.EqualFold(strings.TrimSpace(key), "Task") {
			values = append(values, strings.TrimSpace(value))
		}
	}
	return values
}

// namesTask compares the complete unfolded value so continuation text cannot name a shorter task.
func namesTask(message, plan, id string) bool {
	if id == "" {
		return false
	}
	want := strings.Join(strings.Fields(strings.TrimSuffix(filepath.Base(plan), ".md")+" "+id), " ")
	return slices.ContainsFunc(taskTrailerValues(message), func(value string) bool {
		return strings.Join(strings.Fields(value), " ") == want
	})
}

// candidates lists open unnamed tasks c touches, once per task: a repeat would nag on every later commit.
func candidates(root, plan, text string, c Commit, ok func(Task) bool, dryRun bool) []string {
	var out []string
	for _, t := range parseBytes(plan, []byte(text)).Tasks {
		if !open(t) || (ok != nil && !ok(t)) || namesTask(c.Message, plan, t.ID) {
			continue
		}
		if _, any := covers(root, t.Owns, c.Files); any && announce(plan, t.ID, dryRun) {
			out = append(out, fmt.Sprintf("plans: candidate %s %s in %s (not ticked); tick with claude-code plan task %s --done --sha %s --plan %s", t.ID, strings.TrimSpace(strings.TrimPrefix(t.Title, t.ID)), filepath.Base(plan), textutil.ShellQuote(t.ID), c.Sha, textutil.ShellQuote(plan)))
		}
	}
	return out
}

// memoCap bounds the candidate memo; the oldest keys fall off first.
const memoCap = 500

func memoFile() string { return filepath.Join(ScratchDir(), "candidates") }

func readMemo() []string {
	data, _ := os.ReadFile(memoFile()) // a missing memo is an empty one
	return slices.DeleteFunc(strings.Split(string(data), "\n"), func(k string) bool { return k == "" })
}

func writeMemo(keys []string) {
	if os.MkdirAll(ScratchDir(), 0o700) == nil {
		_ = paths.AtomicWrite(memoFile(), []byte(strings.Join(keys, "\n")+"\n"), 0o600) // an unwritable memo only repeats a hint
	}
}

// announce reports whether task id of plan has not been announced as a candidate yet, recording it unless dryRun.
func announce(plan, id string, dryRun bool) bool {
	keys, key := readMemo(), plan+"\t"+id
	if slices.Contains(keys, key) {
		return false
	}
	if !dryRun {
		keys = append(keys, key)
		writeMemo(keys[max(0, len(keys)-memoCap):])
	}
	return true
}

// landingKey is a memo key for a landing of root; the end is blank when only the prefix is wanted.
func landingKey(root string, ends ...string) string {
	return strings.Join(append([]string{"landing", paths.Canon(root)}, ends...), "\t")
}

// LandingClaimed reports whether a landing of root already ended at sha.
func LandingClaimed(root, sha string) bool {
	prefix := landingKey(root) + "\t"
	for _, k := range readMemo() {
		if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, "\t"+sha) {
			return true
		}
	}
	return false
}

// ClaimLanding records a reflog move in the bounded memo before processing it.
func ClaimLanding(root, before, after string) (fresh bool, err error) {
	err = paths.WithFileLock(plansLock(), func() error {
		key := landingKey(root, before, after)
		keys := readMemo()
		if slices.Contains(keys, key) {
			return nil
		}
		keys = append(keys, key)
		if err := os.MkdirAll(ScratchDir(), 0o700); err != nil {
			return err
		}
		if err := paths.AtomicWrite(memoFile(), []byte(strings.Join(keys[max(0, len(keys)-memoCap):], "\n")+"\n"), 0o600); err != nil {
			return err
		}
		fresh = true
		return nil
	})
	return fresh, err
}

// forget clears a task's candidate memo, so a reopened task can be announced again.
func forget(plan, id string) {
	keys := readMemo()
	if i := slices.Index(keys, plan+"\t"+id); i >= 0 {
		writeMemo(slices.Delete(keys, i, i+1))
	}
}

func tickTargets(root, worktree string, skip []string, commits []Commit) ([]string, map[string]func(Task) bool) {
	entries, err := os.ReadDir(Home(root))
	if err != nil {
		return nil, nil
	}
	var files []string
	for _, c := range commits {
		files = append(files, c.Files...)
	}
	named := func(path, id string) bool {
		return slices.ContainsFunc(commits, func(c Commit) bool { return namesTask(c.Message, path, id) })
	}
	var targets []string
	allow := map[string]func(Task) bool{}
	for _, d := range loadPlans(entries, Home(root), skip, nil) {
		recent := eligible(d.path, worktree)
		elig := func(t Task) bool { return recent(t) || t.Claim != "" }
		for _, t := range d.plan.Tasks {
			if !open(t) {
				continue
			}
			if _, any := covers(root, t.Owns, files); named(d.path, t.ID) || (any && elig(t)) {
				targets = append(targets, d.path)
				allow[d.path] = elig
				break
			}
		}
	}
	return targets, allow
}

// TaskTrailers resolves every requested task before staging; an id open in no plan is a note, never a refusal.
func TaskTrailers(root, plan string, ids []string) (trailer string, notes []string, err error) {
	if len(ids) == 0 {
		return "", nil, nil
	}
	home := Home(root)
	entries, err := os.ReadDir(home)
	if err != nil && plan == "" {
		return "", []string{fmt.Sprintf("plans: no plans home (%v); committed without a Task trailer", err)}, nil
	}
	all := loadPlans(entries, home, MirrorDests(), nil)
	if plan != "" {
		if all, err = scopePlan(root, plan, home, all); err != nil {
			return "", nil, err
		}
	}
	var trailers []string
	for _, id := range ids {
		line, note, err := resolveTrailer(all, WorktreeName(root), id, plan != "")
		if err != nil {
			return "", nil, err
		}
		if note != "" {
			notes = append(notes, note)
			continue
		}
		trailers = append(trailers, line)
	}
	if len(trailers) == 0 {
		return "", notes, nil
	}
	slices.Sort(trailers)
	return "\n\n" + strings.Join(slices.Compact(trailers), "\n"), notes, nil
}

// scopePlan narrows all to the one dated plan --plan names, refusing a draft mirror or a plan landing would not find.
func scopePlan(root, plan, home string, all []datedPlan) ([]datedPlan, error) {
	plan, err := ResolvePlan(root, plan)
	if err != nil {
		return nil, err
	}
	if slices.Contains(MirrorDests(), plan) {
		return nil, fmt.Errorf("plans: %s is an unapproved draft mirror", plan)
	}
	found := slices.IndexFunc(all, func(d datedPlan) bool { return paths.SamePath(d.path, plan) })
	if found < 0 {
		return nil, fmt.Errorf("plans: %s is not a dated plan in %s, the only place landing finds the plan its trailer names", plan, home)
	}
	return all[found : found+1], nil
}

// resolveTrailer finds the one open task id; a closed or unknown id is a note, so the commit goes on without it.
func resolveTrailer(all []datedPlan, worktree, id string, explicit bool) (line, note string, err error) {
	if _, ok := taskIndex(id); ok {
		return "", "plans: --task " + id + " is an index, not a task id; committed without its trailer", nil
	}
	var hits, near, closed, reopen []string
	for _, d := range all {
		base := strings.TrimSuffix(filepath.Base(d.path), ".md")
		tasks, others, twins := trailerTasks(d, worktree, id, explicit)
		near = append(near, others...)
		// findTask is the resolver `plan task` and landing ticks use, so a trailer names the task they find
		switch t, ok := findTask(Plan{Tasks: tasks}, id); {
		case len(twins) > 1: // a wrong tick is worse than a refusal
			hits = append(hits, twins...)
		case ok && open(t):
			hits = append(hits, base)
		case ok:
			closed, reopen = append(closed, base), append(reopen, reopenCmd(d.path, id))
		}
	}
	switch {
	case len(hits) == 1:
		return "Task: " + hits[0] + " " + id, "", nil
	case len(hits) > 1:
		return "", "", fmt.Errorf("plans: task %q is open in %s; choose one with --plan <file> or give each a distinct id", id, strings.Join(hits, " and "))
	case len(closed) > 0:
		return "", fmt.Sprintf("plans: task %q is already ticked or struck in %s; committed without its trailer (reopen it with `%s`)",
			id, strings.Join(closed, ", "), strings.Join(reopen, "` or `")), nil
	}
	slices.SortFunc(near, func(a, b string) int {
		return cmp.Or(cmp.Compare(taskDistance(id, a), taskDistance(id, b)), strings.Compare(a, b))
	})
	near = slices.Compact(near)
	return "", fmt.Sprintf("plans: no open task %q in a recent or claimed plan (--plan <file> reaches any); committed without its trailer; nearest ids: %s",
		id, strings.Join(near[:min(5, len(near))], ", ")), nil
}

// trailerTasks is d's tasks a trailer may name, the open ones' other ids, and "plan:line" for each open id match.
func trailerTasks(d datedPlan, worktree, id string, explicit bool) (tasks []Task, near, twins []string) {
	base := strings.TrimSuffix(filepath.Base(d.path), ".md")
	for _, t := range d.plan.Tasks {
		if !explicit && !eligible(d.path, worktree)(t) && t.Claim == "" {
			continue
		}
		tasks = append(tasks, t)
		switch {
		case open(t) && t.ID == id:
			twins = append(twins, fmt.Sprintf("%s:%d", base, t.Start+1))
		case open(t) && t.ID != "":
			near = append(near, t.ID)
		}
	}
	return tasks, near, twins
}

func taskDistance(a, b string) int {
	row := make([]int, len(b)+1)
	for i := range row {
		row[i] = i
	}
	for i := range len(a) {
		next := make([]int, len(b)+1)
		next[0] = i + 1
		for j := range len(b) {
			cost := 0
			if a[i] != b[j] {
				cost = 1
			}
			next[j+1] = min(next[j]+1, row[j+1]+1, row[j]+cost)
		}
		row = next
	}
	return row[len(b)]
}

// ErrNoTrunk is the refusal when no trunk branch can be established, so no commit can be known to have landed on it.
var ErrNoTrunk = errors.New("plans: nothing ticked: the trunk branch is unknown (no usable origin/HEAD, init.defaultBranch, main or master); " +
	"tick by hand with `claude-code plan task <id> --done --sha <sha> --plan <file>`")

// trunkTip is HEAD's tip and whether it is trunk: origin/HEAD if a local branch, else init.defaultBranch, main, master.
func trunkTip(ctx context.Context, root string) (tip string, on bool, err error) {
	if WorktreeName(root) != "" {
		return "", false, nil
	}
	trunk, cur, tip, err := trunkBranch(ctx, root)
	if err != nil {
		return "", false, err
	}
	return tip, cur == trunk, nil
}

// trunkBranch names the trunk branch, the checked-out branch and its tip; it works from any linked worktree.
func trunkBranch(ctx context.Context, root string) (trunk, cur, tip string, err error) {
	out, err := proc.RunGitInherit(ctx, root, "for-each-ref", "--format=%(HEAD)\t%(refname)\t%(symref)\t%(objectname)", "refs/heads", "refs/remotes/origin/HEAD")
	if err != nil {
		return "", "", "", err
	}
	var origin string
	heads := map[string]bool{}
	for line := range strings.SplitSeq(out, "\n") {
		f := strings.Split(line, "\t")
		if len(f) != 4 {
			continue
		}
		if f[1] == "refs/remotes/origin/HEAD" {
			origin = strings.TrimPrefix(f[2], "refs/remotes/origin/")
			continue
		}
		name := strings.TrimPrefix(f[1], "refs/heads/")
		heads[name] = true
		if f[0] == "*" {
			cur, tip = name, f[3]
		}
	}
	if heads[origin] {
		return origin, cur, tip, nil
	}
	cfg, _ := proc.RunGitInherit(ctx, root, "config", "--get", "init.defaultBranch") // unset is the empty answer
	for _, name := range []string{strings.TrimSpace(cfg), "main", "master"} {
		if heads[name] {
			return name, cur, tip, nil
		}
	}
	return "", "", "", ErrNoTrunk
}

func readCommit(ctx context.Context, root, sha string) (Commit, error) {
	raw, err := proc.RunGitInherit(ctx, root, "show", "--no-renames", "-z", "--name-only", "--format=%H%x00%B%x00", sha, "--")
	if err != nil {
		return Commit{}, err
	}
	_, rest, _ := strings.Cut(raw, "\x00")
	message, files, _ := strings.Cut(rest, "\x00")
	c := Commit{Sha: sha[:min(7, len(sha))], Message: message}
	for f := range strings.SplitSeq(strings.TrimPrefix(files, "\x00\n"), "\x00") {
		if f != "" {
			c.Files = append(c.Files, f)
		}
	}
	return c, nil
}

// commitsOnMain reports whether the primary checkout is on its trunk and every commit is in that branch's history.
func commitsOnMain(ctx context.Context, root string, commits []Commit) (bool, error) {
	tip, on, err := trunkTip(ctx, root)
	if err != nil || !on {
		return false, err
	}
	for _, c := range commits {
		if strings.HasPrefix(tip, c.Sha) { // the tip itself, the common commit: no history walk
			continue
		}
		_, err := proc.RunGitInherit(ctx, root, "merge-base", "--is-ancestor", c.Sha, "HEAD")
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}
