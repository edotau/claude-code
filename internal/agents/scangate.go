package agents

import (
	"os"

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

// readOnlyInherited reports this process runs under a read-only dispatch, so any dispatch it starts stays read-only.
func readOnlyInherited() bool {
	return os.Getenv(event.ReadOnlyEnv) == "1"
}

// withReadOnlyEnv marks a read-only dispatch's environment so the scan gate in its hook calls refuses writes.
func withReadOnlyEnv(env []string, readOnly bool) []string {
	env = proc.ScrubEnv(env, proc.EnvRules{DropNames: []string{event.ReadOnlyEnv}})
	if !readOnly {
		return env
	}
	return append(env, event.ReadOnlyEnv+"=1")
}

func withScanGateEnv(env []string, mode string) []string {
	if mode == "" {
		return env
	}
	env = proc.ScrubEnv(env, proc.EnvRules{DropNames: []string{event.ScanGateEnv, event.ScanGateAltEnv}})
	return append(env, event.ScanGateEnv+"="+mode)
}
