package pi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// toolInput is the union of every harness tool's parameters as pi_tools.ts declares them.
type toolInput struct {
	Pattern       string   `json:"pattern"`
	Path          string   `json:"path"`
	Query         string   `json:"query"`
	IncludeDomain string   `json:"include_domain"`
	ExcludeDomain string   `json:"exclude_domain"`
	Grep          string   `json:"grep"`
	Scope         string   `json:"scope"`
	Base          string   `json:"base"`
	Language      string   `json:"language"`
	Script        string   `json:"script"`
	Limit         *float64 `json:"limit"`
	Max           *float64 `json:"max"`
	Callers       *float64 `json:"callers"`
	MaxLines      *float64 `json:"max_lines"`
	Depth         *float64 `json:"depth"`
	Offset        *float64 `json:"offset"`
	TimeoutMS     *float64 `json:"timeout_ms"`
	Answer        bool     `json:"answer"`
	FixedStrings  bool     `json:"fixed_strings"`
	NoCallers     bool     `json:"no_callers"`
	Tests         bool     `json:"tests"`
	Reverse       bool     `json:"reverse"`
	Delta         bool     `json:"delta"`
	Serial        bool     `json:"serial"`
	All           bool     `json:"all"`
	Test          bool     `json:"test"`
	ReadOnly      bool     `json:"read_only"`
	Targets       []string `json:"targets"`
	Queries       []string `json:"queries"`
	Paths         []string `json:"paths"`
	Commands      []string `json:"commands"`
}

// toolRun is one child run a fallback tool needs: binary, argv, optional stdin, wall-clock limit and output shaper.
type toolRun struct {
	bin     string
	argv    []string
	stdin   []byte
	timeout time.Duration
	shape   func(res proc.Result) IPCToolResult
}

// harnessBin is the claude-code binary beside hookBin, or the one on PATH.
func harnessBin(hookBin string) string {
	if hookBin == "" {
		return "claude-code"
	}
	return filepath.Join(filepath.Dir(hookBin), "claude-code")
}

// execTool runs a harness tool as a claude-code (or rg) child; it backs a driver with no injected Tool callback.
func execTool(ccBin string) func(context.Context, IPCToolArgs) (IPCToolResult, error) {
	return func(ctx context.Context, args IPCToolArgs) (IPCToolResult, error) {
		var in toolInput
		if len(args.Input) > 0 && json.Unmarshal(args.Input, &in) != nil {
			return IPCToolResult{Text: args.Name + ": input does not match the tool schema", IsError: true}, nil
		}
		run, refusal := planTool(ccBin, args, in)
		if refusal != "" {
			return IPCToolResult{Text: refusal, IsError: true}, nil
		}
		cctx, cancel := context.WithTimeout(ctx, run.timeout)
		defer cancel()
		spec := proc.Spec{Name: run.bin, Args: run.argv, Env: os.Environ(), Dir: args.Cwd}
		if sid := strings.TrimSpace(args.SessionID); sid != "" {
			spec.Env = proc.MergeEnv([]string{subagents.DispatchIDEnv + "=" + sid}, spec.Env)
		}
		if spec.Dir == "" {
			spec.Dir, _ = os.Getwd()
		}
		if run.stdin != nil {
			spec.Stdin = bytes.NewReader(run.stdin)
		}
		res, err := proc.Run(cctx, spec)
		if err != nil && res.ExitCode < 0 {
			return IPCToolResult{Text: args.Name + ": " + err.Error(), IsError: true}, nil
		}
		return run.shape(res), nil
	}
}

// planTool maps one tool call to its child run; refusal is the error text for a call that cannot run.
func planTool(cc string, args IPCToolArgs, in toolInput) (toolRun, string) {
	switch args.Name {
	case "glob":
		return globRun(in), ""
	case "websearch":
		return websearchRun(cc, in)
	case "graph_slice":
		return graphSliceRun(cc, in)
	case "ctx_search":
		in.Delta = in.Delta && strings.TrimSpace(args.SessionID) != ""
		return ctxSearchRun(cc, in)
	case "run_goroutines":
		return goroutinesRun(cc, args.Input, in), ""
	case "ctx_batch":
		return ctxBatchRun(cc, in)
	case "verify_changes":
		return verifyRun(cc, in), ""
	case "run_script":
		return scriptRun(cc, in)
	}
	return toolRun{}, args.Name + ": unknown harness tool"
}

func plainRun(bin string, argv []string, timeout time.Duration) toolRun {
	return toolRun{bin: bin, argv: argv, timeout: timeout, shape: plainResult}
}

// plainResult is trimmed stdout, else stderr, else the exit code; a non-zero exit is an error.
func plainResult(res proc.Result) IPCToolResult {
	text := cmpText(string(res.Stdout), string(res.Stderr), "exit "+strconv.Itoa(res.ExitCode))
	return IPCToolResult{Text: text, IsError: res.ExitCode != 0}
}

func cmpText(parts ...string) string {
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			return t
		}
	}
	return ""
}

