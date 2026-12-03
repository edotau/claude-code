package docs

import (
	"bytes"
	"cmp"
	"context"
	"errors"

	"github.com/edotau/claude-code/internal/memory"

	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/routing/inflight"
)

const harnessCommitPattern = `(?:^|[^\w.-])(?:claude-code|\.hookd)\s+worktree\s+commit\b`

// tickMatch matches git or harness commits, alone or behind rtk or a && chain.
var tickMatch = core.Gate(`\bgit\b[^;&|\n]*\bcommit\b|`+harnessCommitPattern, "commit")

// planDone matches a `[rtk] claude-code plan task ... --done` command, whose tick is written before the hook runs.
var planDone = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?m)(?:^|[;&|(])\s*(?:rtk\s+)?(?:\S*/)?(?:claude-code|\.hookd)\s+plan\s+task\b[^;&|\n]*\s--done\b`)
})

// freeSlots (machine cap 4 x CPUs as in inflight.ComputeLimits, less live agents; D28) and readyClaims are seams.
var (
	freeSlots   = func() int { return max(inflight.MachineCap(runtime.NumCPU())-inflight.Count().Total, 0) }
	readyClaims = func(in *core.Input) map[string][]string {
		hits, _ := worktree.LiveClaims(worktree.ClaimSource{Alive: proc.Alive, Self: worktree.SessionSlug(in.SessionID),
			Owner: inflight.SessionOwner, Leaf: func(c worktree.Claim) string {
				if c.Agent == "" || time.Since(time.Unix(c.TS, 0)) > inflight.Idle {
					return ""
				}
				return "leaf " + c.Agent[:min(8, len(c.Agent))]
			}, Label: func(pid int) string {
				return worktree.SessionLabel(worktree.Proc{PID: pid, Comm: cmp.Or(proc.Comm(pid), "claude")})
			}})
		out := make(map[string][]string, len(hits))
		for p, hs := range hits {
			for _, h := range hs {
				out[p] = append(out[p], h.Who)
			}
		}
		return out
	}
)

// Tick advances named tasks after commits land on main, strikes decided ones, then lists the ready ones; advisory.
func Tick(in *core.Input) core.Result {
	res := tickEvent(in)
	res.Context = core.JoinContext(res.Context, strings.Join(strikeDecided(in), "\n"), awaitingNote(in))
	cmd := in.ToolCommand()
	if !strings.Contains(res.Context, "plans: ticked") && (in.ToolFailed() || !planDone().MatchString(cmd)) {
		return res
	}
	main := ticksRepo(in.CWD, cmd)
	if main == "" {
		return res
	}
	ready := plans.ReadyInput{Root: main, Slots: freeSlots(), Claims: func() map[string][]string { return readyClaims(in) }}
	lines := plans.Autofill(plans.AutofillInput{ReadyInput: ready, Session: in.SessionID}).Lines
	if len(in.SessionID) >= 16 {
		lines = slices.DeleteFunc(lines, func(l string) bool {
			if !strings.HasPrefix(l, "plans: autofill held ") {
				return false
			}
			first, err := core.SeenAdd("docs/plantick-held", in.SessionID, l)
			return err == nil && !first
		})
	}
	res.Context = core.JoinContext(res.Context, strings.Join(lines, "\n"))
	return res
}

// awaitingEvery is how often one returned-but-unconfirmed task is reminded per session.
const awaitingEvery = 10 * time.Minute

// awaitingNote reminds main, on every Bash call, of IN_PROGRESS tasks whose leaf handed back unconfirmed; never blocks.
func awaitingNote(in *core.Input) string {
	if in.ToolName != "Bash" {
		return ""
	}
	var lines []string
	bucket := time.Now().Unix() / int64(awaitingEvery/time.Second) // one reminder per task per window, not per Bash call
	for _, c := range planCands(in.CWD, "") {
		for _, id := range plans.Awaiting(c.parsed) {
			line := fmt.Sprintf("plans: %s returned, not confirmed: claude-code plan task %q --plan %s --done --sha <hash> (or --strike <why>)",
				id, id, c.plan)
			if first, err := core.SeenAdd("docs/plantick-awaiting", in.SessionID, fmt.Sprint(bucket, line)); err == nil && !first {
				continue
			}
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// commitTargets are the trees cmd's commit, merge, pull and worktree-commit calls run in, then cwd; "" is unknowable.
func commitTargets(cwd, cmd string) []string {
	var out []string
	shell.EachGit(cmd, cwd, func(target, verb string, _ []string) bool {
		switch verb {
		case "commit", "merge", "pull", shell.WorktreeCommit:
			out = append(out, target)
		case shell.Uninspectable:
			out = append(out, "")
		}
		return false
	})
	return append(out, cwd)
}

var anyDirArg = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\s-C\s+("[^"]+"|'[^']+'|\S+)`) })

