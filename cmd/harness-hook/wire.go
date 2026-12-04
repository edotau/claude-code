package main

import (
	"path/filepath"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/engine"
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

// defaultHandlers lists hook modules in run order; empty until the root wires the seven modules at fan-in.
func defaultHandlers(stateDir string) []event.HookHandler {
	return []event.HookHandler{}
}
