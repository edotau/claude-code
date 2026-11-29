package dispatchhook

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	agentpkg "github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/assets"
	_ "github.com/edotau/claude-code/internal/driver/claude" // registers the claude row an unsigned agent's pick falls through to
	_ "github.com/edotau/claude-code/internal/driver/codex"
	_ "github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/paths/pathstest"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
)

// runAgentEffort returns the decoded updatedInput (nil when the hook emitted nothing) and the exit code.
func runAgentEffort(t *testing.T, stdin string) (map[string]any, int) {
	t.Helper()
	var out bytes.Buffer
	code := runEffortHook(strings.NewReader(stdin), &out)
	if strings.TrimSpace(out.String()) == "" {
		return nil, code
	}
	var doc agentEffortDoc
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("emitted invalid JSON (%v): %q", err, out.String())
	}
	if doc.HSO.Event != "PreToolUse" {
		t.Errorf("hookEventName = %q, want PreToolUse", doc.HSO.Event)
	}
	return doc.HSO.UpdatedInput, code
}

// agentEffortDoc is the full emitted payload, for tests asserting systemMessage and additionalContext.
type agentEffortDoc struct {
	SystemMessage string `json:"systemMessage"`
	HSO           struct {
		Event             string         `json:"hookEventName"`
		AdditionalContext string         `json:"additionalContext"`
		UpdatedInput      map[string]any `json:"updatedInput"`
	} `json:"hookSpecificOutput"`
}

func runAgentEffortFull(t *testing.T, stdin string) agentEffortDoc {
	t.Helper()
	var out bytes.Buffer
	runEffortHook(strings.NewReader(stdin), &out)
	var doc agentEffortDoc
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatalf("emitted invalid JSON (%v): %q", err, out.String())
	}
	return doc
}

// effortHome points CLAUDE_CONFIG_DIR at a fresh dir (no ambient recall hit, no real roster) holding the agent specs.
func effortHome(t *testing.T, agents ...string) string {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	for _, a := range agents {
		writeAgentFile(t, cfg, a)
	}
	return cfg
}

func TestAgentEffortSystemMessageAndContextBothPresent(t *testing.T) {
	effortHome(t)
	doc := runAgentEffortFull(t, `{"tool_name":"Agent","tool_input":{"prompt":"fix the typo in the help text"}}`)
	if want := "dispatch-effort: low → haiku effort=low (mechanical)"; doc.SystemMessage != want {
		t.Errorf("systemMessage = %q, want %q", doc.SystemMessage, want)
	}
	if doc.HSO.AdditionalContext == "" {
		t.Error("additionalContext must still be present alongside systemMessage")
	}
	if doc.HSO.UpdatedInput["model"] != "haiku" {
		t.Errorf("updatedInput[model] = %v, want haiku", doc.HSO.UpdatedInput["model"])
	}
}

// The hook is advisory plumbing and must never block.
func TestAgentEffortAlwaysProceeds(t *testing.T) {
	effortHome(t)
	for _, stdin := range []string{``, `not-json`, `{}`, `{"tool_name":"Agent"}`, `{"tool_name":"Agent","tool_input":{}}`,
		`{"tool_name":"Agent","tool_input":{"prompt":"fix a typo"}}`} {
		if _, code := runAgentEffort(t, stdin); code != core.ExitProceed {
			t.Errorf("stdin %q exited %d, want ExitProceed", stdin, code)
		}
	}
}

// wantModel "" means the dispatch is left untouched (explicit or roster-pinned models, other tools, path-shaped types).
func TestAgentEffortModelPin(t *testing.T) {
	effortHome(t, "pinned-agent:sonnet", "inherit-agent:inherit")
	cases := []struct{ name, stdin, wantModel string }{
		{"low -> haiku", `{"tool_name":"Agent","tool_input":{"prompt":"fix the typo in the help text"}}`, "haiku"},
		{"medium -> sonnet", `{"tool_name":"Agent","tool_input":{"prompt":"add a --verbose flag to the token command"}}`, "sonnet"},
		{"ordinary multi-step -> sonnet", `{"tool_name":"Agent","tool_input":{"prompt":"refactor the retry ladder and split the hook helpers"}}`, "sonnet"},
		{"auth or migration -> opus", `{"tool_name":"Agent","tool_input":{"prompt":"refactor the auth ladder and migrate the hooks"}}`, "opus"},
		{"audit -> opus", `{"tool_name":"Agent","tool_input":{"prompt":"audit the safety-scan rules for false blocks"}}`, "opus"},
		{"explicit model wins", `{"tool_name":"Agent","tool_input":{"prompt":"fix a typo","model":"opus"}}`, ""},
		{"inherit is unset", `{"tool_name":"Agent","tool_input":{"prompt":"fix the typo in the help text","model":"inherit"}}`, "haiku"},
		{"other tool ignored", `{"tool_name":"Bash","tool_input":{"prompt":"fix a typo","command":"ls"}}`, ""},
		{"Task tool filled", `{"tool_name":"Task","tool_input":{"prompt":"fix a typo"}}`, "haiku"},
		{"empty subagent_type", `{"tool_name":"Agent","tool_input":{"prompt":"fix the typo in README","subagent_type":""}}`, "haiku"},
		{"path-shaped type untouched", `{"tool_name":"Agent","tool_input":{"prompt":"fix a typo","subagent_type":"../etc/agents/x"}}`, ""},
		{"roster pin wins", `{"tool_name":"Agent","tool_input":{"prompt":"fix a typo","subagent_type":"pinned-agent"}}`, ""},
		{"roster inherit = session model", `{"tool_name":"Agent","tool_input":{"prompt":"fix a typo","subagent_type":"inherit-agent"}}`, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, _ := runAgentEffort(t, c.stdin)
			if c.wantModel == "" && got != nil {
				t.Errorf("dispatch was rewritten to %v, want untouched", got)
			}
			if c.wantModel != "" && (got == nil || got["model"] != c.wantModel) {
				t.Errorf("updatedInput = %v, want model=%q", got, c.wantModel)
			}
		})
	}
}