var cdCall = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?:^|[^\w./-])(?:cd|pushd)\s`) })

var leadingCD = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^\s*cd\s+("[^"]+"|'[^']+'|[^\s&;]+)\s*&&`)
})

// relativeRepeatedC reports several -C args with a relative one, which git resolves cumulatively.
func relativeRepeatedC(cmd string) bool {
	ms := anyDirArg().FindAllStringSubmatch(cmd, -1)
	return len(ms) > 1 && slices.ContainsFunc(ms, func(m []string) bool {
		return !filepath.IsAbs(paths.ExpandHome(strings.Trim(m[1], `"'`)))
	})
}

// ticksCandidates: commit targets, every -C arg, each command's dir; ok is false when a dir is lost or uninspectable.
func ticksCandidates(cwd, cmd string) (cands []string, ok bool) {
	cands = commitTargets(cwd, cmd)
	commits := len(cands) - 1
	if slices.Contains(cands, "") {
		return nil, false
	}
	base, lead := cwd, leadingCD().FindStringSubmatch(cmd)
	if lead != nil {
		base = candidateDir(lead[1], cwd) // the cd target replaces cwd
		cands = cands[:len(cands)-1]
	}
	for _, m := range anyDirArg().FindAllStringSubmatch(cmd, -1) {
		cands = append(cands, candidateDir(m[1], base))
	}
	lost := false
	shell.EachSegmentDir(cmd, cwd, func(_ string, _ []string, dir string, segLost bool) {
		cands, lost = append(cands, dir), lost || segLost
	})
	// a cd past the leading one is unknowable for a plan-task call; a commit's own target already follows it
	cdPast := len(cdCall().FindAllString(cmd, 2)) > len(lead)/2 && commits == 0
	return cands, !lost && !cdPast && !relativeRepeatedC(cmd)
}

// candidateDir unquotes p, expands a leading ~ or ~/ and anchors a relative path to base.
func candidateDir(p, base string) string {
	return paths.AnchorPath(paths.ExpandHome(strings.Trim(p, `"'`)), base)
}

// ticksRepo is the one main checkout cmd's repos resolve to; "" when none or several, so no other repo is named.
func ticksRepo(cwd, cmd string) string {
	cands, ok := ticksCandidates(cwd, cmd)
	if !ok {
		return ""
	}
	var main string
	for _, d := range cands {
		_, m := paths.CheckoutOf(d)
		if m == "" || m == main {
			continue
		}
		if main != "" {
			return ""
		}
		main = m
	}
	return main
}

func tickEvent(in *core.Input) core.Result {
	cmd := in.ToolCommand()
	if in.ToolName != "Bash" {
		return core.Result{}
	}
	if !tickMatch.MatchString(cmd) {
		return tickFastForward(in, cmd)
	}
	out := in.Nested("tool_response", "stdout")
	if out == "" {
		out = in.ToolResponseText()
	}
	ff := tickFastForward(in, cmd)
	var blocks []string
	if ff.Context != "" {
		blocks = append(blocks, ff.Context)
	}
	var stderr bytes.Buffer
	stderr.WriteString(ff.Stderr)
	shas := landedShas(in, cmd, out)
	for _, sha := range shas {
		blocks = append(blocks, tickCommit(in, cmd, sha, &stderr)...)
	}
	res := core.ExitResult(core.ExitProceed, stderr.String())
	res.Context = core.JoinContext(blocks...)
	return res
}

