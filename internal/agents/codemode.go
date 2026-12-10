package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/analyze"
	graphserve "github.com/edotau/claude-code/internal/tools/codegraph/serve"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
	"github.com/edotau/claude-code/internal/verb"
)

const (
	codemodeEnv        = "CODEMODE"
	codemodeMCPName    = "claude-code-codemode"
	codemodeMCPVersion = "1.0.0"
	agentsCodemodeLn   = "claude-code agents codemode [on|off|only|status] [--format text|json]\n" +
		"       claude-code agents codemode --exec < request.json\n" +
		"       claude-code agents codemode --mcp [--servers a,b] [--cache D]\n" +
		"       claude-code agents codemode --call <server>.<tool> ['{\"k\":\"v\"}']\n" +
		"       claude-code agents codemode --store <key> <json> | --load <key>\n" +
		"       claude-code agents codemode --swarm <json|@file|-> | --swarm-status [parent]"
)

// scriptRequest is one code-mode tool call, sent on stdin by the codemode mod (schema 1) or by MCP clients.
type scriptRequest struct {
	Schema    int    `json:"schema"`
	Language  string `json:"language"`
	Script    string `json:"script"`
	TimeoutMS int    `json:"timeout_ms"`
}

// scriptResult is what the mod and MCP server return; a script's own failure is its exit_code, never a CLI error.
type scriptResult struct {
	Schema     int      `json:"schema"`
	ExitCode   int      `json:"exit_code"`
	Stdout     string   `json:"stdout"`
	Stderr     string   `json:"stderr"`
	Truncated  bool     `json:"truncated"`
	DurationMS int64    `json:"duration_ms"`
	Formatted  []string `json:"formatted,omitempty"`
	Lint       []string `json:"lint,omitempty"`
}

const (
	scriptSchema         = 1
	scriptDefaultTimeout = 2 * time.Minute
	scriptMaxTimeout     = 10 * time.Minute
	scriptOutputCap      = 256 << 10 // bytes kept of each stream
)

// scriptInterpreters maps inline-flag languages to their binary and source flag; "go" runs via a temp main.go.
var scriptInterpreters = map[string][2]string{
	"bash":       {"bash", "-c"},
	"sh":         {"sh", "-c"},
	"python":     {"python3", "-c"},
	"javascript": {"node", "-e"},
}

// runCodemodeExec runs one script request from stdin and prints its result; the harness, not the mod, owns the shell.
func runCodemodeExec(ctx context.Context, streams verb.IO) int {
	const name = "agents codemode --exec"
	var req scriptRequest
	if err := json.NewDecoder(streams.In).Decode(&req); err != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("read the request from stdin: %w", err))
	}
	if req.Schema != scriptSchema {
		return verb.FailRuntime(streams, name, errors.New("want schema 1, language bash|sh|python|javascript|go and a script"))
	}
	out, err := execScript(ctx, req)
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	return verb.WriteJSONExit(streams, out)
}

// execScript validates and runs one multi-language script with CODEMODE=on so the PATH shim passes raw output through.
func execScript(ctx context.Context, req scriptRequest) (scriptResult, error) {
	return execScriptWithEnv(ctx, req, nil)
}