func clean(list []string) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func intOf(v *float64) (int, bool) {
	if v == nil {
		return 0, false
	}
	return int(*v), true
}

func globRun(in toolInput) toolRun {
	pat := cmpText(in.Pattern, "*")
	limit, _ := intOf(in.Limit)
	if limit <= 0 {
		limit = 200
	}
	limit = min(limit, 1000)
	argv := []string{"--files", "--hidden", "-g", "!.git", "-g", pat}
	if dir := strings.TrimSpace(in.Path); dir != "" {
		argv = append(argv, dir)
	}
	return toolRun{bin: "rg", argv: argv, timeout: 15 * time.Second, shape: func(res proc.Result) IPCToolResult {
		if res.ExitCode != 0 && res.ExitCode != 1 {
			return IPCToolResult{Text: cmpText(string(res.Stderr), "glob exit "+strconv.Itoa(res.ExitCode)), IsError: true}
		}
		all := clean(strings.Split(string(res.Stdout), "\n"))
		shown := all[:min(len(all), limit)]
		if len(all) > limit {
			shown = append(shown, fmt.Sprintf("[truncated: showing %d of %d matches]", limit, len(all)))
		}
		if len(shown) == 0 {
			return IPCToolResult{Text: "no matches"}
		}
		return IPCToolResult{Text: strings.Join(shown, "\n")}
	}}
}

func websearchRun(cc string, in toolInput) (toolRun, string) {
	q := strings.TrimSpace(in.Query)
	if q == "" {
		return toolRun{}, "websearch: query is required"
	}
	argv := []string{"network", "websearch", q}
	if in.IncludeDomain != "" {
		argv = append(argv, "--include-domain", in.IncludeDomain)
	}
	if in.ExcludeDomain != "" {
		argv = append(argv, "--exclude-domain", in.ExcludeDomain)
	}
	if n, ok := intOf(in.Max); ok && n != 0 {
		argv = append(argv, "--max", strconv.Itoa(max(1, n)))
	}
	if in.Answer {
		argv = append(argv, "--answer")
	}
	return plainRun(cc, argv, 30*time.Second), ""
}

func graphSliceRun(cc string, in toolInput) (toolRun, string) {
	targets, grep := clean(in.Targets), strings.TrimSpace(in.Grep)
	if len(targets) == 0 && grep == "" {
		return toolRun{}, "graph_slice: provide targets or grep"
	}
	argv := []string{"graph", "slice"}
	if grep != "" {
		argv = append(argv, "--grep", grep)
		if in.FixedStrings {
			argv = append(argv, "--fixed-strings")
		}
	}
	if n, ok := intOf(in.Callers); in.NoCallers {
		argv = append(argv, "--no-callers")
	} else if ok {
		argv = append(argv, "--callers", strconv.Itoa(max(0, n)))
	}
	if n, ok := intOf(in.MaxLines); ok {
		argv = append(argv, "--max-lines", strconv.Itoa(max(0, n)))
	}
	if in.Tests {
		argv = append(argv, "--tests")
	}
	return plainRun(cc, append(argv, targets...), 30*time.Second), ""
}

func ctxSearchRun(cc string, in toolInput) (toolRun, string) {
	queries := clean(append(append([]string{}, in.Queries...), in.Query))
	if len(queries) == 0 {
		return toolRun{}, "ctx_search: provide queries or query"
	}
	argv := []string{"ctx", "search"}
	for _, p := range clean(append(append([]string{}, in.Paths...), in.Path)) {
		argv = append(argv, "--path", p)
	}
	if n, ok := intOf(in.Depth); ok {
		argv = append(argv, "--depth", strconv.Itoa(max(0, n)))
	}
	if s := strings.TrimSpace(in.Scope); s != "" {
		argv = append(argv, "--scope", s)
	}
	if n, ok := intOf(in.Limit); ok {
		argv = append(argv, "--limit", strconv.Itoa(max(1, n)))
	}
	if n, ok := intOf(in.Offset); ok {
		argv = append(argv, "--offset", strconv.Itoa(max(0, n)))
	}
	if in.Reverse {
		argv = append(argv, "--reverse")
	}
	if in.Delta {
		argv = append(argv, "--delta")
	}
	argv = append(append(argv, "--"), queries...)
	return plainRun(cc, argv, 30*time.Second), ""
}

func ctxBatchRun(cc string, in toolInput) (toolRun, string) {
	cmds := clean(in.Commands)
	if len(cmds) == 0 {
		return toolRun{}, "ctx_batch: provide commands"
	}
	argv := []string{"ctx", "batch"}
	for _, q := range clean(in.Queries) {
		argv = append(argv, "--query", q)
	}
	if in.Serial {
		argv = append(argv, "--serial")
	}
	if n, ok := intOf(in.Limit); ok {
		argv = append(argv, "--limit", strconv.Itoa(max(1, n)))
	}
	return plainRun(cc, append(append(argv, "--"), cmds...), 120*time.Second), ""
}