// landedShas is the commit shas cmd's output names, else the recent HEAD for a commit whose output has none.
func landedShas(in *core.Input, cmd, out string) []string {
	var shas []string
	for _, re := range []*regexp.Regexp{core.CommitLine(), rtkCommitLine()} {
		for _, m := range re.FindAllStringSubmatch(out, -1) {
			if !slices.Contains(shas, m[1]) {
				shas = append(shas, m[1])
			}
		}
	}
	if len(shas) > 0 || in.ToolFailed() || !landsQuietly(cmd, out) {
		return shas
	}
	if sha := recentHead(in.CWD, cmd); sha != "" {
		shas = append(shas, sha)
	}
	return shas
}

// landsQuietly reports a real commit command whose output cannot name its sha.
func landsQuietly(cmd, out string) bool {
	return verbCommit().MatchString(cmd) || realCommit(cmd) && (strings.TrimSpace(out) == "" || quietFlag().MatchString(cmd))
}

// rtkCommitLine matches the `ok <sha>` line rtk prints in place of git's `[branch sha] subject` line.
var rtkCommitLine = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?m)^ok ([0-9a-f]{7,40})\s*$`) })

// verbCommit matches the worktree commit verb, whose output carries no sha line.
var verbCommit = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(harnessCommitPattern) })

// quietFlag matches commit's -q/--quiet (alone or bundled), which prints no summary line to find a sha in.
var quietFlag = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\s(?:--quiet|-[a-zA-Z]*q[a-zA-Z]*)(?:\s|$)`) })

// commitRun matches a real `git [-C d|-c k=v|--flag]... commit`, not a log or grep that mentions the word.
var commitRun = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[\s;&|(])git(?:\s+(?:-[Cc]\s+(?:"[^"]*"|'[^']*'|\S+)|--?\S+))*\s+commit\b`)
})

// realCommit reports whether cmd runs a git commit that is not a dry run.
func realCommit(cmd string) bool {
	return shell.EachGit(cmd, "", func(_ string, verb string, args []string) bool {
		return verb == "commit" && !strings.Contains(strings.Join(args, " "), "--dry-run")
	})
}

// recentWindow is how young HEAD must be for a quiet commit's fallback; the payload gives no call start time.
const recentWindow = 2 * time.Minute

// recentHead is the HEAD sha of the first candidate repo whose HEAD was committed just now, else "".
func recentHead(cwd, cmd string) string {
	ctx, cancel := core.HookContext("docs-plan")
	defer cancel()
	for _, d := range commitTargets(cwd, cmd) {
		if d == "" {
			continue
		}
		out, err := proc.RunGit(ctx, d, "log", "-1", "--format=%H %ct", "HEAD")
		if err != nil {
			continue
		}
		sha, ct, ok := strings.Cut(strings.TrimSpace(out), " ")
		if sec, perr := strconv.ParseInt(ct, 10, 64); ok && perr == nil && time.Since(time.Unix(sec, 0)) < recentWindow {
			return sha
		}
	}
	return ""
}

// tickCommit ticks every plan one landed commit advances and returns the context blocks.
func tickCommit(in *core.Input, cmd, sha string, stderr io.Writer) []string {
	ctx, cancel := core.HookContext("docs-plan")
	defer cancel()
	dir, full := commitRepoDir(ctx, in.CWD, cmd, sha)
	if dir == "" {
		return nil
	}
	top := toplevel(dir)
	bench := make(chan error, 1) // the bench queue and the plan tick share no state, so their git reads overlap
	parallel.Go(func() { benchOnCommit(ctx, in, dir, sha); bench <- nil }, func(err error) { bench <- err })
	results, tied, err := plans.DeferTick(top, full, nil, in.SessionID)
	parallel.Rethrow(<-bench)
	if err != nil {
		fmt.Fprintf(stderr, "plan-tick: %v\n", err)
	}
	var blocks []string
	for _, r := range results {
		blocks = append(blocks, r.Lines(sha)...)
	}
	if n := plans.TieNote(tied); n != "" {
		blocks = append(blocks, n)
	}
	return blocks
}

