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
	"os/exec"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/dispatch/codemode"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/proc"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
	"github.com/edotau/claude-code/internal/verb"
)

const agentsCodemodeLn = "claude-code agents codemode [on|off|status] [--format text|json]\n" +
	"       claude-code agents codemode --exec < request.json\n" +
	"       claude-code agents codemode --goroutines <json|@file|->\n" +
	"       claude-code agents codemode --mcp [--servers a,b] [--cache D]\n" +
	"       claude-code agents codemode --call <server>.<tool> ['{\"k\":\"v\"}']\n" +
	"       claude-code agents codemode --store <key> <json> | --load <key>\n" +
	"       claude-code agents codemode --swarm <json|@file|-> | --swarm-status [parent]"

func codemodeOptions() codemode.Options {
	return codemode.Options{
		LoadCapabilities: gateway.LoadCapabilities,
		LoadMCPJSON:      LoadMCPJSONServers,
		RegisterExtra: func(s *mcp.Server) {
			registerChatroomMCPTools(s)
			registerOpsMCPTools(s)
		},
		Prompt:    codemodePromptCaller{},
		ListSwarm: func(parent ids.DispatchID) any { return ListSwarmChildren(parent) },
		RunSwarm: func(ctx context.Context, raw json.RawMessage) (any, error) {
			var req SwarmRequest
			if err := json.Unmarshal(raw, &req); err != nil {
				return nil, err
			}
			return RunSwarm(ctx, req)
		},
	}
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
	goroutinesSpec := fs.String("goroutines", "", "run a single-agent concurrent goroutines DAG from JSON, @path, or -")
	goroutinesWorker := fs.String("goroutines-worker", "", "internal detached goroutines worker id")
	swarmSpec := fs.String("swarm", "", "run a batch Pi swarm from JSON, @path, or - (stdin)")
	swarmStatus := fs.Bool("swarm-status", false, "list persisted child leaves for the current or named parent dispatch")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsCodemodeLn))
	if code != -1 {
		return code
	}
	if *goroutinesWorker != "" {
		return runCodemodeGoroutinesWorker(ctx, *goroutinesWorker, streams)
	}
	if *goroutinesSpec != "" {
		return runCodemodeGoroutines(ctx, *goroutinesSpec, streams)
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
		if err := codemode.ServeMCP(ctx, *servers, toolmcp.ManagerConfig{CacheTTL: *cache}, codemodeOptions(), streams.In, streams.Out); err != nil {
			return verb.FailRuntime(streams, "agents codemode --mcp", err)
		}
		return verb.ExitOK
	}
	if *exec || (len(pos) == 1 && pos[0] == "exec") { // the word is the pre-flag spelling
		return runCodemodeExec(ctx, streams)
	}
	return runCodemodePin(ctx, pos, *format, streams)
}

func runCodemodeExec(ctx context.Context, streams verb.IO) int {
	const name = "agents codemode --exec"
	var req codemode.ScriptRequest
	if err := json.NewDecoder(streams.In).Decode(&req); err != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("read the request from stdin: %w", err))
	}
	if req.Schema != codemode.ScriptSchema {
		return verb.FailRuntime(streams, name, errors.New("want schema 1, language bash|sh|python|javascript|go and a script"))
	}
	out, err := codemode.ExecScript(ctx, req)
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	return verb.WriteJSONExit(streams, out)
}

func runCodemodeCall(ctx context.Context, target string, pos []string, streams verb.IO) int {
	srv, tool, ok := strings.Cut(strings.TrimSpace(target), ".")
	if !ok || srv == "" || tool == "" {
		return verb.FailRuntime(streams, "agents codemode --call", errors.New("want <server>.<tool>"))
	}
	args := map[string]any{}
	if len(pos) > 0 && strings.TrimSpace(pos[0]) != "" {
		if err := json.Unmarshal([]byte(strings.TrimSpace(pos[0])), &args); err != nil {
			return verb.FailRuntime(streams, "agents codemode --call", fmt.Errorf("parse json args: %w", err))
		}
	}
	raw, err := codemode.InvokeBridgeRPC(ctx, http.MethodPost, "/call", map[string]any{"server": srv, "tool": tool, "args": args})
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
			val, _ = json.Marshal(pos[0])
		}
		if _, err := codemode.InvokeBridgeRPC(ctx, http.MethodPost, "/store", map[string]any{"key": storeKey, "value": val}); err != nil {
			return verb.FailRuntime(streams, "agents codemode --store", err)
		}
		fmt.Fprintln(streams.Out, `{"ok":true}`)
		return verb.ExitOK
	}
	raw, err := codemode.InvokeBridgeRPC(ctx, http.MethodGet, "/load?key="+url.QueryEscape(loadKey), nil)
	if err != nil {
		return verb.FailRuntime(streams, "agents codemode --load", err)
	}
	fmt.Fprintln(streams.Out, strings.TrimSpace(string(raw)))
	return verb.ExitOK
}

