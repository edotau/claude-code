// The dispatch group's PreToolUse runner: cap → pin → claim on one Agent/Task/Workflow spawn, so a blocked
// dispatch claims nothing; the post-side runners (Release, Stop) follow Effort below.
package dispatchhook

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/transcript"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/hooks/docs"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/inflight"
	"github.com/edotau/claude-code/internal/routing/router"
)

// agentCallRe finds `agent(` call sites in a Workflow script.
var agentCallRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`(?:^|[^\w$.])agent\s*\(`) })

// lowerFirst lowercases desc's first letter unless its first word looks like an acronym or identifier.
func lowerFirst(desc string) string {
	word := strings.TrimRight(strings.Fields(desc + " x")[0], ".,:;!?")
	if strings.ContainsAny(word, "._/`0123456789") {
		return desc
	}
	r := []rune(desc)
	i := 0
	for i < len(r) && unicode.IsSpace(r[i]) {
		i++
	}
	if i >= len(r) || !unicode.IsUpper(r[i]) || (i+1 < len(r) && unicode.IsUpper(r[i+1])) {
		return desc
	}
	r[i] = unicode.ToLower(r[i])
	return string(r)
}

// Effort: the pin step, then the claim (never a refusal) (a Workflow claims one slot per agent() site).
func Effort(in *core.Input) core.Result {
	if !core.SpawnTools[in.ToolName] && in.ToolName != "Workflow" {
		return core.Result{}
	}
	ctx := prefetchGuidance(prefetchRecall(context.Background(), in), in) // both overlap sessionCap and PrefetchPlan
	defer waitRecall(ctx)
	owner := inflight.SessionOwner()
	if owner == 0 {
		return agentEffortResult(ctx, in) // an unidentifiable owner claims nothing: fail open
	}
	claimIn := claimInput(in)
	plan := docs.PrefetchPlan(claimIn) // read-only, so it overlaps the recall; the claim write stays after the cap check
	account, lim := sessionCap(ctx)
	claim := inflight.Claim{Owner: owner, ID: in.Nested("tool_use_id"), Account: account, N: 1, Transcript: in.TranscriptPath}
	res := agentEffortResult(ctx, in)
	if res.Decision == core.Block || claim.ID == "" { // no tool_use_id: no release could match the claim, so make none
		return res
	}
	if in.ToolName == "Workflow" {
		claim.N = min(max(workflowLeaves(in, res), 1), lim.For(account), lim.Total)
	}
	inflight.TryClaim(claim, lim) // the slot is recorded for display; a spawn over the cap is never refused
	return core.WithStderr(res, docs.ClaimPlanTask(claimIn, claim.ID, plan))
}

// claimInput is in, with a resent relay wrapper's prompt swapped for its brief so the claim sees `Task:`.
func claimInput(in *core.Input) *core.Input {
	prompt := in.Nested("tool_input", "prompt")
	if brief := relayBrief(prompt, in.SessionID); brief != prompt {
		return in.WithToolField("prompt", brief)
	}
	return in
}

// sessionCap reads billing account and limits on two goroutines after warming the shared provider registry once.
func sessionCap(ctx context.Context) (string, inflight.Limits) {
	warmProviders()
	var account string
	done := make(chan struct{})
	go func() {
		defer close(done)
		account = router.SessionAccountContext(ctx)
	}()
	lim := router.CurrentLimits()
	<-done
	return account, lim
}

// workflowLeaves counts agent() call sites in the script the Workflow runs: the pin step's rewrite, else the original.
func workflowLeaves(in *core.Input, res core.Result) int {
	script, _ := res.UpdatedInput["script"].(string)
	if script == "" {
		script = in.Nested("tool_input", "script")
	}
	if script == "" {
		if path := in.Nested("tool_input", "scriptPath"); path != "" {
			if data, err := os.ReadFile(path); err == nil {
				script = string(data)
			}
		}
	}
	return len(agentCallRe().FindAllStringIndex(script, -1))
}

// Release side of the cap: PostToolUseFailure, PostToolUse(Workflow), SubagentStop retire the dispatch-effort markers.

// Release retires the exact tool_use_id a spawn or Workflow claimed; a blocked dispatch wrote none, so it is a no-op.
func Release(in *core.Input) core.Result {
	res := core.Result{Context: reportFailedJobs(in)}
	if id := in.Nested("tool_use_id"); id != "" {
		if owner := inflight.SessionOwner(); owner != 0 {
			inflight.Release(owner, id)
			if core.SpawnTools[in.ToolName] { // only a spawn claims a plan task; a failed one never reaches SubagentStop
				res = core.WithStderr(res, docs.ClearPlanClaim(in.CWD, id))
			}
		}
	}
	return res
}

// reapLeaf kills the stopping leaf's leftover background shells; a seam for tests.
var reapLeaf = reapLeafBackground

