package sdk

import (
	"context"
	"maps"

	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/rtkwrap"
	copilot "github.com/github/copilot-sdk/go"
)

// rtkPreToolUseFor puts a bash call's command in its rtk form, reading CODEMODE from env when set on the dispatch.
func rtkPreToolUseFor(env []string) copilot.PreToolUseHandler {
	ctx := context.Background()
	if len(env) > 0 {
		ctx = proc.WithValues(ctx, proc.ValuesFromEnv(env))
	}
	return func(in copilot.PreToolUseHookInput, _ copilot.HookInvocation) (*copilot.PreToolUseHookOutput, error) {
		args, _ := in.ToolArgs.(map[string]any)
		cmd, _ := args["command"].(string)
		if in.ToolName != "bash" || cmd == "" {
			return &copilot.PreToolUseHookOutput{}, nil
		}
		form := rtkwrap.ForModel(ctx, cmd, in.WorkingDirectory)
		if form == cmd {
			return &copilot.PreToolUseHookOutput{}, nil
		}
		out := maps.Clone(args)
		out["command"] = form
		return &copilot.PreToolUseHookOutput{ModifiedArgs: out}, nil
	}
}
