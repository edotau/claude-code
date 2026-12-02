package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/driver/codex"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/hooks/hooktelemetry"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/memory/memtest"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/settings"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/inflight"
)

func TestDispatchBlockingGateFailsClosedOnPanic(t *testing.T) {
	gate := bound("gate", "Bash", time.Second, func(*core.Input) core.Result { panic("scan blew up") })
	gate.Spec.Blocks = true
	leaf := core.ParseInput(strings.NewReader(`{"tool_name":"Bash","agent_id":"a1","tool_input":{"command":"ls"}}`))
	res, _ := Dispatch([]Bound{gate}, "PreToolUse", leaf, &bytes.Buffer{})
	if res.Decision != core.Block || !strings.Contains(res.Reason, "gate") {
		t.Errorf("panicking Blocks:true handler must block, even for a leaf, got %+v", res)
	}
}

// A panic in a module's own process: an advisory module proceeds, a Blocks gate blocks.
func TestRunDirectPanicAdvisoryProceedsGateBlocks(t *testing.T) {
	dir := t.TempDir()
	defer hooktelemetry.DirForTest(dir)()
	for _, name := range []string{"memory-start", "safety-scan"} {
		orig := native[name]
		native[name] = func(*core.Input) core.Result { panic("module blew up") }
		t.Cleanup(func() { native[name] = orig })
	}
	var out, errb bytes.Buffer
	if code := runDirect("", "memory-start", strings.NewReader(`{"session_id":"s"}`), &out, &errb); code != core.ExitProceed ||
		!strings.Contains(errb.String(), "panic: module blew up") {
		t.Errorf("advisory panic: exit %d stderr %q; want proceed with the panic on stderr", code, errb.String())
	}
	errb.Reset()
	if code := runDirect("", "safety-scan", hosttest.BashPayload("ls"), &out, &errb); code != core.ExitBlock ||
		!strings.Contains(errb.String(), "panic: module blew up") {
		t.Errorf("gate panic: exit %d stderr %q; want ExitBlock naming the panic", code, errb.String())
	}
	assertDirectTelemetry(t, dir, hooktelemetry.OutcomePanic, 2)
}

func assertDirectTelemetry(t *testing.T, dir, outcome string, count int) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "telemetry-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("telemetry files %v: %v", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(string(raw), `"outcome":"`+outcome+`"`); got != count {
		t.Errorf("%s outcomes = %d, want %d: %s", outcome, got, count, raw)
	}
}

// unparseable are a garbled, a truncated and an empty hook payload; every host sends a JSON object on a gated event.
var unparseable = []string{`{not json`, `{"tool_name":"Bash","tool_input":{"command":"rm -rf /ho`, ``}

// `hook PreToolUse --<gate>` blocks a payload that does not parse; a non-gate module still runs and proceeds.
func TestRunModuleGateBlocksUnparseablePayload(t *testing.T) {
	flagHarness(t)
	ran := 0
	orig := native["rtk-rewrite"]
	native["rtk-rewrite"] = func(in *core.Input) core.Result { ran++; return orig(in) }
	t.Cleanup(func() { native["rtk-rewrite"] = orig })
	for _, payload := range unparseable {
		code, _, errb := runFlags("PreToolUse", strings.NewReader(payload), "--safety-scan")
		if code != core.ExitBlock || !strings.Contains(errb, "safety-scan: unreadable hook payload (") {
			t.Errorf("--safety-scan on %q: exit %d stderr %q; want ExitBlock naming the hook and payload", payload, code, errb)
		}
		if code, out, errb := runFlags("PreToolUse", strings.NewReader(payload), "--rtk-rewrite"); denied(code, out) {
			t.Errorf("--rtk-rewrite on %q: exit %d stdout %q stderr %q; a non-gate must not block", payload, code, out, errb)
		}
	}
	if ran != len(unparseable) {
		t.Errorf("rtk-rewrite ran %d times, want %d", ran, len(unparseable))
	}
	t.Setenv("HARNESS_HOOK_AGENT", "gemini")
	if code, out, _ := runFlags("PreToolUse", strings.NewReader(""), "--safety-scan"); code != core.ExitProceed ||
		!strings.Contains(out, `"deny"`) {
		t.Errorf("gemini empty payload: exit %d stdout %q; want the JSON deny agy blocks on", code, out)
	}
	t.Setenv("HARNESS_HOOK_AGENT", "")
	if code, _, errb := runFlags("PreToolUse", hosttest.BashPayload("ls -la"), "--safety-scan"); code != core.ExitProceed {
		t.Errorf("valid ls: exit %d stderr %q, want proceed", code, errb)
	}
	if code, _, errb := runFlags("PreToolUse", hosttest.BashPayload("rm -rf /"), "--safety-scan"); code != core.ExitBlock || strings.Contains(errb, "unreadable") {
		t.Errorf("valid rm -rf /: exit %d stderr %q, want the scan's own block", code, errb)
	}
}

