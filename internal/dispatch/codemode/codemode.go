// Package codemode runs multi-language scripts, progressive-disclosure MCP bridging, and a loopback RPC hub.
package codemode

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/analyze"
	graphserve "github.com/edotau/claude-code/internal/tools/codegraph/serve"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
	"github.com/edotau/claude-code/internal/workflow"
)

const (
	Env          = "CODEMODE"
	MCPName      = "claude-code-codemode"
	MCPVersion   = "1.0.0"
	ScriptSchema = 1

	scriptDefaultTimeout = 2 * time.Minute
	scriptMaxTimeout     = 10 * time.Minute
	scriptOutputCap      = 256 << 10
)

// ScriptRequest is one code-mode tool call, sent on stdin by the codemode mod (schema 1) or by MCP clients.
type ScriptRequest struct {
	Schema    int    `json:"schema"`
	Language  string `json:"language"`
	Script    string `json:"script"`
	Cwd       string `json:"cwd,omitempty"`
	ReadOnly  bool   `json:"read_only,omitempty"`
	TimeoutMS int    `json:"timeout_ms"`
}

// ScriptResult is what the mod and MCP server return; a script's own failure is its exit_code, never a CLI error.
type ScriptResult struct {
	Schema     int      `json:"schema"`
	ExitCode   int      `json:"exit_code"`
	Stdout     string   `json:"stdout"`
	Stderr     string   `json:"stderr"`
	Truncated  bool     `json:"truncated"`
	SpillPath  string   `json:"spill_path,omitempty"`
	DurationMS int64    `json:"duration_ms"`
	Formatted  []string `json:"formatted,omitempty"`
	Lint       []string `json:"lint,omitempty"`
}

// PinReport shows the vault pin and this process's CODEMODE; the environment wins when both are set.
type PinReport struct {
	Pin    string `json:"pin,omitempty"`
	Pinned bool   `json:"pinned"`
	Env    string `json:"env,omitempty"`
	Active bool   `json:"active"`
	Note   string `json:"note,omitempty"`
}

// bashEnvLoaded skips the launch's BASH_ENV profile loader (~25 ms a bash), as this server's env already holds it.
const bashEnvLoaded = "AGY_BASH_ENV_LOADED=1"

// scriptInterpreters maps inline-flag languages to their binary and source flag; "go" runs via a temp main.go.
var scriptInterpreters = map[string][2]string{
	"bash":       {"bash", "-c"},
	"sh":         {"sh", "-c"},
	"python":     {"python3", "-c"},
	"javascript": {"node", "-e"},
}

// shimPython holds each cwd's real python3 behind a version-manager shim, which costs ~150 ms a start.
var shimPython sync.Map

// interpreter is name's binary for cwd; a python3 in a shims directory resolves once to the executable it runs.
func interpreter(ctx context.Context, name, cwd string, env []string) string {
	if name != "python3" {
		return name
	}
	if real, ok := shimPython.Load(cwd); ok {
		return real.(string)
	}
	path, err := exec.LookPath(name)
	if err != nil || filepath.Base(filepath.Dir(path)) != "shims" {
		return name
	}
	res, err := proc.Run(ctx, proc.Spec{Dir: cwd, Name: path, Args: []string{"-c", "import sys; print(sys.executable)"}, Env: env})
	real := strings.TrimSpace(string(res.Stdout))
	if err != nil || res.ExitCode != 0 || !filepath.IsAbs(real) {
		return name
	}
	shimPython.Store(cwd, real)
	return real
}

// ExecScript validates and runs one multi-language script with CODEMODE=on so the PATH shim passes raw output through.
func ExecScript(ctx context.Context, req ScriptRequest) (ScriptResult, error) {
	return execScriptWithEnv(ctx, req, nil)
}

// execScriptWithEnv runs one script with CODEMODE=on plus optional bridge env vars from the Meta-MCP hub.
func execScriptWithEnv(ctx context.Context, req ScriptRequest, extraEnv []string) (ScriptResult, error) {
	return execScriptRaw(ctx, req, extraEnv, !req.ReadOnly)
}

func effectiveCwd(raw string) string {
	if s := strings.TrimSpace(raw); s != "" {
		return filepath.Clean(s)
	}
	cwd, _ := os.Getwd()
	return cwd
}

