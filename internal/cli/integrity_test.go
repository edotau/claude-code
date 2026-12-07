package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/cli/menu"
	"github.com/edotau/claude-code/internal/core/capability"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

func TestAppDispatchAndErrors(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	var gotArgs []string
	app := NewApp(
		Verb{Name: "alpha", Summary: "old", Run: func(_ context.Context, _ []string, _ IO) int { return ExitRuntime }},
		Verb{Name: "alpha", Summary: "latest", Run: func(_ context.Context, args []string, s IO) int {
			gotArgs = args
			_, _ = s.Out.Write([]byte("ran alpha\n"))
			return ExitOK
		}},
	)

	var out, errBuf bytes.Buffer
	ioStreams := IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}
	if code := app.Run(context.Background(), []string{"alpha", "--flag", "v"}, ioStreams); code != ExitOK {
		t.Fatalf("Run(alpha) = %d, want %d", code, ExitOK)
	}
	if strings.Join(gotArgs, " ") != "--flag v" || !strings.Contains(out.String(), "ran alpha") {
		t.Errorf("dispatch mismatch: args=%v out=%q", gotArgs, out.String())
	}
	if code := app.Run(context.Background(), []string{"help", "alpha"}, ioStreams); code != ExitOK || len(gotArgs) != 1 || gotArgs[0] != "-h" {
		t.Errorf("help alpha: code=%d args=%v, want ExitOK and [-h]", code, gotArgs)
	}
	out.Reset()
	if code := app.Run(context.Background(), []string{"version"}, ioStreams); code != ExitOK || !strings.HasPrefix(out.String(), "claude-code ") {
		t.Errorf("version: code=%d out=%q", code, out.String())
	}
	errBuf.Reset()
	if code := app.Run(context.Background(), []string{"no-such-verb"}, ioStreams); code != ExitUsage || errBuf.Len() == 0 {
		t.Errorf("unknown verb: code=%d err=%q, want ExitUsage", code, errBuf.String())
	}
}

func TestAppMenuAndCompletion(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	ran := false
	app := NewApp(Verb{Name: "alpha", Summary: "first verb", Run: func(_ context.Context, _ []string, _ IO) int {
		ran = true
		return ExitOK
	}}).withCompletion()

	var out, errBuf bytes.Buffer
	streams := IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}
	if code := app.Run(context.Background(), []string{"menu", "--format", "json"}, streams); code != ExitOK {
		t.Fatalf("menu --format json = %d, err=%q", code, errBuf.String())
	}
	var sections []menu.GroupSection
	if err := json.Unmarshal(out.Bytes(), &sections); err != nil || len(sections) == 0 {
		t.Fatalf("decode menu json: err=%v sections=%v", err, sections)
	}
	if code := app.Run(context.Background(), []string{"menu", "--format", "yaml"}, streams); code != ExitUsage {
		t.Errorf("invalid menu format = %d, want ExitUsage", code)
	}
	if code := app.Run(context.Background(), []string{"menu", "--pick"}, IO{In: strings.NewReader("alpha\n"), Out: &out, Err: &errBuf}); code != ExitOK || !ran {
		t.Errorf("menu --pick: code=%d ran=%v", code, ran)
	}
	out.Reset()
	if code := app.Run(context.Background(), []string{"__complete", "al"}, streams); code != ExitOK || strings.TrimSpace(out.String()) != "alpha" {
		t.Errorf("__complete al: code=%d out=%q", code, out.String())
	}
	if code := app.Run(context.Background(), []string{"completion", "fish"}, streams); code != ExitUsage {
		t.Errorf("completion fish = %d, want ExitUsage", code)
	}
}

