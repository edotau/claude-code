package wthook

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/inflight"
)

// claimAlive probes a claims file's owner pid; a var seam so tests decide which owners are live.
var claimAlive = proc.Alive

// claimComm names a claim owner's process; a var seam so tests never read a real process for a fake pid.
var claimComm = proc.Comm

// claimShown caps how many claimed paths one ask names.
const claimShown = 5

// gitStageCmd pre-screens a Bash command for a git add/commit before any claims file is read.
var gitStageCmd = core.Gate(`\bgit\b[^;&|\n]*\b(?:add|commit)\b`, "git")

// verbText pre-screens a Bash command for a worktree-commit call, which commits like git.
var verbText = core.Gate(`\bworktree\b[\s\S]*\bcommit\b`, "worktree")

// stageText reports text that may stage or commit: a git add/commit or a worktree-commit call.
func stageText(cmd string) bool { return gitStageCmd.MatchString(cmd) || verbText.MatchString(cmd) }

// liveClaims maps each path other live parties claim to its claimants; a dead owner pid's file is removed.
func liveClaims(in *core.Input) (map[string][]worktree.ClaimHit, error) {
	return worktree.LiveClaims(worktree.ClaimSource{Alive: claimAlive, Self: worktree.SessionSlug(in.SessionID), Owner: claimOwner,
		Leaf: siblingLeaf(in), Dispatch: hookDispatch(in), Label: func(pid int) string {
			return worktree.SessionLabel(worktree.Proc{PID: pid, Comm: cmp.Or(claimComm(pid), "claude")})
		}})
}

// siblingLeaf names another leaf's claim in this session's file while its transcript is fresh; own and main's yield "".
func siblingLeaf(in *core.Input) func(worktree.Claim) string {
	live := map[string]bool{}
	return func(c worktree.Claim) string {
		if c.Agent == "" || c.Agent == claimAgent(in) {
			return ""
		}
		ok, seen := live[c.Agent]
		if !seen {
			tr := filepath.Join(inflight.SubagentDir(in.TranscriptPath), "agent-"+c.Agent+".jsonl")
			st, err := os.Stat(tr)
			ok = err == nil && time.Since(st.ModTime()) < inflight.Idle && !leafEnded(tr)
			live[c.Agent] = ok
		}
		if !ok {
			return ""
		}
		return "leaf " + c.Agent[:min(8, len(c.Agent))]
	}
}

// leafEnded: the leaf's last assistant turn ended or handed back undenied, or the user interrupted it after.
func leafEnded(transcript string) bool {
	lines, ok := tailLines(transcript)
	if !ok {
		return false
	}
	failed := map[string]bool{} // tool_use_id → is_error, for results after the last assistant turn
	later := false              // a record follows the last assistant turn
	for _, line := range slices.Backward(lines) {
		var rec leafRecord
		if json.Unmarshal([]byte(line), &rec) != nil || rec.Type == "" {
			continue
		}
		if rec.Type == "assistant" {
			return turnEnded(rec, failed, later)
		}
		later = true
		for _, c := range rec.blocks() {
			if c.interrupted() {
				return true
			}
			if c.Type == "tool_result" {
				failed[c.ToolUseID] = c.IsError
			}
		}
	}
	return false
}

// tailLines is the last leafTail bytes of transcript split into lines; false when it cannot be opened.
func tailLines(transcript string) ([]string, bool) {
	f, err := os.Open(transcript)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil && st.Size() > leafTail {
		_, _ = f.Seek(-leafTail, io.SeekEnd)
	}
	b, _ := io.ReadAll(f)
	return strings.Split(strings.TrimSpace(string(b)), "\n"), true
}

// turnEnded: an ended turn (a max_tokens cut only as the last record; recovery appends one), or an undenied hand-back.
func turnEnded(rec leafRecord, failed map[string]bool, later bool) bool {
	switch rec.Message.StopReason {
	case "end_turn":
		return true
	case "max_tokens", "stop_sequence":
		if !later {
			return true
		}
	}
	return slices.ContainsFunc(rec.blocks(), func(c leafContent) bool {
		isErr, seen := failed[c.ID]
		return c.Type == "tool_use" && c.Name == "SubagentHandback" && seen && !isErr
	})
}

// leafRecord is the slice of a transcript line leafEnded reads; a denied tool call's result carries is_error.
type leafRecord struct {
	Type    string `json:"type"`
	Message struct {
		StopReason string          `json:"stop_reason"`
		Content    json.RawMessage `json:"content"` // a block list, or a plain string prompt
	} `json:"message"`
}

// blocks is the record's content blocks; a plain string prompt has none.
func (r leafRecord) blocks() []leafContent {
	var out []leafContent
	_ = json.Unmarshal(r.Message.Content, &out)
	return out
}

