package ask

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/hooks/dispatchhook"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/served"
)

const (
	chainModel   = "gpt-6-astra"
	chainServed  = "databricks-" + chainModel
	chainAnswer  = `{"status":"DONE","summary":"reviewed the diff","unfixed":[],"tests":"judged","method":"solo","changes":[],"subtree_index":[]}`
	chainBriefIn = "Objective: review the diff for regressions\nScope: internal/x.go\n"
)

// chainFixture is the arm fixture with every tier on astra and a fake codex answering chainAnswer.
func chainFixture(t *testing.T) {
	t.Helper()
	armRateFixture(t, nil, nil)
	row := func(name string) string {
		return `"` + name + `":{"preset":"databricks","host":"https://` + name + `.cloud.databricks.com",` +
			`"auth":{"type":"key","env":"` + strings.ToUpper(name) + `_WS_TOKEN"},` +
			`"models":{"haiku":"` + chainModel + `","sonnet":"` + chainModel + `","opus":"` + chainModel + `"}}`
	}
	gh := `"github":{"personal":{"protocol":"openai","base_url":"https://api.githubcopilot.com","login":"octo",` +
		`"auth":{"type":"cli","login":"copilot"},"models":{"sonnet":"auto"}}}`
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{`+row("dev")+`,`+row("qa")+`},`+gh+`}}`)
	for _, name := range []string{"dev", "qa"} {
		if err := served.Save(served.Served{Profile: name, FetchedAt: time.Now(), Models: []served.ServedModel{{ID: chainServed, Ready: "READY"}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := providers.SetOpencodeMenu([]providers.OpencodeModel{{ID: chainModel, Label: "GPT-6 Astra", Responses: true}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(paths.ConfigDir(), "arm-codex-answer"), []byte("echo '"+chainAnswer+"'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := assets.RenderPrompts()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Path != "agents/codex.md" { // the hook reads the type's baked route from this file
			continue
		}
		dst := filepath.Join(paths.ConfigDir(), f.Path)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, []byte(f.Body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// relayCarrier is the Haiku model the relay itself runs on; no reported field may name it.
const relayCarrier = "claude-haiku-4-5"

// relayTranscript is a codex relay's transcript: its prompt and one Bash call and result per [command, result] pair.
func relayTranscript(t *testing.T, prompt string, calls ...[2]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "subagents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := func(v any) string { b, _ := json.Marshal(v); return string(b) + "\n" }
	var body strings.Builder
	body.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"content": prompt}}))
	for i, c := range calls {
		id := "toolu_" + strconv.Itoa(i+1)
		body.WriteString(line(map[string]any{"type": "assistant", "message": map[string]any{"model": relayCarrier, "content": []map[string]any{
			{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": c[0]}}}}}))
		body.WriteString(line(map[string]any{"type": "user", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": id, "content": c[1]}}}}))
	}
	tx := filepath.Join(dir, "agent-a1.jsonl")
	if err := os.WriteFile(tx, []byte(body.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent-a1.meta.json"), []byte(`{"agentType":"codex"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return tx
}

// relayHandback runs the hand-back hook, in cwd, on a relay whose transcript is tx.
func relayHandback(t *testing.T, tx, cwd, message string) core.Result {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "SubagentHandback", "agent_id": "a1", "session_id": "s1",
		"agent_transcript_path": tx, "cwd": cwd, "tool_input": map[string]any{"message": message}})
	return dispatchhook.Handback(core.ParseInput(strings.NewReader(string(payload))))
}

// chainHop is one dispatch step's outputs: the rewritten prompt and label, the ask line and its parsed words.
type chainHop struct {
	prompt, desc, askLine, briefPath string
	args                             []string
	ask                              dispatchhook.AskWords
}

// chainDispatch runs the Agent PreToolUse hook on a Haiku-carried codex relay and parses the ask line it bakes.
func chainDispatch(t *testing.T, brief string) chainHop {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Agent", "session_id": "s1", "cwd": t.TempDir(),
		"tool_input": map[string]any{"subagent_type": "codex", "model": "haiku", "description": "haiku: review the diff", "prompt": brief}})
	res := dispatchhook.EffortSpawn(core.ParseInput(strings.NewReader(string(raw))))
	h := chainHop{}
	h.prompt, _ = res.UpdatedInput["prompt"].(string)
	h.desc, _ = res.UpdatedInput["description"].(string)
	for l := range strings.SplitSeq(h.prompt, "\n") {
		if strings.HasPrefix(l, "claude-code agents dispatch ") {
			h.askLine = l
		}
	}
	words := shell.Tokens(h.askLine)
	n := len(words) - 2
	if !strings.HasPrefix(h.prompt, assets.RelayPromptMarker) || n < 4 || words[n] != "<" {
		t.Fatalf("prompt %q: want the fixed ask ending in `- < <brief>`", h.prompt)
	}
	var ok bool
	h.briefPath, h.args = words[n+1], words[3:n]
	if h.ask, ok = dispatchhook.ParseAskWords(h.args); !ok {
		t.Fatalf("ask line %q does not parse", h.askLine)
	}
	return h
}

