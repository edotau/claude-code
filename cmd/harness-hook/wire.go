package main

import (
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/claims"
	"github.com/edotau/claude-code/internal/hooks/engine"
	"github.com/edotau/claude-code/internal/hooks/filing"
	"github.com/edotau/claude-code/internal/hooks/guide"
	"github.com/edotau/claude-code/internal/hooks/mask"
	"github.com/edotau/claude-code/internal/hooks/remember"
	"github.com/edotau/claude-code/internal/hooks/rewrite"
	"github.com/edotau/claude-code/internal/hooks/spawn"
	"github.com/edotau/claude-code/internal/observe/telemetry"
)

// wireRunner builds the runner with engine defaults and a day-file recorder under the state directory.
func wireRunner(stateDir string) *engine.Runner {
	opts := engine.Options{Telemetry: telemetry.NewRecorder(telemetryPath(stateDir, time.Now()))}
	return engine.NewRunner(opts, defaultHandlers(stateDir)...)
}

// telemetryPath names one JSONL file per UTC day so a single file never grows without bound.
func telemetryPath(stateDir string, now time.Time) string {
	return filepath.Join(stateDir, "telemetry", "telemetry-"+now.UTC().Format("20060102")+".jsonl")
}

// defaultHandlers explicitly registers all seven approved hook modules in run order (no safety gate).
func defaultHandlers(stateDir string) []event.HookHandler {
	return []event.HookHandler{
		rewrite.New(rewrite.Options{StateDir: stateDir}),
		guide.New(guide.Options{StateDir: stateDir}),
		remember.New(remember.Options{StateDir: stateDir}),
		spawn.New(spawn.Options{}),
		filing.New(filing.Options{}),
		claims.New(claims.Options{StateDir: stateDir}),
		mask.New(mask.Options{StateDir: stateDir}),
	}
}
