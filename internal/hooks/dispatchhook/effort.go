// `dispatch-effort`: PreToolUse on spawn/Workflow: model pin, recall, label; fails OPEN.

// Package dispatchhook is the dispatch group: effort, leaf lifecycle, hand-back checks and codex routing.
package dispatchhook

import (
	"cmp"
	"context"
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	agentpkg "github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/instruction"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/transcript"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// agentLineRe matches a brief's `Agent:` line (read from briefHeader only); agentNameRe the words in it.
var (
	agentLineRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?m)^[ \t]*Agent:[ \t]*(.+)$`) })
	agentNameRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`[a-z]+`) })
	codemodeRe  = sync.OnceValue(func() *regexp.Regexp {
		return regexp.MustCompile(`(?mi)^[ \t]*Codemode:[ \t]*(on|only|off)[ \t\r]*$`)
	})
	blankLineRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\n[ \t\r]*\n\s*`) })
)

// jevHookBudget bounds the detached fill's Jev call (a helper takes 2.5 s); the hook never waits on it.
var jevHookBudget = 5 * time.Second

// dispatchRun memoizes one hook run's agent-file and provider-registry reads; session is the session's model id.
type dispatchRun struct {
	session  func() string
	roster   map[string]string
	efforts  map[string]string // frontmatter effort by agent name, filled by the same read as roster
	registry func() (*providers.Registry, error)
	profile  string // `agents label --profile`: the dispatch --profile
	model    string // `agents label --model`: the dispatch --model, so an alias is not read as the leaf's own model
	hops     map[hopKey]hopResult
}

// hopKey and hopResult memoize runQuery; an external hop is reused only while its eligibility generation holds.
type hopKey struct {
	q    agentpkg.ModelQuery
	hint string
}

type hopResult struct {
	hop  agentpkg.ModelQuery
	note string
	err  error
	gen  router.Generation
}

func (r *dispatchRun) runHop(ctx context.Context, reg *providers.Registry, q agentpkg.ModelQuery, hint string) (agentpkg.ModelQuery, string, error) {
	k := hopKey{q, hint}
	// Claude's query never reads eligibility: namesRoute returns it unchanged
	if h, ok := r.hops[k]; ok && (q.Agent == "claude" || h.gen.Holds(time.Now())) {
		return h.hop, h.note, h.err
	}
	var gen router.Generation
	if q.Agent != "claude" {
		gen = router.TakeGeneration(time.Now())
	}
	hop, note, err := runQuery(ctx, reg, q, hint)
	if r.hops == nil {
		r.hops = map[hopKey]hopResult{}
	}
	r.hops[k] = hopResult{hop, note, err, gen}
	return hop, note, err
}

// Per-run read seams: tests count them; production reads the roster file and the provider registry.
var (
	readAgentFile = os.ReadFile
	loadRegistry  = providers.Load
)

func warmProviders() { _, _ = providers.LoadShared() }

func newDispatchRun(session func() string) *dispatchRun {
	return &dispatchRun{session: session, roster: map[string]string{}, efforts: map[string]string{}, registry: sync.OnceValues(loadRegistry)}
}

func (r *dispatchRun) rosterModel(name string) string {
	m, ok := r.roster[name]
	if !ok {
		m, r.efforts[name] = rosterEntry(name)
		r.roster[name] = m
	}
	return m
}

func (r *dispatchRun) rosterEffort(name string) string {
	r.rosterModel(name)
	return r.efforts[name]
}

// agentEffortResult is the pin step: a spawn gets one UpdatedInput (pin, recall, label), a Workflow its lint result.
func agentEffortResult(ctx context.Context, in *core.Input) core.Result {
	return effortFor(ctx, in, modeFor(in))
}

func effortFor(ctx context.Context, in *core.Input, mode spawnMode) core.Result {
	if !core.SpawnTools[in.ToolName] {
		return core.Result{}
	}
	fixType := effortFixType(ctx, in)
	if fixType != "" && mode == modeDeferred {
		mode = modeToday // the host validates the type before agent.spawn, so only this hook can retype
	}
	if fixType != "" && mode == modeQuery {
		fixType = "" // the mod only sees a type the host already accepted
	}
	// updatedInput REPLACES the whole tool_input record, so every original key must be echoed back.
	updated := in.CloneToolInput()
	if updated == nil {
		return core.Result{}
	}

	promptField, task := spawnTask(in)
	task = relayBrief(task, in.SessionID) // a resent relay wrapper classifies on the brief its ask reads

	session := func() string { u, _ := transcript.LastUsage(in.TranscriptPath); return u.Model }
	e := &effortPlan{updated: updated, run: newDispatchRun(session), mode: mode}
	e.retype(in, fixType)
	task = e.keepPiAgent(in, fixType, promptField, task)
	return e.finish(ctx, in, promptField, task)
}