type leafContent struct {
	Type      string          `json:"type"`
	Name      string          `json:"name"`
	ID        string          `json:"id"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Text      string          `json:"text"`
	Content   json.RawMessage `json:"content"`
}

// interruptMark opens the text Claude Code records when the user interrupts a turn or its tool call.
const interruptMark = "[Request interrupted by user"

// interrupted reports the user's interrupt: its text block, or an errored tool result carrying the mark.
func (c leafContent) interrupted() bool {
	if c.Type == "text" {
		return strings.HasPrefix(c.Text, interruptMark)
	}
	if c.Type != "tool_result" || !c.IsError {
		return false
	}
	var s string
	if json.Unmarshal(c.Content, &s) == nil {
		return strings.HasPrefix(s, interruptMark)
	}
	var parts []leafContent
	_ = json.Unmarshal(c.Content, &parts)
	return slices.ContainsFunc(parts, func(p leafContent) bool { return p.interrupted() })
}

// leafTail bounds how much of a leaf transcript leafEnded reads from its end.
const leafTail = 256 << 10

// claimView is one check's inputs: the hook payload, its deadline, the live claims and this session's clean marks.
type claimView struct {
	ctx    context.Context
	in     *core.Input
	claims map[string][]worktree.ClaimHit
	clean  func() map[string]int64
	scopes map[string][]string
	status map[string]dirtyState // dirtySet per toplevel: the tree is unchanged until the checked command runs
}

// dirtyState is one dirtySet answer.
type dirtyState struct {
	top   string
	dirty map[string]bool
	err   error
}

// dirtyAt is dirtySet(dir), asked of git once per toplevel for this check.
func (v claimView) dirtyAt(dir string) (string, map[string]bool, error) {
	top, _ := paths.CheckoutOf(dir)
	st, ok := v.status[top]
	if !ok {
		st.top, st.dirty, st.err = dirtySet(v.ctx, dir)
		v.status[top] = st
	}
	return st.top, st.dirty, st.err
}

// dirtyPath is dirtySet limited to p: all an edit check asks, at about half the cost of the whole-tree status.
func (v claimView) dirtyPath(p string) (string, map[string]bool, error) {
	top, _ := paths.CheckoutOf(filepath.Dir(p))
	if st, ok := v.status[top]; ok {
		return st.top, st.dirty, st.err
	}
	if top == "" {
		return "", nil, nil
	}
	rel, ok := paths.RelWithin(paths.Real(top), p)
	if !ok {
		return v.dirtyAt(filepath.Dir(p))
	}
	scope := v.scopes[top]
	if len(scope) == 0 {
		scope = []string{literalSpec(rel)}
	}
	var st dirtyState
	st.top, st.dirty, st.err = worktree.ReadDirty(v.ctx, paths.Real(top), append([]string{"--"}, scope...)...)
	v.status[top] = st
	return st.top, st.dirty, st.err
}

// literalSpec quotes rel as a literal pathspec only when it carries pathspec magic or a leading dash.
func literalSpec(rel string) string {
	if strings.ContainsAny(rel, "*?[:\\") || strings.HasPrefix(rel, "-") {
		return ":(literal)" + rel
	}
	return rel
}

func (v *claimView) scopePaths(edits []string) {
	v.scopes = map[string][]string{}
	for _, p := range edits {
		if v.claims != nil && len(v.claims[p]) == 0 {
			continue
		}
		top, _ := paths.CheckoutOf(filepath.Dir(p))
		if rel, ok := paths.RelWithin(paths.Real(top), p); top != "" && ok {
			v.scopes[top] = append(v.scopes[top], literalSpec(rel))
		}
	}
}

// ClaimCheck moves a live-checkout edit to the quick lane, else notes a peer's dirty claimed file; it never refuses.
func ClaimCheck(in *core.Input) core.Result {
	cmd := in.ToolCommand()
	bash := isBash(in)
	git := bash && (gitAnyCmd().MatchString(cmd) || verbText.MatchString(cmd))
	if in.SessionID == "" || bash && !git && !core.MayWrite(cmd) {
		return core.Result{}
	}
	edits, read := editPaths(in), strings.EqualFold(in.CanonicalTool(), "Read")
	if !bash && len(edits) == 0 && !read { // a Read goes to the lane path the next Edit names, passing read-before-edit
		return core.Result{}
	}
	ctx, cancel := core.HookContext("worktree-claim-check")
	defer cancel()
	return checkEdit(ctx, in, cmd, edits, git)
}

// checkEdit moves a live-checkout edit into the quick lane, else runs the lanes verdict and the claim check.
func checkEdit(ctx context.Context, in *core.Input, cmd string, edits []string, git bool) core.Result {
	quick, moved := quickEdit(ctx, in)
	if moved { // the peer-claim notes for the live file still apply; the rewrite stays
		rest := checkRest(ctx, in, cmd, edits, git)
		quick.Context = core.JoinContext(quick.Context, rest.Context)
		quick.Stderr = strings.TrimSpace(quick.Stderr + "\n" + rest.Stderr)
		return quick
	}
	lane := laneVerdict(ctx, in, cmd, edits)
	if lane.Decision != core.Allow {
		lane.Context = core.JoinContext(quick.Context, lane.Context)
		return lane
	}
	res := checkRest(ctx, in, cmd, edits, git)
	res.Stderr = strings.TrimSpace(lane.Stderr + "\n" + res.Stderr)
	res.Context = core.JoinContext(quick.Context, lane.Context, res.Context)
	return res
}

// quickEditTools are the lower-cased tools a quick lane takes, each naming one file_path (Read, so it matches Edit).
var quickEditTools = map[string]bool{"edit": true, "write": true, "multiedit": true, "read": true}

// quickTarget is a call's tracked live-checkout file and its copy in this session's quick lane.
type quickTarget struct {
	live, rel, name, lane string
}

// quickOn: WORKTREE_MODE unset or lanes, in Claude's main session (no agent_id, no dispatch id).
func quickOn(in *core.Input) bool {
	mode := strings.TrimSpace(os.Getenv(worktreeModeEnv))
	return (mode == "" || strings.EqualFold(mode, "lanes")) && in.SessionID != "" && in.Agent() == core.AgentClaude &&
		in.AgentID == "" && os.Getenv(proc.DispatchIDEnv) == ""
}

// quickFile is the call's file when it sits in the live checkout itself (not a linked worktree); ok false otherwise.
func quickFile(in *core.Input) (quickTarget, bool) {
	if !quickEditTools[strings.ToLower(in.CanonicalTool())] || !quickOn(in) { // first: no I/O for any other call
		return quickTarget{}, false
	}
	raw := in.Nested("tool_input", "file_path")
	p := paths.Real(paths.AnchorPath(raw, in.CWD))
	live := paths.Real(paths.ConfigDir())
	if top, _ := paths.CheckoutOf(filepath.Dir(p)); top == "" || paths.Real(top) != live {
		return quickTarget{}, false
	}
	rel, ok := paths.RelWithin(live, p)
	if raw == "" || !ok || rel == "" || rel == "." {
		return quickTarget{}, false
	}
	return quickTarget{live: live, rel: rel, name: quickName(in), lane: filepath.Join(worktree.Root(live), quickName(in))}, true
}

// quickName is the session's quick lane name.
func quickName(in *core.Input) string {
	return "quick-" + paths.Slug(in.SessionID[:min(16, len(in.SessionID))], "", 16, "session")
}

// errUntracked keeps an untracked or ignored file where it is, without a note.
var errUntracked = errors.New("untracked")

// movable is nil when t's file is tracked and clean in the live checkout, or (create) absent there and not ignored.
func (t quickTarget) movable(ctx context.Context, create bool) error {
	hits, err := gitPaths(ctx, t.live, t.live, "ls-files", "-z", "--", ":(literal)"+t.rel) // untracked/ignored stay put
	if err != nil {
		return err
	} else if len(hits) == 0 {
		_, serr := os.Lstat(filepath.Join(t.live, t.rel))
		if _, ign := proc.RunGit(ctx, t.live, "check-ignore", "-q", "--", t.rel); create && errors.Is(serr, os.ErrNotExist) && ign != nil {
			return nil // a new file goes to the lane like a tracked edit; check-ignore exit 1 = not ignored
		}
		return errUntracked
	}
	dirty, err := gitPaths(ctx, t.live, t.live, "diff", "--name-only", "-z", "HEAD", "--", ":(literal)"+t.rel)
	if err == nil && len(dirty) > 0 {
		err = errors.New("live file has uncommitted changes")
	}
	return err
}

// rewrite points the call's file_path at file, with note as the model's context.
func (t quickTarget) rewrite(in *core.Input, file, note string) core.Result {
	if updated := in.CloneToolInput(); updated != nil {
		updated["file_path"] = file
		return core.Result{UpdatedInput: updated, Context: note}
	}
	return core.Result{}
}

// quickEdit moves a main-session tracked live-checkout edit to lane quick-<session>; else unchanged, a failure noted.
func quickEdit(ctx context.Context, in *core.Input) (res core.Result, moved bool) {
	t, ok := quickFile(in)
	if !ok {
		return core.Result{}, false
	}
	if err := t.movable(ctx, strings.EqualFold(in.CanonicalTool(), "Write")); err != nil {
		return quickSkip(t, err), false
	}
	if err := quickLane(ctx, t); err != nil {
		return quickSkip(t, err), false
	}
	file := filepath.Join(t.lane, t.rel)
	if _, err := os.Stat(file); err != nil && !strings.EqualFold(in.CanonicalTool(), "Write") {
		return quickSkip(t, fmt.Errorf("lane %s has no %s", t.name, t.rel)), false
	}
	note := fmt.Sprintf("worktree-claim-check: quick lane: this call on %s goes to lane %s (%s), not the live checkout; "+
		"edit and Read %s directly from now on; Grep/Glob still see the live copy; commit in the lane, then claude-code worktree land %s",
		t.rel, t.name, file, file, t.name)
	res = t.rewrite(in, file, note)
	return res, res.UpdatedInput != nil
}

// quickSkip is the fail-open note for an edit that stays in the live checkout; errUntracked notes nothing.
func quickSkip(t quickTarget, err error) core.Result {
	if err == nil || errors.Is(err, errUntracked) {
		return core.Result{}
	}
	return core.Result{Context: fmt.Sprintf("worktree-claim-check: quick lane %s not used (%s); this call on %s goes to the live checkout unchanged",
		t.name, textutil.FirstLine(err.Error()), t.rel)}
}

// laneComplete: dir has a .git file and its HEAD resolves, so a create that was killed halfway does not count.
func laneComplete(ctx context.Context, dir string) bool {
	fi, err := os.Stat(filepath.Join(dir, ".git"))
	if err != nil || fi.IsDir() {
		return false
	}
	_, err = proc.RunGit(ctx, dir, "rev-parse", "--verify", "-q", "HEAD^{commit}")
	return err == nil
}

// quickLane checks the quick lane is complete and its file fresh; a lane not ready passes this edit through.
func quickLane(ctx context.Context, t quickTarget) error {
	if !laneComplete(ctx, t.lane) {
		return errors.New("lane not ready")
	}
	return laneFresh(ctx, t)
}

// laneFresh leaves t's file alone when the lane has edits of it; else fast-forwards the lane to live HEAD.
func laneFresh(ctx context.Context, t quickTarget) error {
	head, err := proc.RunGit(ctx, t.live, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return err
	}
	head = strings.TrimSpace(head)
	if _, err := proc.RunGit(ctx, t.lane, "diff", "--quiet", "HEAD", "--", ":(literal)"+t.rel); err != nil {
		return nil // uncommitted edits (or an unreadable diff, which the edit then meets itself)
	}
	laneBlob, laneErr := proc.RunGit(ctx, t.lane, "rev-parse", "--verify", "-q", "HEAD:"+t.rel)
	if laneErr == nil {
		if liveBlob, err := proc.RunGit(ctx, t.live, "rev-parse", "--verify", "-q", "HEAD:"+t.rel); err == nil && liveBlob == laneBlob {
			return nil
		}
	} // a file the lane lacks (added on live since) counts as an unchanged base: fast-forward brings it
	base, err := proc.RunGit(ctx, t.lane, "merge-base", "HEAD", head)
	if err != nil {
		return fmt.Errorf("lane %s has no common base with live HEAD", t.name)
	}
	if laneErr == nil {
		if baseBlob, err := proc.RunGit(ctx, t.lane, "rev-parse", "--verify", "-q", strings.TrimSpace(base)+":"+t.rel); err != nil || baseBlob != laneBlob {
			return nil // committed edits of this file in the lane
		}
	}
	return laneFastForward(ctx, t, head)
}

// laneFFWait bounds how long a call waits for another call's fast-forward of the same lane.
const laneFFWait = 2 * time.Second

// laneFastForward merges live HEAD into the lane under a per-lane file lock, so parallel edits of one turn do not
// meet git's index.lock; a call that waited re-checks and finds the winner's fast-forward done.
func laneFastForward(ctx context.Context, t quickTarget, head string) error {
	fail := fmt.Errorf("lane %s is behind live HEAD and cannot fast-forward", t.name)
	if err := os.MkdirAll(worktree.AuditDir(), 0o700); err != nil {
		return fail
	}
	f, err := os.OpenFile(filepath.Join(worktree.AuditDir(), t.name+".ff.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fail
	}
	defer f.Close()
	deadline := time.Now().Add(laneFFWait)
	for !paths.TryLock(f) {
		if time.Now().After(deadline) || ctx.Err() != nil {
			return fail
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, err := proc.RunGit(ctx, t.lane, "merge-base", "--is-ancestor", head, "HEAD"); err == nil {
		return nil // another call already fast-forwarded the lane
	}
	if _, err := proc.RunGit(ctx, t.lane, "merge", "--ff-only", head); err != nil {
		return fail
	}
	return nil
}

// checkRest is the claim and notice check that follows the lanes verdict.
func checkRest(ctx context.Context, in *core.Input, cmd string, edits []string, git bool) core.Result {
	if !isBash(in) {
		return claimResult(ctx, in, edits)
	}
	res := core.Result{}
	if len(edits) > 0 {
		res = claimResult(ctx, in, edits)
	}
	if !git || (len(edits) == 0 && !laneText(cmd) && !noticesPending(in.SessionID)) {
		return res
	}
	notes, warn := noticeContext(ctx, in, newRun(ctx, in))
	res.Context = core.JoinContext(notes, res.Context)
	res.Stderr = strings.TrimSpace(warn + "\n" + res.Stderr)
	return res
}

// noticesPending reports whether a read-only git command has any notice, failure, or divergence check due.
func noticesPending(session string) bool {
	if ents, err := os.ReadDir(filepath.Join(paths.StateDir(), "notices")); err == nil && len(ents) > 0 {
		return true
	}
	if _, err := os.Stat(filepath.Join(worktree.FailuresDir(), "failures.jsonl")); err == nil {
		return true
	}
	stamp := filepath.Join(paths.StateDir(), "worktree-diverged", worktree.SessionSlug(session))
	st, err := os.Stat(stamp)
	return err != nil || time.Since(st.ModTime()) >= busyScanTTL
}

// laneVerdict, in lanes mode, notes a change to the live checkout or, once per session, another repo's main checkout.
func laneVerdict(ctx context.Context, in *core.Input, cmd string, edits []string) core.Result {
	if !worktreeLanes() || len(edits) == 0 && (!isBash(in) || !laneText(cmd)) {
		return core.Result{}
	}
	live := paths.Real(paths.ConfigDir())
	if r := liveVerdict(ctx, in, cmd, edits, live); r.Decision != core.Allow || r.Stderr != "" || r.Context != "" {
		return r
	}
	return otherVerdict(ctx, in, cmd, edits, live)
}

// liveVerdict is laneVerdict's harness-checkout half.
func liveVerdict(ctx context.Context, in *core.Input, cmd string, edits []string, live string) core.Result {
	hits, err := liveTracked(ctx, in, cmd, live, edits)
	if len(hits) == 0 {
		if err = cmp.Or(err, ctx.Err()); err != nil {
			return core.Result{Stderr: fmt.Sprintf("worktree-claim-check: WARNING — could not check lanes-mode protection (%v); allowed", err)}
		}
		return core.Result{}
	}
	hits = slices.Compact(slices.Sorted(slices.Values(hits)))
	names := make([]string, 0, claimShown)
	for _, p := range hits[:min(len(hits), claimShown)] {
		rel, _ := paths.RelWithin(live, p)
		names = append(names, rel)
	}
	what := fmt.Sprintf("lanes mode: %d tracked file(s) of the live checkout (%s) will change; a lane lands there as commits only after its gate and a clean review",
		len(hits), strings.Join(names, ", "))
	create, dir := laneTarget(live, hits[0], in.SessionID+"/"+in.AgentID)
	hint := strings.NewReplacer("~/worktrees/<repo>/<slug>", dir,
		"claude-code worktree create <slug>", create).Replace(assets.HookClaimLaneHint())
	return core.Result{Context: what + "; " + hint}
}

// laneTarget is the create command (run in root) for a lane named by file and worker, and that lane's directory.
func laneTarget(root, file, worker string) (create, dir string) {
	slug := "edit" // a staged hit can name a git command, not a path
	if filepath.IsAbs(file) {
		slug = paths.Slug(strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)), "", 40, slug)
	}
	slug += "-" + textutil.SHA256Hex([]byte(worker))[:8]
	quoted := "'" + strings.ReplaceAll(root, "'", "'\\''") + "'" // single quotes keep $() and backticks inert
	return "cd " + quoted + " && claude-code worktree create " + slug, filepath.Join(paths.LaneRoot(root), slug)
}

// laneSeenKind is the seen store of repos already asked about in lanes mode, per session.
const laneSeenKind = "worktree-lanes"

// otherVerdict notes a tracked change in another repo's main checkout until Claim marks it seen; never blocks.
func otherVerdict(ctx context.Context, in *core.Input, cmd string, edits []string, live string) core.Result {
	for _, root := range otherRoots(in, cmd, edits, live) {
		// Only edit-only checks can skip Git: staging checks may refresh the index through status.
		if !isBash(in) || !laneText(cmd) {
			if seen, err := core.SeenHas(laneSeenKind, in.SessionID, root); err != nil || seen {
				continue
			}
		}
		hits, _ := liveTracked(ctx, in, cmd, root, edits) // a git error fails open
		if len(hits) == 0 {
			continue
		}
		if seen, err := core.SeenHas(laneSeenKind, in.SessionID, root); err != nil || seen {
			continue
		}
		create, _ := laneTarget(root, slices.Sorted(slices.Values(hits))[0], in.SessionID+"/"+in.AgentID)
		return core.Result{Context: fmt.Sprintf("lanes mode: %d tracked file(s) of %s change in its main checkout; "+
			"a lane keeps it clean: %s", len(hits), root, create)}
	}
	return core.Result{}
}

// markLaneRepos records, after a landed edit, the other repos whose ask is then answered for this session.
func markLaneRepos(in *core.Input, edits []string) {
	if !worktreeLanes() || len(edits) == 0 && (!isBash(in) || !laneText(in.ToolCommand())) {
		return
	}
	for _, root := range otherRoots(in, in.ToolCommand(), edits, paths.Real(paths.ConfigDir())) {
		// An existing key makes SeenAdd read-only; avoid its lock without bypassing missing or unreadable stores.
		if seen, err := core.SeenHas(laneSeenKind, in.SessionID, root); err == nil && seen {
			continue
		}
		_, _ = core.SeenAdd(laneSeenKind, in.SessionID, root)
	}
}

// otherRoots is the sorted primary checkouts, besides live, that the edits or git calls of cmd touch.
func otherRoots(in *core.Input, cmd string, edits []string, live string) []string {
	set := map[string]bool{}
	add := func(dir string) {
		top, main := paths.CheckoutOf(dir)
		if top == "" {
			return
		}
		if realTop := paths.Real(top); realTop != live && (top == main || realTop == paths.Real(main)) {
			set[realTop] = true
		}
	}
	for _, p := range edits {
		add(filepath.Dir(p))
	}
	if isBash(in) && laneText(cmd) {
		shell.EachGit(dropScriptHeredocs(core.DropDataHeredocs(cmd)), in.CWD, func(target, _ string, _ []string) bool {
			add(target)
			return false
		})
	}
	return slices.Sorted(maps.Keys(set))
}

// liveTracked is the edited tracked files of live plus what cmd's git add, commit, apply, am or mv changes there.
func liveTracked(ctx context.Context, in *core.Input, cmd, live string, edits []string) (hits []string, err error) {
	var specs []string
	for _, p := range edits {
		if top, _ := paths.CheckoutOf(filepath.Dir(p)); paths.Real(top) != live {
			continue
		}
		if rel, ok := paths.RelWithin(live, p); ok {
			specs = append(specs, ":(literal)"+rel)
		}
	}
	if len(specs) > 0 {
		hits, err = gitPaths(ctx, live, live, append([]string{"ls-files", "-z", "--"}, specs...)...)
	}
	if !isBash(in) || !laneText(cmd) {
		return hits, err
	}
	shell.EachGit(dropScriptHeredocs(core.DropDataHeredocs(cmd)), in.CWD, func(target, verb string, args []string) bool {
		verb, args = verbAsGit(verb, args)
		h, e := laneHits(ctx, target, verb, args, live)
		hits, err = append(hits, h...), cmp.Or(err, e)
		return false
	})
	return hits, err
}

// laneGitCmd pre-screens a Bash command for the git verbs besides add/commit that change tracked files.
var laneGitCmd = core.Gate(`\bgit\b[^;&|\n]*\b(?:apply|am|mv)\b`, "git")

// laneText reports text that may stage, commit, apply a patch or move a file.
func laneText(cmd string) bool { return stageText(cmd) || laneGitCmd.MatchString(cmd) }

// laneHits is one git call's changes to the live checkout; apply and am name no files, so they stand for any.
func laneHits(ctx context.Context, target, verb string, args []string, live string) ([]string, error) {
	w := splitStage(verb, args)
	switch verb {
	case "add", "commit":
		if stagesNothing(verb, w.flags) {
			return nil, nil
		}
		return stagedHits(ctx, target, verb, args, live)
	case "mv":
		if top, _ := paths.CheckoutOf(target); len(w.ops) < 2 || mvDry(w.flags) || paths.Real(top) != live {
			return nil, nil
		}
		specs := make([]string, 0, len(w.ops)-1)
		for _, op := range w.ops[:len(w.ops)-1] {
			specs = append(specs, ":(literal)"+op)
		}
		return gitPaths(ctx, live, target, append([]string{"ls-files", "--cached", "-z", "--"}, specs...)...)
	case "apply", "am":
		if top, _ := paths.CheckoutOf(target); !applyDry(w.flags) && paths.Real(top) == live {
			return []string{filepath.Join(live, "git "+verb)}, nil
		}
	}
	return nil, nil
}

// stagedHits is the dirty tracked files of the live checkout under the scopes of a git add/commit (hunk mode included).
func stagedHits(ctx context.Context, target, verb string, args []string, live string) ([]string, error) {
	if top, _ := paths.CheckoutOf(target); top == "" || paths.Real(top) != live {
		return nil, nil
	}
	var dirty map[string]bool
	var scopes, untracked []string
	errs := parallel.All(3, func(i int) (err error) { // three independent git reads of the same checkout
		switch i {
		case 0:
			_, dirty, err = worktree.ReadDirty(ctx, live)
		case 1:
			scopes, err = stageScopes(ctx, live, target, verb, args)
		default:
			untracked, err = gitPaths(ctx, live, live, "ls-files", "--others", "--exclude-standard", "-z")
		}
		return err
	})
	parallel.Rethrow(errs...)
	if err := cmp.Or(errs...); err != nil {
		return nil, err
	}
	for _, p := range untracked {
		delete(dirty, p)
	}
	var out []string
	for p := range dirty {
		if underAny(p, scopes) {
			out = append(out, p)
		}
	}
	return out, nil
}

// mvDry reports git mv -n, which moves nothing.
func mvDry(flags []string) bool {
	return slices.ContainsFunc(flags, func(f string) bool { return f == "--dry-run" || clusterHas(f, 'n') })
}

// applyDry reports a git apply or am call that only reports (--check, --stat, ...).
func applyDry(flags []string) bool {
	if slices.Contains(flags, "--apply") {
		return false
	}
	return slices.ContainsFunc(flags, func(f string) bool {
		return slices.Contains([]string{"--check", "--stat", "--numstat", "--summary", "--show-current-patch"}, f)
	})
}

// claimResult runs the edit check on each edited path against the live claims.
func claimResult(ctx context.Context, in *core.Input, edits []string) core.Result {
	if len(edits) == 0 {
		return core.Result{}
	}
	gone := inheritedNote(ctx, in, edits) // before liveClaims, whose scan removes a gone owner's claims file
	claims, err := liveClaims(in)         // on error, the claims from the readable files still come back
	res := core.Result{Context: gone}
	if slices.ContainsFunc(edits, func(p string) bool { return len(claims[p]) > 0 }) {
		v := claimView{ctx: ctx, in: in, claims: claims, status: map[string]dirtyState{},
			clean: sync.OnceValue(func() map[string]int64 { return cleanMarks(in.SessionID) })}
		v.scopePaths(edits)
		for _, p := range edits {
			r := v.editCheck(p)
			res.Context = core.JoinContext(res.Context, r.Context)
			res.Stderr = strings.TrimSpace(res.Stderr + "\n" + r.Stderr)
		}
	}
	if err != nil {
		res.Stderr = strings.TrimSpace(claimWarn(err).Stderr + "\n" + res.Stderr)
	}
	return res
}

// inheritedNote names the dirty paths of gone holders in the edited checkout; the first scan removes their files.
func inheritedNote(ctx context.Context, in *core.Input, edits []string) string {
	top, _ := paths.CheckoutOf(edits[0])
	if top == "" {
		return ""
	}
	gone := worktree.GoneHolders(paths.Real(top), claimAlive)
	if len(gone) == 0 {
		return ""
	}
	top, dirty, _ := dirtySet(ctx, edits[0])
	self := worktree.SessionSlug(in.SessionID)
	var lines []string
	for _, rel := range slices.Sorted(maps.Keys(gone)) {
		if h := gone[rel]; dirty[filepath.Join(top, rel)] && !strings.HasPrefix(h.Name, self) && len(lines) < claimShown {
			lines = append(lines, rel+": "+h.Note())
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "worktree-claim-check: " + strings.Join(lines, "; ") + "; the holder is gone, so this session inherits that work: finish, review and commit it as your own"
}

// claimWarn is the fail-open result for a check that could not run.
func claimWarn(err error) core.Result {
	return core.Result{Stderr: fmt.Sprintf("worktree-claim-check: WARNING — could not check file claims (%v); allowed", err)}
}

// MayRefuse reports whether ClaimCheck could note or act on a Bash call; it reads no claims and marks nothing seen.
func MayRefuse(in *core.Input) bool {
	cmd := in.ToolCommand()
	return isBash(in) && (laneText(cmd) || len(core.WrittenPaths(cmd, in.CWD)) > 0)
}

// isBash reports a shell call under any agent's tool name (Claude's Bash, Copilot's bash).
func isBash(in *core.Input) bool { return strings.EqualFold(in.CanonicalTool(), "Bash") }

// editPaths are the call's edited files, absolute and canonical: edit-tool or patch targets, or what Bash writes.
func editPaths(in *core.Input) []string {
	if isBash(in) {
		out := core.WrittenPaths(in.ToolCommand(), in.CWD)
		for i, p := range out {
			out[i] = paths.Real(p)
		}
		return out
	}
	var out []string
	for _, e := range in.EditedPaths() {
		if p := paths.Real(paths.AnchorPath(e.Path, in.CWD)); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// editCheck returns the once-per-(session, path, who) advisory for an edit of a dirty claimed file.
func (v claimView) editCheck(p string) core.Result {
	if len(v.claims[p]) == 0 {
		return core.Result{}
	}
	top, dirty, err := v.dirtyPath(p)
	if err != nil {
		return claimWarn(err)
	}
	v.retireIfClean(top, p, dirty)
	if !unseenDirtyClaim(v.in.SessionID, top, p, dirty, v.claims[p]) {
		return core.Result{}
	}
	hits, err := worktree.FreshHits(v.ctx, top, p, dirty, v.claims[p], v.cleanAt(p))
	if err != nil {
		return claimWarn(err)
	}
	return formatEditAdvisory(v.in.SessionID, top, p, hits)
}

func (v claimView) retireIfClean(top, p string, dirty map[string]bool) {
	// only a claim the last mark left unretired needs a new one: one line per peer edit, not per own edit
	if top != "" && !dirty[p] && slices.ContainsFunc(v.claims[p], func(h worktree.ClaimHit) bool { return h.TS >= v.cleanAt(p) }) {
		markClean(v.in.SessionID, p) // nobody's hunks are left in p: claims made before now are retired
	}
}

func formatEditAdvisory(session, top, p string, hits []worktree.ClaimHit) core.Result {
	rel, _ := paths.RelWithin(top, p)
	var lines []string
	for _, h := range hits {
		if firstSighting(session, p+"\t"+h.Who) {
			lines = append(lines, fmt.Sprintf("%s has uncommitted edits by %s (since %s)", cmp.Or(rel, p), h.Who, clock(h.TS)))
		}
	}
	if len(lines) > 0 && firstSighting(session, howToMark) {
		lines[0] += assets.HookClaimHowTo()
	}
	for i := range lines {
		lines[i] += "."
	}
	return core.Result{Context: strings.Join(lines, "\n")}
}

// howToMark is the seen-store key of the session's first advisory, which alone carries howTo.
const howToMark = "advisory-howto"

// cleanMark prefixes a seen-store line recording that a path was clean (path, then unix time, tab-separated).
const cleanMark = "clean\t"

// markClean records in session's seen store that p is clean now; a store error drops it (the mark is advisory).
func markClean(session, p string) {
	_, _ = core.SeenAdd(seenKind, session, cleanMark+p+"\t"+strconv.FormatInt(time.Now().Unix(), 10))
}

// cleanMarks maps each path session saw clean to the latest time it did.
func cleanMarks(session string) map[string]int64 {
	b, _ := os.ReadFile(seenFile(session))
	out := map[string]int64{}
	for line := range strings.Lines(string(b)) {
		rest, ok := strings.CutPrefix(strings.TrimSuffix(line, "\n"), cleanMark)
		i := strings.LastIndexByte(rest, '\t')
		if !ok || i < 0 {
			continue
		}
		if ts, err := strconv.ParseInt(rest[i+1:], 10, 64); err == nil {
			out[rest[:i]] = max(out[rest[:i]], ts)
		}
	}
	return out
}

// dirtySet is dir's repo toplevel and its dirty paths (absolute, untracked included); "" top outside a repo.
func dirtySet(ctx context.Context, dir string) (string, map[string]bool, error) {
	top, _ := paths.CheckoutOf(dir)
	if top == "" {
		return "", nil, nil
	}
	top = paths.Real(top)
	return worktree.ReadDirty(ctx, top)
}

// cleanAt is this session's latest clean mark on p; 0 when none.
func (v claimView) cleanAt(p string) int64 {
	if v.clean == nil {
		return 0
	}
	return v.clean()[p]
}

// seenKind is the shared seen store's kind for the busy, claim and divergence notices.
const seenKind = "worktree-busy"

func seenFile(session string) string { return core.SeenFile(seenKind, session) }

// unseenDirtyClaim reports whether p is dirty in top and at least one claimant has not yet been reported to session.
func unseenDirtyClaim(session, top, p string, dirty map[string]bool, claims []worktree.ClaimHit) bool {
	return top != "" && dirty[p] && slices.ContainsFunc(claims, func(h worktree.ClaimHit) bool {
		seen, err := core.SeenHas(seenKind, session, p+"\t"+h.Who)
		return err != nil || !seen
	})
}

// firstSighting reports whether key is new to this session, warning on stderr and failing open on a store error.
func firstSighting(session, key string) bool {
	first, err := core.SeenAdd(seenKind, session, key)
	if err != nil {
		fmt.Fprintf(os.Stderr, "worktree-claim-check: seen store: %v\n", err)
	}
	return first
}

func clock(ts int64) string { return time.Unix(ts, 0).Format("15:04") }

// verbAsGit reads a worktree-commit call, by the CLI's own grammar, as the git commit it makes (-- <files>).
func verbAsGit(verb string, args []string) (string, []string) {
	if verb != shell.WorktreeCommit {
		return verb, args
	}
	fs := helptext.NewFlagSet("worktree commit", helptext.Page{})
	fs.SetOutput(io.Discard)
	fs.String("m", "", "")
	dry := fs.Bool("dry-run", false, "")
	files, err := helptext.ParseArgs(fs, args)
	if err != nil || len(files) == 0 {
		return "", nil
	}
	out := []string{"--"}
	if *dry {
		out = []string{"--dry-run", "--"}
	}
	return "commit", append(out, files...)
}

// scriptReader names a non-shell interpreter whose heredoc body is its own script, never shell commands.
var scriptReader = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(python[0-9.]*|node|ruby|perl|php|deno|bun)$`)
})

