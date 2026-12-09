package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/verb"
)

func TestExecScriptLanguages(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		lang   string
		script string
		want   string
	}{
		{"bash", `echo "bash:$CODEMODE"`, "bash:on"},
		{"sh", `printf "sh:%s" "$CODEMODE"`, "sh:on"},
		{"python", `import os; print("py:" + os.environ["CODEMODE"])`, "py:on"},
		{"javascript", `console.log("js:" + process.env.CODEMODE)`, "js:on"},
		{"go", `fmt.Println("go-snippet", 2+2)`, "go-snippet 4"},
		{"go", "package main\nimport (\"fmt\"; \"os\")\nfunc main() { fmt.Println(\"go-full:\" + os.Getenv(\"CODEMODE\")) }\n", "go-full:on"},
	}
	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			res, err := execScript(ctx, scriptRequest{Schema: scriptSchema, Language: tc.lang, Script: tc.script})
			if err != nil {
				t.Fatalf("execScript(%s): %v", tc.lang, err)
			}
			if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != tc.want {
				t.Fatalf("execScript(%s) = {exit:%d stdout:%q stderr:%q}, want %q", tc.lang, res.ExitCode, res.Stdout, res.Stderr, tc.want)
			}
		})
	}
	if _, err := execScript(ctx, scriptRequest{Schema: scriptSchema, Language: "ruby", Script: "puts 1"}); err == nil {
		t.Fatal("unsupported language succeeded, want error")
	}
}

func TestCodemodeScriptAutoFormatsAndLintsEdits(t *testing.T) {
	repo := t.TempDir()
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = repo
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v (%s)", err, out)
	}
	t.Chdir(repo)
	res, err := execScript(context.Background(), scriptRequest{
		Schema:   scriptSchema,
		Language: "python",
		Script:   `open("gen.go","w").write("package p\n// " + "x"*125 + "\nfunc   Gen( a int )int{return a+1}\n")`,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("execScript = (%+v, %v)", res, err)
	}
	if !slices.Equal(res.Formatted, []string{"gen.go"}) {
		t.Fatalf("Formatted = %v, want [gen.go]", res.Formatted)
	}
	if len(res.Lint) != 1 || !strings.Contains(res.Lint[0], "comment_length") {
		t.Fatalf("Lint = %v, want comment_length finding", res.Lint)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "gen.go")); !strings.Contains(string(got), "func Gen(a int) int { return a + 1 }") {
		t.Fatalf("gen.go not formatted: %q", string(got))
	}
}

func startUpstreamDemoMCP(t *testing.T, ctx context.Context) toolmcp.ConnectFunc {
	t.Helper()
	type addIn struct {
		A int `json:"a" jsonschema:"first addend"`
		B int `json:"b" jsonschema:"second addend"`
	}
	type upperIn struct {
		Text string `json:"text" jsonschema:"text to uppercase"`
	}
	return func(cctx context.Context, _ toolmcp.ServerConfig) (*mcp.ClientSession, error) {
		srv := mcp.NewServer(&mcp.Implementation{Name: "demo", Version: "1.0.0"}, nil)
		mcp.AddTool(srv, &mcp.Tool{Name: "add_nums", Description: "Add two integers"},
			func(_ context.Context, _ *mcp.CallToolRequest, in addIn) (*mcp.CallToolResult, map[string]int, error) {
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "ok"}}}, map[string]int{"sum": in.A + in.B}, nil
			})
		mcp.AddTool(srv, &mcp.Tool{Name: "echo_upper", Description: "Uppercase input text"},
			func(_ context.Context, _ *mcp.CallToolRequest, in upperIn) (*mcp.CallToolResult, map[string]string, error) {
				out := strings.ToUpper(in.Text)
				return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, map[string]string{"upper": out}, nil
			})
		st, ct := mcp.NewInMemoryTransports()
		ss, err := srv.Connect(cctx, st, nil)
		if err != nil {
			return nil, err
		}
		t.Cleanup(func() { _ = ss.Close() })
		return mcp.NewClient(&mcp.Implementation{Name: "hub", Version: "1.0.0"}, nil).Connect(cctx, ct, nil)
	}
}