func execScriptRaw(ctx context.Context, req ScriptRequest, extraEnv []string, polish bool) (ScriptResult, error) {
	if req.Schema != 0 && req.Schema != ScriptSchema {
		return ScriptResult{}, fmt.Errorf("want script schema %d, got %d", ScriptSchema, req.Schema)
	}
	lang := strings.ToLower(strings.TrimSpace(cmp.Or(req.Language, "bash")))
	interp, hasInterp := scriptInterpreters[lang]
	if (!hasInterp && lang != "go") || strings.TrimSpace(req.Script) == "" {
		return ScriptResult{}, errors.New("want language bash|sh|python|javascript|go and a non-empty script")
	}
	timeout := min(time.Duration(req.TimeoutMS)*time.Millisecond, scriptMaxTimeout)
	if timeout <= 0 {
		timeout = scriptDefaultTimeout
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cwd := effectiveCwd(req.Cwd)
	if polish && cwd != "" {
		release, err := acquireProcessLocks(runCtx, cwd, []string{"."})
		if err != nil {
			return ScriptResult{}, err
		}
		defer release()
	}
	started := time.Now()
	env := append(os.Environ(), Env+"=on", bashEnvLoaded)
	if len(extraEnv) > 0 {
		env = append(env, extraEnv...)
	}
	var (
		res proc.Result
		err error
	)
	if lang == "go" {
		res, err = runGoScript(runCtx, cwd, req.Script, env)
	} else {
		name := interpreter(runCtx, interp[0], cwd, env)
		res, err = proc.Run(runCtx, proc.Spec{Dir: cwd, Name: name, Args: []string{interp[1], req.Script}, Env: env})
	}
	out := buildScriptResult(runCtx, res, err, timeout, time.Since(started))
	if out.Truncated {
		out.SpillPath = spillTruncatedScript(ctx, lang, res.Stdout, res.Stderr)
	}
	if polish && out.ExitCode == 0 && cwd != "" {
		out.Formatted, out.Lint = polishTouchedScoped(ctx, cwd, started, nil)
	}
	return out, nil
}

// polishTouched formats and lints any repo files created or modified since started.
func polishTouched(ctx context.Context, cwd string, since time.Time) ([]string, []string) {
	return polishTouchedScoped(ctx, cwd, since, nil)
}

func polishTouchedScoped(ctx context.Context, cwd string, since time.Time, owned []string) ([]string, []string) {
	root, touched := analyze.TouchedSince(ctx, cwd, since)
	if len(owned) > 0 && !slices.Contains(owned, ".") {
		touched = filterOwnedFiles(root, cwd, touched, owned)
	}
	if len(touched) == 0 {
		return nil, nil
	}
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	polish := analyze.PolishFiles(pctx, touched)
	var formatted, lint []string
	for _, abs := range polish.Format.Formatted {
		formatted = append(formatted, analyze.RelPath(root, abs))
	}
	for _, f := range polish.Findings {
		f.File = analyze.RelPath(root, f.File)
		lint = append(lint, analyze.FormatFindingLine(f))
		if len(lint) >= 10 {
			break
		}
	}
	return formatted, lint
}

func filterOwnedFiles(root, cwd string, touched, owned []string) []string {
	var out []string
	for _, abs := range touched {
		relRoot := filepath.ToSlash(analyze.RelPath(root, abs))
		relCwd := relRoot
		if cwd != "" {
			if r, err := filepath.Rel(cwd, abs); err == nil && !strings.HasPrefix(r, "..") {
				relCwd = filepath.ToSlash(r)
			}
		}
		for _, own := range owned {
			if workflow.PathsOverlap(relRoot, own) || workflow.PathsOverlap(relCwd, own) {
				out = append(out, abs)
				break
			}
		}
	}
	return out
}

// buildScriptResult caps streams and marks timeouts or failed interpreter starts (exit code <= 0) as errors.
func buildScriptResult(runCtx context.Context, res proc.Result, err error, timeout, elapsed time.Duration) ScriptResult {
	out := ScriptResult{Schema: ScriptSchema, ExitCode: res.ExitCode, DurationMS: elapsed.Milliseconds()}
	var cutOut, cutErr bool
	out.Stdout, cutOut = capOutput(res.Stdout)
	out.Stderr, cutErr = capOutput(res.Stderr)
	out.Truncated = cutOut || cutErr
	switch {
	case runCtx.Err() != nil:
		out.ExitCode = -1
		if cause := context.Cause(runCtx); errors.Is(cause, context.DeadlineExceeded) {
			out.Stderr = strings.TrimSpace(out.Stderr + "\ntimed out after " + timeout.String())
		} else {
			out.Stderr = strings.TrimSpace(out.Stderr + "\ncanceled: " + cause.Error())
		}
	case err != nil && res.ExitCode <= 0:
		out.ExitCode = -1
		out.Stderr = strings.TrimSpace(out.Stderr + "\n" + err.Error())
	}
	return out
}

// runGoScript compiles and executes a Go source file or snippet in a private temp directory.
func runGoScript(ctx context.Context, cwd, src string, env []string) (proc.Result, error) {
	dir, err := os.MkdirTemp("", "codemode-go-*")
	if err != nil {
		return proc.Result{}, fmt.Errorf("create go script dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	file := filepath.Join(dir, "main.go")
	if err := fsx.WriteAtomic(file, []byte(prepareGoSource(src)), 0o600); err != nil {
		return proc.Result{}, fmt.Errorf("write go script: %w", err)
	}
	return proc.Run(ctx, proc.Spec{Dir: cwd, Name: "go", Args: []string{"run", file}, Env: env})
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

// formatScriptResult formats a ScriptResult concisely for MCP tool text output.
func formatScriptResult(r ScriptResult) string {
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
		if r.SpillPath != "" {
			tail = append(tail, formatSpillTail(r.SpillPath))
		} else {
			tail = append(tail, "output truncated")
		}
	}
	parts = append(parts, "["+strings.Join(tail, ", ")+"]")
	return strings.Join(parts, "\n")
}

type mcpRunScriptArgs struct {
	Language  string `json:"language,omitempty" jsonschema:"Interpreter: bash (default), sh, python, javascript, or go"`
	Script    string `json:"script" jsonschema:"Script source to execute; print only the output you need"`
	Cwd       string `json:"cwd,omitempty" jsonschema:"Optional working directory (defaults to session cwd)"`
	ReadOnly  bool   `json:"read_only,omitempty" jsonschema:"True when the script makes no file edits (skips post-run repo mtime walk and lint)"`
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
	Servers []string      `json:"servers"`
	Tools   []ToolSummary `json:"tools"`
	Errors  []string      `json:"errors,omitempty"`
}

// ReadOnlyToolAnn returns standard MCP annotations for read-only, idempotent tools.
func ReadOnlyToolAnn(title string) *mcp.ToolAnnotations {
	no := false
	return &mcp.ToolAnnotations{Title: title, ReadOnlyHint: true, IdempotentHint: true, DestructiveHint: &no, OpenWorldHint: &no}
}

// NewMCPServer exposes run_script, run_goroutines, MCP discovery/bridging, graph_slice, and caller-registered tools.
func NewMCPServer(hub *Hub) *mcp.Server {
	if hub == nil {
		hub = NewHub(nil, nil, toolmcp.ManagerConfig{}, Options{})
	}
	s := toolmcp.NewServer(MCPName, MCPVersion)
	registerRunTool(s, hub)
	registerGoroutinesTool(s, hub)
	registerDiscoveryTools(s, hub)
	if hub.opts.RegisterExtra != nil {
		hub.opts.RegisterExtra(s)
	}
	registerGraphTools(s)
	registerCtxTools(s, hub)
	return s
}

func registerRunTool(s *mcp.Server, hub *Hub) {
	tool := &mcp.Tool{
		Name: "run_script",
		Description: "Run a bash, sh, python, javascript, or go script with raw output (CODEMODE=on, no rtk rewrite); " +
			"edited repo files are auto-formatted and linted. Compose upstream MCP tools and session KV via " +
			"`import codemode` (`call`/`call_batch`/`store`/`load`), `require(process.env.CODEMODE_JS)` (`call`/`callBatch`), " +
			"or `claude-code agents codemode --call <server>.<tool> '<json>'` / `--store` / `--load`.",
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpRunScriptArgs) (*mcp.CallToolResult, ScriptResult, error) {
		extraEnv, err := hub.bridgeEnv()
		if err != nil {
			return nil, ScriptResult{}, err
		}
		res, err := execScriptWithEnv(ctx, ScriptRequest{
			Schema: ScriptSchema, Language: in.Language, Script: in.Script, Cwd: in.Cwd, ReadOnly: in.ReadOnly, TimeoutMS: in.TimeoutMS,
		}, extraEnv)
		if err != nil {
			return nil, ScriptResult{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: formatScriptResult(res)}},
			IsError: res.ExitCode != 0,
		}, res, nil
	})
}

func registerDiscoveryTools(s *mcp.Server, hub *Hub) {
	mcp.AddTool(s, &mcp.Tool{
		Name:        "list_tools",
		Description: "List configured upstream MCP servers and their tools (names and summaries, without full schemas).",
		Annotations: ReadOnlyToolAnn("List Upstream MCP Tools"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpListToolsArgs) (*mcp.CallToolResult, mcpToolListResult, error) {
		limit := in.Limit
		if limit <= 0 {
			limit = 50
		}
		tools, errs := hub.searchTools(ctx, "", in.Server, limit)
		res := mcpToolListResult{Servers: hub.ServerNames(in.Server), Tools: tools, Errors: errs}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: formatToolList(res)}}}, res, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "search_tools",
		Description: "Search upstream MCP tools by keyword or name before calling describe_tool or invoking from run_script.",
		Annotations: ReadOnlyToolAnn("Search Upstream MCP Tools"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpSearchToolsArgs) (*mcp.CallToolResult, mcpToolListResult, error) {
		tools, errs := hub.searchTools(ctx, in.Query, in.Server, in.Limit)
		res := mcpToolListResult{Servers: hub.ServerNames(in.Server), Tools: tools, Errors: errs}
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: formatToolList(res)}}}, res, nil
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "describe_tool",
		Description: "Return the full JSON input schema and access metadata for one upstream MCP tool.",
		Annotations: ReadOnlyToolAnn("Describe Upstream MCP Tool"),
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpDescribeToolArgs) (*mcp.CallToolResult, ToolDetail, error) {
		det, err := hub.describeTool(ctx, in.Server, in.Tool)
		if err != nil {
			return nil, ToolDetail{}, err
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

// ServeMCP serves the Meta-MCP codemode server over stdio until stdin drains or ctx ends.
func ServeMCP(
	ctx context.Context, serversCSV string, cfg toolmcp.ManagerConfig, opts Options, in io.Reader, out io.Writer,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cwd, _ := os.Getwd()
	var only []string
	if strings.TrimSpace(serversCSV) != "" {
		only = strings.Split(serversCSV, ",")
	}
	hub := NewHub(LoadServers(ctx, cwd, only, opts), nil, cfg, opts)
	defer func() { _ = hub.Close() }()
	err := NewMCPServer(hub).Run(ctx, graphserve.DrainTransport(ctx, in, out))
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
		return err
	}
	return nil
}

// ReadSpecInput reads inline JSON, @path, or "-" (stdin) for swarm/script spec arguments.
func ReadSpecInput(spec string, stdin io.Reader) ([]byte, error) {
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

// UpdatePin writes the vault CODEMODE pin unless want is status; a nil store with openErr reports status without error.
func UpdatePin(want string, store *vault.Store, openErr error) (PinReport, error) {
	report := PinReport{Env: os.Getenv(Env)}
	if openErr != nil && want == "status" {
		report.Note = openErr.Error()
		report.Active = shellwrap.CodeModeOn(report.Env)
		return report, nil
	}
	if openErr != nil {
		return report, openErr
	}
	if store == nil {
		return report, errors.New("vault store is required")
	}
	if want != "status" {
		if err := store.SetEnv(Env, want); err != nil {
			return report, err
		}
	}
	var err error
	if report.Pin, report.Pinned, err = store.GetEnv(Env); err != nil {
		return report, err
	}
	report.Active = shellwrap.CodeModeOn(cmp.Or(report.Env, report.Pin))
	if report.Env != "" && report.Pinned && report.Env != report.Pin {
		report.Note = "the CODEMODE environment variable overrides the vault pin in this shell"
	}
	return report, nil
}
