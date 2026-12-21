package gateway

import (
	"cmp"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/dispatch/coord"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/hooks/claims"
	"github.com/edotau/claude-code/internal/hooks/engine"
	"github.com/edotau/claude-code/internal/hooks/guide"
	"github.com/edotau/claude-code/internal/hooks/hold"
	"github.com/edotau/claude-code/internal/hooks/mask"
	"github.com/edotau/claude-code/internal/hooks/quality"
	"github.com/edotau/claude-code/internal/hooks/remember"
	"github.com/edotau/claude-code/internal/hooks/rewrite"
	"github.com/edotau/claude-code/internal/hooks/scan"
	"github.com/edotau/claude-code/internal/hooks/spawn"
	"github.com/edotau/claude-code/internal/observe/telemetry"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/tools/codegraph"
)

type ipcHookEnv struct {
	stateDir  string
	configDir string
	hookBin   string
	store     *coord.Store
	scrubber  *redact.Scrubber
	resolver  *codegraph.Service
}

func newIPCHookEnv(stateDir, configDir, hookBin string) *ipcHookEnv {
	return &ipcHookEnv{
		stateDir:  stateDir,
		configDir: configDir,
		hookBin:   hookBin,
		store:     coord.NewStore(stateDir),
		scrubber:  redact.NewScrubber(),
		resolver:  codegraph.NewService(stateDir),
	}
}

func (e *ipcHookEnv) runHook(ctx context.Context, args pi.IPCHookArgs) (map[string]any, error) {
	if args.Agent == "" {
		args.Agent = "pi"
	}
	res, err := e.runHookRaw(ctx, args)
	if err != nil || len(strings.TrimSpace(res.Raw)) == 0 {
		return map[string]any{}, nil
	}
	out := map[string]any{}
	if json.Unmarshal([]byte(res.Raw), &out) != nil {
		return map[string]any{}, nil
	}
	return out, nil
}

func (e *ipcHookEnv) runHookRaw(ctx context.Context, args pi.IPCHookArgs) (pi.IPCHookRawResult, error) {
	payload := args.Payload
	if len(payload) == 0 {
		payload = json.RawMessage("{}")
	}
	in, parseErr := engine.ParseInput(args.Event, payload)
	var warnings []string
	if parseErr != nil {
		warnings = append(warnings, parseErr.Error())
	}
	if strings.EqualFold(args.Event, "PreInvocation") && in.InvocationNum != nil && *in.InvocationNum > 0 {
		return e.runFollowupInbox(ctx, args.Agent, args.Event, args.OwnerPID, in, warnings), nil
	}
	res := e.runnerFor(args.Agent, in.Event, args.OwnerPID).Run(ctx, in)
	warnings = append(warnings, res.Warnings...)
	for _, r := range res.Runs {
		if r.Error != "" {
			warnings = append(warnings, "hook "+r.Module+": "+r.Error)
		}
	}
	doc, err := engine.RenderFor(args.Agent, res)
	if err != nil {
		warnings = append(warnings, err.Error())
		doc = ipcEmptyFor(args.Agent, args.Event)
	}
	return pi.IPCHookRawResult{Raw: string(doc), Warnings: warnings}, nil
}

func (e *ipcHookEnv) runFollowupInbox(
	ctx context.Context, agent, eventName string, ownerPID int, in event.HookInput, warnings []string,
) pi.IPCHookRawResult {
	h := claims.New(claims.Options{StateDir: e.stateDir, Store: e.store, OwnerPID: ownerPID, Agent: agent})
	dec, err := h.Handle(ctx, in)
	if err != nil || dec.AdditionalContext == "" {
		return pi.IPCHookRawResult{Raw: string(ipcEmptyFor(agent, eventName)), Warnings: warnings}
	}
	doc, err := engine.RenderFor(agent, engine.Result{Event: in.Event, AdditionalContext: dec.AdditionalContext})
	if err != nil {
		warnings = append(warnings, err.Error())
		doc = ipcEmptyFor(agent, eventName)
	}
	return pi.IPCHookRawResult{Raw: string(doc), Warnings: warnings}
}

