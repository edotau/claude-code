package hooks

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/dev/worktree/worktreetest"
	"github.com/edotau/claude-code/internal/driver/codex"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/hooks/core"
	"github.com/edotau/claude-code/internal/hooks/dispatchhook"
	"github.com/edotau/claude-code/internal/hooks/docs"
	"github.com/edotau/claude-code/internal/hooks/memhook"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/memory/memtest"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/settings"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
)

// Every command in the rendered codex/copilot hook files is `.hookd <Event> --<module>` for a module on that event.
func TestVendorHookFilesCallOnlyResolvableHooks(t *testing.T) {
	cmdRe := regexp.MustCompile(`(?:claude-code hook|\.hookd) (\S+)(?: --([a-z][a-z0-9-]*))?`)
	for name, render := range map[string]func() ([]byte, error){"codex": codex.CodexJSON, "copilot": copilot.CopilotJSON} {
		body, err := render()
		if err != nil {
			t.Fatal(err)
		}
		ms := cmdRe.FindAllStringSubmatch(string(body), -1)
		if len(ms) == 0 {
			t.Fatalf("%s: no hook commands rendered", name)
		}
		for _, m := range ms {
			if _, ok := native[m[2]]; !ok || !slices.Contains(settings.HookEvents(), m[1]) || !declaredOn(m[2], m[1]) {
				t.Errorf("%s hook file calls %q, which no module on that event serves", name, m[0])
			}
		}
	}
}

// A direct `hook UserPromptSubmit --paths-resolve` call and the UserPromptSubmit dispatcher emit the same document.
func TestPathResolverRunMatchesDispatcher(t *testing.T) {
	for _, vendor := range []string{core.AgentClaude, core.AgentCopilot} {
		t.Run(vendor, func(t *testing.T) {
			vaulttest.Use(t) // hermetic CLAUDE_CONFIG_DIR + vault (harness hook switches)
			t.Setenv(settings.AgentEnv, vendor)
			t.Setenv("CLAUDE_RECALL_SEMANTIC", "0")     // keep the co-dispatched memory-recall cheap
			f := filepath.Join(t.TempDir(), "shot.png") // an image path still reaches the model; a plain .md does not
			if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			// cwd outside any repo: the co-dispatched lane-queue hook otherwise reads this checkout's real land queue
			payload := `{"cwd":"` + filepath.Dir(f) + `","prompt":"read ` + f + `"}`

			var directOut, directErr bytes.Buffer
			if code := RunArgs("UserPromptSubmit", []string{"--paths-resolve"}, strings.NewReader(payload), &directOut, &directErr); code != core.ExitProceed {
				t.Fatalf("Run exit = %d (stderr %s)", code, &directErr)
			}
			var eventOut, eventErr bytes.Buffer
			if code := runEvent("UserPromptSubmit", "", strings.NewReader(payload), &eventOut, &eventErr); code != core.ExitProceed {
				t.Fatalf("runEvent exit = %d (stderr %s)", code, &eventErr)
			}
			if directOut.String() != eventOut.String() {
				t.Fatalf("direct %q != dispatched %q", &directOut, &eventOut)
			}
			wantVendorPromptDoc(t, vendor, hosttest.OneDoc(t, directOut.String()))
		})
	}
}

// memoryRunners are the memory-area native entries and the memhook runner each must be.
var memoryRunners = map[string]core.Runner{
	"memory-start": dispatchhook.WithDispatchLabels(memhook.Start), "memory-recall": dispatchhook.WithDispatchLabels(memhook.Recall), "memory-update": memhook.Stop,
	"memory-end": memhook.End, "memory-compact": memhook.Compact,
}

// Every memory-* native entry is the intended memhook runner, and no memory-* entry is missing from the map above.
func TestNativeMemoryEntriesAreMemhookRunners(t *testing.T) {
	for name, want := range memoryRunners {
		if reflect.ValueOf(native[name]).Pointer() != reflect.ValueOf(want).Pointer() {
			t.Errorf("%s: native entry is not the memhook runner", name)
		}
	}
	for name := range native {
		if _, ok := memoryRunners[name]; strings.HasPrefix(name, "memory-") && !ok {
			t.Errorf("%s: memory-* native entry has no expected memhook runner", name)
		}
	}
}

// A due dream at SessionStart queues and wakes the stubbed sweep, never relaunching the test binary.
func TestSessionStartMemorySpawnsAreStubbed(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cwd := t.TempDir()
	if _, err := memory.Init(); err != nil {
		t.Fatal(err)
	}
	spawns := memtest.StubSpawn(t, true)
	payload := `{"hook_event_name":"SessionStart","session_id":"44444444-4444-4444-8444-444444444444","cwd":"` + cwd + `"}`
	var out, errb strings.Builder
	if code := runEvent("SessionStart", "", strings.NewReader(payload), &out, &errb); code != core.ExitProceed {
		t.Fatalf("SessionStart exit %d, stderr %q", code, errb.String())
	}
	queued, _ := filepath.Glob(filepath.Join(paths.MemoryStateDir(), "queue", "dream-*.json"))
	if spawns.Catchup.Load() != 1 || len(queued) != 1 {
		t.Errorf("catchup=%d queued dreams=%d, want 1 each", spawns.Catchup.Load(), len(queued))
	}
}

