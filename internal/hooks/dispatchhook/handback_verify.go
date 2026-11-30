package dispatchhook

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/inspect"
	"github.com/edotau/claude-code/internal/agent/waves"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/hooks/docs"
	"github.com/edotau/claude-code/internal/hooks/lane"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
)

// handbackVerify only queues work; the main agent owns the single batched validation pass.
func handbackVerify(in *core.Input, lr leafRead, _ time.Time) []string {
	top := verifyTop(in.CWD, lr.scan.brief)
	if top == "" {
		return nil
	}
	lane := leafCheckout(in, top)
	dirtyTop := cmp.Or(lane, top)
	dirtyOf := sync.OnceValue(func() []string { return core.DirtyPaths(dirtyTop) }) // git status only when a plan applies
	planPath, active, hasActive := plans.Active(plans.Home(top), plans.WorktreeName(dirtyTop), plans.MirrorDests())
	recTask := recordPlanTask(loadRecords(lr.ids))
	named, task, isNamed, ok := docs.NamedPlanTask(lr.scan.brief, recTask)
	if isNamed {
		if !ok {
			return nil
		}
		planPath = named
	} else if task, ok = docs.PlanBriefTask(active, lr.scan.brief, recTask); !hasActive || !ok {
		if task, ok = untiedTask(active, dirtyOf); !ok {
			return nil
		}
	}
	id, dirty := cmp.Or(task.ID, task.Title), dirtyOf()
	files := dirtyOwned(dirty, verifyOwnedPaths(top, dirtyTop, plans.OwnedPaths(task)))
	commit := commitLine(lane, id, planPath, files, dirty)
	if lane == "" && len(files) == 0 { // no lane and no owned edit in the checkout: nothing shows where the leaf worked
		return []string{"verify " + id + ": lane not resolved; not run", commit}
	}
	if err := inspect.QueuePending(in.SessionID, inspect.PendingTask{
		Dir: dirtyTop, Task: id, Files: files, Checks: waves.DeferredChecks(dirtyTop, task, files),
	}); err != nil {
		return []string{"verify " + id + ": queue failed: " + err.Error() + "; main must check owned paths", commit}
	}
	return []string{"verify " + id + ": queued for main batch (run: claude-code agents diff --check --batch)", commit}
}

func verifyOwnedPaths(top, lane string, owned []string) []string {
	out := slices.Clone(owned)
	for i, p := range out {
		if !filepath.IsAbs(p) {
			continue
		}
		if rel, ok := paths.RelWithin(lane, p); ok {
			out[i] = filepath.ToSlash(rel)
		} else if rel, ok := paths.RelWithin(top, p); ok {
			out[i] = filepath.ToSlash(rel)
		}
	}
	return out
}

// commitLine is the commit command, run from the lane when the leaf worked in one.
func commitLine(lane, id, planPath string, files, dirty []string) string {
	cd := ""
	if lane != "" {
		cd = "cd " + textutil.ShellQuote(lane) + " && "
	}
	ids := make([]string, len(files))
	for i, f := range files {
		ids[i] = worktree.FileID(f)
		shared := slices.ContainsFunc(dirty, func(d string) bool { return d != f && worktree.FileID(d) == ids[i] })
		if shared || slices.Contains(dirty, ids[i]) { // an id shared with, or the literal name of, another dirty file
			ids[i] = textutil.ShellQuote(f)
		}
	}
	return "commit+tick: " + cd + "claude-code worktree commit --task '" + id + "' --plan " + planPath +
		` --type "<feat|fix|docs|refactor|test|chore>"` + strings.Join(append([]string{""}, ids...), " ")
}

// leafCheckout is the lane the leaf worked in when it belongs to top's repo; "" when none resolves.
func leafCheckout(in *core.Input, top string) string {
	dir := lane.LeafLane(withAgentID(in))
	if dir == "" || !paths.SamePath(paths.MainCheckout(dir), paths.MainCheckout(top)) {
		return ""
	}
	return dir
}

// withAgentID is in with the hand-back's subagent id, which lane.LeafLane reads from AgentID.
func withAgentID(in *core.Input) *core.Input {
	c := *in
	c.AgentID = in.SubagentID()
	return &c
}