// commitRepoDir is the candidate dir (commit targets, cwd) whose HEAD is sha, else the first holding it.
func commitRepoDir(ctx context.Context, cwd, cmd, sha string) (dir, full string) {
	var holders, fulls []string
	for _, d := range commitTargets(cwd, cmd) {
		if d == "" {
			continue
		}
		out, err := proc.RunGit(ctx, d, "rev-parse", "HEAD", sha+"^{commit}") // fails unless d's repo holds the commit
		if err != nil {
			continue
		}
		head, resolved, _ := strings.Cut(strings.TrimSpace(out), "\n") // resolved: what DeferTick would ask git again
		if resolved = strings.TrimSpace(resolved); len(resolved) != 40 || !plans.ValidSHA(resolved) {
			resolved = sha
		}
		if strings.HasPrefix(head, sha) {
			return d, resolved // linked worktrees share objects; the one whose HEAD is the commit made it
		}
		holders, fulls = append(holders, d), append(fulls, resolved)
	}
	if len(holders) > 0 {
		return holders[0], fulls[0]
	}
	return "", sha
}

var briefTaskRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?mi)^[\s>*-]*Task:[ \t]*(\S.*?)\s*$`)
})

var nonWordRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[^\p{L}\p{N}.]+`) })

// PlanLookup is planCands' result for a spawn, read ahead on its own goroutine; nil means nothing to claim.
type PlanLookup struct {
	done  chan struct{}
	cands []planCand
}

// canClaimBrief reports whether brief or desc has enough signal for matchBriefTask to match an open plan task.
func canClaimBrief(brief, desc string) bool {
	return briefTaskRe().MatchString(brief) || len(strings.Fields(normTask(desc))) >= 3
}

// PrefetchPlan starts the read-only plan lookup ClaimPlanTask needs, so it overlaps the caller's other reads.
func PrefetchPlan(in *core.Input) *PlanLookup {
	if !core.SpawnTools[in.ToolName] || in.Nested("tool_use_id") == "" {
		return nil
	}
	brief, desc := in.Nested("tool_input", "prompt"), in.Nested("tool_input", "description")
	if !canClaimBrief(brief, desc) {
		return &PlanLookup{}
	}
	l := &PlanLookup{done: make(chan struct{})}
	go func() {
		defer close(l.done)
		l.cands = planCands(in.CWD, briefPlan(brief))
	}()
	return l
}

// wait is the prefetched lookup, or a direct one when nothing was prefetched.
func (l *PlanLookup) wait(cwd, brief string) []planCand {
	if l == nil {
		return planCands(cwd, briefPlan(brief))
	}
	if l.done != nil {
		<-l.done
	}
	return l.cands
}

// ClaimPlanTask claims the first candidate plan's task a spawn names, else nothing.
func ClaimPlanTask(in *core.Input, id string, pre *PlanLookup) error {
	brief, desc := in.Nested("tool_input", "prompt"), in.Nested("tool_input", "description")
	if !core.SpawnTools[in.ToolName] || id == "" || !canClaimBrief(brief, desc) {
		return nil
	}
	for _, c := range pre.wait(in.CWD, brief) {
		if task, ok := matchBriefTask(c.parsed, brief, desc); ok {
			return writePlanClaim(in, id, c, task)
		}
	}
	return nil
}

func writePlanClaim(in *core.Input, id string, c planCand, task plans.Task) error {
	if task.Claim != "" { // the locked ClaimFree below re-checks
		return nil
	}
	agent := cmp.Or(in.Nested("tool_input", "subagent_type"), in.ToolName)
	text := fmt.Sprintf("working: %s %s · worktree %s · since %s", agent, id, cmp.Or(c.worktreeName, "main"), time.Now().Format("15:04"))
	if err := plans.ClaimInProgress(c.plan, taskKey(task), text); err != nil { // claim and IN_PROGRESS in one edit
		return fmt.Errorf("plan-claim: %w", err)
	}
	if err := recordClaim(id, c.plan); err != nil {
		return fmt.Errorf("plan-claim: record: %w", err)
	}
	if c.worktreeName == "" {
		return nil
	}
	if _, err := worktree.SetLedgerTask(in.CWD, taskKey(task)+" in "+strings.TrimSuffix(filepath.Base(c.plan), ".md"), time.Now()); err != nil {
		return fmt.Errorf("plan-claim: ledger: %w", err)
	}
	return nil
}

