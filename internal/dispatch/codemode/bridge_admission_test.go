//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package codemode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
)

func TestBridgeNestedAdmissionAtCapacity(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Chdir(t.TempDir())
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	holdBridgeWorkers(t, ctx, proc.WorkerLimit()-1)
	hub := NewHub(nil, nil, toolmcp.ManagerConfig{}, Options{})
	defer func() { _ = hub.Close() }()
	env, err := hub.bridgeEnv()
	if err != nil {
		t.Fatal(err)
	}
	checkNestedBridgeScripts(t, ctx, env)
	res, err := proc.RunScript(ctx, paths.StateDir(), proc.ScriptSpec{
		Interpreter: os.Args[0], Args: []string{"-test.run=^TestBridgeCLIChild$"},
		Env: proc.MergeEnv(append(env, "BRIDGE_ADMISSION_PROBE=1"), os.Environ()),
	})
	if err != nil || !strings.Contains(string(res.Stdout), "nested-ok") {
		t.Fatalf("nested CLI bridge: %v stdout=%s stderr=%s", err, res.Stdout, res.Stderr)
	}
}

func TestBridgeCLIChild(t *testing.T) {
	if os.Getenv("BRIDGE_ADMISSION_PROBE") != "1" {
		return
	}
	data, err := InvokeBridgeRPC(t.Context(), http.MethodPost, "/ctx/batch",
		mcpCtxBatchArgs{Commands: []string{"echo nested-ok"}, TimeoutMS: 300})
	var result memo.CtxBatchResult
	if err != nil || json.Unmarshal(data, &result) != nil || result.Failed != 0 {
		t.Fatalf("CLI bridge result: %s %v", data, err)
	}
	fmt.Print(result.Content)
}

func holdBridgeWorkers(t *testing.T, ctx context.Context, count int) {
	t.Helper()
	for range count {
		release, err := proc.AcquireWorker(ctx, paths.StateDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
	}
}

func checkNestedBridgeScripts(t *testing.T, ctx context.Context, env []string) {
	t.Helper()
	for _, tc := range []struct{ lang, code string }{
		{"python", `import codemode
r = codemode.ctx_batch(["echo nested-ok"], timeout_ms=300)
assert r["failed"] == 0, r
r = codemode.goroutines([{"key":"nested","script":"echo nested-ok","read_only":True}], timeout_ms=300)
assert r["status"] == "passed", r
print("nested-ok")`},
		{"javascript", `const c = require(process.env.CODEMODE_JS);
(async () => {
const b = await c.ctxBatch(["echo nested-ok"], {timeout_ms:300});
if (b.failed) throw Error(JSON.stringify(b));
const g = await c.goroutines([{key:"nested",script:"echo nested-ok",read_only:true}], {timeout_ms:300});
if (g.status !== "passed") throw Error(JSON.stringify(g));
console.log("nested-ok");
})().catch(e => { console.error(e); process.exitCode = 1; });`},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			res, err := execScriptRaw(ctx, ScriptRequest{Language: tc.lang, Script: tc.code, ReadOnly: true, TimeoutMS: 5000}, env, false)
			if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "nested-ok") {
				t.Fatalf("nested bridge: %+v %v", res, err)
			}
		})
	}
}

func TestPythonBridgeDeltaRecovery(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("CLAUDE_SESSION_ID", "delta-helper")
	t.Chdir(t.TempDir())
	hub := NewHub(nil, nil, toolmcp.ManagerConfig{}, Options{})
	defer func() { _ = hub.Close() }()
	env, err := hub.bridgeEnv()
	if err != nil {
		t.Fatal(err)
	}
	code := `import codemode
from pathlib import Path
Path("data.txt").write_text("needle context line\n" * 40)
a = codemode.ctx_search("needle", paths="data.txt", delta=True)
b = codemode.ctx_search("needle", paths="data.txt", delta=True)
c = codemode.ctx_search("needle", paths="data.txt", delta=False)
assert b["hits"][0]["snippet"].startswith("[unchanged "), b
assert a["hits"][0]["snippet"] == c["hits"][0]["snippet"], (a, c)
print("delta-ok")`
	res, err := execScriptRaw(t.Context(), ScriptRequest{Language: "python", Script: code, TimeoutMS: 5000}, env, false)
	if err != nil || res.ExitCode != 0 || !strings.Contains(res.Stdout, "delta-ok") {
		t.Fatalf("Python delta helper: %+v %v", res, err)
	}
}