// verifyLines is one line per finished check, then one line for the deadline cut; "no checks ran" is dropped after it.
func verifyLines(checks []waves.TaskCheck) []string {
	cut := slices.IndexFunc(checks, func(c waves.TaskCheck) bool { return strings.HasPrefix(c.Skip, "not finished") })
	if cut >= 0 {
		checks = checks[:cut+1]
	}
	lines := make([]string, 0, len(checks))
	for _, c := range checks {
		lines = append(lines, c.Line())
	}
	return lines
}

// checkoutTop is dir's git toplevel by stat walk; git runs only for a layout the walk cannot see (bare gitdir).
func checkoutTop(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real // git resolves cwd before its walk, so a lexical walk could find another repo
	}
	if top, _ := paths.CheckoutOf(dir); top != "" {
		return paths.Real(top) // git prints the symlink-resolved toplevel
	}
	return memory.GitToplevel(dir)
}

// verifyTop is cwd's checkout, or the harness when cwd is not the harness and the brief names harness paths.
func verifyTop(cwd, brief string) string {
	top := checkoutTop(cwd)
	cfg := paths.ConfigDir()
	if top != "" && (paths.SamePath(top, cfg) || paths.SamePath(paths.MainCheckout(top), cfg)) {
		return top // the harness itself or one of its linked worktrees
	}
	if htop := checkoutTop(cfg); htop != "" && namesHarness(brief, cfg, plans.Name(htop)) {
		return htop
	}
	return top
}

// namesHarness reports whether brief names a harness file or plan under cfg (absolute or ~/); other repos' plans skip.
func namesHarness(brief, cfg, planDir string) bool {
	forms := []string{filepath.ToSlash(cfg) + "/"}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		if rel, ok := paths.RelWithin(home, cfg); ok && rel != "." {
			forms = append(forms, "~/"+filepath.ToSlash(rel)+"/")
		}
	}
	for _, f := range forms {
		for _, rest := range strings.Split(brief, f)[1:] {
			if !strings.HasPrefix(rest, "plans/") || strings.HasPrefix(rest, "plans/"+planDir+"/") {
				return true
			}
		}
	}
	return false
}

// untiedTask is the one open task of the plan whose owns: covers a dirty path; several or none is no guess.
func untiedTask(plan plans.Plan, dirty func() []string) (plans.Task, bool) {
	var hit []plans.Task
	for _, t := range plan.Tasks { // git status runs only once an open task is reached
		if !t.Done && !t.Dropped && len(dirtyOwned(dirty(), plans.OwnedPaths(t))) > 0 {
			hit = append(hit, t)
		}
	}
	if len(hit) != 1 {
		return plans.Task{}, false
	}
	return hit[0], true
}

func recordPlanTask(recs []agent.Record) string {
	for _, r := range recs {
		if r.PlanTask != "" {
			return r.PlanTask
		}
	}
	return ""
}

// dirtyOwned is the dirty paths that one of owned names or lies under.
func dirtyOwned(dirty, owned []string) []string {
	var out []string
	for _, p := range dirty {
		if slices.ContainsFunc(owned, func(o string) bool { return p == o || strings.HasPrefix(p, strings.TrimSuffix(o, "/")+"/") }) {
			out = append(out, p)
		}
	}
	return out
}

// withVerify puts the verify lines and an advisory return note on top of the hand-back message.
func withVerify(in *core.Input, res core.Result, lines []string) core.Result {
	if in.ToolName != "SubagentHandback" {
		return res
	}
	updated := res.UpdatedInput
	if updated == nil {
		if updated = in.CloneToolInput(); updated == nil {
			return res
		}
	}
	msg, _ := updated["message"].(string)
	if note := returnNote(in, msg); note != "" {
		lines = append(slices.Clone(lines), note)
	}
	if len(lines) == 0 {
		return res
	}
	updated["message"] = strings.Join(lines, "\n") + "\n\n" + msg
	res.UpdatedInput = updated
	return res
}

// returnNote is the advisory line for a claude leaf's hand-back with no valid typed return; other types carry none.
func returnNote(in *core.Input, msg string) string {
	if leafAgentType(in) != agentid.Claude {
		return ""
	}
	if _, _, err := wire.Decode[wire.Handback](msg); err != nil {
		return "typed return missing or invalid: " + err.Error() + "; call SubagentHandback again ending with the JSON return block"
	}
	return ""
}