// AutofillOnHandback fills the slot a stopped leaf freed with the next ready tasks; advisory, errors are notices.
func AutofillOnHandback(in *core.Input) string {
	_, main := paths.CheckoutOf(in.CWD)
	if main == "" {
		return ""
	}
	ready := plans.ReadyInput{Root: main, Slots: freeSlots(), Claims: func() map[string][]string { return readyClaims(in) }}
	return strings.Join(plans.Autofill(plans.AutofillInput{ReadyInput: ready, Session: in.SessionID}).Lines, "\n")
}

// ClearPlanClaim removes the claim a stopping agent's spawn wrote, found by its tool_use_id in the claim text.
func ClearPlanClaim(cwd, id string) error {
	if id == "" {
		return nil
	}
	rec := claimRecord(id)
	claimed, rerr := os.ReadFile(rec) // the plan ClaimPlanTask claimed in; none falls back to the default plans
	if errors.Is(rerr, os.ErrNotExist) && !hasClaimInRecentPlans(cwd, id) {
		return nil
	}
	var errs []error
	for _, c := range planCands(cwd, string(claimed)) {
		for _, t := range c.parsed.Tasks {
			if strings.Contains(t.Claim, " "+id+" ") {
				errs = append(errs, plans.ClearClaimOwned(c.plan, taskKey(t), " "+id+" ")) // keeps IN_PROGRESS (R1)
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("plan-claim: release: %w", err)
	}
	if err := os.Remove(rec); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("plan-claim: release: %w", err)
	}
	return nil
}

// hasClaimInRecentPlans checks whether any dated plan in cwd's or config's plans home holds a claim for id.
func hasClaimInRecentPlans(cwd, id string) bool {
	needle := []byte(" " + id + " ")
	var dirs []string
	if top, _ := paths.CheckoutOf(cwd); top != "" {
		dirs = append(dirs, plans.PeekHome(paths.Real(top)))
	}
	dirs = append(dirs, plans.PeekHome(paths.ConfigDir()))
	for _, d := range dirs {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if !e.Type().IsRegular() || !undatedNameRe().MatchString(e.Name()) || !strings.HasSuffix(e.Name(), ".md") {
				continue
			}
			if b, err := os.ReadFile(filepath.Join(d, e.Name())); err == nil && bytes.Contains(b, needle) {
				return true
			}
		}
	}
	return false
}

// claimRecord is where ClaimPlanTask notes the plan a spawn's claim went to, for the clear that has no brief.
func claimRecord(id string) string {
	return filepath.Join(paths.StateDir(), "plan-claims", url.PathEscape(id))
}

func recordClaim(id, plan string) error {
	rec := claimRecord(id)
	if err := os.MkdirAll(filepath.Dir(rec), 0o700); err != nil {
		return err
	}
	return os.WriteFile(rec, []byte(plan), 0o600)
}

// toplevel is dir's checkout root: a stat walk first, git only when GIT_DIR or GIT_WORK_TREE is set.
// A checkout the walk misses (such as a bare repo) returns "" when neither is set.
func toplevel(dir string) string {
	top, _ := paths.CheckoutOf(dir)
	if top == "" {
		if os.Getenv("GIT_DIR") != "" || os.Getenv("GIT_WORK_TREE") != "" {
			return memory.GitToplevel(dir) // env-directed gitdir layout the stat walk cannot see
		}
		return ""
	}
	return paths.Real(top) // git prints the symlink-resolved toplevel
}

// planCand is a plan a spawn's task may live in; worktreeName is cwd's lane when it is that lane's repo plan.
type planCand struct {
	plan         string
	parsed       plans.Plan
	worktreeName string
}