// dropScriptHeredocs removes heredoc bodies a script interpreter reads; an unquoted body with `$` or a backtick stays.
func dropScriptHeredocs(cmd string) string {
	return core.DropHeredocBodies(cmd, false, func(lines []string, i int) int {
		m := core.HeredocOp().FindAllStringSubmatch(lines[i], -1)
		if len(m) != 1 || !scriptHeredoc(lines[i]) {
			return -1
		}
		end := core.HeredocEnd(lines, i+1, m[0][2]+m[0][3]+m[0][4], m[0][1] == "-")
		if end < 0 || m[0][4] != "" && strings.ContainsAny(strings.Join(lines[i+1:end], "\n"), "$`") {
			return -1
		}
		return end
	})
}

// scriptHeredoc reports a line whose heredoc segment runs a script interpreter and is not piped on.
func scriptHeredoc(line string) bool {
	if strings.Contains(line, "<<<") || strings.Contains(line, ">(") || strings.Contains(line, "<(") {
		return false
	}
	segs, seps := shell.SegmentsSep(line)
	for i, seg := range segs {
		if !core.HeredocOp().MatchString(seg) {
			continue
		}
		rest, _ := shell.Unwrap(shell.Tokens(core.HeredocOp().ReplaceAllString(seg, " ")), "")
		return len(rest) > 0 && scriptReader().MatchString(filepath.Base(rest[0])) && !strings.HasPrefix(seps[i], "|")
	}
	return false
}