func verifyRun(cc string, in toolInput) toolRun {
	argv := []string{"review", "verify"}
	if b := strings.TrimSpace(in.Base); b != "" {
		argv = append(argv, "--base", b)
	}
	if in.All {
		argv = append(argv, "--all")
	}
	if in.Test {
		argv = append(argv, "--test")
	}
	return plainRun(cc, append(argv, clean(in.Paths)...), 180*time.Second)
}

// clampTimeout is a timeout_ms parameter bounded to 1s..10m, defaulting to two minutes.
func clampTimeout(v *float64) time.Duration {
	ms, ok := intOf(v)
	if !ok || ms == 0 {
		ms = 120000
	}
	return time.Duration(min(max(1000, ms), 600000)) * time.Millisecond
}

// goroutinesRun pipes the whole DAG request to codemode, which owns its schema.
func goroutinesRun(cc string, raw json.RawMessage, in toolInput) toolRun {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	return toolRun{bin: cc, argv: []string{"agents", "codemode", "--goroutines", "-"}, stdin: raw,
		timeout: clampTimeout(in.TimeoutMS) + 10*time.Second, shape: goroutinesResult}
}

// goroutinesResult renders the DAG report one task per block; output that is not the report passes through.
func goroutinesResult(res proc.Result) IPCToolResult {
	out := plainResult(res)
	var doc struct {
		Status     string  `json:"status"`
		DurationMS float64 `json:"duration_ms"`
		Tasks      []struct {
			Key        string          `json:"key"`
			Status     string          `json:"status"`
			DurationMS float64         `json:"duration_ms"`
			Error      string          `json:"error"`
			Output     json.RawMessage `json:"output"`
		} `json:"tasks"`
	}
	if json.Unmarshal(res.Stdout, &doc) != nil || doc.Tasks == nil {
		return out
	}
	lines := []string{fmt.Sprintf("goroutines: status=%s tasks=%d duration_ms=%v", doc.Status, len(doc.Tasks), doc.DurationMS)}
	for _, t := range doc.Tasks {
		lines = append(lines, fmt.Sprintf("--- [%s] status=%s (%vms) ---", t.Key, t.Status, t.DurationMS))
		if t.Error != "" {
			lines = append(lines, "error: "+t.Error)
		}
		var o struct {
			Stdout string `json:"stdout"`
		}
		if json.Unmarshal(t.Output, &o) == nil && strings.TrimSpace(o.Stdout) != "" {
			lines = append(lines, strings.TrimSpace(o.Stdout))
		} else if len(t.Output) > 0 && string(t.Output) != "null" {
			lines = append(lines, string(t.Output))
		}
	}
	out.Text = strings.Join(lines, "\n")
	return out
}

func scriptRun(cc string, in toolInput) (toolRun, string) {
	if strings.TrimSpace(in.Script) == "" {
		return toolRun{}, "run_script: script is empty"
	}
	limit := clampTimeout(in.TimeoutMS)
	req := map[string]any{
		"schema": 1, "ability": "code_mode", "session": os.Getenv(subagents.DispatchIDEnv),
		"language": cmpText(in.Language, "bash"), "script": in.Script, "timeout_ms": limit.Milliseconds(),
	}
	if in.ReadOnly {
		req["read_only"] = true
	}
	raw, _ := json.Marshal(req)
	return toolRun{bin: cc, argv: []string{"agents", "codemode", "--exec", "--format", "json"}, stdin: raw,
		timeout: limit + 10*time.Second, shape: scriptResult}, ""
}

// scriptResult renders a code-mode exec reply: stdout, stderr, formatted files, lint and an exit footer.
func scriptResult(res proc.Result) IPCToolResult {
	var r struct {
		Stdout     string   `json:"stdout"`
		Stderr     string   `json:"stderr"`
		Formatted  []string `json:"formatted"`
		Lint       []string `json:"lint"`
		ExitCode   *int     `json:"exit_code"`
		DurationMS int64    `json:"duration_ms"`
		Truncated  bool     `json:"truncated"`
	}
	if json.Unmarshal(res.Stdout, &r) != nil {
		return plainResult(res)
	}
	var parts []string
	if r.Stdout != "" {
		parts = append(parts, strings.TrimRight(r.Stdout, " \t\r\n"))
	}
	if r.Stderr != "" {
		parts = append(parts, "[stderr]\n"+strings.TrimRight(r.Stderr, " \t\r\n"))
	}
	if len(r.Formatted) > 0 {
		parts = append(parts, "[formatted] "+strings.Join(r.Formatted, ", "))
	}
	if len(r.Lint) > 0 {
		parts = append(parts, "[lint]\n"+strings.Join(r.Lint, "\n"))
	}
	code := res.ExitCode
	if r.ExitCode != nil {
		code = *r.ExitCode
	}
	tail := []string{"exit " + strconv.Itoa(code)}
	if r.DurationMS > 0 {
		tail = append(tail, strconv.FormatInt(r.DurationMS, 10)+"ms")
	}
	if r.Truncated {
		tail = append(tail, "output truncated")
	}
	parts = append(parts, "["+strings.Join(tail, ", ")+"]")
	return IPCToolResult{Text: strings.Join(parts, "\n"), IsError: code != 0}
}