func runCodemodeSwarm(ctx context.Context, spec string, statusOnly bool, pos []string, streams verb.IO) int {
	bridgeActive := os.Getenv(codemode.RPCURLEnv) != "" && os.Getenv(codemode.RPCTokenEnv) != ""
	if statusOnly {
		parent := ids.DispatchID(strings.TrimSpace(os.Getenv(DispatchIDEnv)))
		if len(pos) > 0 {
			parent = ids.DispatchID(strings.TrimSpace(pos[0]))
		}
		if bridgeActive {
			raw, err := codemode.InvokeBridgeRPC(ctx, http.MethodGet, "/swarm?parent="+url.QueryEscape(string(parent)), nil)
			if err != nil {
				return verb.FailRuntime(streams, "agents codemode --swarm-status", err)
			}
			fmt.Fprintln(streams.Out, strings.TrimSpace(string(raw)))
			return verb.ExitOK
		}
		return verb.WriteJSONExit(streams, ListSwarmChildren(parent))
	}
	raw, err := codemode.ReadSpecInput(spec, streams.In)
	if err != nil {
		return verb.FailRuntime(streams, "agents codemode --swarm", err)
	}
	var req SwarmRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return verb.FailRuntime(streams, "agents codemode --swarm", fmt.Errorf("parse swarm request: %w", err))
	}
	if bridgeActive {
		resRaw, err := codemode.InvokeBridgeRPC(ctx, http.MethodPost, "/swarm", req)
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

func runCodemodePin(ctx context.Context, pos []string, format string, streams verb.IO) int {
	want := "status"
	if len(pos) == 1 {
		want = pos[0]
	}
	if len(pos) > 1 || !slices.Contains([]string{"on", "off", "status"}, want) ||
		(format != "text" && format != "json") {
		verb.UsageLine(agentsCodemodeLn)(streams.Err)
		return verb.ExitUsage
	}
	store, openErr := gateway.OpenVaultStore(ctx, "")
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	report, err := codemode.UpdatePin(want, store, openErr)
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

func runCodemodeGoroutines(ctx context.Context, spec string, streams verb.IO) int {
	const name = "agents codemode --goroutines"
	raw, err := codemode.ReadSpecInput(spec, streams.In)
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	var req codemode.GoroutinesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("parse goroutines request: %w", err))
	}
	if os.Getenv(codemode.RPCURLEnv) != "" && os.Getenv(codemode.RPCTokenEnv) != "" {
		resRaw, err := codemode.InvokeBridgeRPC(ctx, http.MethodPost, "/goroutines", req)
		if err != nil {
			return verb.FailRuntime(streams, name, err)
		}
		fmt.Fprintln(streams.Out, strings.TrimSpace(string(resRaw)))
		return verb.ExitOK
	}
	cwd, _ := os.Getwd()
	if strings.TrimSpace(req.Cwd) == "" {
		req.Cwd = cwd
	}
	opts := codemodeOptions()
	hub := codemode.NewHub(codemode.LoadServers(ctx, req.Cwd, nil, opts), nil, toolmcp.ManagerConfig{}, opts)
	defer func() { _ = hub.Close() }()
	if req.Detach && strings.TrimSpace(req.AwaitID) == "" {
		return startDetachedCLIGoroutines(req, hub, streams)
	}
	rep, err := hub.PreviewGoroutines(ctx, req)
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	if jc := verb.WriteJSONExit(streams, rep); jc != verb.ExitOK {
		return jc
	}
	if rep.Status == status.WorkFailed {
		return verb.ExitRuntime
	}
	return verb.ExitOK
}

func startDetachedCLIGoroutines(req codemode.GoroutinesRequest, hub *codemode.Hub, streams verb.IO) int {
	const name = "agents codemode --goroutines"
	id, _, initRes, err := codemode.PrepareDetachedCLI(req, hub)
	if err != nil {
		return verb.FailRuntime(streams, name, err)
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return verb.FailRuntime(streams, name, fmt.Errorf("locate executable: %w", err))
	}
	cmd := exec.Command(exe, "agents", "codemode", "--goroutines-worker", id)
	cmd.Dir = req.Cwd
	cmd.Env = os.Environ()
	proc.PrepareDetached(cmd)
	if err := cmd.Start(); err != nil {
		return verb.FailRuntime(streams, name, fmt.Errorf("start detached worker: %w", err))
	}
	codemode.RecordDetachedWorkerPID(id, cmd.Process.Pid)
	_ = cmd.Process.Release()
	return verb.WriteJSONExit(streams, initRes)
}

func runCodemodeGoroutinesWorker(ctx context.Context, id string, streams verb.IO) int {
	cwd, _ := os.Getwd()
	opts := codemodeOptions()
	hub := codemode.NewHub(codemode.LoadServers(ctx, cwd, nil, opts), nil, toolmcp.ManagerConfig{}, opts)
	defer func() { _ = hub.Close() }()
	if err := codemode.RunDetachedWorker(ctx, id, hub); err != nil {
		return verb.FailRuntime(streams, "agents codemode --goroutines-worker", err)
	}
	return verb.ExitOK
}

type codemodePromptCaller struct{}

func (codemodePromptCaller) Prompt(ctx context.Context, systemPrompt, input string) (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	prompt := input
	if strings.TrimSpace(systemPrompt) != "" {
		prompt = strings.TrimSpace(systemPrompt) + "\n\n" + input
	}
	rf := gateway.ResolveFlags{
		Runner:   string(route.RunnerPi),
		Tier:     string(route.TierFast),
		Batch:    true,
		Task:     prompt,
		Affinity: &gateway.RunnerAffinity{Workdir: cwd, Tools: false},
	}
	plan, err := gateway.PlanOrWiden(ctx, route.AgentClaude, gateway.WithProfileProvider(ctx, rf))
	if err != nil || len(plan.Hops) == 0 {
		return "", fmt.Errorf("no route for prompt task: %s", cmp.Or(plan.Reason, errString(err)))
	}
	reg, closeReg, err := NewDriverRegistry()
	if err != nil {
		return "", err
	}
	defer closeReg()
	res, runErr := RunDispatch(ctx, reg, DispatchRun{Plan: plan, Workdir: cwd, Prompt: prompt, Tools: false})
	if runErr != nil {
		return "", runErr
	}
	if res.Completion.Status != status.DispatchOK {
		return "", fmt.Errorf("prompt failed (%s): %s", res.Completion.Status, res.Completion.Error)
	}
	return res.Completion.Answer, nil
}
