package agents

import (
	"context"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/driver/claude"
	"github.com/edotau/claude-code/internal/driver/codex"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/driver/pi"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// DriverRegistry aliases drivers.Registry so cli callers can pass it without duplicating driver wiring.
type DriverRegistry = drivers.Registry

// NewDriverRegistry wires every driver explicitly; the closer stops the opencode pool.
func NewDriverRegistry() (*drivers.Registry, func(), error) {
	oc := opencode.New(gateway.VendorBin("opencode"), opencode.Options{
		Provider: gateway.OpencodeProvider,
		Leases:   gateway.DaemonLeaseClient(context.Background()),
	})
	list := []subagents.Driver{
		claude.New(gateway.VendorBin("claude")),
		codex.New(gateway.VendorBin("codex")),
		copilot.NewDriver(gateway.VendorBin("copilot")),
		gemini.New(gateway.VendorBin(launch.VendorBin(route.AgentGemini))),
		oc,
	}
	piBin := gateway.VendorBin(gateway.PiBinName)
	piPool := gateway.DaemonPiPoolRun(context.Background())
	piSteer := gateway.DaemonPiPoolSteer(context.Background())
	piIPC, closeIPC := newPiIPCHandlers(gateway.PiHookBin())
	closeReg := func() {
		closeIPC()
		_ = oc.Close()
	}
	piFacts := gateway.ColdPiFacts()
	for _, agent := range []route.AgentID{
		route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode,
	} {
		d, err := pi.New(agent, piBin, pi.Options{KeyEnv: launch.DispatchTokenEnv, PoolRun: piPool, PoolSteer: piSteer,
			IPC: piIPC, Facts: piFacts, SessionDir: gateway.PiSessionDir(), Instructions: gateway.PiInstructionFiles(),
			HookBin: gateway.PiHookBin()})
		if err != nil {
			closeReg()
			return nil, nil, err
		}
		list = append(list, d, dispatchexec.NewHTTP(agent, "", dispatchexec.WithTokenEnv(launch.DispatchTokenEnv)))
	}
	reg, err := drivers.New(list...)
	if err != nil {
		closeReg()
		return nil, nil, err
	}
	return reg, closeReg, nil
}

// newPiIPCHandlers wires full in-process hooks, codemode tools, and fail-open Jev classification for Pi drivers.
func newPiIPCHandlers(hookBin string) (pi.IPCHandlers, func()) {
	return gateway.NewIPCHandlers(paths.StateDir(), paths.ConfigDir(), hookBin, "")
}