// Stop retires the stopping agent's claim by agent id (first stop retires; a second is a no-op).
func Stop(in *core.Input) core.Result {
	id := in.SubagentID()
	if id == "" {
		return core.Result{}
	}
	ownerCh := make(chan int, 1)
	go func() { ownerCh <- inflight.SessionOwner() }()
	lr := readLeaf(in.AgentTranscriptPath, leafWants(in), in.CWD)
	note := leafGate(in, id, lr)
	owner := <-ownerCh
	if owner == 0 { // the receipt step needs no owner; only the claim retire does
		return note
	}
	var dirs []string
	if in.AgentTranscriptPath != "" {
		dirs = append(dirs, filepath.Dir(in.AgentTranscriptPath))
	}
	if sub := inflight.SubagentDir(in.TranscriptPath); sub != "" && !slices.Contains(dirs, sub) {
		dirs = append(dirs, sub)
	}
	clearErr := docs.ClearStoppedClaim(in, dirs, id) // before the retire: it reads the same meta.json
	for _, d := range dirs {
		inflight.RetireAgent(owner, d, id)
	}
	reapLeaf(in, lr)                                                           // last: a reap that outruns the host timeout must not strand the claim and the slot
	note.Context = core.JoinContext(note.Context, docs.AutofillOnHandback(in)) // the claim and slot are free now
	return core.WithStderr(note, clearErr)
}

// The leaf-stop gate: no stop while its dispatch runs; an external-agent leaf needs a ran-on line in a tool result.

// leafStopMaxWait keeps a hung dispatch or a fresh sibling from trapping a leaf.
const leafStopMaxWait = 2 * time.Hour

// loadDispatch reads state/dispatch/<id>.json by its exact id (LoadRecord also takes a prefix); tests replace it.
var loadDispatch = func(id string) (agent.Record, error) {
	r, err := agent.LoadRecord(id)
	if err == nil && r.ID != id {
		err = fmt.Errorf("dispatch %q: no exact match", id)
	}
	return r, err
}

// leafWant selects what one pass over a leaf transcript collects.
type leafWant struct {
	ids, brief, files bool
	session           string // the dispatching session: a relay brief file must be its own
}

// leafWants is what the stop gates and the reaper read from the stopping leaf's transcript.
func leafWants(in *core.Input) leafWant {
	return leafWant{ids: in.Agent() == core.AgentClaude, brief: true, files: true, session: in.SessionID}
}

// leafRead is one pass over a leaf transcript: its dispatch ids, brief scan and background output files.
type leafRead struct {
	ids, files []string
	recs       []agent.Record // ids' readable records, loaded once by leafGate and shared by its gates
	scan       leafScan
	openErr    error     // the transcript could not be opened
	scanErr    error     // reading stopped early: scan is partial and files are dropped
	until      time.Time // Handback's deadline for waiting on a running job; zero never waits
}

// readLeaf reads the transcript once; an empty path reads nothing and reports an open error.
func readLeaf(path string, w leafWant, cwd ...string) (r leafRead) {
	r.scan.session = w.session
	if len(cwd) > 0 {
		r.scan.cwd = cwd[0]
	}
	if path == "" {
		r.openErr = os.ErrNotExist
		return r
	}
	f, err := os.Open(path)
	if err != nil {
		r.openErr = err
		return r
	}
	defer f.Close()
	seenFiles := map[string]bool{}
	r.scanErr = textutil.EachLineErr(f, func(b []byte) { r.readLine(w, seenFiles, b) })
	if r.scanErr != nil {
		r.files = nil // an unreadable transcript reaps nothing
	}
	if w.ids {
		for _, p := range r.scan.bgAsks {
			r.scan.addIDs(readEnds(p, savedResultCap))
		}
		r.ids = r.scan.ids
	}
	return r
}

func (r *leafRead) readLine(w leafWant, seenFiles map[string]bool, b []byte) {
	if w.files && bytes.Contains(b, bgOutputKey) {
		r.files = appendOutputFiles(r.files, seenFiles, b)
	}
	if w.brief || w.ids && (bytes.Contains(b, toolUseKey) || bytes.Contains(b, toolResultKey)) {
		r.scan.addLine(b)
	}
}

// leafGate notes a dispatch the stopping leaf started that is still alive and fixes a missing ran-on line; no block.
func leafGate(in *core.Input, agentID string, lr leafRead) core.Result {
	if in.Agent() != core.AgentClaude || in.AgentTranscriptPath == "" || lr.openErr != nil {
		return core.Result{}
	}
	lr.recs = loadRecords(lr.ids)
	expired := liveDispatchVerdict(in, &lr, agentID)
	return mergeGate(expired, ranOnVerdict(in, agentID, &lr))
}

// mergeGate joins the dispatch note and the receipt verdict; the receipt's attached message wins.
func mergeGate(expired, res core.Result) core.Result {
	if expired.SystemMessage == "" || (res.UpdatedInput != nil && expired.UpdatedInput != nil) {
		return res
	}
	if res.SystemMessage != "" {
		expired.SystemMessage = res.SystemMessage + "; " + expired.SystemMessage
	}
	if res.UpdatedInput != nil {
		expired.UpdatedInput = res.UpdatedInput
	}
	return expired
}