// planCands is the named plan alone, else cwd's repo active plan then the harness's, each once; it never writes.
func planCands(cwd, named string) []planCand {
	top, wt := toplevel(cwd), ""
	if top != "" {
		wt = plans.WorktreeName(top)
	}
	if named != "" {
		parsed, _ := plans.Parse(named) // an unreadable named plan has no tasks to claim, and no fallback
		return appendPlanCand(nil, named, parsed, top, wt)
	}
	var out []planCand
	skip, cfgHome := plans.MirrorDests(), plans.PeekHome(paths.ConfigDir())
	if top != "" {
		repoHome := plans.PeekHome(top)
		p, parsed, ok := plans.Active(repoHome, wt, skip)
		out = appendPlanCand(out, p, parsed, top, wt)
		if repoHome == cfgHome && (wt == "" || !ok) {
			return out
		}
	}
	p, parsed, _ := plans.Active(cfgHome, "", skip)
	return appendPlanCand(out, p, parsed, top, wt)
}

func appendPlanCand(out []planCand, p string, parsed plans.Plan, top, wt string) []planCand {
	if p == "" || slices.ContainsFunc(out, func(o planCand) bool { return paths.SameFile(o.plan, p) }) {
		return out
	}
	c := planCand{plan: p, parsed: parsed}
	if top != "" && paths.SameFile(filepath.Dir(p), plans.PeekHome(top)) {
		c.worktreeName = wt
	}
	return append(out, c)
}

// briefPlan is the absolute plan file a brief names, else "".
func briefPlan(brief string) string {
	m := briefPlanRe().FindStringSubmatch(brief)
	if m == nil || !filepath.IsAbs(paths.ExpandHome(m[1])) {
		return ""
	}
	return paths.ExpandHome(m[1])
}

func taskKey(t plans.Task) string { return cmp.Or(t.ID, t.Title) }

func normTask(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimPrefix(s, "phase ")
	return strings.Trim(nonWordRe().ReplaceAllString(s, " "), " .")
}

// matchBriefTask returns the one open task a `Task:` line names (id or exact title), else the description's title match
func matchBriefTask(p plans.Plan, brief, description string) (plans.Task, bool) {
	if m := briefTaskRe().FindStringSubmatch(brief); m != nil {
		return matchTaskByID(p, normTask(m[1]))
	}
	return matchTaskByTitle(p, normTask(description))
}

func matchTaskByID(p plans.Plan, want string) (plans.Task, bool) {
	var hit []plans.Task
	for _, t := range p.Tasks {
		if !t.Done && !t.Dropped && want != "" && (normTask(t.ID) == want || normTask(t.Title) == want) {
			hit = append(hit, t)
		}
	}
	return only(hit)
}

func matchTaskByTitle(p plans.Plan, want string) (plans.Task, bool) {
	if len(strings.Fields(want)) < 3 {
		return plans.Task{}, false
	}
	var hit []plans.Task
	for _, t := range p.Tasks {
		if title := normTask(t.Title); !t.Done && !t.Dropped && (title == want || strings.Contains(title, want)) {
			hit = append(hit, t)
		}
	}
	return only(hit)
}

func only(ts []plans.Task) (plans.Task, bool) {
	if len(ts) != 1 {
		return plans.Task{}, false
	}
	return ts[0], true
}

// ClearStoppedClaim resolves the stopping agent's spawn id from its meta.json and clears that spawn's plan claim.
func ClearStoppedClaim(in *core.Input, dirs []string, id string) error {
	for _, d := range dirs {
		if tu := inflight.ToolUseID(d, id); tu != "" {
			return ClearPlanClaim(in.CWD, tu)
		}
	}
	return nil
}