// finish runs the recall, model pin and label steps and renders the result.
func (e *effortPlan) finish(ctx context.Context, in *core.Input, promptField, task string) core.Result {
	st := in.Nested("tool_input", "subagent_type")
	extraNote := core.JoinContext(e.recall(ctx, in, promptField, task, true), e.guidance(ctx, in, promptField, task), e.benchNote(in.CWD, task))
	if e.mode == modeDeferred {
		return core.Result{Context: extraNote}
	}
	if reason := e.relayPrompt(promptField, in.SessionID); reason != "" {
		return core.Result{Decision: core.Block, Reason: reason}
	}
	if !fixedModelTypes[st] {
		pinNote, pinMsg := pinModelCtx(ctx, e.run, in, e.updated, task)
		e.fix(pinNote)
		e.systemMessage = strings.TrimSpace(e.systemMessage + " " + pinMsg)
		e.changed = e.changed || pinNote != ""
		e.label(ctx, task)
	}
	e.note = strings.TrimSpace(e.note + "\n" + extraNote)
	auto := in.Nested("permission_mode") == "auto" && e.changed && e.mode != modeQuery
	if auto && !e.retyped(st) && !e.relayRewritten(in, promptField) {
		// auto mode gives no verdict on a hook-changed input: send the fixes as context, leave the call as sent
		fields, _ := json.Marshal(changedFields(in.ToolInput(), e.updated, false))
		e.note = strings.TrimSpace(e.note + "\ndispatch-effort: auto mode leaves this call unchanged; resend with " + string(fields))
		e.changed, e.systemMessage = false, ""
	}
	return e.result()
}

// workdirRe reads a brief header's `Workdir:` line (the rest of the line, spaces allowed) for dispatch's --workdir.
var workdirRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?m)^[ \t]*Workdir:[ \t]*(.+?)[ \t\r]*$`) })

// verifyRe reads a brief header's one-line `Verify:` command, which the relay cannot read from the brief file.
var verifyRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?m)^[ \t]*Verify:[ \t]*(.+?)[ \t\r]*$`) })

// headerValue is re's first capture in the brief header, "" for none.
func headerValue(re *regexp.Regexp, header string) string {
	if m := re.FindStringSubmatch(header); m != nil {
		return m[1]
	}
	return ""
}

// relayPrompt wraps a relay prompt in its fixed ask (a marker prompt of this session is rebuilt); non-empty denies.
func (e *effortPlan) relayPrompt(promptField, session string) string {
	st, _ := e.updated["subagent_type"].(string)
	prompt, _ := e.updated[promptField].(string)
	if promptField != "prompt" || !externalTypes[st] || prompt == "" {
		return ""
	}
	path, brief, ok := relayBriefFile(prompt, session)
	if !ok && strings.HasPrefix(prompt, assets.RelayPromptMarker) {
		return "dispatch-effort: this relay prompt's brief file is missing or another session's; resend the original brief"
	}
	if !ok {
		brief = prompt
	}
	header := briefHeader(brief)
	workdir, codemode, verify := headerValue(workdirRe(), header), headerValue(codemodeRe(), header), headerValue(verifyRe(), header)
	if !ok {
		var err error
		if path, err = agentpkg.WriteBrief(agentpkg.SessionBriefName(st, session), brief); err != nil {
			return "dispatch-effort: relay brief file not written (" + err.Error() + "); the Bash-only " + st + " relay has no agents dispatch command to run"
		}
	}
	if wrapped, ok := assets.RelayPrompt(st, path, workdir, relayOverrides(e.run, codemode), verify, agentpkg.ParseOwned(header)); ok && wrapped != prompt {
		e.updated[promptField] = wrapped
		e.changed = true
	}
	return ""
}

// keepPiAgent restores a retyped relay wrapper's brief, then adds `Runner: pi` to a Pi type's brief retyped to claude.
func (e *effortPlan) keepPiAgent(in *core.Input, fixType, promptField, task string) string {
	st := in.Nested("tool_input", "subagent_type")
	if raw := in.Nested("tool_input", "prompt"); fixType != "" && promptField == "prompt" && strings.HasPrefix(raw, assets.RelayPromptMarker) && task != raw {
		e.updated[promptField] = task
	}
	piType := agentid.AgentOfType(st) == agentid.Pi || staleTypeTarget(st) != ""
	if fixType != agentid.Claude || !piType || promptField != "prompt" || agentLineRe().MatchString(briefHeader(task)) {
		return task
	}
	task = "Runner: " + agentid.Pi + "\n" + task
	e.updated[promptField] = task
	e.systemMessage = strings.TrimSpace(e.systemMessage + " Added `Runner: pi` to the brief so the claude leaf runs on the Pi runner.")
	return task
}

