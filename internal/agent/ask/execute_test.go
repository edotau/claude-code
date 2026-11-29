package ask

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/hooks/dispatchhook"
	"github.com/edotau/claude-code/internal/platform/paths"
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

// relayTranscript is a codex relay's transcript: its brief and, with askLine, its one Bash ask and result.
func relayTranscript(t *testing.T, prompt, askLine, result string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "subagents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := func(v any) string { b, _ := json.Marshal(v); return string(b) + "\n" }
	body := line(map[string]any{"type": "user", "message": map[string]any{"content": prompt}})
	if askLine != "" {
		body += line(map[string]any{"type": "assistant", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_use", "id": "toolu_1", "name": "Bash", "input": map[string]any{"command": askLine}}}}})
		body += line(map[string]any{"type": "user", "message": map[string]any{"content": []map[string]any{
			{"type": "tool_result", "tool_use_id": "toolu_1", "content": result}}}})
	}
	tx := filepath.Join(dir, "agent-a1.jsonl")
	if err := os.WriteFile(tx, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent-a1.meta.json"), []byte(`{"agentType":"codex"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	return tx
}

// relayHandback runs the hand-back hook on a relay whose transcript is tx.
func relayHandback(t *testing.T, tx, message string) core.Result {
	t.Helper()
	payload, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "SubagentHandback", "agent_id": "a1",
		"agent_transcript_path": tx, "cwd": t.TempDir(), "tool_input": map[string]any{"message": message}})
	return dispatchhook.Handback(core.ParseInput(strings.NewReader(string(payload))))
}

// chainHop is one dispatch step's outputs: the rewritten prompt and label, the ask line and its parsed words.
type chainHop struct {
	prompt, desc, askLine, briefPath string
	args                             []string
	ask                              dispatchhook.AskWords
}

// chainDispatch runs the Agent PreToolUse hook on a Haiku-carried codex relay and parses the ask line it bakes.
func chainDispatch(t *testing.T) chainHop {
	t.Helper()
	raw, _ := json.Marshal(map[string]any{"hook_event_name": "PreToolUse", "tool_name": "Agent", "session_id": "s1", "cwd": t.TempDir(),
		"tool_input": map[string]any{"subagent_type": "codex", "model": "haiku", "description": "haiku: review the diff", "prompt": chainBriefIn}})
	res := dispatchhook.EffortSpawn(core.ParseInput(strings.NewReader(string(raw))))
	h := chainHop{}
	h.prompt, _ = res.UpdatedInput["prompt"].(string)
	h.desc, _ = res.UpdatedInput["description"].(string)
	for l := range strings.SplitSeq(h.prompt, "\n") {
		if strings.HasPrefix(l, "claude-code agents ask ") {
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

// chainAsk runs the parsed request in the foreground (a background ask only re-execs itself) with the brief on stdin.
func chainAsk(t *testing.T, h chainHop) (out, stderr string, rec agent.Record) {
	t.Helper()
	in, err := os.Open(h.briefPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { in.Close() })
	oldIn := os.Stdin
	os.Stdin = in
	t.Cleanup(func() { os.Stdin = oldIn })
	args := slices.DeleteFunc(slices.Clone(h.args), func(w string) bool { return w == "--background" })
	code, out, stderr := runCLI(t, append([]string{"ask"}, args...)...)
	recs := agent.RecentRecords(1)
	if code != 0 || len(recs) != 1 {
		t.Fatalf("ask exit %d, %d records\nstdout: %s\nstderr: %s", code, len(recs), out, stderr)
	}
	return out, stderr, recs[0]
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

// One relay dispatch end to end with no real CLI; the final hand-back is passed with receipts and blocked without.
func TestRelayChainCodexAstra(t *testing.T) {
	if testing.Short() {
		t.Skip("pre-ship tier: fake vendor spawns")
	}
	chainFixture(t)
	t.Setenv("TMPDIR", t.TempDir())
	h := chainDispatch(t)
	chainCheckHop(t, h)
	out, stderr, rec := chainAsk(t, h)
	if rec.Agent != "codex" || !strings.Contains(rec.Request.Prompt, "review the diff for regressions") {
		t.Fatalf("record = %+v, want one codex record holding the brief", rec)
	}
	got := chainReceipts(t, stderr, rec.ID)
	noRunnerNamed(t, "ran-on receipt", got)
	if hb, _, err := wire.Decode[wire.Handback](strings.TrimSpace(out)); err != nil || hb.Status != "DONE" || hb.Summary != "reviewed the diff" {
		t.Fatalf("answer %q decodes to %+v, %v; want DONE under HandbackSchema", out, hb, err)
	}
	chainHandback(t, h, out, stderr, got)
}

// chainHandback feeds the relay's hand-back through the hook: receipts pass, a self-answer is blocked.
func chainHandback(t *testing.T, h chainHop, out, stderr, receipts string) {
	t.Helper()
	submitted := strings.TrimSpace(out) + "\n" + receipts
	pass := relayHandback(t, relayTranscript(t, h.prompt, h.askLine, out+stderr), submitted)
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
	noRunnerNamed(t, "delivered hand-back", msg+pass.SystemMessage)
	self := relayHandback(t, relayTranscript(t, h.prompt, "", ""), "DONE: I reviewed the diff myself\nUNFIXED: none")
	if self.Decision != core.Block || self.Rule != "relay-not-run" {
		t.Fatalf("hand-back with no ask receipt = %+v, want Block by relay-not-run", self)
	}
}

// chainCheckHop asserts the label and the typed request the hook baked.
func chainCheckHop(t *testing.T, h chainHop) {
	t.Helper()
	if !strings.HasPrefix(h.desc, chainServed+": ") {
		t.Errorf("description = %q, want it to lead with the served id %s", h.desc, chainServed)
	}
	noRunnerNamed(t, "description", h.desc)
	if a := h.ask; a.Value("agent") != "codex" || a.Value("provider") != "databricks" || !a.Has("background") || a.Prompt() != "" {
		t.Fatalf("ask line %q parsed to agent=%q provider=%q, want a background codex ask on databricks reading stdin", h.askLine, a.Value("agent"), a.Value("provider"))
	}
	if brief, err := os.ReadFile(h.briefPath); err != nil || !strings.HasPrefix(string(brief), chainBriefIn) {
		t.Fatalf("brief file %s = %q (%v), want the caller's prompt first", h.briefPath, brief, err)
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