// stagesNothing reports a dry run (add -n, --dry-run) or add -N, which records intent-to-add and stages no content.
func stagesNothing(verb string, flags []string) bool {
	dry, intent := false, false
	for _, f := range flags { // the last of a flag and its --no- form wins, as in git
		switch {
		case f == "--dry-run" || verb == "add" && clusterHas(f, 'n'):
			dry = true
		case f == "--no-dry-run":
			dry = false
		case verb == "add" && (f == "--intent-to-add" || clusterHas(f, 'N')):
			intent = true
		case verb == "add" && f == "--no-intent-to-add":
			intent = false
		}
	}
	return dry || intent
}

// includesStaged reports commit --include (-i), which commits the index along with the operands.
func includesStaged(verb string, flags []string) bool {
	return verb == "commit" && slices.ContainsFunc(flags, func(f string) bool {
		return f == "--include" || clusterHas(f, 'i')
	})
}

// stageScopes are the absolute paths (files or directories) a git add/commit stages; top means the whole tree.
func stageScopes(ctx context.Context, top, target, verb string, args []string) ([]string, error) {
	w := splitStage(verb, args)
	fromFile, err := readPathspecFile(target, w)
	if err != nil {
		return nil, err
	}
	ops := append(w.ops, fromFile...)
	if len(ops) > 0 {
		scopes, err := pathScopes(ctx, top, target, ops)
		if err != nil || !includesStaged(verb, w.flags) {
			return scopes, err
		}
		staged, err := gitPaths(ctx, top, top, "diff", "--cached", "--name-only", "-z")
		return append(scopes, staged...), err
	}
	if file, _ := pathspecFile(w); file != "" && verb == "add" {
		return nil, nil // add --pathspec-from-file stages only the file's entries; an empty file stages nothing
	}
	if w.stagesAll(verb) || verb == "add" {
		return []string{top}, nil // add -A/-u with no pathspec, commit -a
	}
	return gitPaths(ctx, top, top, "diff", "--cached", "--name-only", "-z")
}

