package main

import (
	"os"
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/hooks/claims"
	"github.com/edotau/claude-code/internal/hooks/engine"
	"github.com/edotau/claude-code/internal/hooks/guide"
	"github.com/edotau/claude-code/internal/hooks/mask"
	"github.com/edotau/claude-code/internal/hooks/quality"
	"github.com/edotau/claude-code/internal/hooks/remember"
	"github.com/edotau/claude-code/internal/hooks/rewrite"
	"github.com/edotau/claude-code/internal/hooks/scan"
	"github.com/edotau/claude-code/internal/hooks/spawn"
	"github.com/edotau/claude-code/internal/observe/telemetry"
)

// wireRunnerForEvent builds only the handlers registered for ev, avoiding unused init work per invocation.
func wireRunnerForEvent(stateDir, configDir, agent string, ev event.HookEvent) *engine.Runner {
	opts := engine.Options{
		Telemetry: telemetry.NewRecorder(telemetryPath(stateDir, time.Now())),
		Scanner:   scan.New(scan.Options{ConfigDir: configDir, Agent: agent}), // the only place a verdict source is wired
	}
	if ev == "" {
		return engine.NewRunner(opts, defaultHandlers(stateDir)...)
	}
	return engine.NewRunner(opts, handlersForEvent(stateDir, agent, ev)...)
}

// telemetryPath names one JSONL file per UTC day so a single file never grows without bound.
func telemetryPath(stateDir string, now time.Time) string {
	return filepath.Join(stateDir, "telemetry", "telemetry-"+now.UTC().Format("20060102")+".jsonl")
}

// handlersForEvent constructs only the approved hook modules active on ev, preserving registration order.
// Options.Jev on guide, remember, and spawn stays nil by default; opt in via loopback jev.NewClient.
func handlersForEvent(stateDir, agent string, ev event.HookEvent) []event.HookHandler {
	switch ev {
	case event.PreToolUse:
		return preToolHandlers(stateDir, agent)
	case event.PostToolUse:
		return []event.HookHandler{
			remember.New(remember.Options{StateDir: stateDir}),
			quality.New(quality.Options{StateDir: stateDir}),
			claims.New(claims.Options{StateDir: stateDir, Agent: agent}),
			mask.New(mask.Options{StateDir: stateDir}),
		}
	case event.PostToolUseFailure:
		return []event.HookHandler{quality.New(quality.Options{StateDir: stateDir})}
	case event.UserPromptSubmit:
		return []event.HookHandler{
			guide.New(guide.Options{StateDir: stateDir}),
			remember.New(remember.Options{StateDir: stateDir}),
			claims.New(claims.Options{StateDir: stateDir, Agent: agent}),
		}
	case event.SessionStart:
		// A dispatch sets its id in the child's environment; hookd runs inside that child, so it sees it here.
		dispatched := os.Getenv(subagents.DispatchIDEnv) != ""
		return []event.HookHandler{
			remember.New(remember.Options{StateDir: stateDir, Dispatched: dispatched}),
			quality.New(quality.Options{StateDir: stateDir}),
		}
	case event.PreCompact:
		return []event.HookHandler{remember.New(remember.Options{StateDir: stateDir})}
	case event.InstructionsLoaded:
		return []event.HookHandler{guide.New(guide.Options{StateDir: stateDir})}
	case event.SubagentStart:
		return []event.HookHandler{
			guide.New(guide.Options{StateDir: stateDir}),
			remember.New(remember.Options{StateDir: stateDir}),
			spawn.New(spawn.Options{}),
		}
	case event.SubagentStop:
		return []event.HookHandler{spawn.New(spawn.Options{})}
	case event.Stop:
		return []event.HookHandler{
			remember.New(remember.Options{StateDir: stateDir}),
			spawn.New(spawn.Options{}),
			quality.New(quality.Options{StateDir: stateDir}),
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
		remember.New(remember.Options{StateDir: stateDir}),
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
