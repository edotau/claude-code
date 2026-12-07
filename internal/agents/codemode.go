package agents

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/proc"
	graphserve "github.com/edotau/claude-code/internal/tools/codegraph/serve"
	"github.com/edotau/claude-code/internal/tools/shellwrap"
	"github.com/edotau/claude-code/internal/verb"
)

const (
	codemodeEnv        = "CODEMODE"
	codemodeMCPName    = "claude-code-codemode"
	codemodeMCPVersion = "1.0.0"
	agentsCodemodeLn   = "claude-code agents codemode [on|off|only|status] [--format text|json]\n" +
		"       claude-code agents codemode --exec < request.json\n" +
		"       claude-code agents codemode --mcp"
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
	Schema     int    `json:"schema"`
	ExitCode   int    `json:"exit_code"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	Truncated  bool   `json:"truncated"`
	DurationMS int64  `json:"duration_ms"`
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
	env := append(os.Environ(), codemodeEnv+"=on")
	var (
		res proc.Result
		err error
	)
	if lang == "go" {
		res, err = runGoScript(runCtx, req.Script, env)
	} else {
		res, err = proc.Run(runCtx, proc.Spec{Name: interp[0], Args: []string{interp[1], req.Script}, Env: env})
	}
	return buildScriptResult(runCtx, res, err, timeout, time.Since(started)), nil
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

// newCodemodeMCPServer exposes multi-language run_script over MCP for any agent (Codex, Copilot, Gemini, Claude).
func newCodemodeMCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: codemodeMCPName, Version: codemodeMCPVersion}, nil)
	tool := &mcp.Tool{
		Name: "run_script",
		Description: "Run a bash, sh, python, javascript, or go script with raw output (CODEMODE=on, no rtk rewrite). " +
			"Batch multi-step inspection or file processing in one script and print only what you need.",
	}
	mcp.AddTool(s, tool, func(ctx context.Context, _ *mcp.CallToolRequest, in mcpRunScriptArgs) (*mcp.CallToolResult, scriptResult, error) {
		res, err := execScript(ctx, scriptRequest{
			Schema: scriptSchema, Language: in.Language, Script: in.Script, TimeoutMS: in.TimeoutMS,
		})
		if err != nil {
			return nil, scriptResult{}, err
		}
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: formatScriptResult(res)}},
			IsError: res.ExitCode != 0,
		}, res, nil
	})
	return s
}

// runCodemodeMCP serves the run_script MCP tool over stdio until stdin drains or ctx ends.
func runCodemodeMCP(ctx context.Context, streams verb.IO) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	err := newCodemodeMCPServer().Run(ctx, graphserve.DrainTransport(ctx, streams.In, streams.Out))
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, context.Canceled) {
		return verb.FailRuntime(streams, "agents codemode --mcp", err)
	}
	return verb.ExitOK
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
	serveMCP := fs.Bool("mcp", false, "serve multi-language run_script as an MCP server over stdio")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsCodemodeLn))
	if code != -1 {
		return code
	}
	if *serveMCP || (len(pos) == 1 && pos[0] == "mcp") {
		return runCodemodeMCP(ctx, streams)
	}
	if *exec || (len(pos) == 1 && pos[0] == "exec") { // the word is the pre-flag spelling
		return runCodemodeExec(ctx, streams)
	}
	want := "status"
	if len(pos) == 1 {
		want = pos[0]
	}
	if len(pos) > 1 || !slices.Contains([]string{"on", "off", "only", "status"}, want) ||
		(*format != "text" && *format != "json") {
		verb.UsageLine(agentsCodemodeLn)(streams.Err)
		return verb.ExitUsage
	}
	report, err := codemodeState(ctx, want)
	if err != nil {
		return verb.FailRuntime(streams, "agents codemode", err)
	}
	if *format == "json" {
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