// execScriptWithEnv runs one script with CODEMODE=on plus optional bridge env vars from the Meta-MCP hub.
func execScriptWithEnv(ctx context.Context, req scriptRequest, extraEnv []string) (scriptResult, error) {
	lang := strings.ToLower(strings.TrimSpace(cmp.Or(req.Language, "bash")))
	interp, hasInterp := scriptInterpreters[lang]
	if (!hasInterp && lang != "go") || strings.TrimSpace(req.Script) == "" {
		return scriptResult{}, errors.New("want language bash|sh|python|javascript|go and a non-empty script")
	}
	timeout := min(time.Duration(req.TimeoutMS)*time.Millisecond, scriptMaxTimeout)
	if timeout <= 0 {
		timeout = scriptDefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	started := time.Now()
	cwd, _ := os.Getwd()
	env := append(os.Environ(), codemodeEnv+"=on")
	if len(extraEnv) > 0 {
		env = append(env, extraEnv...)
	}
	var (
		res proc.Result
		err error
	)
	if lang == "go" {
		res, err = runGoScript(runCtx, req.Script, env)
	} else {
		res, err = proc.Run(runCtx, proc.Spec{Name: interp[0], Args: []string{interp[1], req.Script}, Env: env})
	}
	out := buildScriptResult(runCtx, res, err, timeout, time.Since(started))
	if out.ExitCode == 0 && cwd != "" {
		applyCodemodePolish(ctx, cwd, started, &out)
	}
	return out, nil
}

// applyCodemodePolish formats and lints any repo files created or modified by a codemode script.
func applyCodemodePolish(ctx context.Context, cwd string, since time.Time, out *scriptResult) {
	root, touched := analyze.TouchedSince(ctx, cwd, since)
	if len(touched) == 0 {
		return
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	polish := analyze.PolishFiles(pctx, touched)
	for _, abs := range polish.Format.Formatted {
		out.Formatted = append(out.Formatted, analyze.RelPath(root, abs))
	}
	for _, f := range polish.Findings {
		f.File = analyze.RelPath(root, f.File)
		out.Lint = append(out.Lint, analyze.FormatFindingLine(f))
		if len(out.Lint) >= 10 {
			break
		}
	}
}

// buildScriptResult packs stdout/stderr caps and timeout/start errors into one typed scriptResult.
func buildScriptResult(runCtx context.Context, res proc.Result, err error, timeout, elapsed time.Duration) scriptResult {
	out := scriptResult{Schema: scriptSchema, ExitCode: res.ExitCode, DurationMS: elapsed.Milliseconds()}
	var cutOut, cutErr bool
	out.Stdout, cutOut = capOutput(res.Stdout)
	out.Stderr, cutErr = capOutput(res.Stderr)
	out.Truncated = cutOut || cutErr
	switch {
	case runCtx.Err() != nil:
		out.ExitCode = -1
		out.Stderr = strings.TrimSpace(out.Stderr + "\ntimed out after " + timeout.String())
	case err != nil && res.ExitCode <= 0: // the interpreter never started
		out.ExitCode = -1
		out.Stderr = strings.TrimSpace(out.Stderr + "\n" + err.Error())
	}
	return out
}

// runGoScript compiles and executes a Go source file or snippet in a private temp directory.
func runGoScript(ctx context.Context, src string, env []string) (proc.Result, error) {
	dir, err := os.MkdirTemp("", "codemode-go-*")
	if err != nil {
		return proc.Result{}, fmt.Errorf("create go script dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "main.go")
	if err := fsx.WriteAtomic(file, []byte(prepareGoSource(src)), 0o600); err != nil {
		return proc.Result{}, fmt.Errorf("write go script: %w", err)
	}
	return proc.Run(ctx, proc.Spec{Name: "go", Args: []string{"run", file}, Env: env})
}

// prepareGoSource accepts a full Go file, a main-body snippet with imports, or bare statements using fmt.
func prepareGoSource(src string) string {
	if hasPackageClause(src) {
		return src
	}
	if strings.Contains(src, "func main(") {
		return "package main\n\n" + src + "\n"
	}
	return "package main\n\nimport \"fmt\"\n\nvar _ = fmt.Sprint\n\nfunc main() {\n" + src + "\n}\n"
}

// hasPackageClause reports whether the first non-blank, non-line-comment line starts with `package `.
func hasPackageClause(src string) bool {
	for line := range strings.SplitSeq(src, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "//") {
			continue
		}
		return strings.HasPrefix(trimmed, "package ")
	}
	return false
}

// capOutput keeps the first scriptOutputCap bytes of a stream as valid UTF-8 and reports whether it cut any.
func capOutput(b []byte) (string, bool) {
	if len(b) <= scriptOutputCap {
		return string(b), false
	}
	return strings.ToValidUTF8(string(b[:scriptOutputCap]), ""), true
}

// formatScriptResult formats a scriptResult concisely for MCP tool text output.
func formatScriptResult(r scriptResult) string {
	var parts []string
	if r.Stdout != "" {
		parts = append(parts, strings.TrimRight(r.Stdout, "\r\n"))
	}
	if r.Stderr != "" {
		parts = append(parts, "[stderr]\n"+strings.TrimRight(r.Stderr, "\r\n"))
	}
	if len(r.Formatted) > 0 {
		parts = append(parts, "[formatted] "+strings.Join(r.Formatted, ", "))
	}
	if len(r.Lint) > 0 {
		parts = append(parts, "[lint]\n"+strings.Join(r.Lint, "\n"))
	}
	tail := []string{fmt.Sprintf("exit %d", r.ExitCode)}
	if r.DurationMS > 0 {
		tail = append(tail, fmt.Sprintf("%dms", r.DurationMS))
	}
	if r.Truncated {
		tail = append(tail, "output truncated")
	}
	parts = append(parts, "["+strings.Join(tail, ", ")+"]")
	return strings.Join(parts, "\n")
}

type mcpRunScriptArgs struct {
	Language  string `json:"language,omitempty" jsonschema:"Interpreter: bash (default), sh, python, javascript, or go"`
	Script    string `json:"script" jsonschema:"Script source to execute; print only the output you need"`
	TimeoutMS int    `json:"timeout_ms,omitempty" jsonschema:"Wall-clock limit in milliseconds (default 120000, max 600000)"`
}

type mcpListToolsArgs struct {
	Server string `json:"server,omitempty" jsonschema:"Optional upstream MCP server name to filter by"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Maximum tools to return (default 50)"`
}

type mcpSearchToolsArgs struct {
	Query  string `json:"query" jsonschema:"Keywords or tool name to search across upstream MCP servers"`
	Server string `json:"server,omitempty" jsonschema:"Optional upstream MCP server name to filter by"`
	Limit  int    `json:"limit,omitempty" jsonschema:"Maximum matching tools to return (default 10)"`
}

type mcpDescribeToolArgs struct {
	Server string `json:"server" jsonschema:"Upstream MCP server name from list_tools or search_tools"`
	Tool   string `json:"tool" jsonschema:"Exact tool name on that server"`
}

type mcpToolListResult struct {
	Servers []string              `json:"servers"`
	Tools   []codemodeToolSummary `json:"tools"`
	Errors  []string              `json:"errors,omitempty"`
}

func readOnlyToolAnn(title string) *mcp.ToolAnnotations {
	no := false
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: &no, OpenWorldHint: &no}
}

// newCodemodeMCPServer exposes run_script and progressive MCP discovery/bridging over stdio for any agent.
func newCodemodeMCPServer(hub *codemodeHub) *mcp.Server {
	if hub == nil {
		hub = newCodemodeHub(nil, nil, toolmcp.ManagerConfig{})
	}
	s := mcp.NewServer(&mcp.Implementation{Name: codemodeMCPName, Version: codemodeMCPVersion}, nil)
	registerCodemodeRunTool(s, hub)
	registerCodemodeDiscoveryTools(s, hub)
	registerChatroomMCPTools(s)
	registerCodemodeGraphTools(s)
	return s
}

func registerCodemodeRunTool(s *mcp.Server, hub *codemodeHub) {
	tool := &mcp.Tool{
		Name: "run_script",
		Description: "Run a bash, sh, python, javascript, or go script with raw output (CODEMODE=on, no rtk rewrite); " +
			"edited repo files are auto-formatted and linted. Compose upstream MCP tools and session KV via " +
			"`import codemode` (`call`/`call_batch`/`store`/`load`), `require(process.env.CODEMODE_JS)` (`call`/`callBatch`), " +
			"or `claude-code agents codemode --call <server>.<tool> '<json>'` / `--store` / `--load`.",
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpRunScriptArgs) (*mcp.CallToolResult, scriptResult, error) {
		extraEnv, err := hub.bridgeEnv()
		if err != nil {
			return nil, scriptResult{}, err
		}
		res, err := execScriptWithEnv(ctx, scriptRequest{
			Schema: scriptSchema, Language: in.Language, Script: in.Script, TimeoutMS: in.TimeoutMS,
		}, extraEnv)
		if err != nil {
			return nil, scriptResult{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: formatScriptResult(res)}},
			IsError: res.ExitCode != 0,
		}, res, nil
	})
}