// pathScopes are the files (tracked, untracked or staged-deleted) matching pathspecs ops.
func pathScopes(ctx context.Context, top, target string, ops []string) ([]string, error) {
	args := append([]string{"ls-files", "--cached", "--others", "--exclude-standard", "--full-name", "-z", "--"}, ops...)
	files, err := gitPaths(ctx, top, target, args...)
	if err != nil {
		return nil, err
	}
	// Staged deletions are no longer in the index but still belong to the command's pathspec.
	args = append([]string{"diff", "--cached", "--name-only", "-z", "--"}, ops...)
	staged, err := gitPaths(ctx, top, target, args...)
	return append(files, staged...), err
}

// readPathspecFile reads the elements of --pathspec-from-file: LF-separated and C-quoted, or NUL-separated with -z.
func readPathspecFile(dir string, w stageWords) ([]string, error) {
	file, nul := pathspecFile(w)
	if file == "" {
		return nil, nil
	}
	if file == "-" {
		return nil, errors.New("--pathspec-from-file=- reads stdin, which the hook cannot see")
	}
	if !filepath.IsAbs(file) {
		file = filepath.Join(dir, file)
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	sep := "\n"
	if nul {
		sep = "\x00"
	}
	var out []string
	for line := range strings.SplitSeq(string(raw), sep) {
		if !nul {
			line = unquotePathspec(strings.TrimSuffix(line, "\r"))
		}
		if line != "" {
			out = append(out, line)
		}
	}
	return out, nil
}

// unquotePathspec undoes git's C-style quoting of one pathspec line; a line that does not parse is kept as-is.
func unquotePathspec(line string) string {
	if !strings.HasPrefix(line, `"`) {
		return line
	}
	if s, err := strconv.Unquote(line); err == nil {
		return s
	}
	return line
}

// pathspecFile is the --pathspec-from-file operand (`F` or `=F` form) and whether --pathspec-file-nul is set.
func pathspecFile(w stageWords) (file string, nul bool) {
	file = w.values["--pathspec-from-file"]
	for _, f := range w.flags {
		if v, ok := strings.CutPrefix(f, "--pathspec-from-file="); ok {
			file = v
		}
	}
	return file, slices.Contains(w.flags, "--pathspec-file-nul")
}

// gitPaths reads NUL-delimited repo-relative names without Git's display quoting or whitespace trimming.
func gitPaths(ctx context.Context, top, dir string, args ...string) ([]string, error) {
	raw, err := proc.RunGit(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	var out []string
	for s := range strings.SplitSeq(raw, "\x00") {
		if s != "" {
			out = append(out, filepath.Join(top, s))
		}
	}
	return out, nil
}

// commitValueFlags are git commit options whose value is the next word.
var commitValueFlags = sync.OnceValue(func() map[string]bool { return shell.GuardSet("commit_value_flags") })

// allTracked are the add flags that stage every tracked change when no pathspec is given (commit: -a/--all only).
var allTracked = sync.OnceValue(func() map[string]bool { return shell.GuardSet("add_stage_all_flags") })

// stageWords is an add/commit's words by role: pathspecs, option flags, and the value each value-taking flag took.
type stageWords struct {
	ops    []string
	flags  []string
	values map[string]string
}

// splitStage sorts an add/commit's words; `--` ends the options and a flag's value is never read as a flag.
func splitStage(verb string, args []string) stageWords {
	w := stageWords{values: map[string]string{}}
	words, tail := args, []string(nil)
	if i := slices.Index(args, "--"); i >= 0 {
		words, tail = args[:i], args[i+1:]
	}
	for i := 0; i < len(words); i++ {
		a := words[i]
		if !strings.HasPrefix(a, "-") {
			w.ops = append(w.ops, a)
			continue
		}
		w.flags = append(w.flags, a)
		if takesValue, _ := stageFlag(verb, a); takesValue && i+1 < len(words) {
			w.values[a] = words[i+1]
			i++
		}
	}
	w.ops = append(w.ops, tail...)
	return w
}

// stagesAll reports a flag that stages every tracked change when no pathspec is given.
func (w stageWords) stagesAll(verb string) bool {
	return slices.ContainsFunc(w.flags, func(f string) bool {
		_, all := stageFlag(verb, f)
		return all
	})
}

// stageFlag classifies one add/commit flag: whether the next word is its value, and whether it stages all tracked.
func stageFlag(verb, a string) (takesValue, stagesAll bool) {
	if verb != "commit" {
		return a == "--pathspec-from-file", allTracked()[a]
	}
	return commitValueFlags()[a] || valueCluster(a), a == "--all" || clusterHas(a, 'a')
}

// commitValueLetters are the short letters of commit's value flags (-m -F -C -c -t), in file order.
var commitValueLetters = sync.OnceValue(func() string {
	var b strings.Builder
	for _, f := range shell.GuardWords("commit_value_flags") {
		if len(f) == 2 && f[0] == '-' && f[1] != '-' {
			b.WriteByte(f[1])
		}
	}
	return b.String()
})

// clusterStops are the short git commit letters that take a value, attached (-u/-S) or from the next word.
var clusterStops = sync.OnceValue(func() string { return "uS" + commitValueLetters() })

// shortCluster is the letters of a short-flag cluster such as -am; "" for a long flag, a lone dash or a word.
func shortCluster(a string) string {
	if len(a) < 2 || a[0] != '-' || a[1] == '-' {
		return ""
	}
	return a[1:]
}

// valueCluster is a cluster such as -am whose last letter takes the next word; -mc or -um attach it instead.
func valueCluster(a string) bool {
	c := shortCluster(a)
	return len(c) > 1 && strings.IndexAny(c, clusterStops()) == len(c)-1 &&
		strings.IndexByte(commitValueLetters(), c[len(c)-1]) >= 0
}

// clusterHas reports a short-flag cluster holding letter before any value-taking letter.
func clusterHas(a string, letter byte) bool {
	c := shortCluster(a)
	i, stop := strings.IndexByte(c, letter), strings.IndexAny(c, clusterStops())
	return i >= 0 && (stop < 0 || i < stop)
}

// underAny reports whether p equals or sits under one of scopes.
func underAny(p string, scopes []string) bool {
	return slices.ContainsFunc(scopes, func(s string) bool {
		return paths.Within(p, s)
	})
}
