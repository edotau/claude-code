package agents

import (
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// newPiIPCHandlers wires full in-process hooks, codemode tools, and fail-open Jev classification for Pi drivers.
func newPiIPCHandlers(hookBin string) (pi.IPCHandlers, func()) {
	return gateway.NewIPCHandlers(paths.StateDir(), paths.ConfigDir(), hookBin, "")
}