// loadRecords is the readable dispatch records of ids, in dispatch order: the one selection both gates share.
func loadRecords(ids []string) []agent.Record {
	var recs []agent.Record
	for _, id := range ids {
		if rec, err := loadDispatch(id); err == nil {
			recs = append(recs, rec)
		}
	}
	return recs
}

// liveDispatchVerdict waits on each live dispatch, updating lr.recs; one still running becomes a note, never a hold.
func liveDispatchVerdict(in *core.Input, lr *leafRead, agentID string) (expired core.Result) {
	recs, waited := slices.Clone(lr.recs), map[int]bool{}
	for i, rec := range recs {
		if !jobRunning(rec) {
			continue
		}
		rec, err := awaitDispatch(rec, lr.until)
		if err != nil {
			continue
		}
		recs[i] = rec
		if !jobRunning(rec) {
			waited[i] = true
			continue
		}
		if expired.SystemMessage == "" {
			expired = leafStopVerdict(agentID, rec)
		}
	}
	lr.recs = recs
	if len(waited) > 0 { // only then are the receipts used: building them reads every job's log
		if ended := endedReceipts(recs, waited); len(ended) > 0 {
			expired = attachAll(in, ended) // a finished job's answer outranks a still-running note
		}
	}
	return expired
}

// endedReceipts is every finished record's receipt in dispatch order, so an earlier finished job is not dropped.
func endedReceipts(recs []agent.Record, waited map[int]bool) []receipt {
	var ended []receipt
	for i, rec := range recs {
		switch {
		case jobRunning(rec):
		case waited[i]:
			ended = append(ended, endedNote(rec, "ended while the hand-back waited", ""))
		default:
			ended = append(ended, endedNote(rec, "finished before the hand-back", ""))
		}
	}
	return ended
}

// jobRunning is a live dispatch whose pid still belongs to it.
func jobRunning(rec agent.Record) bool { return rec.Alive() && !pidReused(rec) }

// Handback's wait seams: the poll interval and the budget, its spec's less two HookMargins for the read and render.
var (
	handbackPoll = 25 * time.Millisecond
	handbackWait = func() time.Duration { s, _ := core.SpecOf("dispatch-handback"); return s.Budget - 2*core.HookMargin }()
)

// awaitDispatch re-reads a running rec until it ends or until passes; an unreadable record returns the error.
func awaitDispatch(rec agent.Record, until time.Time) (agent.Record, error) {
	for jobRunning(rec) && time.Since(rec.Time) < leafStopMaxWait && time.Now().Add(handbackPoll).Before(until) {
		time.Sleep(handbackPoll)
		next, err := loadDispatch(rec.ID)
		if err != nil {
			return rec, err
		}
		rec = next
	}
	return rec, nil
}

// pidReused is true when rec.PID now runs a process that started after the dispatch did; no recorded start is unknown.
func pidReused(rec agent.Record) bool {
	if rec.PIDStart == "" || rec.PID <= 0 {
		return false
	}
	got, err := proc.StartTime(rec.PID)
	return err == nil && got != rec.PIDStart
}

// leafStopVerdict is the visible note a stop carries while the leaf's dispatch still runs.
func leafStopVerdict(agentID string, rec agent.Record) core.Result {
	return core.Result{SystemMessage: fmt.Sprintf("leaf %s stopped with dispatch %s still running", agentID, rec.ID)}
}

// ranOnPattern matches the `ask: ran on <agent> · ` stderr line or the json "ran_on" field; docs quoting it never.
var ranOnPattern = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`ask: ran on [\w.-]+(?: via [\w.-]+)? · |"ran_on":\s*"ran on [\w.-]+(?: via [\w.-]+)? · `)
})

// ownIDRe matches a whole line naming an ask's own job: the `--background` launch line, the exit line, a bare id.
var ownIDRe = sync.OnceValue(func() *regexp.Regexp {
	const id = `(\d{8}T\d{6}\.\d{3}-[A-Za-z0-9._-]+)`
	return regexp.MustCompile(`^(?:job ` + id + ` started|ask: dispatch ` + id + `|` + id + `$)`)
})

// ansiRe matches a terminal colour or cursor sequence.
var ansiRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`) })

// ownIDs is the ids an ask's output prints of its own job: on its head line and its exit line, never in the answer.
func ownIDs(text string) []string {
	var lines []string
	for l := range strings.SplitSeq(ansiRe().ReplaceAllString(text, ""), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	var ids []string
	if i := slices.IndexFunc(lines, func(l string) bool { return !noteLineRe().MatchString(l) }); i >= 0 {
		id := headID(lines[i])
		if j := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, `{"schema":`) }); id == "" && j >= 0 {
			id = headID(lines[j]) // the envelope follows harness stderr lines such as `copilot: GitHub account …`
		}
		ids = append(ids, id)
	}
	return append(ids, exitID(lines))
}

// noteLineRe is a harness stderr note (`ask: `, `preflight: note: `, `codemode: off …`) printed before the launch line.
var noteLineRe = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-z][a-z0-9._-]*: `) })