func registerCodemodeDiscoveryTools(s *mcp.Server, hub *codemodeHub) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_tools",
		Description: "List configured upstream MCP servers and their tools (names and summaries, without full schemas).",
		Annotations: readOnlyToolAnn("List Upstream MCP Tools"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpListToolsArgs) (*mcp.CallToolResult, mcpToolListResult, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		tools, errs := hub.searchTools(ctx, "", in.Server, limit)
		res := mcpToolListResult{Servers: hub.serverNames(in.Server), Tools: tools, Errors: errs}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: formatToolList(res)}}}, res, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_tools",
		Description: "Search upstream MCP tools by keyword or name before calling describe_tool or invoking from run_script.",
		Annotations: readOnlyToolAnn("Search Upstream MCP Tools"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSearchToolsArgs) (*mcp.CallToolResult, mcpToolListResult, error) {
		tools, errs := hub.searchTools(ctx, in.Query, in.Server, in.Limit)
		res := mcpToolListResult{Servers: hub.serverNames(in.Server), Tools: tools, Errors: errs}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: formatToolList(res)}}}, res, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "describe_tool",
		Description: "Return the full JSON input schema and access metadata for one upstream MCP tool.",
		Annotations: readOnlyToolAnn("Describe Upstream MCP Tool"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpDescribeToolArgs) (*mcp.CallToolResult, codemodeToolDetail, error) {
		det, err := hub.describeTool(ctx, in.Server, in.Tool)
		if err != nil {
			return nil, codemodeToolDetail{}, err
		}
		raw, _ := json.MarshalIndent(det, "", "  ")
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}}, det, nil
	})
}