// The event form blocks an unparseable payload for every gate on the event, matcher or not; non-gates still run.
func TestDispatchGateBlocksUnparseablePayload(t *testing.T) {
	gateRan, otherRan := 0, 0
	gate := bound("gate", "Bash", time.Second, func(*core.Input) core.Result { gateRan++; return core.Result{} })
	gate.Spec.Blocks = true
	other := bound("other", "", time.Second, func(*core.Input) core.Result { otherRan++; return core.Result{Context: "ran"} })
	for _, payload := range unparseable {
		res, _ := Dispatch([]Bound{gate, other}, "PreToolUse", core.ParseInput(strings.NewReader(payload)), io.Discard)
		if res.Decision != core.Block || !strings.Contains(res.Reason, "gate: unreadable hook payload (") || res.Context != "ran" {
			t.Errorf("%q: got %+v; want a block naming the gate plus the non-gate's context", payload, res)
		}
	}
	if gateRan != 0 || otherRan != len(unparseable) {
		t.Errorf("gate ran %d, non-gate ran %d; want 0 and %d", gateRan, otherRan, len(unparseable))
	}
	if res, _ := Dispatch([]Bound{gate, other}, "PreToolUse", bashInput(), io.Discard); res.Decision != core.Allow || gateRan != 1 {
		t.Errorf("valid payload: got %+v, gate ran %d; want allow after the gate ran once", res, gateRan)
	}
}

// `hook PreToolUse` renders the unparseable-payload block as Claude's deny document; a valid payload is not denied.
func TestRunEventGateBlocksUnparseablePayload(t *testing.T) {
	flagHarness(t)
	// safety-scan is the PreToolUse module that still blocks; docs-placement no longer does.
	if code, out, errb := runFlags("PreToolUse", strings.NewReader(unparseable[0]), "--safety-scan"); !denied(code, out) || !strings.Contains(out+errb, "unreadable hook payload") {
		t.Errorf("hook PreToolUse on a garbled payload: exit %d stdout %q stderr %q; want a deny naming the payload", code, out, errb)
	}
	if code, out, errb := runFlags("PreToolUse", hosttest.BashPayload("ls -la")); denied(code, out) {
		t.Errorf("hook PreToolUse on valid ls: exit %d stdout %q stderr %q; want no deny", code, out, errb)
	}
}

// A retired name is a loud no-op, never a silent exit 1; an unknown guard name fails closed.
func TestRetiredAndUnknownGuardHookNames(t *testing.T) {
	var out, errw bytes.Buffer
	if code := RunArgs("PreToolUse", []string{"--old-bash-guard"}, strings.NewReader(`{}`), &out, &errw); code != core.ExitBlock || errw.Len() == 0 {
		t.Errorf("unknown guard on PreToolUse: code %d stderr %q", code, errw.String())
	}
	errw.Reset()
	if code := RunArgs("Stop", []string{"--old-bash-guard"}, strings.NewReader(`{}`), &out, &errw); code != 0 || errw.Len() == 0 {
		t.Errorf("unknown guard on Stop proceeds with a note: code %d stderr %q", code, errw.String())
	}
	errw.Reset()
	if code := RunArgs("PreToolUse", []string{"--access-trace"}, strings.NewReader(`{}`), &out, &errw); code != 1 {
		t.Errorf("a removed non-guard name exits 1, got %d", code)
	}
}