// headID is the id on an ask's first output line: the `job <id> started` launch line or the json envelope's own id.
func headID(line string) string {
	if m := ownIDRe().FindStringSubmatch(line); m != nil {
		return cmp.Or(m[1], m[2], m[3])
	}
	var env struct {
		ID         string `json:"id"`
		DispatchID string `json:"dispatch_id"`
	}
	if !strings.HasPrefix(line, "{") || json.Unmarshal([]byte(line), &env) != nil {
		return ""
	}
	if env.DispatchID != "" {
		env.ID = env.DispatchID
	}
	if m := ownIDRe().FindStringSubmatch(env.ID); m != nil {
		return m[3]
	}
	return ""
}

// exitFooters start the lines an ask prints after its `ask: dispatch <id>` line.
var exitFooters = []string{"ask: ", "observed: ", "report: ", "session: ", "resume: ", "claude-code: ", "[exited with code "}

// exitID is the last `ask: dispatch <id>` line past trailing footer lines (incl. a background `[exited…]`).
func exitID(lines []string) string {
	failure := -1 // the last `claude-code: ` line: what follows it is that error's detail
	for i, l := range lines {
		if strings.HasPrefix(l, "claude-code: ") {
			failure = i
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		l := lines[i]
		if i > 0 && lines[i-1] == "ask: dispatch" {
			l, i = lines[i-1]+" "+l, i-1
		}
		if m := ownIDRe().FindStringSubmatch(l); m != nil && m[2] != "" {
			return m[2]
		}
		if !slices.ContainsFunc(exitFooters, func(p string) bool { return strings.HasPrefix(l, p) }) &&
			(failure < 0 || i < failure) {
			return ""
		}
	}
	return ""
}

// toolUseKey and toolResultKey prefilter the lines an ids-only read parses; an escaped quote in prose never matches.
var (
	toolUseKey, toolResultKey = []byte(`"tool_use"`), []byte(`"tool_result"`)
	bashToolKey, userTypeKey  = []byte(`"Bash"`), []byte(`"user"`)
	handedBackKey             = []byte(handedBackMark)
	relayBlockKey             = []byte(relayBlockMark)
	handbackToolKey           = []byte(`"SubagentHandback"`)
	bgOutputKey               = []byte("Output is being written to: /")
)

// askLaunchWindow is how long after a leaf's ask call its dispatch record may start; a later one is another job.
const askLaunchWindow = 2 * time.Minute

// handedBackMark is SubagentHandback's success result: the run is over, so a later stop block cannot reopen it.
const handedBackMark = "Report delivered to your caller"

// didNotRunRe matches the lines an ask prints when no agent ran: its `did not run` line or a pre-run refusal.
var didNotRunRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?m)^(?:ask: did not run |claude-code: ask: )`)
})

// leafScan is what the gates read from a leaf transcript: ask calls and their results, the hand-back, prior blocks.
type leafScan struct {
	cwd, session      string
	brief             string // the leaf's first user message
	pendingAsks       map[string]time.Time
	seenBrief         bool
	asks              []askCall // the non-denied launching calls: time and command, to tie a polled record to its ask
	askCmds           map[string]string
	askTimes          []time.Time     // when each launching (ask|dispatch) call was made, to find its dispatch record
	askCalls          map[string]bool // tool_use ids of Bash calls that ran an ask, dispatch or result
	reviewCalls       map[string]bool // tool_use ids of `<agent> review` calls: a receipt only, never a job to wait on
	ids               []string        // dispatch ids those calls' own results printed, in order: the leaf's jobs
	ranOn, handedBack bool
	handbacks         map[string]bool // SubagentHandback tool_use ids
	blocked           map[string]bool // ids of hand-backs refused with relayBlockMark: the retry count, each id once even if replayed
	askFailed         bool            // an ask call's result says no agent ran
	resumed           bool
	bgAsks            []string
	polls             map[string]pollCall // tool_use id → each `agents result <id>` call
	reported          []string            // ids already known at the last delivered hand-back
}

func (s *leafScan) hasTrackedCalls() bool {
	return len(s.pendingAsks)+len(s.askCalls)+len(s.reviewCalls)+len(s.polls) > 0
}

func (s *leafScan) wantsLine(b []byte) bool {
	if bytes.Contains(b, toolUseKey) && (bytes.Contains(b, bashToolKey) || bytes.Contains(b, handbackToolKey)) {
		return true
	}
	if bytes.Contains(b, toolResultKey) {
		return s.hasTrackedCalls() || bytes.Contains(b, handedBackKey) || bytes.Contains(b, relayBlockKey)
	}
	return (!s.seenBrief || s.handedBack) && bytes.Contains(b, userTypeKey)
}

// leafToolResult is one tool_result item of a user message.
type leafToolResult struct {
	Type      string          `json:"type"`
	ToolUseID string          `json:"tool_use_id"`
	IsError   bool            `json:"is_error"`
	Content   json.RawMessage `json:"content"`
}

// leafToolUse is one tool_use item of an assistant message; only a Bash command is read.
type leafToolUse struct {
	Type  string `json:"type"`
	ID    string `json:"id"`
	Name  string `json:"name"`
	Input struct {
		Command string `json:"command"`
	} `json:"input"`
}

// addLine reads one transcript line: the brief, tool calls and results, hook blocks; assistant text never counts.
func (s *leafScan) addLine(b []byte) {
	if !s.wantsLine(b) {
		return
	}
	var m struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Message   struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(b, &m) != nil {
		return
	}
	switch {
	case m.Type == "assistant":
		s.addCalls(m.Message.Content, m.Timestamp)
	case m.Type != "user":
	case !s.seenBrief && !bytes.Contains(b, toolResultKey): // the first user message is the brief
		s.seenBrief = true
		s.brief = relayBrief(transcript.ContentText(m.Message.Content), s.session)
	default:
		s.addResults(m.Message.Content)
	}
}

func (s *leafScan) addBgAsk(text string) {
	for _, m := range bgOutputPattern().FindAllStringSubmatch(text, -1) {
		if !slices.Contains(s.bgAsks, m[1]) {
			s.bgAsks = append(s.bgAsks, m[1])
		}
	}
}

// addIDs adds the not yet seen dispatch ids an ask's output prints of its own job.
func (s *leafScan) addIDs(text string) {
	for _, id := range ownIDs(text) {
		if id != "" && !slices.Contains(s.ids, id) {
			s.ids = append(s.ids, id)
		}
	}
}

// askOutputRan reads each background ask's output for a receipt or a did-not-run line.
func askOutputRan(paths []string) (ran, failed bool) {
	for _, p := range paths {
		text := readEnds(p, savedResultCap)
		ok := ranOnPattern().MatchString(text) && boundReceipt(text)
		ran = ran || ok
		failed = failed || !ok && didNotRunRe().MatchString(text)
	}
	return ran, failed
}

// noteHandbackCall keeps a SubagentHandback call's tool-use id, to count its refusals.
func (s *leafScan) noteHandbackCall(it leafToolUse) {
	if it.Type != "tool_use" || it.Name != "SubagentHandback" || it.ID == "" {
		return
	}
	if s.handbacks == nil {
		s.handbacks = map[string]bool{}
	}
	s.handbacks[it.ID] = true
}

// addCalls records the ids (and time, when known) of the Bash calls in an assistant message that run an ask or result.
func (s *leafScan) addCalls(content json.RawMessage, at time.Time) {
	var items []leafToolUse
	if json.Unmarshal(content, &items) != nil {
		return
	}
	for _, it := range items {
		s.noteHandbackCall(it)
		if it.Type != "tool_use" || it.Name != "Bash" {
			continue
		}
		calls := relayCommands(it.Input.Command)
		if it.ID != "" && slices.ContainsFunc(calls, reviewVerb) {
			if s.reviewCalls == nil {
				s.reviewCalls = map[string]bool{}
			}
			s.reviewCalls[it.ID] = true
		}
		calls = slices.DeleteFunc(calls, func(words []string) bool { return askVerb(words) == "" })
		if len(calls) == 0 {
			if job, _, ok := verbJob(it.Input.Command, "wait"); ok && it.ID != "" {
				s.addPoll(it.ID, job, false)
			}
			continue
		}
		if it.ID == "" {
			continue
		}
		s.recordAsk(it, calls, at)
	}
}

// addResults reads a user message's tool results, or a plain-text turn's Stop/SubagentStop hook feedback.
func (s *leafScan) addResults(content json.RawMessage) {
	var items []leafToolResult
	if json.Unmarshal(content, &items) != nil {
		text := transcript.ContentText(content)
		if !strings.Contains(text, "hook feedback:") && s.handedBack {
			s.resumed = true
		}
		return
	}
	for _, it := range items {
		if it.Type == "tool_result" {
			s.scanResult(it)
		}
	}
}

// scanResult reads one tool result: an ask call's ran-on or did-not-run line, a delivered or denied hand-back.
func (s *leafScan) scanResult(it leafToolResult) {
	if !s.isTrackedResult(it.ToolUseID) {
		s.noteHandback(it)
		return
	}
	raw := transcript.ContentText(it.Content)
	text := resultText(raw)
	denied := it.IsError && hookDenyRe().MatchString(text)
	s.resolvePendingAsk(it.ToolUseID, denied)
	s.recordAskOutcome(it, raw, text, denied)
	s.recordPollOutcome(it.ToolUseID, text, !it.IsError)
	s.noteHandback(it)
}

func (s *leafScan) isTrackedResult(id string) bool {
	_, pending := s.pendingAsks[id]
	_, polled := s.polls[id]
	return pending || polled || s.askCalls[id] || s.reviewCalls[id]
}

func (s *leafScan) noteHandback(it leafToolResult) {
	// A PreToolUse deny is an is_error result "PreToolUse:<Tool> hook error: [...]: <reason>", so the mark comes through.
	if s.handbacks[it.ToolUseID] && it.IsError && bytes.Contains(it.Content, relayBlockKey) {
		if s.blocked == nil {
			s.blocked = map[string]bool{}
		}
		s.blocked[it.ToolUseID] = true
	}
	if !it.IsError && bytes.Contains(it.Content, handedBackKey) && strings.Contains(transcript.ContentText(it.Content), handedBackMark) {
		s.handedBack, s.reported = true, slices.Clone(s.ids)
	}
}

func (s *leafScan) resolvePendingAsk(id string, denied bool) {
	if at, ok := s.pendingAsks[id]; ok {
		if !denied {
			s.askTimes = append(s.askTimes, at)
			s.asks = append(s.asks, askCall{at, s.askCmds[id]})
		}
		delete(s.pendingAsks, id)
	}
}

func hasRanReceipt(text string) bool {
	return ranOnPattern().MatchString(text) && boundReceipt(text)
}

func (s *leafScan) recordAskOutcome(it leafToolResult, raw, text string, denied bool) {
	if s.askCalls[it.ToolUseID] && !it.IsError {
		s.addBgAsk(text)
		s.addIDs(strings.TrimPrefix(text, raw+"\n"))
		ran := hasRanReceipt(text)
		if ran {
			s.ranOn = true
		} else if didNotRunRe().MatchString(text) {
			s.askFailed = true
		}
		return
	}
	if !denied && (s.reviewCalls[it.ToolUseID] || s.askCalls[it.ToolUseID]) && hasRanReceipt(text) {
		s.ranOn = true
	}
}

func (s *leafScan) recordPollOutcome(id, text string, success bool) {
	p, ok := s.polls[id]
	if !ok {
		return
	}
	if m := bgOutputPattern().FindStringSubmatch(text); m != nil {
		p.bgFile = m[1]
	} else {
		p.done = true
		if success {
			s.addPollID(p.job)
		}
	}
	s.polls[id] = p
}

// savedResultRe matches a persisted tool result's "Full output saved to:" path; only a tool-results file is read.
var savedResultRe = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`(?m)^Output too large \([^)]*\)\. Full output saved to: (/\S*/tool-results/[^\s/]+)$`)
})

// savedResultCap bounds each end (head and tail) read from a persisted tool result.
const savedResultCap = 64 << 10

// resultText is a tool result's text; a persisted result (2 KB preview) gains the head and tail of its saved output.
func resultText(text string) string {
	m := savedResultRe().FindStringSubmatch(text)
	if m == nil {
		return text
	}
	saved := readEnds(m[1], savedResultCap)
	if saved == "" {
		return text
	}
	return text + "\n" + saved
}

// readEnds is the first and last n bytes of the file, all of it when it fits in 2n; "" when it cannot be read.
func readEnds(path string, n int64) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	size := fi.Size()
	if size <= 2*n {
		b, _ := io.ReadAll(io.NewSectionReader(f, 0, size))
		return string(b)
	}
	head, _ := io.ReadAll(io.NewSectionReader(f, 0, n))
	tail, _ := io.ReadAll(io.NewSectionReader(f, size-n, n))
	return string(head) + "\n" + string(tail)
}

// leafAgentType is the stopping leaf's type: the payload's agent_type, else the meta.json beside its transcript.
func leafAgentType(in *core.Input) string {
	if t := in.Nested("agent_type"); t != "" {
		return t
	}
	return leafMeta(in).AgentType
}

// leafMetaFile is the host's meta.json beside a leaf transcript.
type leafMetaFile struct {
	AgentType   string `json:"agentType"`
	Description string `json:"description"`
}

// leafMeta reads the leaf's meta.json; a missing or malformed file is empty.
func leafMeta(in *core.Input) (m leafMetaFile) {
	if b, err := os.ReadFile(strings.TrimSuffix(in.AgentTranscriptPath, ".jsonl") + ".meta.json"); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// leafLabel is the model prefix of the leaf's Agent description (`<model>: task`), "" when it has none.
func leafLabel(in *core.Input) string {
	model, _, ok := strings.Cut(leafMeta(in).Description, ": ")
	if !ok || model == "" || strings.ContainsAny(model, " \t") {
		return ""
	}
	return model
}

// externalTypes are the leaf types named for the external agent they request; the type is the request.
var externalTypes = func() map[string]bool {
	m := map[string]bool{}
	for _, n := range agentid.External() {
		m[agentid.SubagentType(n)] = true
	}
	m[agentid.Pi] = true // an in-flight leaf typed with the old bare "pi" still passes the relay gate
	return m
}()

// typeAgent is the roster agent an external leaf type runs: its own name for the old bare "pi" alias.
func typeAgent(st string) string { return cmp.Or(agentid.AgentOfType(st), st) }

// externalAgent reports name as an external roster agent: a CLI word or an Agent: line name, never a type.
func externalAgent(name string) bool { return slices.Contains(agentid.External(), name) }

// isRelay is a leaf of an external type (reachable through the type gate's fallback).
func isRelay(in *core.Input) bool { return externalTypes[leafAgentType(in)] }

// relayAgent is the external agent the leaf's type dispatches, else claude.
func relayAgent(in *core.Input) string {
	if st := leafAgentType(in); externalTypes[st] {
		return typeAgent(st)
	}
	return agentid.Claude
}

// labelAgent is true for an agent a dispatch label may name: claude or an external roster agent.
func labelAgent(name string) bool { return name == agentid.Claude || externalAgent(name) }

// ranOnVerdict fixes a gated leaf's missing ran-on line: it holds, attaches or notes, and never drops the report.
func ranOnVerdict(in *core.Input, agentID string, lr *leafRead) core.Result {
	if !isRelay(in) || lr.scanErr != nil {
		return core.Result{}
	}
	ran := lr.relayRan()
	switch {
	case ran && lr.scan.handedBack: // the delivered hand-back already carried any relay line
		return core.Result{}
	case ran: // a proven run still gets the relay line when its record contradicts the dispatch
		return withRelayLine(in, lr.recs, core.Result{})
	case lr.scan.askFailed: // the ask ran and refused or found no agent: the failure is the report, not a reason to re-ask
		return askFailedNote(in, lr, agentID)
	case lr.scan.resumed:
		return core.Result{SystemMessage: fmt.Sprintf("leaf %s: resumed after its hand-back; no new `ask: ran on` receipt this round", agentID)}
	case lr.scan.handedBack: // the delivered hand-back already carried the fix
		return core.Result{}
	}
	return receiptFix(in, lr)
}

// relayRan: a tool result or a background ask's output holds a bound receipt; a did-not-run output marks askFailed.
func (lr *leafRead) relayRan() bool {
	if lr.scan.ranOn {
		return true
	}
	ran, failed := askOutputRan(lr.scan.bgAsks)
	lr.scan.askFailed = lr.scan.askFailed || failed
	return ran
}

// askFailedNote notes an ask that ran no agent; before the hand-back, the relay line names the relay as what ran.
func askFailedNote(in *core.Input, lr *leafRead, agentID string) core.Result {
	note := fmt.Sprintf("leaf %s: its dispatch did not run an agent", agentID)
	if lr.scan.handedBack {
		return core.Result{SystemMessage: note}
	}
	return attach(in, relayLine(in, relayAskFailed, relayRun{})+"\n"+note, jobOut{})
}

// Handback runs the receipt and verify steps on SubagentHandback (it ends a background leaf before SubagentStop).
func Handback(in *core.Input) core.Result {
	id := in.SubagentID()
	if id == "" || in.ToolName != "SubagentHandback" {
		return core.Result{}
	}
	leaf := *in
	leaf.AgentTranscriptPath = leafTranscript(in, id)
	lr := readLeaf(leaf.AgentTranscriptPath, leafWants(&leaf), leaf.CWD)
	lr.until = time.Now().Add(handbackWait)
	res := leafGate(&leaf, id, lr)
	return withVerify(in, res, handbackVerify(&leaf, lr))
}

// The leaf-stop reaper: after a stop the gate lets through, kill the leaf's own leftover background shells.

// bgOutputPattern matches both background notices; Monitor results name no output path.
var bgOutputPattern = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`Command (?:running in background with ID: [A-Za-z0-9]+\.|was moved to the background \(ID: [A-Za-z0-9]+\)[^"]*?\.) Output is being written to: (/[^\s"]+?/tasks/[A-Za-z0-9]+\.output)\.`)
})

func boundReceipt(text string) bool {
	for _, id := range ownIDs(text) {
		if _, err := loadDispatch(id); err == nil {
			return true
		}
	}
	return false
}

func (s *leafScan) recordAsk(it leafToolUse, calls [][]string, at time.Time) {
	if s.askCalls == nil {
		s.askCalls = map[string]bool{}
	}
	s.askCalls[it.ID] = true
	if job, follow, ok := verbJob(it.Input.Command, "result"); ok {
		s.addPoll(it.ID, job, follow)
	}
	if slices.ContainsFunc(calls, func(words []string) bool { return askVerb(words) != "result" }) {
		if s.pendingAsks == nil {
			s.pendingAsks = map[string]time.Time{}
		}
		s.pendingAsks[it.ID] = at
		if s.askCmds == nil {
			s.askCmds = map[string]string{}
		}
		s.askCmds[it.ID] = it.Input.Command
	}
}

func (s *leafScan) addPoll(id, job string, follow bool) {
	if s.polls == nil {
		s.polls = map[string]pollCall{}
	}
	s.polls[id] = pollCall{job: job, follow: follow}
}

// askCall is one launching Bash call of the leaf: when it was made and its command text.
type askCall struct {
	at  time.Time
	cmd string
}

// addPollID binds a poll-named job that this session's record ties to one of the leaf's own asks.
func (s *leafScan) addPollID(job string) {
	rec, err := loadDispatch(job)
	if err != nil || slices.Contains(s.ids, job) || rec.Owner == 0 || rec.Owner != watchOwner() {
		return
	}
	if askBound(s.asks, s.brief, rec) {
		s.ids = append(s.ids, job)
	}
}

// askBound: rec was launched inside the launch window of one of asks and is tied to it by task text or leaf brief.
func askBound(asks []askCall, brief string, rec agent.Record) bool {
	return slices.ContainsFunc(asks, func(a askCall) bool {
		return !a.at.IsZero() && !rec.Time.Before(a.at) && rec.Time.Sub(a.at) < askLaunchWindow &&
			(askTied(a.cmd, rec) || briefTied(a.cmd, brief, rec))
	})
}

// briefTied: a relay passes its brief on unchanged, so it ties a `- < file` ask whose file is gone by hand-back.
func briefTied(cmd, brief string, rec agent.Record) bool {
	if want := withoutRecall(brief); want == "" || withoutRecall(rec.Request.Prompt) != want {
		return false
	}
	return slices.ContainsFunc(shell.Segments(cmd), func(seg string) bool {
		name, _ := askTask(seg)
		return name == rec.Agent
	})
}

// askTied: rec has the ask's agent and a prompt equal to its task, memory-recall block aside; no task ties nothing.
func askTied(cmd string, rec agent.Record) bool {
	for _, seg := range shell.Segments(cmd) {
		name, task := askTask(seg)
		if task != "" && name == rec.Agent && withoutRecall(rec.Request.Prompt) == task {
			return true
		}
	}
	return false
}

// askTask is the ask segment's agent and normalized task by ask's own grammar; "" task: stdin or none, nothing to tie.
func askTask(seg string) (name, task string) {
	seg = relayOutputMerge().ReplaceAllString(seg, "") // the relay's trailing 2>&1 is no part of the ask
	argv, file, err := relayInput(seg)                 // argv ends before a `< file` redirect, glued (`<file`) or spaced
	if err != nil {
		return "", ""
	}
	full := unwrapRelay(argv)
	words := agentCommand(full)
	if len(words) < 2 || askVerb(full) == "" {
		return "", ""
	}
	a, ok := ParseAskWords(words[2:])
	if !ok {
		return "", ""
	}
	name, task = a.Value("agent"), a.Prompt()
	if file != "" {
		b, _ := os.ReadFile(file)
		task = string(b)
	}
	return name, normalizeTask(task)
}

// relayBriefFile is the file and content behind a hook-written relay prompt, only if this session's hook wrote it.
func relayBriefFile(text, session string) (path, brief string, ok bool) {
	if !strings.HasPrefix(text, assets.RelayPromptMarker) {
		return "", "", false
	}
	for line := range strings.SplitSeq(text, "\n") {
		if _, file, err := relayInput(line); err == nil && file != "" {
			if b, ok := agent.ReadOwnBrief(file, session); ok {
				return file, b, true
			}
		}
	}
	return "", "", false
}

// relayBrief is the caller's brief behind a hook-written relay prompt; else text.
func relayBrief(text, session string) string {
	if _, b, ok := relayBriefFile(text, session); ok {
		return b
	}
	return text
}

func withoutRecall(prompt string) string {
	prompt = strings.TrimRight(agent.WithoutReviewLoop(prompt), "\n") // ask appends the rule after the recall block
	prompt = docs.StripGuidance(prompt)
	// Match AgentRecall's suffix, not a marker mentioned in the task.
	legacy := strings.ReplaceAll(assets.MemoryRecallFooter(), "memory search --id", "memory show") // pre-2026-11-25 records
	if strings.HasSuffix(prompt, assets.MemoryRecallFooter()) || strings.HasSuffix(prompt, legacy) {
		if i := strings.LastIndex(prompt, "\n\n<memory-recall>\n- "); i >= 0 {
			prompt = prompt[:i]
		}
	}
	return normalizeTask(prompt)
}

func normalizeTask(s string) string { return strings.Join(strings.Fields(s), " ") }

var hookDenyRe = sync.OnceValue(func() *regexp.Regexp {
	// Anchored at the result's start: a denial of this very call, not a nested line a command printed.
	return regexp.MustCompile(`(?i)^\s*(?:PreToolUse[^\n]*(?:hook error|denied|blocked)|[^\n]{0,200}"permissionDecision"\s*:\s*"deny")`)
})