func formatToolList(res mcpToolListResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "servers (%d): %s\n", len(res.Servers), cmp.Or(strings.Join(res.Servers, ", "), "none"))
	for _, t := range res.Tools {
		if t.Description != "" {
			fmt.Fprintf(&b, "- %s.%s: %s\n", t.Server, t.Name, t.Description)
		} else {
			fmt.Fprintf(&b, "- %s.%s\n", t.Server, t.Name)
		}
	}
	for _, e := range res.Errors {
		fmt.Fprintf(&b, "[error] %s\n", e)
	}
	return strings.TrimRight(b.String(), "\n")
}

// runCodemodeMCP serves the Meta-MCP codemode server over stdio until stdin drains or ctx ends.
func runCodemodeMCP(ctx context.Context, serversCSV string, cfg toolmcp.ManagerConfig, streams verb.IO) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cwd, _ := os.Getwd()
	var only []string
	if strings.TrimSpace(serversCSV) != "" {
		only = strings.Split(serversCSV, ",")
	}
	hub := newCodemodeHub(loadCodemodeServers(ctx, cwd, only), nil, cfg)
	defer func() { _ = hub.Close() }()
	err := newCodemodeMCPServer(hub).Run(ctx, graphserve.DrainTransport(ctx, streams.In, streams.Out))
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
		return verb.FailRuntime(streams, "agents codemode --mcp", err)
	}
	return verb.ExitOK
}

func runCodemodeCall(ctx context.Context, target string, pos []string, streams verb.IO) int {
	srv, tool, ok := strings.Cut(strings.TrimSpace(target), ".")
	if !ok || srv == "" || tool == "" {
		return verb.FailRuntime(streams, "agents codemode --call", errors.New("want <server>.<tool>"))
	}
	args := map[string]any{}
	rawArgs := ""
	if len(pos) > 0 {
		rawArgs = strings.TrimSpace(pos[0])
	}
	if rawArgs != "" {
		if err := json.Unmarshal([]byte(rawArgs), &args); err != nil {
			return verb.FailRuntime(streams, "agents codemode --call", fmt.Errorf("parse json args: %w", err))
		}
	}
	raw, err := invokeBridgeRPC(ctx, http.MethodPost, "/call", map[string]any{"server": srv, "tool": tool, "args": args})
	if err != nil {
		return verb.FailRuntime(streams, "agents codemode --call", err)
	}
	var env struct {
		Result json.RawMessage `json:"result"`
	}
	if json.Unmarshal(raw, &env) == nil && len(env.Result) > 0 {
		fmt.Fprintln(streams.Out, string(env.Result))
		return verb.ExitOK
	}
	fmt.Fprintln(streams.Out, strings.TrimSpace(string(raw)))
	return verb.ExitOK
}