func TestPathsPlansCommand(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PLANS_DIR", "")
	t.Setenv("PLAN_DRAFTS_DIR", "")

	app := NewApp(NewPathsVerb())
	root := t.TempDir()
	customPlans := filepath.Join(t.TempDir(), "custom-plans")
	var out, errBuf bytes.Buffer
	streams := IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}

	code := app.Run(context.Background(), []string{"paths", "plans", "--root", root, "--plans-dir", customPlans, "--format", "json"}, streams)
	if code != ExitOK {
		t.Fatalf("paths plans = %d, err=%q", code, errBuf.String())
	}
	var got paths.PlansPaths
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("decode paths json: %v", err)
	}
	if got.Plans != customPlans || got.PlansSource != paths.SourceFlag || got.DraftsSource != paths.SourceDefault {
		t.Errorf("unexpected resolved paths: %+v", got)
	}
	if code := app.Run(context.Background(), []string{"paths", "unknown"}, streams); code != ExitUsage {
		t.Errorf("paths unknown = %d, want ExitUsage", code)
	}
	if code := app.Run(context.Background(), []string{"paths", "plans", "--format", "xml"}, streams); code != ExitUsage {
		t.Errorf("paths plans bad format = %d, want ExitUsage", code)
	}
	verifyWorkflowCLI(t)
	verifySelfRelay(t)
}

