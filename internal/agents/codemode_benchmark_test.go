package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/platform/httpx"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
)

type benchFuncTool struct {
	spec capability.ToolSpec
}

func (b benchFuncTool) Name() string              { return b.spec.Name }
func (b benchFuncTool) Spec() capability.ToolSpec { return b.spec }
func (b benchFuncTool) Call(_ context.Context, args map[string]any) (map[string]any, error) {
	return map[string]any{"ok": true, "n": len(args)}, nil
}

func newBenchHub(nTools int) *codemodeHub {
	hub := newCodemodeHub(nil, nil)
	tools := make([]capability.FunctionTool, 0, nTools)
	for i := range nTools {
		name := fmt.Sprintf("tool_op_%03d", i)
		desc := fmt.Sprintf("Inspect repository callers and symbols for module %d", i)
		if i == nTools/2 {
			name = "graph_callers"
			desc = "Who calls the given symbols; returns hits with depth, tier and site."
		}
		tools = append(tools, benchFuncTool{spec: capability.ToolSpec{Name: name, Description: desc, Access: capability.AccessRead}})
	}
	hub.configs["graph"] = toolmcp.ServerConfig{Name: "graph", Command: "stub"}
	hub.conns["graph"] = buildUpstreamConn("graph", nil, tools)
	return hub
}

func BenchmarkCodemodeSearchTools100(b *testing.B) {
	hub := newBenchHub(100)
	defer func() { _ = hub.Close() }()
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		hits, _ := hub.searchTools(ctx, "callers symbols depth", "", 10)
		if len(hits) == 0 {
			b.Fatal("expected hits")
		}
	}
}

func BenchmarkCodemodeRPCBridgeCall(b *testing.B) {
	hub := newBenchHub(10)
	defer func() { _ = hub.Close() }()
	if _, err := hub.bridgeEnv(); err != nil {
		b.Fatalf("bridgeEnv: %v", err)
	}
	client := httpx.NewLoopbackClient(0)
	body := `{"server":"graph","tool":"graph_callers","args":{"a":1}}`
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		req, _ := http.NewRequest(http.MethodPost, hub.rpcURL+"/call", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+hub.rpcToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			b.Fatalf("bridge call = (%v, %v)", resp, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

func BenchmarkCodemodeKVStoreLoad(b *testing.B) {
	hub := newBenchHub(1)
	defer func() { _ = hub.Close() }()
	val := json.RawMessage(`{"items":[1,2,3,4,5],"cursor":"abc"}`)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if err := hub.storeKV("k", val); err != nil {
			b.Fatal(err)
		}
		if _, ok := hub.loadKV("k"); !ok {
			b.Fatal("missing key")
		}
	}
}

func BenchmarkCodemodePythonLoop20Calls(b *testing.B) {
	hub := newBenchHub(10)
	defer func() { _ = hub.Close() }()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := newCodemodeMCPServer(hub).Connect(ctx, st, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "bench", Version: "1.0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	script := `import codemode
n = 0
for i in range(20):
    r = codemode.call("graph", "graph_callers", {"i": i})
    if r.get("ok"):
        n += 1
print(n)
`
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      "run_script",
			Arguments: map[string]any{"language": "python", "script": script},
		})
		if err != nil || res.IsError {
			b.Fatalf("CallTool = (%+v, %v)", res, err)
		}
	}
}

func BenchmarkCodemodeNodeLoop20Calls(b *testing.B) {
	hub := newBenchHub(10)
	defer func() { _ = hub.Close() }()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := newCodemodeMCPServer(hub).Connect(ctx, st, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "bench", Version: "1.0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	script := `(async () => {
  const cm = require(process.env.CODEMODE_JS);
  const res = await Promise.all(Array.from({length: 20}, (_, i) => cm.call("graph", "graph_callers", {i})));
  console.log(res.filter(r => r.ok).length);
})()`
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      "run_script",
			Arguments: map[string]any{"language": "javascript", "script": script},
		})
		if err != nil || res.IsError {
			b.Fatalf("CallTool = (%+v, %v)", res, err)
		}
	}
}

func BenchmarkCodemodePythonBatch20Calls(b *testing.B) {
	hub := newBenchHub(10)
	defer func() { _ = hub.Close() }()
	ctx := context.Background()
	st, ct := mcp.NewInMemoryTransports()
	ss, err := newCodemodeMCPServer(hub).Connect(ctx, st, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "bench", Version: "1.0"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	script := `import codemode
res = codemode.call_batch([("graph", "graph_callers", {"i": i}) for i in range(20)])
print(sum(1 for r in res if r.get("result", {}).get("ok")))
`
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{
			Name:      "run_script",
			Arguments: map[string]any{"language": "python", "script": script},
		})
		if err != nil || res.IsError {
			b.Fatalf("CallTool = (%+v, %v)", res, err)
		}
	}
}