// chainJob is one background job as the relay sees it: the launch output, the wait row, and the child's output.
type chainJob struct {
	id, started, waitRow, out, stderr string
	rec                               agent.Record
}

var jobStartedRe = regexp.MustCompile(`job (\S+) started`)

// chainLaunch runs the ask with --background on the brief file: the job id, launch output and child argv.
func chainLaunch(t *testing.T, h chainHop) (id, started string, child []string) {
	t.Helper()
	in, err := os.Open(h.briefPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close() })
	oldIn := os.Stdin
	os.Stdin = in
	t.Cleanup(func() { os.Stdin = oldIn })
	var childEnv []string
	var logPath string
	t.Cleanup(agent.StubSpawnForTest(func(argv, env []string, log string) error { child, childEnv, logPath = argv, env, log; return nil }))
	code, started, stderr := runCLI(t, append([]string{"ask"}, h.args...)...)
	m := jobStartedRe.FindStringSubmatch(started)
	if code != 0 || m == nil || len(child) < 4 || child[2] != "--job" || child[3] != m[1] {
		t.Fatalf("background ask exit %d, child argv %q\nstdout: %s\nstderr: %s; want `job <id> started` and an `--job <id>` child", code, child, started, stderr)
	}
	if !slices.Contains(childEnv, proc.DispatchIDEnv+"="+m[1]) {
		t.Fatalf("child env lacks %s=%s", proc.DispatchIDEnv, m[1])
	}
	if fi, err := os.Stat(logPath); err != nil || fi.IsDir() {
		t.Fatalf("detached log %q was not opened: %v", logPath, err)
	}
	return m[1], started, child
}

// chainBackground runs the child argv in-process (no test re-exec), then waits with agent.Wait as `agents wait` does.
func chainBackground(t *testing.T, h chainHop) chainJob {
	t.Helper()
	id, started, child := chainLaunch(t, h)
	j := chainJob{id: id, started: started}
	var code int
	if code, j.out, j.stderr = runCLI(t, append([]string{"ask"}, child[2:]...)...); code != 0 {
		t.Fatalf("job %s exit %d\nstdout: %s\nstderr: %s", j.id, code, j.out, j.stderr)
	}
	rows, err := agent.Wait(t.Context(), []string{j.id}, 10*time.Second, 20*time.Millisecond)
	if err != nil || len(rows) != 1 || rows[0].State != agent.WaitDone {
		t.Fatalf("wait %s = %+v, %v; want done", j.id, rows, err)
	}
	j.waitRow = rows[0].Line()
	if j.rec, err = agent.LoadRecord(j.id); err != nil {
		t.Fatal(err)
	}
	return j
}

// noRunnerNamed fails when a reported field names the Haiku carrier or the pi runner instead of what ask ran.
func noRunnerNamed(t *testing.T, field, text string) {
	t.Helper()
	for _, bad := range []string{"claude-haiku", "haiku", "runner=pi", "ran on pi", "· pi ·", "via pi"} {
		if strings.Contains(text, bad) {
			t.Errorf("%s = %q names %q, which is a runner and never the reported agent or model", field, text, bad)
		}
	}
}

// One relay dispatch end to end with no real CLI: the background job, its wait and result, then the hand-back verdict.
func TestRelayChainCodexAstra(t *testing.T) {
	if testing.Short() {
		t.Skip("pre-ship tier: fake vendor spawns")
	}
	chainFixture(t)
	repo := hosttest.Repo(t) // before TMPDIR moves: the shared template repo must outlive this test's temp dir
	t.Setenv("TMPDIR", t.TempDir())
	plan := filepath.Join(repo, "plans", "2026-11-29-chain.md")
	hosttest.WriteRel(t, repo, "plans/2026-11-29-chain.md", "# P\n\n- [ ] 1.2 review the diff owns: internal/x.go\n")
	h := chainDispatch(t, chainBriefIn+"Task 1.2 of "+plan+"\n")
	chainCheckHop(t, h, plan)
	j := chainBackground(t, h)
	if j.rec.Agent != "codex" || !strings.Contains(j.rec.Request.Prompt, "review the diff for regressions") {
		t.Fatalf("record = %+v, want one codex record holding the brief", j.rec)
	}
	got := chainReceipts(t, j.stderr, j.id)
	noRunnerNamed(t, "ran-on receipt", got)
	if hb, _, err := wire.Decode[wire.Handback](strings.TrimSpace(j.out)); err != nil || hb.Status != "DONE" || hb.Summary != "reviewed the diff" {
		t.Fatalf("answer %q decodes to %+v, %v; want DONE under HandbackSchema", j.out, hb, err)
	}
	chainHandback(t, h, j, got, repo)
}