// TestMain stubs the live-process scans and detached spawns so no hook test reads the machine or spawns.
func TestMain(m *testing.M) {
	cleanup := hosttest.Setup()
	scan := worktree.ProcessScan
	worktreetest.StubProcessScanForTest(scan.In, scan.Up, scan.Procs, scan.Agents)
	tb := &hosttest.MainTB{}
	memtest.StubSpawn(tb, true)
	worktree.PeerScan = func(string, []string) ([]worktree.Proc, error) { return nil, nil }
	code := m.Run()
	for _, f := range tb.Cleanups {
		f()
	}
	hosttest.Cleanup()
	cleanup()
	os.Exit(code)
}

func allowInput(t *testing.T, tool, agentID, cwd string, in map[string]any) *core.Input {
	t.Helper()
	payload := map[string]any{"tool_name": tool, "session_id": "S", "cwd": cwd, "tool_input": in}
	if agentID != "" {
		payload["agent_id"] = agentID
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return core.ParseInput(bytes.NewReader(b))
}

// A Bash write of a stray markdown is a note, not a block, for a leaf too; nothing is left to lift.
func TestLeafBashAllowLiftsPlacement(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	repo, _ := filepath.EvalSymlinks(hosttest.Repo(t))
	t.Setenv("CLAUDE_CONFIG_DIR", repo)
	cases := []struct {
		module, cmd string
		raw         core.Runner
	}{
		{"docs-placement", "echo hi > NOTES.md", docs.Placement},
	}
	for _, c := range cases {
		in := map[string]any{"command": c.cmd}
		if r := c.raw(allowInput(t, "Bash", "a1", repo, in)); r.Decision == core.Block || r.SystemMessage == "" {
			t.Fatalf("%s raw for a leaf: %q gave %+v, want a SystemMessage note and no block", c.module, c.cmd, r)
		}
		if r := native[c.module](allowInput(t, "Bash", "a1", repo, in)); r.Decision == core.Block || r.SystemMessage == "" {
			t.Errorf("%s as a leaf: %+v, want a note and no block", c.module, r)
		}
	}
}

// The lift is Bash-only and never lifts a Floor block (the Plan agent's plans-home confinement).
func TestLeafBashAllowSkipsEditsAndFloor(t *testing.T) {
	t.Setenv(proc.DispatchIDEnv, "")
	block := func(floor bool) core.Runner {
		return func(*core.Input) core.Result {
			return core.Result{Decision: core.Block, Reason: "no", Rule: "r", Floor: floor}
		}
	}
	cmd := map[string]any{"command": "x"}
	bash := allowInput(t, "Bash", "a1", "", cmd)
	main := allowInput(t, "Bash", "", "", cmd)
	edit := allowInput(t, "Edit", "a1", "", map[string]any{"file_path": "/tmp/x.md"})
	if r := leafBashAllow(block(false), bash); r.Decision != core.Allow || !strings.Contains(r.Context, "r\nno") {
		t.Errorf("leaf Bash block: %+v, want allow with the rule and reason in the note", r)
	}
	if r := leafBashAllow(block(true), bash); r.Decision != core.Block {
		t.Errorf("leaf Bash floor block lifted: %+v", r)
	}
	if r := leafBashAllow(block(false), edit); r.Decision != core.Block {
		t.Errorf("leaf Edit block lifted: %+v", r)
	}
	if r := leafBashAllow(block(false), main); r.Decision != core.Block {
		t.Errorf("main Bash block lifted: %+v", r)
	}
	t.Setenv(proc.DispatchIDEnv, "20261124T000000.000-codex") // a dispatched agent has no agent_id
	if r := leafBashAllow(block(false), main); r.Decision != core.Allow {
		t.Errorf("dispatched Bash block not lifted: %+v", r)
	}
}

// A direct `hook Stop --docs-plan` call on Gemini emits the same Stop continuation block as the Stop dispatcher.
func TestStopDocsPlanDirectMatchesDispatcher(t *testing.T) {
	vaulttest.Use(t)
	t.Setenv(settings.AgentEnv, core.AgentGemini)
	orig := native["docs-plan"]
	native["docs-plan"] = func(*core.Input) core.Result {
		return core.Result{Decision: core.Block, Reason: "active plan has open tasks"}
	}
	t.Cleanup(func() { native["docs-plan"] = orig })
	payload := `{"hook_event_name":"Stop","session_id":"s"}`

	var directOut, directErr, eventOut, eventErr bytes.Buffer
	if code := RunArgs("Stop", []string{"--docs-plan"}, strings.NewReader(payload), &directOut, &directErr); code != core.ExitProceed {
		t.Fatalf("RunArgs exit = %d (stderr %s)", code, &directErr)
	}
	if code := runEvent("Stop", "", strings.NewReader(payload), &eventOut, &eventErr); code != core.ExitProceed {
		t.Fatalf("runEvent exit = %d (stderr %s)", code, &eventErr)
	}
	if directOut.String() != eventOut.String() {
		t.Fatalf("direct %q != dispatched %q", &directOut, &eventOut)
	}
	doc := hosttest.OneDoc(t, directOut.String())
	if doc["decision"] != "continue" || doc["reason"] != "active plan has open tasks" {
		t.Errorf("Stop doc = %v, want decision=continue with the open-tasks reason", doc)
	}
}
