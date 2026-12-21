package gateway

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
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/dispatch/codemode"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	graphserve "github.com/edotau/claude-code/internal/tools/codegraph/serve"
	"github.com/edotau/claude-code/internal/tools/ctxstore"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
)

var errIPCNoVerdict = errors.New("jev: no classify verdict")

// IPCSockPath is the proxy daemon's unified Unix socket for in-process hooks, harness tools, and Jev classification.
func IPCSockPath() string { return filepath.Join(paths.StateDir(), "ipc.sock") }

// StartDaemonIPC builds the shared IPC handlers and serves them on <stateDir>/ipc.sock alongside the warm pools.
func StartDaemonIPC(stateDir, configDir, hookBin, jevEndpoint string) (pi.IPCHandlers, *pi.IPCMux, func()) {
	handlers, closeHandlers := NewIPCHandlers(stateDir, configDir, hookBin, jevEndpoint)
	if strings.TrimSpace(stateDir) == "" {
		return handlers, nil, closeHandlers
	}
	sock := filepath.Join(stateDir, "ipc.sock")
	mux, err := pi.NewIPCMux(sock, 16, handlers)
	if err != nil {
		logx.Default().Component("daemon.ipc").Warn("ipc socket unavailable", "path", sock, "err", err)
		return handlers, nil, closeHandlers
	}
	if err := mux.Start(context.Background()); err != nil {
		_ = mux.Close()
		logx.Default().Component("daemon.ipc").Warn("ipc socket start failed", "path", sock, "err", err)
		return handlers, nil, closeHandlers
	}
	return handlers, mux, func() { _ = mux.Close(); closeHandlers() }
}

// NewIPCHandlers wires full in-process hooks, zero-fork harness tools, and fail-open Jev classification.
func NewIPCHandlers(stateDir, configDir, hookBin, jevEndpoint string) (pi.IPCHandlers, func()) {
	stateDir = cmp.Or(strings.TrimSpace(stateDir), paths.StateDir())
	configDir = cmp.Or(strings.TrimSpace(configDir), paths.ConfigDir())
	hookBin = cmp.Or(strings.TrimSpace(hookBin), PiHookBin())
	hub := codemode.NewHub(nil, nil, toolmcp.ManagerConfig{}, codemode.Options{})
	fallback := pi.DefaultToolFunc(hookBin)
	hooks := newIPCHookEnv(stateDir, configDir, hookBin)
	jevClient := openIPCJev(jevEndpoint)
	h := pi.IPCHandlers{
		Hook: func(ctx context.Context, args pi.IPCHookArgs) (map[string]any, error) {
			return hooks.runHook(ctx, args)
		},
		HookRaw: func(ctx context.Context, args pi.IPCHookArgs) (pi.IPCHookRawResult, error) {
			return hooks.runHookRaw(ctx, args)
		},
		Tool: func(ctx context.Context, args pi.IPCToolArgs) (pi.IPCToolResult, error) {
			return runIPCTool(ctx, stateDir, hub, fallback, args)
		},
		Classify: func(ctx context.Context, args pi.IPCClassifyArgs) (jev.Answer, error) {
			return runIPCClassify(ctx, jevClient, args)
		},
	}
	return h, func() { _ = hub.Close() }
}

func openIPCJev(endpoint string) *jev.Client {
	client, err := jev.NewClient(endpoint, 0)
	if err != nil {
		client, _ = jev.NewClient("", 0)
	}
	return client
}

func runIPCClassify(ctx context.Context, client *jev.Client, args pi.IPCClassifyArgs) (jev.Answer, error) {
	if client == nil {
		return jev.Answer{}, errIPCNoVerdict
	}
	resp, err := client.Ask(ctx, jev.Request{
		State: args.Text, Questions: map[string]jev.Question{"classify": jev.Noul(args.System, nil)},
	})
	if err != nil {
		return jev.Answer{}, err
	}
	ans, ok := resp.Answers["classify"]
	if !ok {
		return jev.Answer{}, errIPCNoVerdict
	}
	return ans, nil
}