func (e *ipcHookEnv) runnerFor(agent string, ev event.HookEvent, ownerPID int) *engine.Runner {
	tel := filepath.Join(e.stateDir, "telemetry", "telemetry-"+time.Now().UTC().Format("20060102")+".jsonl")
	opts := engine.Options{Telemetry: telemetry.NewRecorder(tel), Agent: agent}
	if ev == "" || ev == event.PreToolUse {
		opts.Scanner = scan.New(scan.Options{ConfigDir: e.configDir, Agent: agent})
	}
	if agent == "" || agent == "claude" {
		opts.Holder = hold.New(e.stateDir)
	}
	return engine.NewRunner(opts, e.handlersFor(agent, ev, ownerPID)...)
}

func (e *ipcHookEnv) handlersFor(agent string, ev event.HookEvent, ownerPID int) []event.HookHandler {
	detach := func(in event.HookInput) error { return detachIPCRemember(e.hookBin, in) }
	cl := func() event.HookHandler {
		return claims.New(claims.Options{StateDir: e.stateDir, Store: e.store, OwnerPID: ownerPID, Agent: agent})
	}
	mk := func() event.HookHandler { return mask.New(mask.Options{StateDir: e.stateDir, Scrubber: e.scrubber}) }
	switch ev {
	case event.PreToolUse:
		if agent == "gemini" {
			return []event.HookHandler{cl()}
		}
		return []event.HookHandler{
			rewrite.New(rewrite.Options{StateDir: e.stateDir, ConfigDir: e.configDir}),
			guide.New(guide.Options{StateDir: e.stateDir}),
			remember.New(remember.Options{StateDir: e.stateDir, Agent: agent}),
			cl(),
		}
	case event.PostToolUse:
		return []event.HookHandler{
			remember.New(remember.Options{StateDir: e.stateDir, Agent: agent}),
			quality.New(quality.Options{StateDir: e.stateDir, Agent: agent}),
			cl(),
			mk(),
		}
	case event.PostToolUseFailure:
		return []event.HookHandler{quality.New(quality.Options{StateDir: e.stateDir, Agent: agent})}
	case event.UserPromptSubmit:
		return []event.HookHandler{
			guide.New(guide.Options{StateDir: e.stateDir}),
			remember.New(remember.Options{StateDir: e.stateDir, Agent: agent, DetachScreen: detach}),
			cl(),
		}
	default:
		return e.lifecycleHandlers(agent, ev, detach, mk)
	}
}

func (e *ipcHookEnv) lifecycleHandlers(
	agent string, ev event.HookEvent, detach func(event.HookInput) error, mk func() event.HookHandler,
) []event.HookHandler {
	switch ev {
	case event.SessionStart:
		return []event.HookHandler{
			remember.New(remember.Options{StateDir: e.stateDir, Agent: agent}),
			quality.New(quality.Options{StateDir: e.stateDir, Agent: agent}),
		}
	case event.PreCompact:
		return []event.HookHandler{remember.New(remember.Options{StateDir: e.stateDir, Agent: agent, DetachCapture: detach})}
	case event.InstructionsLoaded:
		return []event.HookHandler{guide.New(guide.Options{StateDir: e.stateDir})}
	case event.SubagentStart:
		return []event.HookHandler{
			guide.New(guide.Options{StateDir: e.stateDir}),
			remember.New(remember.Options{StateDir: e.stateDir, Agent: agent}),
			spawn.New(spawn.Options{}),
		}
	case event.SubagentStop:
		return []event.HookHandler{spawn.New(spawn.Options{})}
	case event.SessionEnd:
		return []event.HookHandler{remember.New(remember.Options{StateDir: e.stateDir, Agent: agent}), spawn.New(spawn.Options{})}
	case event.Stop:
		return []event.HookHandler{
			remember.New(remember.Options{StateDir: e.stateDir, Agent: agent, Resolver: e.resolver, DetachCapture: detach}),
			spawn.New(spawn.Options{}),
			quality.New(quality.Options{StateDir: e.stateDir, Agent: agent}),
			mk(),
		}
	default:
		return nil
	}
}

func ipcEmptyFor(agent, eventName string) []byte {
	agent = cmp.Or(agent, "")
	if agent == "gemini" && eventName != string(event.PostToolUse) {
		return nil
	}
	if agent == "copilot" {
		return nil
	}
	return []byte("{}\n")
}
