package main

import (
	"cmp"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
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
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/codegraph"
)

// wireRunnerForEvent builds only the handlers registered for ev, avoiding unused init work per invocation.
func wireRunnerForEvent(stateDir, configDir, agent string, ev event.HookEvent) *engine.Runner {
	opts := engine.Options{
		Telemetry: telemetry.NewRecorder(telemetryPath(stateDir, time.Now())),
		Agent:     agent,
	}
	if ev == "" || ev == event.PreToolUse {
		opts.Scanner = scan.New(scan.Options{ConfigDir: configDir, Agent: agent})
	}
	if agent == "" || agent == "claude" {
		opts.Holder = hold.New(stateDir)
	}
	if ev == "" {
		return engine.NewRunner(opts, defaultHandlers(stateDir)...)
	}
	return engine.NewRunner(opts, handlersForEvent(stateDir, agent, ev)...)
}

// hostAgent names the session the hook process belongs to; an unnamed one is Claude Code.
func hostAgent(agent string) route.AgentID {
	return route.AgentID(cmp.Or(agent, string(route.AgentClaude)))
}

// telemetryPath names one JSONL file per UTC day so a single file never grows without bound.
func telemetryPath(stateDir string, now time.Time) string {
	return filepath.Join(stateDir, "telemetry", "telemetry-"+now.UTC().Format("20060102")+".jsonl")
}

// sessionStartHandlers builds the SessionStart modules; a dispatched child carries its id in the environment.
func sessionStartHandlers(stateDir, agent string) []event.HookHandler {
	dispatched := os.Getenv(subagents.DispatchIDEnv) != ""
	return []event.HookHandler{
		remember.New(remember.Options{StateDir: stateDir, Agent: agent, Dispatched: dispatched}),
		quality.New(quality.Options{StateDir: stateDir, Agent: agent}),
	}
}

// handlersForEvent constructs the hook modules active on ev; guide, remember, and spawn open Jev when opted in.
func handlersForEvent(stateDir, agent string, ev event.HookEvent) []event.HookHandler {
	switch ev {
	case event.PreToolUse:
		return preToolHandlers(stateDir, agent)
	case event.PostToolUse:
		return []event.HookHandler{
			remember.New(remember.Options{StateDir: stateDir, Agent: agent}),
			quality.New(quality.Options{StateDir: stateDir, Agent: agent}),
			claims.New(claims.Options{StateDir: stateDir, Agent: agent}),
			mask.New(mask.Options{StateDir: stateDir}),
		}
	case event.PostToolUseFailure:
		return []event.HookHandler{quality.New(quality.Options{StateDir: stateDir, Agent: agent})}
	case event.UserPromptSubmit:
		return []event.HookHandler{
			guide.New(guide.Options{StateDir: stateDir, Host: hostAgent(agent)}),
			remember.New(remember.Options{StateDir: stateDir, Agent: agent, DetachScreen: detachRemember}),
			claims.New(claims.Options{StateDir: stateDir, Agent: agent}),
		}
	case event.SessionStart:
		return sessionStartHandlers(stateDir, agent)
	case event.PreCompact:
		return []event.HookHandler{remember.New(remember.Options{StateDir: stateDir, Agent: agent, DetachCapture: detachRemember})}
	case event.InstructionsLoaded:
		return []event.HookHandler{guide.New(guide.Options{StateDir: stateDir})}
	case event.SubagentStart:
		return []event.HookHandler{
			guide.New(guide.Options{StateDir: stateDir, Host: hostAgent(agent)}),
			remember.New(remember.Options{StateDir: stateDir, Agent: agent}),
			spawn.New(spawn.Options{}),
		}
	case event.SubagentStop:
		return []event.HookHandler{spawn.New(spawn.Options{})}
	case event.SessionEnd:
		return []event.HookHandler{remember.New(remember.Options{StateDir: stateDir, Agent: agent}), spawn.New(spawn.Options{})}
	case event.Stop:
		return []event.HookHandler{
			remember.New(remember.Options{StateDir: stateDir, Agent: agent, Resolver: codegraph.NewService(stateDir), DetachCapture: detachRemember}),
			spawn.New(spawn.Options{}),
			quality.New(quality.Options{StateDir: stateDir, Agent: agent}),
			mask.New(mask.Options{StateDir: stateDir}),
		}
	default:
		return nil
	}
}

func preToolHandlers(stateDir, agent string) []event.HookHandler {
	if agent == "gemini" {
		return []event.HookHandler{claims.New(claims.Options{StateDir: stateDir, Agent: agent})}
	}
	return []event.HookHandler{
		rewrite.New(rewrite.Options{StateDir: stateDir}),
		guide.New(guide.Options{StateDir: stateDir}),
		remember.New(remember.Options{StateDir: stateDir, Agent: agent}),
		claims.New(claims.Options{StateDir: stateDir, Agent: agent}),
	}
}

// defaultHandlers explicitly registers all seven approved hook modules in run order (no safety gate).
func defaultHandlers(stateDir string) []event.HookHandler {
	return []event.HookHandler{
		rewrite.New(rewrite.Options{StateDir: stateDir}),
		guide.New(guide.Options{StateDir: stateDir}),
		remember.New(remember.Options{StateDir: stateDir}),
		spawn.New(spawn.Options{}),
		quality.New(quality.Options{StateDir: stateDir}),
		claims.New(claims.Options{StateDir: stateDir}),
		mask.New(mask.Options{StateDir: stateDir}),
	}
}

// detachedFlag marks the child that finishes remember's Jev work after the hook replied: turn capture, prompt screen.
const detachedFlag = "--detached"

// detachRemember re-runs this binary for the Jev step alone, its payload in an unlinked temp file on stdin.
func detachRemember(in event.HookInput) error {
	exe, err := os.Executable()
	if err != nil {
		return err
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
	cmd := exec.Command(exe, string(in.Event), detachedFlag)
	cmd.Stdin = payload
	proc.PrepareDetached(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// runDetachedRemember is the child side of detachRemember: a prompt payload is screened, any other is captured.
func runDetachedRemember(eventName string, stdin io.Reader, stderr io.Writer) {
	raw, err := io.ReadAll(stdin)
	if err != nil {
		warn(stderr, "read stdin: %v", err)
		return
	}
	in, err := engine.ParseInput(eventName, raw)
	if err != nil {
		warn(stderr, "%v", err)
		return
	}
	opts := remember.Options{StateDir: paths.StateDir()}
	if in.Event == event.UserPromptSubmit {
		if _, err := remember.ScreenDetached(context.Background(), opts, in); err != nil {
			warn(stderr, "screen: %v", err)
		}
		return
	}
	if _, err := remember.CaptureDetached(context.Background(), opts, in); err != nil {
		warn(stderr, "capture: %v", err)
	}
}