func runIPCTool(
	ctx context.Context, stateDir string, hub *codemode.Hub,
	fallback func(context.Context, pi.IPCToolArgs) (pi.IPCToolResult, error), args pi.IPCToolArgs,
) (pi.IPCToolResult, error) {
	switch args.Name {
	case "run_script":
		return runIPCScript(ctx, args)
	case "run_goroutines":
		return runIPCGoroutines(ctx, hub, args)
	case "glob":
		return runIPCGlob(ctx, hub, args)
	case "graph_slice":
		return runIPCSlice(ctx, hub, args)
	case "ctx_search":
		return runIPCCtxSearch(ctx, stateDir, fallback, args)
	default:
		if fallback != nil {
			return fallback(ctx, args)
		}
		return pi.IPCToolResult{Text: "unsupported tool: " + args.Name, IsError: true}, nil
	}
}

func runIPCScript(ctx context.Context, args pi.IPCToolArgs) (pi.IPCToolResult, error) {
	var req codemode.ScriptRequest
	if err := json.Unmarshal(args.Input, &req); err != nil {
		return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
	}
	req.Cwd = cmp.Or(req.Cwd, args.Cwd)
	res, err := codemode.ExecScript(ctx, req)
	if err != nil {
		return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
	}
	raw, merr := json.Marshal(res)
	if merr != nil {
		return pi.IPCToolResult{Text: merr.Error(), IsError: true}, nil
	}
	return pi.IPCToolResult{Text: string(raw), IsError: res.ExitCode != 0}, nil
}

func runIPCGoroutines(ctx context.Context, hub *codemode.Hub, args pi.IPCToolArgs) (pi.IPCToolResult, error) {
	var req codemode.GoroutinesRequest
	if err := json.Unmarshal(args.Input, &req); err != nil {
		return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
	}
	req.Cwd = cmp.Or(req.Cwd, args.Cwd)
	res, err := hub.PreviewGoroutines(ctx, req)
	if err != nil {
		return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
	}
	return pi.IPCToolResult{Text: codemode.FormatGoroutines(res), IsError: res.Status == status.WorkFailed}, nil
}

func runIPCGlob(ctx context.Context, hub *codemode.Hub, args pi.IPCToolArgs) (pi.IPCToolResult, error) {
	var in codemode.GoroutineGlobSpec
	if len(args.Input) > 0 && json.Unmarshal(args.Input, &in) != nil {
		return pi.IPCToolResult{Text: "glob: invalid input", IsError: true}, nil
	}
	in.Pattern = cmp.Or(strings.TrimSpace(in.Pattern), "*")
	limit := in.Limit
	if limit <= 0 {
		limit = 200
	}
	in.Limit = min(limit, 1000) + 1
	res, err := hub.ExecGoroutines(ctx, codemode.GoroutinesRequest{
		Cwd: args.Cwd, Tasks: []codemode.GoroutinesTaskSpec{{Key: "g", ReadOnly: true, Glob: &in}},
	})
	if err != nil || res.Status == status.WorkFailed {
		return pi.IPCToolResult{Text: ipcTaskErr(res, err), IsError: true}, nil
	}
	out, _ := res.Outputs["g"].(map[string]any)
	files, _ := out["files"].([]string)
	if len(files) == 0 {
		return pi.IPCToolResult{Text: "no matches"}, nil
	}
	capN := in.Limit - 1
	if len(files) > capN {
		shown := append(append([]string(nil), files[:capN]...), fmt.Sprintf("[truncated: showing %d+ matches]", capN))
		return pi.IPCToolResult{Text: strings.Join(shown, "\n")}, nil
	}
	return pi.IPCToolResult{Text: strings.Join(files, "\n")}, nil
}