func runCodemodeKV(ctx context.Context, storeKey, loadKey string, pos []string, streams verb.IO) int {
	if storeKey != "" {
		if len(pos) == 0 {
			return verb.FailRuntime(streams, "agents codemode --store", errors.New("want JSON value argument"))
		}
		val := json.RawMessage(strings.TrimSpace(pos[0]))
		if !json.Valid(val) {
			quoted, _ := json.Marshal(pos[0])
			val = quoted
		}
		if _, err := invokeBridgeRPC(ctx, http.MethodPost, "/store", map[string]any{"key": storeKey, "value": val}); err != nil {
			return verb.FailRuntime(streams, "agents codemode --store", err)
		}
		fmt.Fprintln(streams.Out, `{"ok":true}`)
		return verb.ExitOK
	}
	raw, err := invokeBridgeRPC(ctx, http.MethodGet, "/load?key="+url.QueryEscape(loadKey), nil)
	if err != nil {
		return verb.FailRuntime(streams, "agents codemode --load", err)
	}
	fmt.Fprintln(streams.Out, strings.TrimSpace(string(raw)))
	return verb.ExitOK
}

func runCodemodeSwarm(ctx context.Context, spec string, statusOnly bool, pos []string, streams verb.IO) int {
	if statusOnly {
		parent := ids.DispatchID(strings.TrimSpace(os.Getenv(DispatchIDEnv)))
		if len(pos) > 0 {
			parent = ids.DispatchID(strings.TrimSpace(pos[0]))
		}
		if os.Getenv(codemodeRPCURLEnv) != "" && os.Getenv(codemodeRPCTokenEnv) != "" {
			raw, err := invokeBridgeRPC(ctx, http.MethodGet, "/swarm?parent="+url.QueryEscape(string(parent)), nil)
			if err != nil {
				return verb.FailRuntime(streams, "agents codemode --swarm-status", err)
			}
			fmt.Fprintln(streams.Out, strings.TrimSpace(string(raw)))
			return verb.ExitOK
		}
		return verb.WriteJSONExit(streams, ListSwarmChildren(parent))
	}
	raw, err := readSwarmSpec(spec, streams.In)
	if err != nil {
		return verb.FailRuntime(streams, "agents codemode --swarm", err)
	}
	var req SwarmRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return verb.FailRuntime(streams, "agents codemode --swarm", fmt.Errorf("parse swarm request: %w", err))
	}
	if os.Getenv(codemodeRPCURLEnv) != "" && os.Getenv(codemodeRPCTokenEnv) != "" {
		resRaw, err := invokeBridgeRPC(ctx, http.MethodPost, "/swarm", req)
		if err != nil {
			return verb.FailRuntime(streams, "agents codemode --swarm", err)
		}
		fmt.Fprintln(streams.Out, strings.TrimSpace(string(resRaw)))
		return verb.ExitOK
	}
	rep, err := RunSwarm(ctx, req)
	if err != nil {
		return verb.FailRuntime(streams, "agents codemode --swarm", err)
	}
	if jc := verb.WriteJSONExit(streams, rep); jc != verb.ExitOK {
		return jc
	}
	if rep.Failed > 0 {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func readSwarmSpec(spec string, stdin io.Reader) ([]byte, error) {
	s := strings.TrimSpace(spec)
	switch {
	case s == "-":
		return io.ReadAll(stdin)
	case strings.HasPrefix(s, "@"):
		return os.ReadFile(strings.TrimSpace(s[1:]))
	default:
		return []byte(s), nil
	}
}

// codemodeReport shows the vault pin and this process's CODEMODE; the environment wins when both are set.
type codemodeReport struct {
	Pin    string `json:"pin,omitempty"`
	Pinned bool   `json:"pinned"`
	Env    string `json:"env,omitempty"`
	Active bool   `json:"active"`
	Note   string `json:"note,omitempty"`
}

func runAgentsCodemode(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents codemode", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	exec := fs.Bool("exec", false, "run one script request from stdin and print its result as JSON")
	serveMCP := fs.Bool("mcp", false, "serve Meta-MCP codemode (run_script + tool discovery) over stdio")
	servers := fs.String("servers", "", "comma-separated upstream MCP server names to bridge in --mcp mode")
	cache := fs.Duration("cache", 0, "keep read-only upstream tool results this long in --mcp mode (0 = off)")
	callTarget := fs.String("call", "", "call <server>.<tool> through the active CODEMODE_RPC_URL bridge")
	storeKey := fs.String("store", "", "store a JSON value in the active codemode session KV")
	loadKey := fs.String("load", "", "load a JSON value from the active codemode session KV")
	swarmSpec := fs.String("swarm", "", "run a batch Pi swarm from JSON, @path, or - (stdin)")
	swarmStatus := fs.Bool("swarm-status", false, "list persisted child leaves for the current or named parent dispatch")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsCodemodeLn))
	if code != -1 {
		return code
	}
	if *swarmSpec != "" || *swarmStatus {
		return runCodemodeSwarm(ctx, *swarmSpec, *swarmStatus, pos, streams)
	}
	if *callTarget != "" {
		return runCodemodeCall(ctx, *callTarget, pos, streams)
	}
	if *storeKey != "" || *loadKey != "" {
		return runCodemodeKV(ctx, *storeKey, *loadKey, pos, streams)
	}
	if *serveMCP || (len(pos) == 1 && pos[0] == "mcp") {
		return runCodemodeMCP(ctx, *servers, toolmcp.ManagerConfig{CacheTTL: *cache}, streams)
	}
	if *exec || (len(pos) == 1 && pos[0] == "exec") { // the word is the pre-flag spelling
		return runCodemodeExec(ctx, streams)
	}
	return runCodemodePin(ctx, pos, *format, streams)
}