// relayRewritten is true when this hook replaced the prompt with the relay wrapper, which applies in place in any mode.
func (e *effortPlan) relayRewritten(in *core.Input, promptField string) bool {
	wrapped, _ := e.updated[promptField].(string)
	return strings.HasPrefix(wrapped, assets.RelayPromptMarker) && wrapped != in.Nested("tool_input", "prompt")
}

func (e *effortPlan) retyped(st string) bool {
	got, _ := e.updated["subagent_type"].(string)
	return got != st
}

// effortFixType is the type to retype to: a stale name's, code mode's, or confident Open-Jev's; "" for none.
func effortFixType(ctx context.Context, in *core.Input) string {
	st, prompt := in.Nested("tool_input", "subagent_type"), relayBrief(in.Nested("tool_input", "prompt"), in.SessionID)
	if to := staleTypeTarget(st); to != "" { // a bare "pi" is the coworker type now
		return cmp.Or(codemodeTarget(to, prompt), to)
	}
	if to := codemodeTarget(st, prompt); to != "" {
		return to
	}
	if st == "" && !explicitModel(in) && !agentLineRe().MatchString(briefHeader(prompt)) {
		if to := agentid.SubagentType(readyHookAgent(hookAgent(prompt))); to != "" && slices.Contains(dispatchTypes(), to) {
			return to
		}
	}
	return ""
}

func spawnTask(in *core.Input) (field, task string) {
	if task = in.Nested("tool_input", "prompt"); task != "" {
		return "prompt", task
	}
	return "description", in.Nested("tool_input", "description")
}

type effortPlan struct {
	run           *dispatchRun
	updated       map[string]any
	note          string
	systemMessage string
	changed       bool
	mode          spawnMode
}

// recall appends the memory-recall block to the prompt, or returns it as a note; the mod's query skips it (it stamps).
func (e *effortPlan) recall(ctx context.Context, in *core.Input, promptField, task string, asNote bool) string {
	if wrapped, _ := e.updated[promptField].(string); e.mode == modeQuery || agentpkg.IsReviewBrief(task) || strings.HasPrefix(wrapped, assets.RelayPromptMarker) {
		return "" // a resent relay wrapper already has its recall in the brief file
	}
	suffix, note := briefRecall(ctx, in.SessionID, task, asNote)
	if suffix != "" {
		e.updated[promptField] = task + suffix
		e.changed = true
	}
	return note
}

// guidance appends dense <system-guidance> to in-context spawns (or returns a context note in deferred mode).
func (e *effortPlan) guidance(ctx context.Context, in *core.Input, promptField, task string) string {
	wrapped, _ := e.updated[promptField].(string)
	if e.mode == modeQuery || externalTypes[in.Nested("tool_input", "subagent_type")] ||
		strings.HasPrefix(wrapped, assets.RelayPromptMarker) {
		return "" // relay wrappers get <system-guidance> via agents dispatch startGuidance
	}
	block := guidanceLookup(ctx, paths.ConfigDir(), in.CWD, task)
	if block == "" {
		return ""
	}
	if e.mode == modeDeferred || in.Nested("permission_mode") == "auto" {
		return "system-guidance for this dispatch:" + block
	}
	base := wrapped
	if base == "" {
		base = task
	}
	e.updated[promptField] = base + block
	e.changed = true
	return ""
}

type guidanceKey struct{}

type guidancePrefetch struct {
	cfg, cwd, task string
	block          string
	done           chan struct{} // closed once block is set, so every lookup reads the same value
}

// prefetchGuidance starts the read-only guidance lookup alongside recall so both overlap sessionCap.
func prefetchGuidance(ctx context.Context, in *core.Input) context.Context {
	if !core.SpawnTools[in.ToolName] || externalTypes[in.Nested("tool_input", "subagent_type")] {
		return ctx
	}
	_, task := spawnTask(in)
	if strings.HasPrefix(task, assets.RelayPromptMarker) {
		return ctx
	}
	p := &guidancePrefetch{cfg: paths.ConfigDir(), cwd: in.CWD, task: task, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		if b, err := instruction.GuidanceBlock(p.cfg, p.cwd, p.task); err == nil {
			p.block = b
		}
	}()
	return context.WithValue(ctx, guidanceKey{}, p)
}