func runIPCSlice(ctx context.Context, hub *codemode.Hub, args pi.IPCToolArgs) (pi.IPCToolResult, error) {
	if len(args.Input) == 0 {
		return pi.IPCToolResult{Text: "graph_slice: provide targets or grep", IsError: true}, nil
	}
	envelope, err := json.Marshal(struct {
		Cwd   string `json:"cwd,omitempty"`
		Tasks []struct {
			Key      string          `json:"key"`
			ReadOnly bool            `json:"read_only"`
			Slice    json.RawMessage `json:"slice"`
		} `json:"tasks"`
	}{Cwd: args.Cwd, Tasks: []struct {
		Key      string          `json:"key"`
		ReadOnly bool            `json:"read_only"`
		Slice    json.RawMessage `json:"slice"`
	}{{Key: "s", ReadOnly: true, Slice: args.Input}}})
	if err != nil {
		return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
	}
	var req codemode.GoroutinesRequest
	if err := json.Unmarshal(envelope, &req); err != nil {
		return pi.IPCToolResult{Text: "graph_slice: " + err.Error(), IsError: true}, nil
	}
	res, err := hub.ExecGoroutines(ctx, req)
	if err != nil || res.Status == status.WorkFailed {
		return pi.IPCToolResult{Text: ipcTaskErr(res, err), IsError: true}, nil
	}
	gr, ok := res.Outputs["s"].(graph.Result)
	if !ok {
		return pi.IPCToolResult{Text: "graph_slice: unexpected output", IsError: true}, nil
	}
	return pi.IPCToolResult{Text: graphserve.Format(gr)}, nil
}

type ipcCtxSearchInput struct {
	Queries []string `json:"queries"`
	Query   string   `json:"query"`
	Paths   []string `json:"paths"`
	Path    string   `json:"path"`
	Depth   *int     `json:"depth"`
	Scope   string   `json:"scope"`
	Limit   int      `json:"limit"`
	Offset  int      `json:"offset"`
	Reverse bool     `json:"reverse"`
	Delta   bool     `json:"delta"`
}

func runIPCCtxSearch(
	ctx context.Context, stateDir string, fallback func(context.Context, pi.IPCToolArgs) (pi.IPCToolResult, error),
	args pi.IPCToolArgs,
) (pi.IPCToolResult, error) {
	var in ipcCtxSearchInput
	if len(args.Input) > 0 && json.Unmarshal(args.Input, &in) != nil {
		return pi.IPCToolResult{Text: "ctx_search: invalid input", IsError: true}, nil
	}
	queries := compactStrings(append(in.Queries, in.Query))
	if len(queries) == 0 {
		return pi.IPCToolResult{Text: "ctx_search: provide queries or query", IsError: true}, nil
	}
	targets := compactStrings(append(in.Paths, in.Path))
	for _, p := range targets {
		if strings.HasPrefix(p, "http://") || strings.HasPrefix(p, "https://") {
			if fallback != nil {
				return fallback(ctx, args)
			}
		}
	}
	wd := cmp.Or(strings.TrimSpace(args.Cwd), ".")
	st, err := ctxstore.Open(ctx, ctxstore.Options{StateDir: stateDir, Workdir: wd})
	if err != nil {
		return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
	}
	defer func() { _ = st.Close() }()
	limit := in.Limit
	if limit <= 0 {
		limit = 5
	}
	req := memo.CtxSearchRequest{
		Schema: memo.CtxSchema, Queries: queries, Paths: targets, Depth: in.Depth,
		Scope: memo.CtxScope(strings.TrimSpace(in.Scope)), SessionID: strings.TrimSpace(args.SessionID),
		Worktree: wd, Limit: limit, Offset: max(0, in.Offset), Reverse: in.Reverse,
	}
	search := st.Search
	if in.Delta && req.SessionID != "" {
		search = st.SearchDelta
	}
	res, err := search(ctx, req)
	if err != nil {
		return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
	}
	return pi.IPCToolResult{Text: ctxstore.FormatSearch(res)}, nil
}

func compactStrings(list []string) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func ipcTaskErr(res codemode.GoroutinesResult, err error) string {
	if err != nil {
		return err.Error()
	}
	if res.Error != "" {
		return res.Error
	}
	for _, t := range res.Tasks {
		if t.Error != "" {
			return t.Error
		}
	}
	return "task failed"
}

func detachIPCRemember(hookBin string, in event.HookInput) error {
	if hookBin == "" {
		return errors.New("hook binary unavailable")
	}
	payload, err := os.CreateTemp("", "hookd-capture-*.json")
	if err != nil {
		return err
	}
	defer func() {
		_ = payload.Close()
		_ = os.Remove(payload.Name())
	}()
	if _, err := payload.Write(in.Raw); err != nil {
		return err
	}
	if _, err := payload.Seek(0, io.SeekStart); err != nil {
		return err
	}
	cmd := exec.Command(hookBin, string(in.Event), "--detached")
	cmd.Stdin = payload
	proc.PrepareDetached(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