func runCodemodePin(ctx context.Context, pos []string, format string, streams verb.IO) int {
	want := "status"
	if len(pos) == 1 {
		want = pos[0]
	}
	if len(pos) > 1 || !slices.Contains([]string{"on", "off", "only", "status"}, want) ||
		(format != "text" && format != "json") {
		verb.UsageLine(agentsCodemodeLn)(streams.Err)
		return verb.ExitUsage
	}
	report, err := codemodeState(ctx, want)
	if err != nil {
		return verb.FailRuntime(streams, "agents codemode", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	fmt.Fprintf(streams.Out, "codemode: active=%t  pin=%s  env=%s\n",
		report.Active, cmp.Or(report.Pin, "-"), cmp.Or(report.Env, "-"))
	verb.WriteLine(streams.Out, report.Note)
	return verb.ExitOK
}

// codemodeState writes the pin unless want is status; status tolerates a missing vault and reports no pin.
func codemodeState(ctx context.Context, want string) (codemodeReport, error) {
	report := codemodeReport{Env: os.Getenv(codemodeEnv)}
	store, err := gateway.OpenVaultStore(ctx, "")
	if err != nil && want == "status" {
		report.Note = err.Error()
		report.Active = shellwrap.CodeModeOn(report.Env)
		return report, nil
	}
	if err != nil {
		return report, err
	}
	defer func() { _ = store.Close() }()
	if want != "status" {
		if err := store.SetEnv(codemodeEnv, want); err != nil {
			return report, err
		}
	}
	if report.Pin, report.Pinned, err = store.GetEnv(codemodeEnv); err != nil {
		return report, err
	}
	report.Active = shellwrap.CodeModeOn(cmp.Or(report.Env, report.Pin))
	if report.Env != "" && report.Pinned && report.Env != report.Pin {
		report.Note = "the CODEMODE environment variable overrides the vault pin in this shell"
	}
	return report, nil
}