func tickFastForward(in *core.Input, cmd string) core.Result {
	if !strings.Contains(cmd, "merge") && !strings.Contains(cmd, "pull") && !hasWorktreeLand(cmd) {
		return core.Result{}
	}
	ctx, cancel := core.HookContext("docs-plan")
	defer cancel()
	before, after, dir, capped := landedRange(ctx, in.CWD, cmd)
	if dir == "" {
		return core.Result{}
	}
	top := toplevel(dir)
	fresh, err := plans.ClaimLanding(top, before, after)
	if err != nil {
		return core.Result{Stderr: fmt.Sprintf("plan-tick: %v\n", err)}
	}
	if !fresh {
		return core.Result{}
	}
	bench := make(chan error, 1) // a fast-forward fires no commit hook; its bench queue shares no state with the tick
	parallel.Go(func() { BenchLanded(ctx, top, before, after, in.SessionID); bench <- nil }, func(err error) { bench <- err })
	var notes bytes.Buffer
	err = plans.TickRange(ctx, top, "", before+".."+after, "", plans.MirrorDests(), false, &notes)
	parallel.Rethrow(<-bench)
	res := core.Result{Context: notes.String()}
	if err != nil && !errors.Is(err, plans.ErrNotOnTrunk) { // a lane or a feature branch ticks nothing, by design
		res.Stderr = fmt.Sprintf("plan-tick: %v\n", err)
	}
	if capped {
		res.Stderr += fmt.Sprintf("plan-tick: land scan hit the %d-row reflog cap; older landed commits were not ticked\n", landingRowCap)
	}
	return res
}

var landingRun = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(strings.Replace(commitRun().String(), `\s+commit\b`, `\s+(?:merge|pull)\b`, 1))
})

// landingEntry matches a HEAD reflog subject (and unix time) a merge, pull or `worktree land` wrote.
var landingEntry = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?m)^(?:(?:merge|pull)[^:\x00]*: (?:Fast-forward|Merge made by)|worktree land: fast-forward)[^\x00]*\x00HEAD@\{(\d+)\}$`)
})

// worktreeLand matches `worktree land` (--drain too); collapse picks into a collector lane (collapse.go:363).
var worktreeLand = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?:^|[^\w.-])(?:claude-code|\.hookd)\s+worktree\s+land\b`)
})

// hasWorktreeLand verifies with shell tokenization that cmd runs `worktree land`, not a quoted or echoed string.
func hasWorktreeLand(cmd string) bool {
	if !worktreeLand().MatchString(cmd) {
		return false
	}
	found := false
	shell.EachSegmentDir(cmd, "", func(_ string, toks []string, _ string, _ bool) {
		for i := 0; i+2 < len(toks); i++ {
			if b := filepath.Base(toks[i]); (b == "claude-code" || b == ".hookd") && toks[i+1] == "worktree" && toks[i+2] == "land" {
				found = true
			}
		}
	})
	return found
}

// landedRange is the HEAD move a fresh merge, pull or worktree land left as the newest reflog row.
func landedRange(ctx context.Context, cwd, cmd string) (before, after, dir string, capped bool) {
	land := hasWorktreeLand(cmd)
	if !land && (!landingRun().MatchString(cmd) || !hasGitMergeOrPull(cmd)) {
		return "", "", "", false
	}
	for _, d := range commitTargets(cwd, cmd) {
		if _, main := paths.CheckoutOf(d); land && d != "" && main != "" {
			d = main // a land moves the main checkout's HEAD, not the lane's
		}
		top := toplevel(d) // the same root tickFastForward claims with (plantick.go:590-591)
		claimed := func(sha string) bool { return plans.LandingClaimed(top, sha) }
		if before, after, capped = reflogLanding(ctx, d, land, claimed); before != "" {
			return before, after, d, capped
		}
	}
	return "", "", "", false
}

// landingRowCap is how many reflog rows a land's scan reads; one more is read to tell a cut-off scan.
const landingRowCap = 256

// reflogLanding is the fresh landing at HEAD's reflog top; a drain spans its land rows and the commit rows between.
func reflogLanding(ctx context.Context, d string, many bool, claimed func(sha string) bool) (before, after string, capped bool) {
	if d == "" {
		return "", "", false
	}
	depth := "-2"
	if many {
		depth = fmt.Sprintf("-%d", landingRowCap+1)
	}
	raw, err := proc.RunGit(ctx, d, "reflog", depth, "--date=unix", "--format=%H%x00%gs%x00%gd", "HEAD")
	if err != nil {
		return "", "", false
	}
	rows := strings.Split(strings.TrimSpace(raw), "\n")
	if len(rows) < 2 || !freshLanding(rows[0], many) {
		return "", "", false
	}
	last := 0
	if many {
		last, capped = lastLandRow(rows, claimed)
	}
	after, _, _ = strings.Cut(rows[0], "\x00")
	before, _, _ = strings.Cut(rows[last+1], "\x00")
	return before, after, capped
}