func guidanceLookup(ctx context.Context, cfg, cwd, task string) string {
	if p, ok := ctx.Value(guidanceKey{}).(*guidancePrefetch); ok && p.cfg == cfg && p.cwd == cwd && p.task == task {
		t := time.NewTimer(250 * time.Millisecond)
		defer t.Stop()
		select {
		case <-p.done:
			return p.block
		case <-t.C:
			return ""
		}
	}
	return boundedGuidance(cfg, cwd, task)
}

// boundedGuidance builds the guidance block within 250ms so a large directory walk never stalls a spawn.
func boundedGuidance(cfg, cwd, task string) string {
	ch := make(chan string, 1)
	go func() {
		b, err := instruction.GuidanceBlock(cfg, cwd, task)
		if err != nil {
			b = ""
		}
		ch <- b
	}()
	select {
	case b := <-ch:
		return b
	case <-time.After(250 * time.Millisecond):
		return ""
	}
}

type recallKey struct{}

type recallPrefetch struct {
	task string
	done chan struct{}
	text string
}

// prefetchRecall starts the read-only recall search for a spawn's task so it overlaps the cap check.
func prefetchRecall(ctx context.Context, in *core.Input) context.Context {
	if !core.SpawnTools[in.ToolName] {
		return ctx
	}
	_, task := spawnTask(in)
	if agentpkg.IsReviewBrief(task) {
		return ctx
	}
	p := &recallPrefetch{task: task, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		p.text, _ = memory.AgentRecall(ctx, in.SessionID, task)
	}()
	return context.WithValue(ctx, recallKey{}, p)
}

// waitRecall joins the prefetch so no recall-index write outlives the hook's return.
func waitRecall(ctx context.Context) {
	if p, ok := ctx.Value(recallKey{}).(*recallPrefetch); ok {
		<-p.done
	}
}

func recallSearch(ctx context.Context, session, task string) string {
	if p, ok := ctx.Value(recallKey{}).(*recallPrefetch); ok && p.task == task {
		<-p.done
		return p.text
	}
	text, _ := memory.AgentRecall(ctx, session, task)
	return text
}

// briefRecall is a dispatch's memory-recall block, as text to append to its brief or, with asNote, a context note.
func briefRecall(ctx context.Context, session, task string, asNote bool) (suffix, note string) {
	recallBlock := recallSearch(ctx, session, task)
	if recallBlock == "" {
		return "", ""
	}
	if !asNote {
		memory.LogBriefRecall(session, recallBlock)
		return recallBlock, ""
	}
	if recallBlock = freshPointers(session, recallBlock); recallBlock == "" {
		return "", ""
	}
	memory.LogBriefRecall(session, recallBlock)
	return "", "memory-recall for this dispatch (paste into the brief if relevant):" + recallBlock
}

// freshPointers drops pointer lines already noted this session and records the rest; "" when none are new.
func freshPointers(session, block string) string {
	if session == "" {
		return block
	}
	prev, _ := os.ReadFile(core.SeenFile("memory/dispatch-recall-seen", session))
	seen := strings.Split(string(prev), "\n")
	var out, shown []string
	fresh := false
	for l := range strings.SplitSeq(block, "\n") {
		if ptr, ok := strings.CutPrefix(l, "- "); ok {
			key, _, _ := strings.Cut(ptr, " ")
			if key != "" && slices.Contains(seen, key) || memory.HasSeenID(session, key) {
				continue
			}
			if first, _ := core.SeenAdd("memory/dispatch-recall-seen", session, key); !first {
				continue
			}
			seen, shown = append(seen, key), append(shown, key)
			fresh = true
		}
		out = append(out, l)
	}
	if !fresh {
		return ""
	}
	memory.MarkSeenPointers(session, shown) // main now holds these pointers; its prompt recall must not repeat them
	return strings.Join(out, "\n")
}

// label prefixes the description with the run's model, on every brief: only the description changes.
func (e *effortPlan) label(ctx context.Context, task string) {
	changed, note := applyLabel(ctx, e.run, e.updated, task)
	e.changed = changed || e.changed
	e.fix(note)
}

// fix adds one note line per fix; every fix of a call rides the same updatedInput, so auto mode resends once.
func (e *effortPlan) fix(note string) {
	if note != "" {
		e.note = strings.TrimSpace(e.note + "\n" + note)
	}
}

func (e *effortPlan) result() core.Result {
	switch {
	case e.changed:
		return core.Result{UpdatedInput: e.updated, Context: e.note, SystemMessage: e.systemMessage}
	case e.note != "":
		return core.Result{Context: e.note, SystemMessage: e.systemMessage}
	}
	return core.Result{}
}