func writeWorkflowFixture(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	plansDir := filepath.Join(root, "plans")
	if err := os.MkdirAll(plansDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(plansDir, "README.md"), []byte("# Plans\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	skillPath := filepath.Join(root, "SKILL.md")
	doc := "---\nname: demo-wf\ndescription: demo\n---\n\n### Step check\n\n```yaml\nkey: check\nkind: builtin\nuse: analyze.check_plans\n```\n"
	if err := os.WriteFile(skillPath, []byte(doc), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, skillPath
}

func verifyWorkflowCLI(t *testing.T) {
	t.Helper()
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root, skillPath := writeWorkflowFixture(t)
	app := NewApp(NewWorkflowVerb(nil))
	var out, errBuf bytes.Buffer
	streams := IO{In: strings.NewReader(""), Out: &out, Err: &errBuf}
	if code := app.Run(t.Context(), []string{"workflow", "inspect", skillPath, "--format", "json"}, streams); code != ExitOK {
		t.Fatalf("workflow inspect = %d err=%q", code, errBuf.String())
	}
	var insp workflowInspectReport
	if err := json.Unmarshal(out.Bytes(), &insp); err != nil || len(insp.Stages) != 1 || !insp.Stages[0].Registered {
		t.Fatalf("workflow inspect = (%+v, %v)", insp, err)
	}
	out.Reset()
	errBuf.Reset()
	args := []string{
		"workflow", "run", skillPath, "--workdir", root,
		"--var", "root=" + root, "--var", "plans_dir=plans",
		"--parallel-policy", "fail_fast", "--auto-memory",
		"--format", "stream", "--text-only", "--buffer-size", "8", "--flush-interval", "25ms",
	}
	if code := app.Run(t.Context(), args, streams); code != ExitOK {
		t.Fatalf("workflow run stream = %d err=%q", code, errBuf.String())
	}
	if code := app.Run(t.Context(), []string{"workflow", "run", skillPath, "--parallel-policy", "bogus"}, streams); code != ExitUsage {
		t.Fatalf("invalid parallel-policy = %d, want ExitUsage", code)
	}
	var sawDone bool
	for line := range strings.SplitSeq(strings.TrimSpace(out.String()), "\n") {
		var ev workflow.StreamEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil || ev.Output != nil {
			t.Fatalf("bad stream event %q: err=%v ev=%+v", line, err, ev)
		}
		if ev.Kind == workflow.EventWorkflowDone {
			sawDone = true
		}
	}
	if !sawDone {
		t.Fatalf("missing workflow_done in stream: %s", out.String())
	}
}

func verifySelfRelay(t *testing.T) {
	t.Helper()
	var errBuf bytes.Buffer
	t.Setenv(dispatchIDEnv, "20261204T120000.000-codex")
	warnSelfRelay(&errBuf, "codex")
	if !strings.Contains(errBuf.String(), "self-relay") {
		t.Fatalf("expected self-relay warning, got %q", errBuf.String())
	}
	errBuf.Reset()
	warnSelfRelay(&errBuf, "gemini")
	if errBuf.Len() != 0 {
		t.Fatalf("unexpected cross-family warning: %q", errBuf.String())
	}
	verifySharedRegistryMemoryNotStaleCached(t)
}

func verifySharedRegistryMemoryNotStaleCached(t *testing.T) {
	t.Helper()
	wm := bank.NewWorkingMemory(nil, "")
	ctx := workflow.WithMemory(t.Context(), wm)
	reg := sharedToolRegistry()
	args := map[string]any{"query": "freshnote", "session_id": "cache-test"}
	before, err := reg.CallTool(ctx, bank.ToolNameRecall, args)
	if err != nil {
		t.Fatalf("initial memory.recall: %v", err)
	}
	if hits, _ := before["hits"].([]any); len(hits) != 0 {
		t.Fatalf("expected 0 hits before remember, got %d", len(hits))
	}
	if _, err := reg.CallTool(ctx, bank.ToolNameRemember, map[string]any{
		"session_id": "cache-test", "title": "Fresh", "body": "freshnote value",
	}); err != nil {
		t.Fatalf("memory.remember: %v", err)
	}
	after, err := reg.CallTool(ctx, bank.ToolNameRecall, args)
	if err != nil {
		t.Fatalf("second memory.recall: %v", err)
	}
	if hits, _ := after["hits"].([]any); len(hits) != 1 {
		t.Fatalf("memory.recall returned stale cached hits (%d), want 1", len(hits))
	}
}

func TestWorkflowLazyMCPMounting(t *testing.T) {
	noMCP := &skilldoc.Doc{Name: "plain", Front: skilldoc.Frontmatter{Uses: []string{"cli:graph"}}}
	if got := collectRequestedMCPServers(noMCP); len(got) != 0 {
		t.Fatalf("collectRequestedMCPServers(noMCP) = %v, want empty", got)
	}
	base := sharedToolRegistry()
	inv, closeNoop := mountWorkflowMCPTools(t.Context(), noMCP, "", base)
	closeNoop()
	if inv != base {
		t.Fatal("mountWorkflowMCPTools wrapped base when no mcp:* was requested")
	}
	// Verify repo .mcp.json resolution uses workdir (not process cwd) via vendorcfg.NewClaude().
	repoDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repoDir, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, ".mcp.json"),
		[]byte(`{"mcpServers":{"repo_srv":{"command":"echo","args":["ok"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfgs := resolveWorkflowMCPConfigs([]string{"mcp:repo_srv"}, repoDir); len(cfgs) != 1 || cfgs[0].Command != "echo" {
		t.Fatalf("resolveWorkflowMCPConfigs(workdir) = %+v, want repo_srv", cfgs)
	}
	withMCP := &skilldoc.Doc{
		Name:  "mcp-wf",
		Front: skilldoc.Frontmatter{Uses: []string{"mcp:graph", "cli:rg"}},
		Stages: []skilldoc.Stage{{
			Key: "fan", Uses: []string{"mcp:graph"},
			Steps: []skilldoc.Stage{{Key: "sub", Uses: []string{"mcp:custom"}}},
		}},
	}
	want := []string{"mcp:graph", "mcp:custom"}
	if got := collectRequestedMCPServers(withMCP); !reflect.DeepEqual(got, want) {
		t.Fatalf("collectRequestedMCPServers = %v, want %v", got, want)
	}
	verifyInMemoryMCPMount(t, base)
}

func verifyInMemoryMCPMount(t *testing.T, base capability.ToolInvoker) {
	t.Helper()
	type echoIn struct {
		Msg string `json:"msg"`
	}
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "test-mcp", Version: "1.0.0"}, nil)
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "ping_echo", Description: "echo message"},
		func(_ context.Context, _ *sdkmcp.CallToolRequest, in echoIn) (*sdkmcp.CallToolResult, map[string]any, error) {
			return nil, map[string]any{"echo": in.Msg}, nil
		})
	st, ct := sdkmcp.NewInMemoryTransports()
	srvSess, err := srv.Connect(t.Context(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srvSess.Close() }()
	connect := func(ctx context.Context, _ mcp.ServerConfig) (*sdkmcp.ClientSession, error) {
		return sdkmcp.NewClient(&sdkmcp.Implementation{Name: "cli", Version: "1.0.0"}, nil).Connect(ctx, ct, nil)
	}
	inv, closeMCP := mountMCPServers(t.Context(), []mcp.ServerConfig{{Name: "mcp:test"}}, base, connect)
	defer closeMCP()
	out, err := inv.CallTool(t.Context(), "ping_echo", map[string]any{"msg": "hi"})
	if err != nil || out["echo"] != "hi" {
		t.Fatalf("mounted MCP CallTool = (%v, %v)", out, err)
	}
}