// landGap is the longest pause between two rows of one land; an older row belongs to another command.
const landGap = 5 * time.Minute

var reflogTime = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`HEAD@\{(\d+)\}$`) })

// rowTime is a reflog row's unix time (zero when unreadable).
func rowTime(row string) time.Time {
	if m := reflogTime().FindStringSubmatch(row); m != nil {
		if sec, err := strconv.ParseInt(m[1], 10, 64); err == nil {
			return time.Unix(sec, 0)
		}
	}
	return time.Time{}
}

// lastLandRow is the oldest row of rows[0]'s land (commit rows skipped); a claimed sha or landGap ends it.
func lastLandRow(rows []string, claimed func(sha string) bool) (last int, capped bool) {
	prev := rowTime(rows[0])
	for k := 1; k < len(rows)-1; k++ {
		sha, rest, _ := strings.Cut(rows[k], "\x00")
		at := rowTime(rows[k])
		switch {
		case claimed != nil && claimed(sha), prev.Sub(at) > landGap:
			return last, false
		case freshLanding(rows[k], true):
			last = k
		case !strings.HasPrefix(rest, "commit"):
			return last, false
		}
		prev = at
	}
	return last, len(rows) > landingRowCap // every row read, no stop reached: older lands may lie past the cap
}

// freshLanding reports a landing row within recentWindow; landOnly takes only `worktree land:` rows.
func freshLanding(row string, landOnly bool) bool {
	_, rest, _ := strings.Cut(row, "\x00")
	if landOnly && !strings.HasPrefix(rest, "worktree land:") {
		return false
	}
	m := landingEntry().FindStringSubmatch(rest)
	if m == nil {
		return false
	}
	sec, err := strconv.ParseInt(m[1], 10, 64)
	return err == nil && time.Since(time.Unix(sec, 0)) < recentWindow
}

// hasGitMergeOrPull verifies with shell tokenization that cmd invokes git merge or pull, not a quoted string.
func hasGitMergeOrPull(cmd string) bool {
	return shell.EachGit(cmd, "", func(_ string, verb string, _ []string) bool {
		return verb == "merge" || verb == "pull"
	})
}

// PlanBriefTask is the open task a hand-back worked in a parsed active plan: its plan_task, else its Task: line.
func PlanBriefTask(parsed plans.Plan, brief, planTask string) (plans.Task, bool) {
	if planTask != "" {
		return matchTaskByID(parsed, normTask(planTask))
	}
	if m := briefTaskRe().FindStringSubmatch(brief); m != nil {
		return matchTaskByID(parsed, normTask(m[1]))
	}
	return plans.Task{}, false
}

var (
	briefPlanRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(~?/\S*plans/\S+?\.md)`) })
	taskOfRe    = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?i)\bTask\s+([\w.]+)\s+of\b`) })
)

// NamedPlanTask is the open task of the plan a brief names, never another plan's; named is false if none.
func NamedPlanTask(brief, planTask string) (planPath string, task plans.Task, named, ok bool) {
	m := briefPlanRe().FindStringSubmatch(brief)
	if m == nil {
		return "", plans.Task{}, false, false
	}
	planPath = paths.ExpandHome(m[1])
	parsed, err := plans.Parse(planPath)
	if err != nil {
		return planPath, plans.Task{}, true, false
	}
	id := planTask
	if t := briefTaskRe().FindStringSubmatch(brief); t != nil {
		id = t[1]
	} else if t := taskOfRe().FindStringSubmatch(brief); t != nil {
		id = t[1]
	}
	task, ok = matchTaskByID(parsed, normTask(id))
	return planPath, task, true, ok
}