// chainHandback feeds the relay's launch, wait and result calls through the hook, then the not-run paths.
func chainHandback(t *testing.T, h chainHop, j chainJob, receipts, repo string) {
	t.Helper()
	calls := [][2]string{{h.askLine, j.started}, {"claude-code agents wait " + j.id + " --timeout 9m", j.waitRow},
		{"claude-code agents result -f " + j.id, j.out + j.stderr}}
	submitted := strings.TrimSpace(j.out) + "\n" + receipts
	pass := relayHandback(t, relayTranscript(t, h.prompt, calls...), repo, submitted)
	if pass.Decision == core.Block || pass.Rule == "relay-not-run" || pass.Verdict == core.VerdictRefused {
		t.Fatalf("hand-back with the ask's receipts = %+v, want it passed", pass)
	}
	msg, rewritten := pass.UpdatedInput["message"].(string)
	if !rewritten { // the hook left the message as submitted
		msg = submitted
	}
	if !strings.Contains(msg, "ask: ran on codex") {
		t.Errorf("delivered message %q lost the ran-on receipt", msg)
	}
	if !slices.ContainsFunc(strings.Fields(msg), func(w string) bool { return w == j.id }) || !strings.Contains(msg, "dispatch "+j.id) {
		t.Errorf("delivered message %q does not bind job %s from the relay's launch output", msg, j.id)
	}
	if !strings.Contains(msg, "verify 1.2:") { // only the brief file names the plan; the wrapper prompt does not
		t.Errorf("delivered message %q lacks the verify line for the task the brief file names", msg)
	}
	noRunnerNamed(t, "delivered hand-back", msg+pass.SystemMessage)
	chainNotRun(t, h, j, repo)
}

// chainNotRun: the self-answer and failed-ask paths name the asked agent, never the carrier.
func chainNotRun(t *testing.T, h chainHop, j chainJob, repo string) {
	t.Helper()
	other := [2]string{"echo working", "working"} // a Bash call that is no ask, so the carrier's model is in its transcript
	self := relayHandback(t, relayTranscript(t, h.prompt, other), repo, "DONE: I reviewed the diff myself\nUNFIXED: none")
	if self.Decision != core.Block || self.Rule != "relay-not-run" {
		t.Fatalf("hand-back with no ask receipt = %+v, want Block by relay-not-run", self)
	}
	noRunnerNamed(t, "self-answer block", self.Reason+self.SystemMessage)
	failed := relayHandback(t, relayTranscript(t, h.prompt, [2]string{h.askLine, "claude-code: ask: boom"}), repo, "BLOCKED: the ask failed\nUNFIXED: none")
	text, _ := failed.UpdatedInput["message"].(string)
	text += failed.Reason + failed.SystemMessage
	noRunnerNamed(t, "failed-ask hand-back", text)
	if i := strings.Index(text, "RELAY:"); i >= 0 && (!strings.Contains(text[i:], "asked=codex") || !strings.Contains(text[i:], "ran=none")) {
		t.Errorf("failed-ask RELAY line in %q, want the asked agent and ran=none", text)
	}
}

// chainCheckHop asserts the label, the typed request the hook baked and the caller's brief in the file.
func chainCheckHop(t *testing.T, h chainHop, plan string) {
	t.Helper()
	if !strings.HasPrefix(h.desc, chainServed+": ") {
		t.Errorf("description = %q, want it to lead with the served id %s", h.desc, chainServed)
	}
	noRunnerNamed(t, "description", h.desc)
	if a := h.ask; a.Value("agent") != "codex" || a.Value("provider") != "databricks" || !a.Has("background") || a.Prompt() != "" {
		t.Fatalf("ask line %q parsed to agent=%q provider=%q, want a background codex ask on databricks reading stdin", h.askLine, a.Value("agent"), a.Value("provider"))
	}
	if brief, err := os.ReadFile(h.briefPath); err != nil || !strings.HasPrefix(string(brief), chainBriefIn) || !strings.Contains(string(brief), plan) {
		t.Fatalf("brief file %s = %q (%v), want the caller's prompt first and its plan task", h.briefPath, brief, err)
	}
	if strings.Contains(h.prompt, plan) {
		t.Errorf("relay prompt %q repeats the brief; the brief belongs in the file only", h.prompt)
	}
}

// chainReceipts is the ask: ran on and ask: dispatch lines of stderr, checked against the served model and id.
func chainReceipts(t *testing.T, stderr, id string) string {
	t.Helper()
	var receipts []string
	for l := range strings.SplitSeq(stderr, "\n") {
		if strings.HasPrefix(l, "ask: ran on ") || strings.HasPrefix(l, "ask: dispatch ") {
			receipts = append(receipts, l)
		}
	}
	got := strings.Join(receipts, "\n")
	if !strings.Contains(got, "ask: ran on codex") || !strings.Contains(got, chainServed) || !strings.Contains(got, "ask: dispatch "+id) {
		t.Fatalf("receipt lines %q, want ran-on codex · %s and dispatch %s\nstderr: %s", got, chainServed, id, stderr)
	}
	return got
}