func connectTestCodemodeMCP(t *testing.T, ctx context.Context, hub *codemodeHub) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := newCodemodeMCPServer(hub).Connect(ctx, st, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1.0.0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestCodemodeMetaMCPBridgeAndDiscovery(t *testing.T) {
	ctx := context.Background()
	cfgs := map[string]toolmcp.ServerConfig{
		"mcp:demo":     {Name: "mcp:demo", Command: "demo-bin"},
		"mcp:codemode": {Name: "mcp:codemode", Command: "claude-code", Args: []string{"agents", "codemode", "--mcp"}},
	}
	hub := newCodemodeHub(cfgs, startUpstreamDemoMCP(t, ctx), toolmcp.ManagerConfig{})
	defer func() { _ = hub.Close() }()
	if names := hub.serverNames(""); !slices.Equal(names, []string{"demo"}) {
		t.Fatalf("serverNames = %v, want [demo] (self codemode must be filtered)", names)
	}
	cs := connectTestCodemodeMCP(t, ctx, hub)
	listed, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	gotTools := make([]string, 0, len(listed.Tools))
	for _, tool := range listed.Tools {
		gotTools = append(gotTools, tool.Name)
	}
	slices.Sort(gotTools)
	if !slices.Equal(gotTools, []string{"describe_tool", "list_tools", "run_script", "search_tools"}) {
		t.Fatalf("ListTools = %v", gotTools)
	}
	assertCallContains(t, ctx, cs, "search_tools", map[string]any{"query": "integers"}, "demo.add_nums")
	assertCallContains(t, ctx, cs, "describe_tool", map[string]any{"server": "demo", "tool": "add_nums"}, `"first addend"`)
	assertCallContains(t, ctx, cs, "run_script", map[string]any{
		"language": "python",
		"script":   `import codemode; rs = codemode.call_batch([("demo", "add_nums", {"a": 19, "b": 23}), ("demo", "echo_upper", {"text": "ok"})]); codemode.store("total", rs[0]["result"]["sum"]); print("py-batch", rs[0]["result"]["sum"], rs[1]["result"]["upper"])`,
	}, "py-batch 42 OK")
	assertCallContains(t, ctx, cs, "run_script", map[string]any{
		"language": "javascript",
		"script":   `(async () => { const cm = require(process.env.CODEMODE_JS); const n = await cm.load("total"); const rs = await cm.callBatch([{ server: "demo", tool: "echo_upper", args: { text: "sum-" + n } }]); console.log(rs[0].result.upper); })()`,
	}, "SUM-42")
	resp, err := http.Get(hub.rpcURL + "/tools")
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated bridge GET = (%v, %v), want 401", resp, err)
	}
	_ = resp.Body.Close()
	var out, errBuf bytes.Buffer
	if code := runCodemodeMCP(ctx, "none", toolmcp.ManagerConfig{}, verb.IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}); code != verb.ExitOK {
		t.Fatalf("runCodemodeMCP(EOF) = %d (stderr=%q), want 0", code, errBuf.String())
	}
}

func assertCallContains(t *testing.T, ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any, want string) {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("CallTool(%s) = (%+v, %v)", name, res, err)
	}
	tc, ok := res.Content[0].(*mcp.TextContent)
	if !ok || !strings.Contains(tc.Text, want) {
		t.Fatalf("CallTool(%s) text = %q, want substring %q", name, tc.Text, want)
	}
}

func seedSwarmDispatchRecord(t *testing.T, dir string, id, parent ids.DispatchID, taskKey, answer string) {
	t.Helper()
	rec := subagents.Dispatch{
		ID:     id,
		Status: status.DispatchOK,
		Time:   time.Now().UTC(),
		Answer: answer,
		Trace:  subagents.Trace{Dispatch: id, Parent: parent, TaskKey: taskKey},
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("marshal %s: %v", id, err)
	}
	if err := os.WriteFile(filepath.Join(dir, string(id)+".json"), raw, 0o600); err != nil {
		t.Fatalf("write %s: %v", id, err)
	}
}

func TestRunSwarmParentKeyedRecoveryAndRPC(t *testing.T) {
	ctx := context.Background()
	cfgDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	wd, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	dispDir := filepath.Join(cfgDir, "state", "dispatch")
	if err := os.MkdirAll(dispDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	parent := ids.DispatchID("20261208T231000.000-opencode")
	seedSwarmDispatchRecord(t, dispDir, "20261208T231001.000-leaf", parent, swarmTaskKey("k1", "task one", wd), `{"v":1}`)
	seedSwarmDispatchRecord(t, dispDir, "20261208T231002.000-leaf", parent, swarmTaskKey("k2", "task two", wd), `{"v":2}`)
	req := SwarmRequest{
		Parent:  string(parent),
		Workdir: wd,
		Tasks:   []SwarmTask{{Key: "k1", Brief: "task one"}, {Key: "k2", Brief: "task two"}},
	}
	rep, err := RunSwarm(ctx, req)
	if err != nil || rep.Total != 2 || rep.OK != 2 || rep.Reused != 2 || rep.Failed != 0 {
		t.Fatalf("RunSwarm = (%+v, %v)", rep, err)
	}
	if kids := ListSwarmChildren(parent); kids.Total != 2 || kids.OK != 2 {
		t.Fatalf("ListSwarmChildren = %+v", kids)
	}
	hub := newCodemodeHub(nil, nil, toolmcp.ManagerConfig{})
	defer func() { _ = hub.Close() }()
	cs := connectTestCodemodeMCP(t, ctx, hub)
	script := `import codemode, json
r = codemode.swarm([{"key": "k1", "brief": "task one"}, {"key": "k2", "brief": "task two"}], workdir=` + string(mustJSON(t, wd)) + `, parent=` + string(mustJSON(t, string(parent))) + `)
k = codemode.swarm_results(` + string(mustJSON(t, string(parent))) + `)
print(json.dumps({"reused": r["reused"], "ok": k["ok"]}))`
	assertCallContains(t, ctx, cs, "run_script", map[string]any{"language": "python", "script": script}, `"reused": 2`)
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}
