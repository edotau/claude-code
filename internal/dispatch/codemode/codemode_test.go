package codemode

import (
	"bytes"
	"context"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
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
			res, err := ExecScript(ctx, ScriptRequest{Schema: ScriptSchema, Language: tc.lang, Script: tc.script})
			if err != nil {
				t.Fatalf("ExecScript(%s): %v", tc.lang, err)
			}
			if res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != tc.want {
				t.Fatalf("ExecScript(%s) = {exit:%d stdout:%q stderr:%q}, want %q", tc.lang, res.ExitCode, res.Stdout, res.Stderr, tc.want)
			}
		})
	}
	if _, err := ExecScript(ctx, ScriptRequest{Schema: ScriptSchema, Language: "ruby", Script: "puts 1"}); err == nil {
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
	res, err := ExecScript(context.Background(), ScriptRequest{
		Schema:   ScriptSchema,
		Language: "python",
		Script:   `open("gen.go","w").write("package p\n// " + "x"*125 + "\nfunc   Gen( a int )int{return a+1}\n")`,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("ExecScript = (%+v, %v)", res, err)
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

func connectTestCodemodeMCP(t *testing.T, ctx context.Context, hub *Hub) *mcp.ClientSession {
	t.Helper()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := NewMCPServer(hub).Connect(ctx, st, nil)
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
	hub := NewHub(cfgs, startUpstreamDemoMCP(t, ctx), toolmcp.ManagerConfig{}, Options{})
	defer func() { _ = hub.Close() }()
	if names := hub.ServerNames(""); !slices.Equal(names, []string{"demo"}) {
		t.Fatalf("ServerNames = %v, want [demo] (self codemode must be filtered)", names)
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
	wantTools := []string{"ctx_batch", "ctx_execute", "ctx_search", "describe_tool", "graph_slice", "list_tools",
		"run_goroutines", "run_script", "search_tools"}
	if !slices.Equal(gotTools, wantTools) {
		t.Fatalf("ListTools = %v, want %v", gotTools, wantTools)
	}
	assertCallContains(t, ctx, cs, "run_goroutines", map[string]any{
		"tasks": []map[string]any{{"key": "t1", "call": "demo.add_nums", "args": map[string]any{"a": 7, "b": 8}}},
	}, `"sum":15`)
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
	var out bytes.Buffer
	if err := ServeMCP(ctx, "none", toolmcp.ManagerConfig{}, Options{}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("ServeMCP(EOF) = %v, want nil", err)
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

func TestGoroutinesPoolLimitsAndBounds(t *testing.T) {
	tasks := make([]GoroutinesTaskSpec, 12)
	bound := make([]goroutineBoundTask, 12)
	for i := range tasks {
		tasks[i] = GoroutinesTaskSpec{Key: "t", Script: "echo ok"}
		bound[i] = goroutineBoundTask{spec: tasks[i]}
	}
	_, initC, maxC, cooldown := resolveGoroutinesBounds(GoroutinesRequest{Tasks: tasks})
	if initC < 4 || maxC < initC || cooldown <= 0 {
		t.Fatalf("resolveGoroutinesBounds = (init=%d, max=%d, cooldown=%v)", initC, maxC, cooldown)
	}
	limits := resolveGoroutinesPoolLimits(nil, bound)
	if limits["proc"] < 2 || limits["proc"] > 8 {
		t.Fatalf("resolveGoroutinesPoolLimits proc = %d, want 2..8", limits["proc"])
	}
}