// updatedInput replaces the whole input record, so every original key must survive.
func TestAgentEffortPreservesAllInputKeys(t *testing.T) {
	effortHome(t)
	in := `{"tool_name":"Agent","tool_input":{"prompt":"fix the typo in the help text","description":"fix typo",` +
		`"isolation":"worktree","run_in_background":false,"subagent_type":"general-purpose"}}`
	got, _ := runAgentEffort(t, in)
	want := map[string]any{"prompt": "fix the typo in the help text", "description": "haiku: fix typo", "isolation": "worktree",
		"run_in_background": false, "subagent_type": "general-purpose", "model": "haiku", "effort": "low"}
	if len(got) != len(want) {
		t.Fatalf("updatedInput has %d keys, want %d: %v", len(got), len(want), got)
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("updatedInput[%q] = %v, want %v", k, got[k], v)
		}
	}
}

// seedHomeRecallBlock writes n id-marked home-bank blocks repeating the query terms so BM25 scores them close.
func seedHomeRecallBlock(t *testing.T, n int) {
	t.Helper()
	if err := os.MkdirAll(paths.MemoryStoreDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("# Conventions\n\n")
	for i := range n {
		fmt.Fprintf(&b, "- deploy pipeline staging signoff rule %d %s<!-- id:%08x -->\n", i, strings.Repeat("padding ", 40), i+1)
	}
	if err := os.WriteFile(filepath.Join(paths.MemoryStoreDir(), "conventions.md"), []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

const recallPrompt = "stage the deploy pipeline staging signoff rollout"

// recallDispatch is an Agent payload carrying prompt plus extra raw JSON fields.
func recallDispatch(prompt, extra string) string {
	return fmt.Sprintf(`{"tool_name":"Agent","tool_input":{"prompt":%q%s}}`, prompt, extra)
}

func TestAgentEffortExplicitModelRecallAppendsPromptOnly(t *testing.T) {
	effortHome(t)
	seedHomeRecallBlock(t, 1)
	doc := runAgentEffortFull(t, recallDispatch(recallPrompt, `,"model":"opus"`))
	if doc.HSO.UpdatedInput != nil {
		t.Errorf("updatedInput = %v, want none: recall is note-only", doc.HSO.UpdatedInput)
	}
	if !strings.Contains(doc.HSO.AdditionalContext, "<memory-recall>") {
		t.Errorf("context missing the recall block: %q", doc.HSO.AdditionalContext)
	}
	if doc.SystemMessage != "" {
		t.Errorf("systemMessage = %q, want empty — the model never changed", doc.SystemMessage)
	}
}

// An empty bank plus an explicit model means no rewrite applies: nothing is emitted.
func TestAgentEffortNoHitsNoPinEmitsNothing(t *testing.T) {
	effortHome(t)
	if got, code := runAgentEffort(t, recallDispatch(recallPrompt, `,"model":"opus"`)); got != nil || code != core.ExitProceed {
		t.Errorf("updatedInput = %v code=%d, want nil/ExitProceed", got, code)
	}
}

// A prompt already carrying a <memory-recall> block must not get a second one.
func TestAgentEffortRecallSkipsPromptAlreadyCarryingMarker(t *testing.T) {
	effortHome(t)
	seedHomeRecallBlock(t, 1)
	already := recallPrompt + "\n\n<memory-recall>\n- old hit\n</memory-recall>"
	if got, _ := runAgentEffort(t, recallDispatch(already, `,"model":"opus"`)); got != nil {
		t.Errorf("prompt already carrying a recall block was rewritten: %v", got)
	}
}

// The model fill and the recall append can both fire on one dispatch without dropping an original key.
func TestAgentEffortRecallPreservesAllInputKeysWithModelFill(t *testing.T) {
	effortHome(t)
	seedHomeRecallBlock(t, 1)
	res := effortResult(recallDispatch(recallPrompt,
		`,"description":"deploy work","isolation":"worktree","run_in_background":false,"subagent_type":"general-purpose"`))
	got := res.UpdatedInput
	if got == nil {
		t.Fatal("emitted nothing, want an updatedInput")
	}
	want := map[string]any{"description": "sonnet: deploy work", "isolation": "worktree", "run_in_background": false, "subagent_type": "general-purpose"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("updatedInput[%q] = %v, want %v (original key dropped)", k, got[k], v)
		}
	}
	if got["model"] == nil {
		t.Error("model was not filled alongside the recall append")
	}
	if !strings.Contains(res.Context, "<memory-recall>") || got["prompt"] != recallPrompt {
		t.Errorf("recall must ride the context only: context %q, prompt %q", res.Context, got["prompt"])
	}
}

// A recall engine that cannot read the bank (config dir is a file) still fills the model and never blocks.
func TestAgentEffortRecallEngineFailureFallsBackToTodaysBehavior(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "blocked")
	if err := os.WriteFile(notADir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", notADir)
	got, code := runAgentEffort(t, `{"tool_name":"Agent","tool_input":{"prompt":"fix the typo in the help text"}}`)
	if code != core.ExitProceed {
		t.Errorf("exit = %d, want ExitProceed despite an unreadable bank", code)
	}
	if got == nil || got["model"] != "haiku" {
		t.Errorf("updatedInput = %v, want model=haiku despite the recall failure", got)
	}
}

// effortResult runs the pin step on a payload without the emitter.
func effortResult(payload string) core.Result {
	return agentEffortResult(context.Background(), core.ParseInput(strings.NewReader(payload)))
}

// runEffortHook renders the pin step through the production PreToolUse emitter.
func runEffortHook(r *strings.Reader, stdout *bytes.Buffer) int {
	return core.Emit(core.AgentClaude, "PreToolUse", agentEffortResult(context.Background(), core.ParseInput(r)), stdout, os.Stderr)
}

// Recall rides additionalContext in every permission mode and never edits the prompt.
func TestAgentEffortRecallByPermissionMode(t *testing.T) {
	for _, mode := range []string{"auto", "default", ""} {
		t.Run(cmp.Or(mode, "unset"), func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			seedHomeRecallBlock(t, 2)
			res := effortResult(fmt.Sprintf(`{"tool_name":"Agent","permission_mode":%q,"tool_input":{"prompt":%q,"model":"opus"}}`,
				mode, recallPrompt))
			note := strings.Contains(res.Context, "memory-recall for this dispatch") && strings.Contains(res.Context, "<memory-recall>")
			if !note || res.UpdatedInput != nil {
				t.Errorf("context %q, updatedInput %v; want the recall note and no updatedInput", res.Context, res.UpdatedInput)
			}
		})
	}
}

func labelOf(t *testing.T, subagentType, prompt, desc string) string {
	t.Helper()
	stubLabelModels(t, "")
	stubResolve(t, tierOracle)
	payload := fmt.Sprintf(`{"tool_name":"Agent","tool_input":{"subagent_type":%q,"model":"sonnet","prompt":%q,"description":%q}}`,
		subagentType, prompt, desc)
	r := effortResult(payload)
	if r.UpdatedInput == nil {
		return desc
	}
	d, _ := r.UpdatedInput["description"].(string)
	return d
}

// stubLabelModels makes every vendor leaf's planned model cell (route table), never a live lookup.
func stubLabelModels(t *testing.T, cell string) {
	t.Helper()
	stubResolve(t, func(agentpkg.ModelQuery) string { return cell })
}

// stubResolve replaces the resolver with f's model for each query, and the ladder with the query as typed.
func stubResolve(t *testing.T, f func(agentpkg.ModelQuery) string) {
	t.Helper()
	orig, origRun := resolveModel, runQuery
	t.Cleanup(func() { resolveModel, runQuery = orig, origRun })
	resolveModel = func(_ *providers.Registry, q agentpkg.ModelQuery, _ time.Time) (agentpkg.ModelRoute, *agentpkg.AutoChoice, error) {
		return agentpkg.ModelRoute{Agent: q.Agent, Model: f(q)}, nil, nil
	}
	runQuery = func(_ context.Context, _ *providers.Registry, q agentpkg.ModelQuery, _ string) (agentpkg.ModelQuery, string, error) {
		return q, "", nil
	}
}

// tierOracle labels a query `<agent>-<model>`: the typed model, else the task tier, else "pin" (the agent's own).
func tierOracle(q agentpkg.ModelQuery) string {
	return q.Agent + "-" + cmp.Or(q.Model, q.Default, "pin")
}

func TestDispatchAgentLabels(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	prompt := "Agent: gemini → codex\nreview the thing"
	got := labelOf(t, "claude", prompt, "review thing")
	if got != "sonnet: review thing" {
		t.Fatalf("label = %q, want %q", got, "sonnet: review thing")
	}
	// Running twice (the labelled description fed back in) does not double-prefix.
	if again := labelOf(t, "claude", prompt, got); again != got {
		t.Errorf("second run = %q, want unchanged %q", again, got)
	}
	if got := labelOf(t, "Explore", prompt, "review thing"); got != "sonnet: review thing" {
		t.Errorf("Explore label = %q, want its own model prefix", got)
	}
	cases := []struct{ st, agent, want string }{
		{"claude", "copilot", "copilot-sonnet: task"},
		{"pi", "claude", "pi-sonnet: task"},
		{"claude", "claude (in-context)", "sonnet: task"},
		{"claude", "claude", "sonnet: task"},
		{"pi", "codex → gemini", "pi-sonnet: task"},
	}
	// Mode: compare joins with ", "; relay (explicit or absent) keeps the arrow.
	for _, c := range []struct{ prompt, want string }{
		{"Mode: compare\nAgent: codex, gemini", "sonnet: task"},
		{"Agent: codex, gemini\nMode: Compare", "sonnet: task"},
		{"Mode: relay\nAgent: codex → gemini", "sonnet: task"},
		{"Agent: codex → gemini", "sonnet: task"},
	} {
		if got := labelOf(t, "claude", c.prompt, "task"); got != c.want {
			t.Errorf("prompt %q = %q, want %q", c.prompt, got, c.want)
		}
	}
	for _, c := range cases {
		if got := labelOf(t, c.st, "do it\nAgent: "+c.agent, "task"); got != c.want {
			t.Errorf("%s + Agent: %s = %q, want %q", c.st, c.agent, got, c.want)
		}
	}
}

// Descriptions start lowercase and drop a hand-typed prefix that repeats the row's own type, for any subagent type.
func TestDispatchLabelLowercase(t *testing.T) {
	useAgentsDir(t, "claude", "Plan")
	lower := []struct{ st, agent, desc, want string }{
		{"claude", "copilot", "Fix bug", "copilot-sonnet: fix bug"},
		{"claude", "copilot", "copilot: Fix bug", "copilot-sonnet: fix bug"},
		{"claude", "none", "Exercising live-session cap", "sonnet: exercising live-session cap"},
		{"claude", "none", "HTTP retry", "sonnet: HTTP retry"},
		{"claude", "copilot", "CLAUDE.md rewrite", "copilot-sonnet: CLAUDE.md rewrite"},
		{"claude", "none", "internal_x fix", "sonnet: internal_x fix"},
		{"claude", "none", "Fix v2 bug", "sonnet: fix v2 bug"},
		{"claude", "none", "V2 bug", "sonnet: V2 bug"},
		{"claude", "none", "Done. Next", "sonnet: done. Next"},
		{"claude", "none", "claude: RTK hook", "sonnet: RTK hook"},
		{"claude", "copilot", "copilot: repair tests", "copilot-sonnet: repair tests"},
		{"Plan", "none", "Plan: Repo-wide package consolidation", "sonnet: repo-wide package consolidation"},
	}
	for _, c := range lower {
		if got := labelOf(t, c.st, "do it\nAgent: "+c.agent, c.desc); got != c.want {
			t.Errorf("%s + Agent: %s on %q = %q, want %q", c.st, c.agent, c.desc, got, c.want)
		}
	}
}

// A routed leaf's label names the agent and the model it is planned to run.
func TestDispatchLabelNamesRoutedModel(t *testing.T) {
	useAgentsDir(t, "claude")
	payload := func(prompt string) string {
		return fmt.Sprintf(`{"tool_name":"Agent","tool_input":{"subagent_type":"claude","model":"sonnet","prompt":%q,"description":"review diff"}}`, prompt)
	}
	stubLabelModels(t, "gpt-6.1-sol")
	for prompt, want := range map[string]string{
		"Agent: codex\nreview":               "gpt-6.1-sol: review diff",
		"Agent: pi\nreview":                  "gpt-6.1-sol: review diff",
		"Agent: claude (in-context)\nreview": "sonnet: review diff", // an in-context leaf keeps its own model
	} {
		r := effortResult(payload(prompt))
		if got, _ := r.UpdatedInput["description"].(string); got != want {
			t.Errorf("%q: label = %q, want %q", prompt, got, want)
		}
	}
}

// autoDispatch is an auto-mode Agent payload for type st with a pinned model and description desc.
func autoDispatch(st, desc string) string {
	return fmt.Sprintf(`{"tool_name":"Agent","permission_mode":"auto","tool_input":{"subagent_type":%q,"model":"sonnet",`+
		`"prompt":"do it","description":%q}}`, st, desc)
}

// Auto mode rewrites a missing model prefix like every other mode: no deny, the prefixed description in updatedInput.
func TestDispatchLabelAutoModeRewrites(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	stubLabelModels(t, "")
	r := effortResult(autoDispatch("claude", "fix bug"))
	if r.Decision == core.Block || r.UpdatedInput != nil || !strings.Contains(r.Context, `resend with {"description":"sonnet: fix bug"`) {
		t.Fatalf("unprefixed auto dispatch = %+v, want no updatedInput and a resend hint for \"sonnet: fix bug\"", r)
	}
	r = effortResult(autoDispatch("claude", "sonnet: fix bug"))
	if r.Decision == core.Block || r.UpdatedInput != nil {
		t.Fatalf("right prefix = %+v, want it untouched", r)
	}
}

// A brief's wrong label is fixed in one updatedInput, any mode; its prompt is byte-identical.
func TestDispatchBriefFixedNotDenied(t *testing.T) {
	useAgentsDir(t, "claude")
	stubLabelModels(t, "claude-sonnet-5.5")
	const brief = "Objective: fix it"
	for _, tc := range []struct {
		mode, st, desc string
		notes          int // one note line per fix
	}{
		{"default", "claude", "opus: fix it", 1},
		{"default", "claude", "sonnet: fix it", 0}, // an equivalent label is accepted as typed
		{"default", "claude", "fix it", 1},
		{"default", "claude", "claude-sonnet-5.5: fix it", 0},
		{"auto", "claude", "fix it", 1},
		{"auto", "claude", "claude-sonnet-5.5: fix it", 0},
	} {
		raw, _ := json.Marshal(map[string]any{"tool_name": "Agent", "permission_mode": tc.mode,
			"tool_input": map[string]any{"subagent_type": tc.st, "model": "claude-sonnet-5.5", "effort": "medium", "prompt": brief, "description": tc.desc}})
		r := agentEffortResult(context.Background(), core.ParseInput(bytes.NewReader(raw)))
		if tc.mode == "auto" && tc.notes > 0 {
			assertAutoResend(t, r, tc.st, tc.desc, tc.notes)
			continue
		}
		assertRunBriefRow(t, fmt.Sprintf("%s/%s/%q", tc.mode, tc.st, tc.desc), tc.notes, brief, r)
	}
}

// assertRunBriefRow checks one row: not denied, label and type fixed with the prompt untouched, or left alone.
func assertRunBriefRow(t *testing.T, tag string, notes int, brief string, r core.Result) {
	t.Helper()
	d, _ := r.UpdatedInput["description"].(string)
	fixed := notes > 0
	switch {
	case r.Decision == core.Block:
		t.Errorf("%s denied: %s", tag, r.Reason)
	case fixed && (d != "claude-sonnet-5.5: fix it" || r.UpdatedInput["subagent_type"] != "claude" || r.UpdatedInput["prompt"] != brief):
		t.Errorf("%s: updatedInput %v, want the label and type fixed, prompt byte-identical", tag, r.UpdatedInput)
	case !fixed && r.UpdatedInput != nil:
		t.Errorf("%s: right label rewritten: %v", tag, r.UpdatedInput)
	case strings.Count(r.Context, "dispatch-effort: ") != notes:
		t.Errorf("%s: context %q, want %d fix notes", tag, r.Context, notes)
	}
}

func assertAutoResend(t *testing.T, r core.Result, st, desc string, notes int) {
	t.Helper()
	tag := fmt.Sprintf("auto/%s/%q", st, desc)
	fields := resendFields(t, r)
	if r.Decision == core.Block || r.UpdatedInput != nil || strings.Count(r.Context, "dispatch-effort: ") != notes+1 {
		t.Errorf("%s: blocked %v, updatedInput %v, context %q; want the call unblocked and unchanged", tag, r.Decision == core.Block, r.UpdatedInput, r.Context)
	}
	if len(fields) != 1 || fields["description"] != "claude-sonnet-5.5: fix it" {
		t.Errorf("%s: resend fields %v, want only the description label", tag, fields)
	}
}

// resendFields parses the JSON an auto-mode note tells the caller to resend with; nil when there is none.
func resendFields(t *testing.T, r core.Result) map[string]any {
	t.Helper()
	_, js, ok := strings.Cut(r.Context, "resend with ")
	if !ok {
		return nil
	}
	var fields map[string]any
	if err := json.NewDecoder(strings.NewReader(js)).Decode(&fields); err != nil {
		t.Fatalf("resend hint in %q is not JSON: %v", r.Context, err)
	}
	return fields
}

// An `inherit` agent file labels with the session's model, read from the transcript.
func TestDispatchLabelInheritUsesSessionModel(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	stubLabelModels(t, "")
	if err := os.MkdirAll(filepath.Join(cfg, "agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "agents", "claude.md"), []byte("---\nname: claude\nmodel: inherit\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tx := filepath.Join(t.TempDir(), "session.jsonl")
	line := `{"type":"assistant","message":{"model":"claude-opus-4-7","usage":{"input_tokens":1,"output_tokens":1}}}` + "\n"
	if err := os.WriteFile(tx, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"tool_name":"Agent","transcript_path":%q,"tool_input":{"subagent_type":"claude","prompt":"do it","description":"fix bug"}}`, tx)
	r := effortResult(payload)
	if d, _ := r.UpdatedInput["description"].(string); d != "claude-opus-4-7: fix bug" {
		t.Fatalf("description = %q (result %+v), want the session model prefix", d, r)
	}
}

// One dispatch-effort run reads the leaf's agent file once and loads the provider registry at most once.
func TestAgentEffortReadsRosterAndRegistryOnce(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	file := filepath.Join(cfg, "agents", "worker.md")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("---\nname: worker\nmodel: haiku\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reads, loads := 0, 0
	origRead, origLoad := readAgentFile, loadRegistry
	t.Cleanup(func() { readAgentFile, loadRegistry = origRead, origLoad })
	readAgentFile = func(p string) ([]byte, error) {
		if p == file {
			reads++
		}
		return origRead(p)
	}
	loadRegistry = func() (*providers.Registry, error) {
		loads++
		return &providers.Registry{Providers: map[string]*providers.Provider{"dbx": {Models: map[string]string{"haiku": "dbx-haiku"}}}}, nil
	}
	payload := `{"tool_name":"Agent","tool_input":{"subagent_type":"worker","prompt":"fix x","description":"fix x"}}`
	r := effortResult(payload)
	if d, _ := r.UpdatedInput["description"].(string); d != "haiku: fix x" || reads != 1 || loads > 1 {
		t.Fatalf("description %q, agent-file reads %d, registry loads %d; want \"haiku: fix x\", 1, <=1", d, reads, loads)
	}
}

const armDevOverlay = `{"providers":{"databricks":{"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"pat"}}}}}`

// A label is side-effect free: a discovery pin must not advance the rotation in quota.json.
func TestLabelWritesNoQuotaState(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", armDevOverlay)
	vaulttest.SetRecord(t, "copilot", "profile", "dev")
	vaulttest.SetRecord(t, "copilot", "model", "auto")
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-value") // with copilot installed, the pick reaches the rotation
	pathstest.FakeVendor(t, "copilot", "exit 0")
	before, _ := os.ReadFile(router.StatePath())
	labelModel(context.Background(), newDispatchRun(nil), map[string]any{}, "copilot", "review the diff")
	after, _ := os.ReadFile(router.StatePath())
	if !bytes.Equal(before, after) {
		t.Errorf("quota.json changed by a label: %q -> %q", before, after)
	}
}

// useAgentsDir points CLAUDE_CONFIG_DIR at a fresh dir whose agents/ holds one file per name.
func useAgentsDir(t *testing.T, names ...string) string {
	t.Helper()
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	for _, n := range names {
		writeAgentFile(t, cfg, n)
	}
	return cfg
}

// writeAgentFile writes agents/<name>.md; a "name:model" argument also sets its frontmatter model.
func writeAgentFile(t *testing.T, cfg, spec string) {
	t.Helper()
	name, model, _ := strings.Cut(spec, ":")
	body := "---\nname: " + name + "\n"
	if model != "" {
		body += "model: " + model + "\n"
	}
	if err := os.MkdirAll(filepath.Join(cfg, "agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg, "agents", name+".md"), []byte(body+"---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// allowedTypes are the current file-backed roster plus the built-ins covered by the label inventory.
var allowedTypes = []string{"claude", "Explore", "Plan", "general-purpose"}

// TestDispatchLabelInventory: every type × model source × description shape ends with exactly one `<model>: ` prefix.
func TestDispatchLabelInventory(t *testing.T) {
	const task = "review the diff"
	for _, st := range allowedTypes {
		for _, src := range []string{"explicit", "file", "none"} {
			cfg := useAgentsDir(t, "claude", "Plan")
			stubLabelModels(t, "")
			stubResolve(t, tierOracle)
			model := map[string]string{"explicit": "opus", "file": "haiku"}[src]
			if src == "file" {
				writeAgentFile(t, cfg, st+":haiku")
			}
			pinned, _, _ := dispatchLabel(context.Background(), LabelInput{Type: st, Model: map[string]string{"explicit": "opus"}[src], Brief: task})
			if src == "none" {
				_, model, _ = dispatchLabel(context.Background(), LabelInput{Type: st, Brief: task})
			}
			if pinned != model {
				t.Errorf("%s/%s: agents label = %q, want %q", st, src, pinned, model)
			}
			want := model + ": " + task
			for kind, desc := range map[string]string{"plain": task, "correct": want, "wrong": "gpt-4-1-mini: " + task,
				"doubled": model + ": " + want, "d1": "sonnet: databricks-gpt-6-1-sol: " + task} {
				assertInventoryRow(t, st, src, kind, desc, want)
			}
		}
	}
}

// assertInventoryRow runs one dispatch outside and inside auto mode and checks the description is the same rewrite.
func assertInventoryRow(t *testing.T, st, src, kind, desc, want string) {
	t.Helper()
	in := map[string]any{"subagent_type": st, "prompt": "review the diff", "description": desc}
	if src == "explicit" {
		in["model"] = "opus"
	}
	for _, auto := range []bool{false, true} {
		doc := map[string]any{"tool_name": "Agent", "tool_input": in}
		if auto {
			doc["permission_mode"] = "auto"
		}
		raw, _ := json.Marshal(doc)
		r := agentEffortResult(context.Background(), core.ParseInput(bytes.NewReader(raw)))
		got, _ := r.UpdatedInput["description"].(string)
		if auto && r.UpdatedInput == nil {
			got, _ = resendFields(t, r)["description"].(string)
		}
		if got == "" {
			got = desc
		}
		if r.Decision == core.Block || got != want {
			t.Errorf("%s/%s/%s auto=%v: description %q (blocked %v: %s), want %q", st, src, kind, auto, got, r.Decision == core.Block, r.Reason, want)
		}
	}
}

// A routed leaf's Agent: line mentioning claude-code must not stack the wrapper's alias on its model.
func TestDispatchLabelRoutedLeafIgnoresAgentLineWords(t *testing.T) {
	useAgentsDir(t, "claude")
	stubLabelModels(t, "databricks-gpt-6-1-sol")
	payload := `{"tool_name":"Agent","permission_mode":"auto","tool_input":{"subagent_type":"claude","model":"sonnet",` +
		`"prompt":"Agent: pi (run via claude-code agents ask --agent pi)\nreview","description":"databricks-gpt-6-1-sol: review phase 2"}}`
	if r := effortResult(payload); r.Decision == core.Block {
		t.Fatalf("correctly labelled pi dispatch was blocked: %s", r.Reason)
	}
}

// A second note-mode recall in one session must not repeat pointers the first recall note already gave.
func TestAgentEffortRecallNoteSkipsPointersAlreadyGiven(t *testing.T) {
	effortHome(t)
	seedHomeRecallBlock(t, 1)
	in := core.ParseInput(strings.NewReader(`{"session_id":"11111111-2222-3333-4444-555555555555","tool_name":"Agent"}`))
	recall := func() string {
		return (&effortPlan{updated: map[string]any{}}).recall(context.Background(), in, "prompt", recallPrompt, true)
	}
	if first := recall(); !strings.Contains(first, "memory-recall for this dispatch") {
		t.Fatalf("first dispatch lacks the recall note: %q", first)
	}
	if second := recall(); strings.Contains(second, "memory-recall for this dispatch") {
		t.Errorf("second dispatch repeated the pointers: %q", second)
	}
}

// codexHopRun seeds codex on databricks dev, ages the config past the racy window and takes the first hop.
func codexHopRun(t *testing.T) (*dispatchRun, *providers.Registry, agentpkg.ModelQuery, *int) {
	t.Helper()
	cfg := vaulttest.Use(t)
	vaulttest.Put(t, vault.Overlay, "providers", armDevOverlay)
	vaulttest.SetRecord(t, "codex", "profile", "dev")
	vaulttest.SetRecord(t, "codex", "model", "databricks-gpt-6-1-sol")
	vaulttest.Secret(t, "DATABRICKS_DEV_PAT", "test-value")
	t.Setenv(route.OverlayVar, "")
	pathstest.FakeVendor(t, "codex", "exit 0")
	reg, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	if err := filepath.WalkDir(cfg, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(p, old, old)
	}); err != nil {
		t.Fatal(err)
	}
	calls, orig := 0, runQuery
	t.Cleanup(func() { runQuery = orig })
	runQuery = func(ctx context.Context, reg *providers.Registry, q agentpkg.ModelQuery, hint string) (agentpkg.ModelQuery, string, error) {
		calls++
		return orig(ctx, reg, q, hint)
	}
	run, q := newDispatchRun(nil), agentpkg.ModelQuery{Agent: "codex", Fallback: route.FallbackNone}
	if first, _, err := run.runHop(context.Background(), reg, q, "sonnet"); err != nil || first.Agent != "codex" || first.Profile != "dev" {
		t.Fatalf("initial hop = %+v, err %v; want codex on dev", first, err)
	}
	return run, reg, q, &calls
}

func TestDispatchRunHopRejectsNewlyExhaustedAccount(t *testing.T) {
	run, reg, q, _ := codexHopRun(t)
	now := time.Now()
	if err := router.MarkExhausted("databricks·dev", now.Add(time.Hour), now, "test quota"); err != nil {
		t.Fatal(err)
	}
	if hop, _, err := run.runHop(context.Background(), reg, q, "sonnet"); err == nil || !strings.Contains(err.Error(), "exhausted") {
		t.Fatalf("hop %+v, err %v; want refusal after its account was marked exhausted", hop, err)
	}
}

// TestDispatchRunHopSeesOtherProcessMark: an unchanged state reuses the hop; another process's mark recomputes it.
func TestDispatchRunHopSeesOtherProcessMark(t *testing.T) {
	if os.Getenv("HOOKS_TEST_MARK_EXHAUSTED") != "" {
		now := time.Now()
		if err := router.MarkExhausted("databricks·dev", now.Add(time.Hour), now, "peer quota"); err != nil {
			t.Fatal(err)
		}
		return
	}
	run, reg, q, calls := codexHopRun(t)
	ctx := context.Background()
	if _, _, err := run.runHop(ctx, reg, q, "sonnet"); err != nil || *calls != 1 {
		t.Fatalf("unchanged state: runQuery calls %d, err %v; want the hop reused", *calls, err)
	}
	peer := exec.Command(os.Args[0], "-test.run=^TestDispatchRunHopSeesOtherProcessMark$")
	peer.Env = append(os.Environ(), "HOOKS_TEST_MARK_EXHAUSTED=1")
	if out, err := peer.CombinedOutput(); err != nil {
		t.Fatalf("peer mark: %v\n%s", err, out)
	}
	if hop, _, err := run.runHop(ctx, reg, q, "sonnet"); err == nil || !strings.Contains(err.Error(), "exhausted") {
		t.Fatalf("hop %+v, err %v (calls %d); want refusal after another process marked the account", hop, err, *calls)
	}
}

// BenchmarkDispatchEffort measures parsing, recall, pinning, notices and emission with an offline local fixture.
func BenchmarkDispatchEffort(b *testing.B) {
	repo := dispatchEffortFixture(b)
	for _, tc := range []struct{ name, fields string }{
		{"claudePlain", `"subagent_type":"claude","description":"fix typo","prompt":"Fix the typo in the help text and report."`},
		{"ownedBrief", `"subagent_type":"claude","description":"sonnet: fix parser","prompt":"Owned: internal/alpha/sub/sub.go\n\nTask: fix the parser bug and add regression coverage"`},
		{"explicit", `"subagent_type":"claude","model":"sonnet","description":"sonnet: fix parser","prompt":"Fix the parser bug and add regression coverage"`},
	} {
		b.Run(tc.name, func(b *testing.B) {
			payload := fmt.Sprintf(`{"cwd":%q,"session_id":"bench1","tool_name":"Agent","tool_input":{%s}}`, repo, tc.fields)
			var out bytes.Buffer
			if code := runEffortHook(strings.NewReader(payload), &out); code != core.ExitProceed {
				b.Fatalf("fixture: exit %d, output %q", code, out.String())
			}
			b.ReportAllocs()
			for b.Loop() {
				out.Reset()
				runEffortHook(strings.NewReader(payload), &out)
			}
		})
	}
}

func dispatchEffortFixture(b *testing.B) string {
	b.Helper()
	cfg := vaulttest.Use(b)
	b.Setenv("HOME", b.TempDir())
	b.Setenv("ANTHROPIC_BASE_URL", "")
	b.Setenv("HARNESS_HOOK_AGENT", "")
	b.Setenv(route.OverlayVar, "")
	repo := writeBenchRepoFixture(b)
	b.Setenv("CLAUDE_PROJECT_DIR", repo)
	b.Chdir(repo)
	files := map[string]string{
		filepath.Join(cfg, "agents", "claude.md"):               "---\nname: claude\n---\n",
		filepath.Join(paths.MemoryStoreDir(), "conventions.md"): "# Conventions\n\n- parser bug regression coverage requires a focused test <!-- id:00000001 -->\n",
	}
	for path, body := range files {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			b.Fatal(err)
		}
		old := time.Now().Add(-time.Hour)
		if err := os.Chtimes(path, old, old); err != nil {
			b.Fatal(err)
		}
	}
	return repo
}

// A relay spawn's prompt becomes its fixed ask reading a brief file that holds the caller's prompt; a rerun keeps it.
func TestRelayPromptRewrittenToFixedAsk(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	spawn := func(prompt string) core.Result {
		raw, _ := json.Marshal(map[string]any{"tool_name": "Agent", "tool_input": map[string]any{
			"subagent_type": "codex", "model": "haiku", "description": "haiku: review", "prompt": prompt}})
		return effortResult(string(raw))
	}
	res := spawn("Workdir: /tmp/w\n\nreview the diff")
	prompt, _ := res.UpdatedInput["prompt"].(string)
	m := regexp.MustCompile(`- < (\S+)`).FindStringSubmatch(prompt)
	if !strings.HasPrefix(prompt, assets.RelayPromptMarker) || m == nil || !strings.Contains(prompt, `"agent":"codex"`) || !strings.Contains(prompt, "--workdir /tmp/w") {
		t.Fatalf("prompt = %q, want the fixed codex ask with its workdir", prompt)
	}
	if got, _ := os.ReadFile(m[1]); !strings.Contains(string(got), "review the diff") {
		t.Fatalf("brief file = %q, want the caller's prompt", got)
	}
	if again, _ := spawn(prompt).UpdatedInput["prompt"].(string); again != "" && again != prompt {
		t.Fatalf("a rewritten prompt was rewritten again: %q", again)
	}
}

// relaySpawnDoc is an Agent payload for relay type st with prompt and permission mode mode.
func relaySpawnDoc(st, prompt, mode string) string {
	raw, _ := json.Marshal(map[string]any{"tool_name": "Agent", "permission_mode": mode, "tool_input": map[string]any{
		"subagent_type": st, "model": "haiku", "description": "haiku: review", "prompt": prompt}})
	return string(raw)
}

// A marker prompt naming a file the hook did not write (outside the brief dir, a symlink, another session) is no brief.
func TestRelayBriefReadsOnlyHookWrittenFiles(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	own, err := agentpkg.WriteBrief(agentpkg.SessionBriefName("codex", "sess-1"), "the real brief")
	if err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.md")
	if err := os.WriteFile(outside, []byte("not a brief"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := own[:len(own)-len(".md")-32] + strings.Repeat("a", 32) + ".md"
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	wrap := func(path string) string {
		return assets.RelayPromptMarker + ":\n```bash\nclaude-code agents ask - < " + path + "\n```\n"
	}
	if got := relayBrief(wrap(own), "sess-1"); got != "the real brief" {
		t.Errorf("own brief = %q, want its content", got)
	}
	if got := relayBrief(wrap(own), "sess-2"); got != wrap(own) {
		t.Errorf("another session read the brief: %q", got)
	}
	for _, path := range []string{outside, link} {
		if got := relayBrief(wrap(path), "sess-1"); got != wrap(path) {
			t.Errorf("relayBrief read %s: %q, want the prompt itself", path, got)
		}
	}
	wrapped := assets.RelayPromptMarker + ":\n```bash\nclaude-code agents ask - < " + own + "\n```\n"
	if got := claimInput(core.ParseInput(strings.NewReader(relaySpawnDoc("codex", wrapped, "")))).Nested("tool_input", "prompt"); got != wrapped {
		t.Errorf("claim input without a session read the brief of session sess-1: %q", got)
	}
	doc := map[string]any{"session_id": "sess-1", "tool_name": "Agent", "tool_input": map[string]any{"subagent_type": "codex", "prompt": wrapped}}
	raw, _ := json.Marshal(doc)
	if got := claimInput(core.ParseInput(bytes.NewReader(raw))).Nested("tool_input", "prompt"); got != "the real brief" {
		t.Errorf("claim input = %q, want the wrapped brief so a resent relay still claims its Task:", got)
	}
}

// A marker prompt built for another relay type is rebuilt for the dispatched one on the same brief file.
func TestRelayWrapperRebuiltForDispatchedType(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	path, err := agentpkg.WriteBrief(agentpkg.SessionBriefName("codex", ""), "review the diff")
	if err != nil {
		t.Fatal(err)
	}
	codex, _ := assets.RelayPrompt("codex", path, "", nil, "", nil)
	res := effortResult(relaySpawnDoc("gemini", codex, ""))
	got, _ := res.UpdatedInput["prompt"].(string)
	if !strings.Contains(got, `"agent":"gemini"`) || strings.Contains(got, `"agent":"codex"`) || !strings.Contains(got, path) {
		t.Fatalf("prompt = %q, want the gemini ask on the same brief file", got)
	}
}

// A brief that cannot be written denies the relay call: a Bash-only relay never starts with no ask.
func TestRelayBriefWriteFailureDenies(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	res := effortResult(relaySpawnDoc("codex", "review the diff", ""))
	if res.Decision != core.Block || !strings.Contains(res.Reason, "no ask to run") {
		t.Fatalf("result = %+v, want a block naming the missing ask", res)
	}
}

// The auto-mode resend names the Agent tool's own keys, not the spawn mod's.
func TestChangedFieldsNamesAgentKeys(t *testing.T) {
	orig := map[string]any{"subagent_type": "a", "prompt": "p"}
	upd := map[string]any{"subagent_type": "b", "prompt": "q"}
	if got := changedFields(orig, upd, false); got["subagent_type"] != "b" || got["prompt"] != "q" || got["subagentType"] != nil {
		t.Errorf("agent keys = %v", got)
	}
	if got := changedFields(orig, upd, true); got["subagentType"] != "b" || got["subagent_type"] != nil {
		t.Errorf("mod keys = %v", got)
	}
}

// An explicit --profile replaces the baked profile:auto in a relay's label route.
func TestRelayRouteProfileBeatsBakedAuto(t *testing.T) {
	run := newDispatchRun(nil)
	run.profile = "qa"
	provider, profile, _ := relayRoute(run, askLine{Provider: "databricks", Profile: "auto"})
	if provider != "" || profile != "qa" {
		t.Errorf("route = %q/%q, want the typed profile qa and no baked provider", provider, profile)
	}
}

// Auto mode applies no updatedInput: a relay's rewrite is a deny carrying the prompt to resend, and the resend passes.
func TestRelayPromptAutoModeDeniesWithResend(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	res := effortResult(relaySpawnDoc("codex", "Verify: go test ./x\n\nreview the diff", "auto"))
	_, js, ok := strings.Cut(res.Reason, "resend this Agent call with ")
	if res.Decision != core.Block || !ok {
		t.Fatalf("auto relay = %+v, want a block carrying the resend fields", res)
	}
	var fields map[string]any
	if err := json.NewDecoder(strings.NewReader(js)).Decode(&fields); err != nil {
		t.Fatalf("resend fields in %q: %v", res.Reason, err)
	}
	prompt, _ := fields["prompt"].(string)
	if !strings.HasPrefix(prompt, assets.RelayPromptMarker) || !strings.Contains(prompt, `go test ./x`) {
		t.Fatalf("resend prompt = %q, want the fixed ask with the quoted Verify command", prompt)
	}
	if again := effortResult(relaySpawnDoc("codex", prompt, "auto")); again.Decision == core.Block {
		t.Fatalf("the resent prompt was blocked: %s", again.Reason)
	}
}

// A wrapped relay retyped to claude gets its brief back, even when the brief already names its agent.
func TestRetypedRelayWrapperRestoresBrief(t *testing.T) {
	useAgentsDir(t, "claude", "coworker")
	stubLabelModels(t, "")
	t.Setenv("TMPDIR", t.TempDir())
	brief := "Agent: pi\nCodemode: off\n\nreview the diff"
	path, err := agentpkg.WriteBrief(agentpkg.SessionBriefName("coworker", ""), brief)
	if err != nil {
		t.Fatal(err)
	}
	wrapper, ok := assets.RelayPrompt("coworker", path, "", map[string]string{"codemode": "off"}, "", nil)
	if !ok {
		t.Fatal("no coworker relay prompt")
	}
	res := effortResult(relaySpawnDoc("coworker", wrapper, ""))
	got, _ := res.UpdatedInput["prompt"].(string)
	if st, _ := res.UpdatedInput["subagent_type"].(string); st != "claude" || got != brief {
		t.Fatalf("retyped = %q with prompt %q, want claude and the original brief", st, got)
	}
}

// The spawn mod query for a relay whose brief cannot be written answers a refusal prompt, not `{}` and the raw brief.
func TestSpawnAnswerRefusesWhenRelayBriefNotWritten(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", filepath.Join(t.TempDir(), "missing"))
	res := spawnAnswer(core.ParseInput(strings.NewReader(relaySpawnDoc("codex", "review the diff", ""))))
	var out map[string]string
	if err := json.Unmarshal([]byte(res.Stdout), &out); err != nil || !strings.Contains(out["prompt"], "no ask to run") || strings.Contains(out["prompt"], "review the diff") {
		t.Fatalf("answer %q (%v), want a prompt that refuses with the reason and drops the brief", res.Stdout, err)
	}
}

// A brief's Workdir differs from the relay's cwd: the diff check in the prompt runs in the workdir.
func TestRelayPromptDiffRunsInWorkdir(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	path, err := agentpkg.WriteBrief(agentpkg.SessionBriefName("codex", ""), "task")
	if err != nil {
		t.Fatal(err)
	}
	for workdir, want := range map[string]string{"/tmp/w x": "`rtk git -C '/tmp/w x' diff --stat`", "": "`rtk git diff --stat`"} {
		got, _ := assets.RelayPrompt("codex", path, workdir, nil, "", nil)
		if !strings.Contains(got, want) {
			t.Errorf("workdir %q: prompt lacks %s: %q", workdir, want, got)
		}
	}
}

// A verify command reaches bash in the workdir as one argument: background parts and comments stay inside it.
func TestRelayVerifyCompoundStaysInWorkdir(t *testing.T) {
	for _, verify := range []string{"go test ./a & go test ./b; wait", "go test ./... # scoped check"} {
		got, _ := assets.RelayPrompt("codex", "/dev/null", "/tmp/w", nil, verify, nil)
		if want := strconv.Quote("cd /tmp/w && bash -c " + textutil.QuoteSH(verify)); !strings.Contains(got, want) {
			t.Errorf("verify %q not passed whole to bash in the workdir: %q", verify, got)
		}
	}
}

// The verb's --profile and --model reach the relay's generated ask, not only its label route.
func TestRelayOverridesReachAsk(t *testing.T) {
	run := newDispatchRun(nil)
	run.profile, run.model = "qa", "sonnet"
	got, _ := assets.RelayPrompt("codex", "/dev/null", "", relayOverrides(run, "Off"), "", nil)
	baked, _ := relayAskLine("codex")
	ask, _ := readAskLine(quotedFields(askLineOf(t, got))[3:])
	if ask.Profile != "qa" || ask.Provider != "" || ask.Model != "sonnet" || !strings.Contains(got, `"codemode":"off"`) {
		t.Errorf("ask route = %+v in %q, want qa/sonnet with no provider", ask, got)
	}
	if p, pr, m := relayRoute(run, baked); p != ask.Provider || pr != ask.Profile || m != ask.Model {
		t.Errorf("label route %q/%q/%q differs from the ask's %+v", p, pr, m, ask)
	}
}

// An apostrophe in an override stays inside the --overlay argument.
func TestRelayOverlayQuotesApostrophe(t *testing.T) {
	run := newDispatchRun(nil)
	run.model = "it's; touch /tmp/x"
	got, _ := assets.RelayPrompt("codex", "/dev/null", "", relayOverrides(run, ""), "", nil)
	ask, _ := readAskLine(quotedFields(askLineOf(t, got))[3:])
	if ask.Model != run.model {
		t.Errorf("model = %q, want %q intact in %q", ask.Model, run.model, got)
	}
}

// askLineOf is the `claude-code agents ask` line of a relay prompt.
func askLineOf(t *testing.T, prompt string) string {
	t.Helper()
	for line := range strings.SplitSeq(prompt, "\n") {
		if strings.HasPrefix(line, "claude-code agents ask ") {
			return line
		}
	}
	t.Fatalf("no ask line in %q", prompt)
	return ""
}

// A marker prompt whose brief file is gone or another session's is denied, never wrapped again as a fresh brief.
func TestRelayMarkerPromptWithoutOwnBriefDenied(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("TMPDIR", t.TempDir())
	own, err := agentpkg.WriteBrief(agentpkg.SessionBriefName("codex", "sess-1"), "the real brief")
	if err != nil {
		t.Fatal(err)
	}
	wrapper, _ := assets.RelayPrompt("codex", own, "", nil, "", nil)
	doc := func(session string) string {
		raw, _ := json.Marshal(map[string]any{"session_id": session, "tool_name": "Agent", "tool_input": map[string]any{
			"subagent_type": "codex", "model": "haiku", "description": "haiku: review", "prompt": wrapper}})
		return string(raw)
	}
	if res := effortResult(doc("sess-2")); res.Decision != core.Block || !strings.Contains(res.Reason, "resend the original brief") {
		t.Errorf("foreign-session brief: %+v, want a deny", res)
	}
	if err := os.Remove(own); err != nil {
		t.Fatal(err)
	}
	if res := effortResult(doc("sess-1")); res.Decision != core.Block || !strings.Contains(res.Reason, "resend the original brief") {
		t.Errorf("missing brief file: %+v, want a deny", res)
	}
}