// TestSafetyScanAttributionFooterCopilotShape: the Copilot payload gets the reason as permissionDecisionReason.
func TestSafetyScanAttributionFooterCopilotShape(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cmd := `git commit -m "feat: x" -m "Co-Authored-By: Claude <noreply@anthropic.com>"`
	payload := bytes.NewReader(copilotJSON(cmd))
	var out, errb bytes.Buffer
	if got := runDirect("", "safety-scan", payload, &out, &errb); got != core.ExitBlock {
		t.Fatalf("%q: got %d want ExitBlock (out=%s err=%s)", cmd, got, out.String(), errb.String())
	}
	var doc struct {
		Decision string `json:"permissionDecision"`
		Reason   string `json:"permissionDecisionReason"`
	}
	if err := json.Unmarshal(out.Bytes(), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Decision != "deny" || !strings.Contains(strings.ToLower(doc.Reason), "attribution") {
		t.Errorf("permissionDecisionReason missing 'attribution': %s", out.String())
	}
}

func TestCopilotPayloadOverridesCodexVendor(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HARNESS_HOOK_AGENT", "codex")
	payload := `{"sessionId":"copilot","toolName":"bash","toolArgs":{"command":"sudo apt install x"}}`
	if vendor := core.ParseInput(strings.NewReader(payload)).Agent(); vendor != core.AgentCopilot {
		t.Fatalf("Vendor() = %q, want %q", vendor, core.AgentCopilot)
	}
	var stdout strings.Builder
	if rc := runDirect("", "safety-scan", strings.NewReader(payload), &stdout, io.Discard); rc != core.ExitBlock {
		t.Fatalf("rc = %d, want ExitBlock (%d)", rc, core.ExitBlock)
	}
	var out struct {
		PermissionDecision string `json:"permissionDecision"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &out); err != nil {
		t.Fatal(err)
	}
	if out.PermissionDecision != "deny" {
		t.Fatalf("Copilot permission decision = %q, want deny", out.PermissionDecision)
	}
}

// copilotJSON is the Copilot-shaped Bash hook payload for cmd.
func copilotJSON(cmd string) []byte {
	b, _ := json.Marshal(map[string]any{"sessionId": "x", "toolName": "Bash", "toolArgs": map[string]string{"command": cmd}})
	return b
}

// A worktree create or remove that panics or overruns exits 1: exit 0 would report a worktree made or removed.
func TestWorktreeDispatchFailureExitsNonzero(t *testing.T) {
	for _, tc := range []struct{ module, failure string }{
		{"worktree-create", "panic"}, {"worktree-create", "timeout"}, {"worktree-remove", "panic"}, {"worktree-remove", "timeout"},
	} {
		t.Run(tc.module+"/"+tc.failure, func(t *testing.T) {
			release, finished := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() { close(release); <-finished })
			spec := specOf(tc.module)
			spec.Budget = time.Millisecond
			run := func(*core.Input) core.Result {
				defer close(finished)
				if tc.failure == "panic" {
					panic(tc.module + " failed")
				}
				<-release
				return core.Result{Stdout: "/unusable/worktree"}
			}
			var out, errb bytes.Buffer
			res, err := Dispatch([]Bound{{Group: "worktree", Spec: spec, Run: run}}, spec.Event, &core.Input{}, &errb)
			if err != nil {
				t.Fatal(err)
			}
			code := core.Emit(core.AgentClaude, spec.Event, res, &out, &errb)
			if code != 1 || out.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q; want exit 1 without a worktree path", code, out.String())
			}
			if !strings.Contains(errb.String(), tc.module) {
				t.Fatalf("missing failed handler diagnostic: %q", errb.String())
			}
		})
	}
}

// A declared module on a non-PreToolUse wrong event never blocks; a blocking one exits 0 and names its event.
func TestDeclaredModuleOnWrongEventDecidesByBlocks(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	for _, s := range settings.Specs() {
		event := settings.EventStop
		if s.Event == event {
			event = settings.EventSessionEnd
		}
		if declaredOn(s.Name, event) { // a module spanning events (docs-plan) serves the other one
			continue
		}
		want := map[bool]int{false: 1, true: 0}[s.Blocks] // exit 1 is Claude Code's non-blocking error; nothing exits 2 here
		var out, errb bytes.Buffer
		code := RunArgs(event, []string{"--" + s.Name}, strings.NewReader(`{}`), &out, &errb)
		if code != want || s.Blocks != strings.Contains(errb.String(), "runs on "+s.Event) {
			t.Errorf("hook %s --%s: exit %d stderr %q; want exit %d, naming %s only when Blocks", event, s.Name, code, errb.String(), want, s.Event)
		}
	}
}

// A gate whose blocking call outlasts its HookContext fails open before the dispatcher's timer calls it an overrun.
func TestHookContextExpiresBeforeDispatcherBudget(t *testing.T) {
	spec := specOf("docs-placement") // an overrun would skip the handler and lose its note
	orig := core.HookMargin
	t.Cleanup(func() { core.HookMargin = orig })
	core.HookMargin = spec.Budget - 30*time.Millisecond // HookContext reads the registry budget: its deadline is 30ms in
	spec.Budget = 400 * time.Millisecond                // the handler returns at 30ms; slack keeps a loaded machine from an overrun
	run := func(*core.Input) core.Result {
		ctx, cancel := core.HookContext(spec.Name)
		defer cancel()
		<-ctx.Done()
		return core.Result{Stderr: fmt.Sprintf("failed open: %v", ctx.Err())}
	}
	var log bytes.Buffer
	res, err := Dispatch([]Bound{{Group: "docs", Spec: spec, Run: run}}, spec.Event, core.ParseInput(strings.NewReader(`{"tool_name":"Write"}`)), &log)
	if err != nil || res.Decision == core.Block || !strings.Contains(res.Stderr, "failed open: context deadline exceeded") {
		t.Fatalf("got %+v err %v log %q; want the handler's own fail-open, no overrun", res, err, log.String())
	}
	core.HookMargin = specOf(spec.Name).Budget // a margin that eats the budget leaves half of it, never zero
	ctx, cancel := core.HookContext(spec.Name)
	defer cancel()
	if dl, _ := ctx.Deadline(); time.Until(dl) < specOf(spec.Name).Budget/4 {
		t.Fatalf("deadline %s away; want about half the %s budget", time.Until(dl), specOf(spec.Name).Budget)
	}
}

// A failing worktree handler must fail the dispatcher: Claude Code reads exit 0 as "worktree created".
func TestWorktreeFailureKeepsExitCode(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	orig := native["worktree-create"]
	native["worktree-create"] = func(*core.Input) core.Result { return core.Result{Stderr: "worktree-create: boom", ExitCode: 1} }
	t.Cleanup(func() { native["worktree-create"] = orig })

	var out, errb strings.Builder
	code := runEvent("WorktreeCreate", "", strings.NewReader(`{"hook_event_name":"WorktreeCreate","name":"x"}`), &out, &errb)
	if code != 1 || !strings.Contains(errb.String(), "boom") || out.Len() != 0 {
		t.Fatalf("code=%d stdout=%q stderr=%q; want exit 1, empty stdout, stderr kept", code, out.String(), errb.String())
	}
}

// A background Agent's PostToolUse reaches no dispatch runner (dispatch-workflow matches Workflow only): claim stays.
func TestAgentPostToolUseKeepsBackgroundClaim(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	if inflight.SessionOwner() == 0 {
		t.Skip("session owner unavailable")
	}
	pre := `{"hook_event_name":"PreToolUse","tool_name":"Agent","tool_use_id":"toolu_bg","tool_input":{"prompt":"x","model":"sonnet"}}`
	post := `{"hook_event_name":"PostToolUse","tool_name":"Agent","tool_use_id":"toolu_bg","tool_response":{"status":"async_launched"}}`
	runEvent("PreToolUse", "", strings.NewReader(pre), &bytes.Buffer{}, &bytes.Buffer{})
	runEvent("PostToolUse", "", strings.NewReader(post), &bytes.Buffer{}, &bytes.Buffer{})
	if m, _ := filepath.Glob(filepath.Join(inflight.Dir(), inflight.Prefix+"*toolu_bg")); len(m) != 1 {
		t.Fatalf("claim markers after the Agent PostToolUse = %v, want the one claimed at PreToolUse", m)
	}
}

// `claude-code hook PreToolUse --codex-agent-route` (RunArgs) must emit the same wire shape the native runner renders.
func TestCodexAgentRouteThroughRunKeepsWireShape(t *testing.T) {
	root := vaulttest.Use(t)
	t.Setenv(settings.AgentEnv, core.AgentCodex)
	t.Setenv(settings.CodexProfileEnv, "probe")
	vaulttest.Put(t, vault.Overlay, "providers", `{"providers":{"databricks":{"probe":{"preset":"databricks","host":"https://example.invalid","auth":{"type":"none"}}}},"routing":{"cells":{"codex":{"sonnet":{"model":"gpt-6-astra","effort":"high"}}}}}`)
	catalog := filepath.Join(root, "catalog.json")
	if err := os.WriteFile(catalog, []byte(`{"models":[{"slug":"databricks-gpt-6-astra","visibility":"list"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(settings.CodexCatalogEnv, catalog)
	body, _ := json.Marshal(map[string]any{"session_id": "native-session", "tool_use_id": "spawn-1", "tool_name": "collaborationspawn_agent",
		"model": "databricks-gpt-6-1-sol", "tool_input": map[string]any{"fork_turns": "none", "message": "add a --verbose flag", "task_name": "probe_child", "agent_type": "default"}})

	var directOut, directErr, runOut, runErr bytes.Buffer
	if code := runDirect("", "codex-agent-route", bytes.NewReader(body), &directOut, &directErr); code != core.ExitProceed {
		t.Fatalf("direct exit = %d", code)
	}
	if code := RunArgs("PreToolUse", []string{"--codex-agent-route"}, bytes.NewReader(body), &runOut, &runErr); code != core.ExitProceed {
		t.Fatalf("Run exit = %d (stderr %s)", code, &runErr)
	}
	if runOut.Len() == 0 || runOut.String() != directOut.String() {
		t.Fatalf("Run output %q != direct %q (want a non-empty routed allow)", &runOut, &directOut)
	}
	h, _ := hosttest.OneDoc(t, runOut.String())["hookSpecificOutput"].(map[string]any)
	if updated, _ := h["updatedInput"].(map[string]any); h["permissionDecision"] != "allow" || updated["model"] != "databricks-gpt-6-astra" {
		t.Fatalf("wire shape = %v", h)
	}
}

// stopFormatFixture is a git repo holding an unformatted mine.go plus a transcript that triggers the stop gates.
type stopFormatFixture struct {
	mine string
	ugly string
	stop func(id string, active bool) (int, string)
}

// newStopFormatFixture hermetically sets up the Stop event run through the checkpoint, update and format groups.
func newStopFormatFixture(t *testing.T) stopFormatFixture {
	t.Helper()
	for _, bin := range []string{"gofmt", "git"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skip(bin + " not on PATH")
		}
	}
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HARNESS_VAULT_KEY", "0123456789abcdef0123456789abcdef")
	t.Setenv(memory.UpdateChildEnv, "")
	for _, k := range []string{"ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL", "ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL"} {
		t.Setenv(k, "")
	}
	memtest.StubSpawn(t, false)
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	if out, err := exec.Command("git", "-C", repo, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	ugly := "package x\nfunc  F( ) {}\n"
	mine := filepath.Join(repo, "mine.go")
	_ = os.WriteFile(mine, []byte(ugly), 0o644)
	tr := filepath.Join(t.TempDir(), "t.jsonl")
	edit := `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Edit","input":{"file_path":"/r/a.go"}}]}}` + "\n"
	write := fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write","input":{"file_path":%q}}]}}`+"\n", mine)
	usage := `{"type":"assistant","message":{"model":"claude-sonnet-4-5","usage":{"input_tokens":180000,"cache_read_input_tokens":0,"output_tokens":0}}}` + "\n"
	_ = os.WriteFile(tr, []byte(strings.Repeat(edit, 5)+write+usage), 0o600)
	stop := func(id string, active bool) (int, string) {
		p := fmt.Sprintf(`{"session_id":%q,"cwd":%q,"transcript_path":%q,"stop_hook_active":%t}`, id, repo, tr, active)
		var out, errb bytes.Buffer
		code := runEvent("Stop", "", strings.NewReader(p), &out, &errb)
		return code, errb.String() + out.String()
	}
	return stopFormatFixture{mine: mine, ugly: ugly, stop: stop}
}

// Stop notes the unsaved memory update without blocking, formats, and keeps another module's block when one fires.
func TestStopCombinesBlocksAndStillFormats(t *testing.T) {
	f := newStopFormatFixture(t)
	mine, ugly, stop := f.mine, f.ugly, f.stop
	code, msg := stop("s1", false)
	if code != core.ExitProceed || !strings.Contains(msg, "memory update") {
		t.Fatalf("memory alone must note, not block: got %d, msg=%q", code, msg)
	}
	if b, _ := os.ReadFile(mine); string(b) == ugly {
		t.Error("the format group must run on Stop")
	}

	format := native["format-stop"]
	native["format-stop"] = func(in *core.Input) core.Result {
		r := format(in)
		r.Decision, r.Reason = core.Block, "leaf still running"
		return r
	}
	t.Cleanup(func() { native["format-stop"] = format })
	_ = os.WriteFile(mine, []byte(ugly), 0o644)
	code, msg = stop("s2", true)
	if code != core.ExitBlock || !strings.Contains(msg, "leaf still running") || strings.Contains(msg, "Context usage") {
		t.Errorf("another module's block must survive the memory note: code=%d msg=%q", code, msg)
	}
	if b, _ := os.ReadFile(mine); string(b) == ugly {
		t.Error("the format group must run even when the stop is blocked")
	}
}

// hookAgents is every agent a hook payload can name.
var hookAgents = []string{core.AgentClaude, core.AgentCodex, core.AgentCopilot, core.AgentGemini, core.AgentOpencode}

// stubNatives swaps every module's Runner for one returning verdicts[name] (unset: a silent pass); ran records calls.
func stubNatives(t *testing.T, verdicts map[string]core.Result) map[string]bool {
	var mu sync.Mutex
	ran := map[string]bool{}
	for name, orig := range native {
		native[name] = func(*core.Input) core.Result {
			mu.Lock()
			ran[name] = true
			mu.Unlock()
			return verdicts[name]
		}
		t.Cleanup(func() { native[name] = orig })
	}
	return ran
}

// toolPayload is agent's hook payload naming a tool s's matcher accepts (agy's toolCall shape for gemini).
func toolPayload(agent string, s settings.EventSpec) *strings.Reader {
	tool := strings.Trim(strings.Split(s.Matcher, "|")[0], ".*$")
	if agent == core.AgentGemini {
		return strings.NewReader(fmt.Sprintf(`{"toolCall":{"name":%q,"args":{}}}`, tool))
	}
	return strings.NewReader(fmt.Sprintf(`{"hook_event_name":%q,"session_id":"s","tool_name":%q}`, s.Event, tool))
}

// nativeRuns reports whether agent's own hook file runs module name as `hook <Event> --<name>`.
func nativeRuns(agent string, s settings.EventSpec) bool {
	return slices.ContainsFunc(settings.SpecsFor(agent, "native"), func(n settings.EventSpec) bool {
		return n.Name == s.Name && n.Matcher == s.Matcher
	})
}

// `hook <Event> --all` runs, per agent and module, exactly what that agent's hook file runs one module at a time.
func TestEventFormAgreesWithModuleForm(t *testing.T) {
	ran := stubNatives(t, nil)
	for _, agent := range hookAgents {
		t.Setenv(settings.AgentEnv, agent)
		for _, s := range settings.Specs() {
			clear(ran)
			RunArgs(s.Event, []string{settings.AllFlag}, toolPayload(agent, s), io.Discard, io.Discard)
			if want := nativeRuns(agent, s); ran[s.Name] != want {
				t.Errorf("%s · %s --%s: event form ran=%v, module form runs=%v", agent, s.Event, s.Name, ran[s.Name], want)
			}
			checkRealTools(t, ran, agent, s)
		}
	}
}

// checkRealTools runs s's event form on agent's own tool names and checks it runs s where agent's hook file would.
func checkRealTools(t *testing.T, ran map[string]bool, agent string, s settings.EventSpec) {
	for _, tool := range realTools[agent] {
		if s.Matcher == "" {
			return
		}
		clear(ran)
		RunArgs(s.Event, []string{settings.AllFlag}, realPayload(agent, s.Event, tool), io.Discard, io.Discard)
		// ran is keyed by module name, so a name shared by two groups counts when either spec runs.
		want := slices.ContainsFunc(settings.Specs(), func(o settings.EventSpec) bool {
			return o.Name == s.Name && o.Event == s.Event && nativeRuns(agent, o) && renderedMatch(t, agent, o, tool)
		})
		if ran[s.Name] != want {
			t.Errorf("%s · %s %s --%s: event form ran=%v, module form runs=%v", agent, s.Event, tool, s.Name, ran[s.Name], want)
		}
	}
}

// realTools are each agent's own hook tool names for a shell command and a file write.
var realTools = map[string][]string{
	core.AgentClaude:   {"Bash", "Write"},
	core.AgentCodex:    {"Bash", "apply_patch"},       // codex/permissions.go matchesBash; apply_patch is its file write
	core.AgentCopilot:  {"bash", "create"},            // copilot/home.go CopilotJSON: Write|create, lowercased names
	core.AgentGemini:   {"run_command", "write_file"}, // gemini/settings.go AgyMatcher
	core.AgentOpencode: {"Bash", "Write"},             // opencode/hooks.go claudeTool and plugin.go TOOLS rename to Claude's
}

// realPayload is agent's own PreToolUse/PostToolUse document for tool: agy's toolCall, Copilot's camelCase shape.
func realPayload(agent, event, tool string) *strings.Reader {
	switch agent {
	case core.AgentGemini:
		return strings.NewReader(fmt.Sprintf(`{"toolCall":{"name":%q,"args":{}}}`, tool))
	case core.AgentCopilot:
		return strings.NewReader(fmt.Sprintf(`{"sessionId":"s","toolName":%q,"toolArgs":"{}"}`, tool))
	}
	return strings.NewReader(fmt.Sprintf(`{"hook_event_name":%q,"session_id":"s","tool_name":%q}`, event, tool))
}

// renderedMatch reports whether the matcher agent's rendered hook file puts on module s selects tool.
func renderedMatch(t *testing.T, agent string, s settings.EventSpec, tool string) bool {
	m := s.Matcher
	switch agent {
	case core.AgentGemini:
		var ok bool
		if m, ok = gemini.AgyMatcher(s.Matcher); !ok {
			return false
		}
	case core.AgentCopilot:
		m = renderedMatcher(t, copilot.CopilotJSON, s.Event, s.Name)
	case core.AgentCodex:
		m = renderedMatcher(t, codex.CodexJSON, s.Event, s.Name)
	}
	return m == "" || regexp.MustCompile(`^(?:`+m+`)$`).MatchString(tool)
}

// renderedMatcher is the matcher on module name's entry in a vendor's rendered hooks JSON (Copilot flat, Codex nested).
func renderedMatcher(t *testing.T, render func() ([]byte, error), event, name string) string {
	raw, err := render()
	if err != nil {
		t.Fatal(err)
	}
	var ms []string
	var doc struct {
		Hooks map[string][]struct {
			Matcher string
			Bash    string
			Hooks   []struct{ Command string }
		}
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for k, entries := range doc.Hooks {
		if !strings.EqualFold(k, event) {
			continue
		}
		for _, e := range entries {
			for _, h := range append([]struct{ Command string }{{e.Bash}}, e.Hooks...) {
				if f := strings.Fields(h.Command); slices.Contains(f, "--"+name) {
					ms = append(ms, e.Matcher)
				}
			}
		}
	}
	if len(ms) == 0 {
		t.Fatalf("module %s is not in the rendered %s hooks", name, event)
	}
	if slices.Contains(ms, "") {
		return ""
	}
	return strings.Join(ms, "|")
}

// consumerDeny is the stdout document agent's hook consumer refuses a call on, at exit 0, for decision d.
func consumerDeny(agent string, d core.Decision, reason string) map[string]any {
	decision := "deny"
	if d == core.Ask && (agent == core.AgentClaude || agent == core.AgentOpencode) { // Claude asks; opencode's plugin blocks on ask
		decision = "ask"
	}
	switch agent {
	case core.AgentGemini: // agy: top-level decision, exit 0
		return map[string]any{"decision": decision, "reason": reason}
	case core.AgentCopilot:
		return map[string]any{"permissionDecision": decision, "permissionDecisionReason": reason}
	}
	return map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": settings.EventPreToolUse, "permissionDecision": decision, "permissionDecisionReason": reason}}
}

// Any PreToolUse module's block or ask, in either form, renders so the agent's consumer refuses the call and sees why.
func TestBlockRendersAsConsumerDeny(t *testing.T) {
	verdicts := map[string]core.Result{}
	stubNatives(t, verdicts)
	for _, s := range settings.Specs() {
		if s.Event != settings.EventPreToolUse {
			continue
		}
		for _, d := range []core.Decision{core.Block, core.Ask} {
			reason := fmt.Sprintf("stub %s decision %d", s.Name, d)
			clear(verdicts)
			verdicts[s.Name] = core.Result{Decision: d, Reason: reason}
			for _, agent := range hookAgents {
				checkConsumerDeny(t, agent, s, d, reason)
			}
		}
	}
}

// checkConsumerDeny runs s in the module form, and the event form where agent binds it, and checks the refusal.
func checkConsumerDeny(t *testing.T, agent string, s settings.EventSpec, d core.Decision, reason string) {
	t.Setenv(settings.AgentEnv, agent)
	forms := [][]string{{"--" + s.Name}}
	if nativeRuns(agent, s) {
		forms = append(forms, []string{settings.AllFlag})
	}
	for _, f := range forms {
		if why := consumerRefuses(agent, s, d, reason, f[0]); why != "" {
			t.Errorf("%s %s decision %d: %s", agent, f[0], d, why)
		}
	}
}

// consumerRefuses runs `hook <Event> <flag>` and is "" when agent's consumer refuses the call and gets the reason.
func consumerRefuses(agent string, s settings.EventSpec, d core.Decision, reason, flag string) string {
	code, stdout, stderr := runFlags(s.Event, toolPayload(agent, s), flag)
	if code == core.ExitBlock && agent != core.AgentGemini { // Claude, codex, copilot >= 1.0.70 and opencode's plugin
		if !strings.Contains(stderr, reason) {
			return fmt.Sprintf("exit 2 with stderr %q, want the reason", stderr)
		}
		return ""
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(stdout), &doc); code != core.ExitProceed || err != nil {
		return fmt.Sprintf("exit %d stdout %q: neither exit 2 nor a deny document", code, stdout)
	}
	got, _ := json.Marshal(doc) // map keys marshal sorted, so equal documents compare equal
	if want, _ := json.Marshal(consumerDeny(agent, d, reason)); string(got) != string(want) {
		return fmt.Sprintf("stdout %s, want exactly %s", stdout, want)
	}
	return ""
}

// writePayloads are agent's PreToolUse documents writing "hi" to files: a Claude Write each, or one Codex apply_patch.
func writePayloads(agent, cwd string, files []string) []string {
	if agent == core.AgentCodex {
		var patch strings.Builder
		for _, f := range files {
			fmt.Fprintf(&patch, "*** Add File: %s\n+hi\n", f)
		}
		b, _ := json.Marshal(map[string]any{"hook_event_name": settings.EventPreToolUse, "session_id": "s", "cwd": cwd,
			"tool_name": "apply_patch", "tool_input": map[string]string{"command": "*** Begin Patch\n" + patch.String() + "*** End Patch\n"}})
		return []string{string(b)}
	}
	var out []string
	for _, f := range files {
		b, _ := json.Marshal(map[string]any{"hook_event_name": settings.EventPreToolUse, "session_id": "s", "cwd": cwd,
			"tool_name": "Write", "tool_input": map[string]string{"file_path": f, "content": "hi"}})
		out = append(out, string(b))
	}
	return out
}

// runWrites runs each PreToolUse payload under flag and reports whether any was denied or rewritten.
func runWrites(payloads []string, flag string) (deny, redirected bool) {
	for _, p := range payloads {
		code, stdout, _ := runFlags(settings.EventPreToolUse, strings.NewReader(p), flag)
		deny = deny || denied(code, stdout)
		redirected = redirected || strings.Contains(stdout, `"updatedInput"`)
	}
	return deny, redirected
}

// A Codex file write reaches the docs gates through its rendered matcher and the event form, decided as Claude's Write.
func TestCodexFileWriteRunsDocGates(t *testing.T) {
	cfg := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	repo, _ := filepath.EvalSymlinks(hosttest.Repo(t))
	for _, c := range []struct {
		gate     string
		files    []string
		redirect bool // a native Claude Write of a stray markdown is rewritten; nothing here is denied
	}{
		{"docs-placement", []string{"NOTES.md"}, true},
		{"docs-placement", []string{"README.md"}, false},
		{"docs-placement", []string{"src/a.go", "STRAY.md"}, true},
		{"docs-placement", []string{filepath.Join(cfg, "plans", "draft.md")}, false},
	} {
		if m := renderedMatcher(t, codex.CodexJSON, settings.EventPreToolUse, c.gate); !regexp.MustCompile(`^(?:` + m + `)$`).MatchString("apply_patch") {
			t.Errorf("%s: Codex's rendered matcher %q never selects apply_patch", c.gate, m)
		}
		for _, agent := range []string{core.AgentClaude, core.AgentCodex} {
			t.Setenv(settings.AgentEnv, agent)
			for _, flag := range []string{"--" + c.gate, settings.AllFlag} {
				deny, redirected := runWrites(writePayloads(agent, repo, c.files), flag)
				if deny {
					t.Errorf("%s %s %s %v: denied, want a redirect or note", agent, flag, c.gate, c.files)
				}
				if want := c.redirect && agent == core.AgentClaude; redirected != want {
					t.Errorf("%s %s %s %v: redirected=%v, want %v", agent, flag, c.gate, c.files, redirected, want)
				}
			}
		}
	}
}

// A gate timeout preserves both the retry reason and the host-specific refusal.
func TestRunDirectGateOverrunBlocks(t *testing.T) {
	dir := t.TempDir()
	defer hooktelemetry.DirForTest(dir)()
	flagHarness(t)
	orig := gateDeadline
	gateDeadline = func(settings.EventSpec) time.Duration { return 50 * time.Millisecond }
	t.Cleanup(func() { gateDeadline = orig })
	release, finished := make(chan struct{}), make(chan struct{}, 2)
	o := native["safety-scan"]
	native["safety-scan"] = func(*core.Input) core.Result {
		defer func() { finished <- struct{}{} }()
		<-release
		return core.Result{}
	}
	t.Cleanup(func() { close(release); <-finished; <-finished; native["safety-scan"] = o })
	var out, errb bytes.Buffer
	if code := runDirect("", "safety-scan", hosttest.BashPayload("ls"), &out, &errb); code != core.ExitBlock ||
		!strings.Contains(errb.String(), "safety-scan timed out; blocked, retry") {
		t.Errorf("gate overrun: exit %d stderr %q; want ExitBlock with a retry reason", code, errb.String())
	}
	t.Setenv("HARNESS_HOOK_AGENT", "gemini")
	out.Reset()
	if code := runDirect("", "safety-scan", hosttest.BashPayload("ls"), &out, io.Discard); code != core.ExitProceed ||
		!strings.Contains(out.String(), `"deny"`) {
		t.Errorf("agy gate overrun: exit %d stdout %q; want the JSON deny", code, out.String())
	}
	assertDirectTelemetry(t, dir, hooktelemetry.OutcomeOverrun, 2)
}

func TestRunDirectAdvisoryOverrunProceeds(t *testing.T) {
	t.Setenv("HARNESS_HOOK_TELEMETRY", "off")
	orig := gateDeadline
	gateDeadline = func(settings.EventSpec) time.Duration { return 10 * time.Millisecond }
	t.Cleanup(func() { gateDeadline = orig })
	release, finished := make(chan struct{}), make(chan struct{})
	run := func(*core.Input) core.Result {
		defer close(finished)
		<-release
		return core.Result{Decision: core.Block, Reason: "late refusal"}
	}
	var out, errb bytes.Buffer
	done := make(chan int, 1)
	exited := make(chan struct{})
	t.Cleanup(func() { close(release); <-finished; <-exited })
	go func() {
		defer close(exited)
		done <- runModuleDirect("", "memory-start", run, strings.NewReader(`{}`), &out, &errb)
	}()
	select {
	case code := <-done:
		want := "hook memory-start: overran its 10ms budget (skipped)\n"
		if code != core.ExitProceed || out.Len() != 0 || errb.String() != want {
			t.Errorf("exit=%d stdout=%q stderr=%q; want proceed, empty stdout, %q", code, out.String(), errb.String(), want)
		}
	case <-time.After(300 * time.Millisecond):
		t.Error("direct advisory module did not return within its budget")
	}
}

func TestDispatchOverrunDrainBounded(t *testing.T) {
	t.Setenv("HARNESS_HOOK_TELEMETRY", "off")
	orig := drainBudget
	drainBudget = 10 * time.Millisecond
	t.Cleanup(func() { drainBudget = orig })
	release, finished := make(chan struct{}), make(chan struct{})
	slow := bound("slow", "Bash", 10*time.Millisecond, func(*core.Input) core.Result {
		defer close(finished)
		<-release
		return core.Result{}
	})
	fast := bound("fast", "Bash", 15*time.Second, func(*core.Input) core.Result { return core.Result{} })
	var log bytes.Buffer
	done := make(chan struct{})
	t.Cleanup(func() { close(release); <-finished; <-done })
	go func() {
		defer close(done)
		res, _, err := dispatch([]Bound{slow, fast}, "PreToolUse", bashInput(), &log)
		if err != nil || res.Decision != core.Allow {
			t.Errorf("dispatch result=%+v error=%v", res, err)
		}
	}()
	select {
	case <-done:
		if !strings.Contains(log.String(), "an overrun handler is still running at exit") {
			t.Errorf("missing abandoned-handler diagnostic: %q", log.String())
		}
	case <-time.After(300 * time.Millisecond):
		t.Error("drain inherited the completed handler's 15s budget")
	}
}

// drainFifo reads the fifo without blocking the test: a skipped telemetry write leaves it with no writer.
func drainFifo(t *testing.T, file string) {
	go func() {
		if reader, err := os.Open(file); err == nil {
			_, _ = io.Copy(io.Discard, reader)
			_ = reader.Close()
		}
	}()
	t.Cleanup(func() { // release a drain still waiting for a writer
		if w, err := os.OpenFile(file, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			_ = w.Close()
		}
	})
}

func TestDirectTelemetryCannotFlipAllow(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "telemetry-"+time.Now().Format("20060102")+".jsonl")
	if err := exec.Command("/usr/bin/mkfifo", file).Run(); err != nil {
		t.Skip(err)
	}
	defer hooktelemetry.DirForTest(dir)()
	defer hooktelemetry.WaitForTest(10 * time.Millisecond)()
	orig, deadline := native["safety-scan"], gateDeadline
	native["safety-scan"] = func(*core.Input) core.Result { return core.Result{} }
	gateDeadline = func(settings.EventSpec) time.Duration { return 5 * time.Second } // the gate stays far inside it: only telemetry is slow, so an overrun block is not a flip
	defer func() { native["safety-scan"], gateDeadline = orig, deadline }()
	done := make(chan int, 1)
	go func() { done <- runDirect("", "safety-scan", hosttest.BashPayload("ls"), io.Discard, io.Discard) }()
	select {
	case code := <-done:
		if code != core.ExitProceed {
			t.Errorf("slow telemetry flipped allow: exit %d", code)
		}
	case <-time.After(10 * time.Second): // a fifo with no reader blocks forever, so any finite bound has teeth
		t.Error("telemetry stalled verdict")
	}
	drainFifo(t, file)
	deadlineAt := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadlineAt) {
		f, err := os.OpenFile(file+".lock", os.O_WRONLY, 0)
		if os.IsNotExist(err) {
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		locked := paths.TryLock(f)
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
		if locked {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("telemetry worker did not finish")
}

type stalledHookWriter struct{ release <-chan struct{} }

func (w stalledHookWriter) Write(p []byte) (int, error) { <-w.release; return len(p), nil }

func TestDirectPanicStderrBackpressureReturns(t *testing.T) {
	orig, deadline := native["safety-scan"], gateDeadline
	native["safety-scan"] = func(*core.Input) core.Result { panic("broken gate") }
	gateDeadline = func(settings.EventSpec) time.Duration { return 30 * time.Millisecond }
	defer func() { native["safety-scan"], gateDeadline = orig, deadline }()
	release := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- runDirect("", "safety-scan", hosttest.BashPayload("ls"), io.Discard, stalledHookWriter{release})
	}()
	select {
	case code := <-done:
		if code != core.ExitBlock {
			t.Errorf("panic exit %d", code)
		}
		close(release)
	case <-time.After(200 * time.Millisecond):
		t.Error("stderr backpressure defeated gate deadline")
		close(release)
		<-done
	}
}

// The review-simplicity module renders its advisory as PostToolUse JSON on stdout through the registry.
func TestReviewSimplicityModuleEmitsPostToolUse(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	p := filepath.Join(t.TempDir(), "a.go")
	if err := os.WriteFile(p, []byte("package fx\n\n// one\n// two\nfunc Z() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	payload := fmt.Sprintf(`{"hook_event_name":"PostToolUse","tool_name":"Write","cwd":%q,"tool_input":{"file_path":%q}}`,
		filepath.Dir(p), p)
	var out bytes.Buffer
	if code := RunArgs("PostToolUse", []string{"--review-simplicity"}, strings.NewReader(payload), &out, &bytes.Buffer{}); code != core.ExitProceed {
		t.Fatalf("exit %d", code)
	}
	if !strings.Contains(out.String(), `"hookEventName":"PostToolUse"`) || !strings.Contains(out.String(), "long_comment") {
		t.Errorf("stdout = %q, want PostToolUse JSON naming long_comment", out.String())
	}
}
