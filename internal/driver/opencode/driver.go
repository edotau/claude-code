// Package opencode drives the opencode agent: a warm `opencode serve` pool with leased sessions, and `opencode run`.
package opencode

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// knownMajor is the protocol this driver speaks: opencode 2.x, the /api session server and `run --standalone`.
const knownMajor = "2."

// Options tunes the driver; the zero value is usable.
type Options struct {
	PoolSize int // warm `opencode serve` processes; <= 0 means 2
}

// Driver runs opencode on the serve runner (a leased session) or the cli runner (`opencode run`).
type Driver struct {
	bin     string
	pool    *Pool
	mu      sync.Mutex
	version string // cached after the first successful probe
}

var _ subagents.Driver = (*Driver)(nil)

// New returns a driver for the opencode binary at bin; Close stops every server it started.
func New(bin string, opts Options) *Driver {
	return &Driver{bin: bin, pool: NewPool(bin, opts.PoolSize)}
}

// Pool is the driver's lease manager, for a daemon that serves leases to other processes.
func (d *Driver) Pool() *Pool { return d.pool }

// Close stops the warm servers and any cold server still leased.
func (d *Driver) Close() error { return d.pool.Close() }

func (d *Driver) Agent() route.AgentID { return route.AgentOpencode }

func (d *Driver) Runners() []route.Runner { return []route.Runner{route.RunnerServe, route.RunnerCLI} }

// Abilities lists opencode's native rows; neither has passed a live check in this tree.
func (d *Driver) Abilities() []subagents.AbilityRow {
	runners := d.Runners()
	return []subagents.AbilityRow{
		{Ability: subagents.AbilityCodeMode, Runners: runners,
			Switch: subagents.Switch{Kind: subagents.SwitchEnv, Name: "OPENCODE_EXPERIMENTAL_CODE_MODE", Value: "on"}},
		{Ability: subagents.AbilityFanOut, Runners: runners,
			Switch: subagents.Switch{Kind: subagents.SwitchTool, Name: "task", Value: "allow"}},
	}
}

// Version probes `opencode --version` and returns the bare version, such as 2.4.4.
func (d *Driver) Version(ctx context.Context) (string, error) {
	d.mu.Lock()
	cached := d.version
	d.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	res, err := proc.Run(ctx, proc.Spec{Name: d.bin, Args: []string{"--version"}})
	if err != nil {
		return "", fmt.Errorf("opencode --version: %w", err)
	}
	fields := strings.Fields(string(res.Stdout))
	if len(fields) == 0 {
		return "", fmt.Errorf("opencode --version printed nothing")
	}
	v := strings.TrimPrefix(fields[len(fields)-1], "v")
	d.mu.Lock()
	d.version = v
	d.mu.Unlock()
	return v, nil
}

// Start runs spec on its route's runner: serve leases a session, cli starts a standalone run.
func (d *Driver) Start(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	notes := d.versionNotes(ctx)
	env := withAbilityEnv(spec.Env, spec.Abilities)
	switch spec.Route.Runner {
	case route.RunnerServe:
		return startServe(ctx, d.pool, spec, env, notes)
	case route.RunnerCLI:
		return startCLI(ctx, d.bin, spec, env, notes)
	}
	return nil, fmt.Errorf("opencode: runner %q is not one of serve, cli", spec.Route.Runner)
}

// versionNotes reports an unprobed or unknown version on the stream; the run still uses the 2.x protocol.
func (d *Driver) versionNotes(ctx context.Context) []string {
	v, err := d.Version(ctx)
	if err != nil {
		return []string{"opencode version unknown (" + err.Error() + "); running the 2.x protocol"}
	}
	if !strings.HasPrefix(v, knownMajor) {
		return []string{"opencode version " + v + " is not a known protocol (known: 2.x); running the 2.x protocol"}
	}
	return nil
}

// withAbilityEnv appends each applied env switch; other switch kinds need nothing at launch here.
func withAbilityEnv(env []string, plans []subagents.AbilityPlan) []string {
	out := env
	for _, p := range plans {
		if p.Applied && p.Switch != nil && p.Switch.Kind == subagents.SwitchEnv {
			out = append(withoutNames(out, p.Switch.Name), p.Switch.Name+"="+p.Switch.Value)
		}
	}
	return out
}

// selfHolder names this process as a lease's holder, so its exit frees the seat.
func selfHolder() (servers.Holder, error) {
	pid := os.Getpid()
	start, err := proc.StartTime(pid)
	if err != nil {
		return servers.Holder{}, fmt.Errorf("opencode: holder start time: %w", err)
	}
	return servers.Holder{PID: pid, Start: start}, nil
}
