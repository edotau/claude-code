package agents

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/dispatch/codemode"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/hooks/engine"
	"github.com/edotau/claude-code/internal/hooks/mask"
	"github.com/edotau/claude-code/internal/hooks/rewrite"
	"github.com/edotau/claude-code/internal/hooks/scan"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/paths"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
)

var errPiNoClassify = errors.New("jev: no classify verdict")

// newPiIPCHandlers wires in-process hooks, codemode tools, and fail-open Jev classification for Pi drivers.
func newPiIPCHandlers(hookBin string) (pi.IPCHandlers, func()) {
	hub := codemode.NewHub(nil, nil, toolmcp.ManagerConfig{}, codemode.Options{})
	fallback := pi.DefaultToolFunc(hookBin)
	runner := engine.NewRunner(
		engine.Options{Scanner: scan.New(scan.Options{ConfigDir: paths.ConfigDir(), Agent: "pi"})},
		rewrite.New(rewrite.Options{StateDir: paths.StateDir(), ConfigDir: paths.ConfigDir()}),
		mask.New(mask.Options{StateDir: paths.StateDir()}),
	)
	jevClient, _ := jev.NewClient("", 0)
	h := pi.IPCHandlers{
		Hook: func(ctx context.Context, args pi.IPCHookArgs) (map[string]any, error) {
			return runPiHook(ctx, runner, args)
		},
		Tool: func(ctx context.Context, args pi.IPCToolArgs) (pi.IPCToolResult, error) {
			return runPiTool(ctx, hub, fallback, args)
		},
		Classify: func(ctx context.Context, args pi.IPCClassifyArgs) (jev.Answer, error) {
			return runPiClassify(ctx, jevClient, args)
		},
	}
	return h, func() { _ = hub.Close() }
}

func runPiHook(ctx context.Context, runner *engine.Runner, args pi.IPCHookArgs) (map[string]any, error) {
	payload := args.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	in, err := engine.ParseInput(args.Event, payload)
	if err != nil {
		return map[string]any{}, nil
	}
	doc, err := engine.RenderFor("pi", runner.Run(ctx, in))
	if err != nil || len(doc) == 0 {
		return map[string]any{}, nil
	}
	out := map[string]any{}
	if json.Unmarshal(doc, &out) != nil {
		return map[string]any{}, nil
	}
	return out, nil
}

func runPiTool(
	ctx context.Context, hub *codemode.Hub, fallback func(context.Context, pi.IPCToolArgs) (pi.IPCToolResult, error),
	args pi.IPCToolArgs,
) (pi.IPCToolResult, error) {
	switch args.Name {
	case "run_script":
		var req codemode.ScriptRequest
		if err := json.Unmarshal(args.Input, &req); err != nil {
			return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
		}
		if req.Cwd == "" {
			req.Cwd = args.Cwd
		}
		res, err := codemode.ExecScript(ctx, req)
		return marshalPiToolJSON(res, err, res.ExitCode != 0)
	case "run_goroutines":
		var req codemode.GoroutinesRequest
		if err := json.Unmarshal(args.Input, &req); err != nil {
			return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
		}
		if req.Cwd == "" {
			req.Cwd = args.Cwd
		}
		res, err := hub.PreviewGoroutines(ctx, req)
		if err != nil {
			return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
		}
		return pi.IPCToolResult{Text: codemode.FormatGoroutines(res), IsError: res.Status == status.WorkFailed}, nil
	default:
		if fallback != nil {
			return fallback(ctx, args)
		}
		return pi.IPCToolResult{Text: "unsupported tool: " + args.Name, IsError: true}, nil
	}
}

func marshalPiToolJSON(v any, err error, failed bool) (pi.IPCToolResult, error) {
	if err != nil {
		return pi.IPCToolResult{Text: err.Error(), IsError: true}, nil
	}
	raw, merr := json.Marshal(v)
	if merr != nil {
		return pi.IPCToolResult{Text: merr.Error(), IsError: true}, nil
	}
	return pi.IPCToolResult{Text: string(raw), IsError: failed}, nil
}

func runPiClassify(ctx context.Context, client *jev.Client, args pi.IPCClassifyArgs) (jev.Answer, error) {
	if client == nil {
		return jev.Answer{}, errPiNoClassify
	}
	resp, err := client.Ask(ctx, jev.Request{
		State: args.Text, Questions: map[string]jev.Question{"classify": jev.Noul(args.System, nil)},
	})
	if err != nil {
		return jev.Answer{}, err
	}
	ans, ok := resp.Answers["classify"]
	if !ok {
		return jev.Answer{}, errPiNoClassify
	}
	return ans, nil
}
