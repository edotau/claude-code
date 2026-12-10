package agents

import (
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/proc"
)

func normalizeScanGate(raw string) (string, bool) {
	mode, ok := event.ScanGateMode(raw).Normalize()
	if !ok {
		return "", false
	}
	return string(mode), true
}

func withScanGateEnv(env []string, mode string) []string {
	if mode == "" {
		return env
	}
	env = proc.ScrubEnv(env, proc.EnvRules{DropNames: []string{event.ScanGateEnv, event.ScanGateAltEnv}})
	return append(env, event.ScanGateEnv+"="+mode)
}
