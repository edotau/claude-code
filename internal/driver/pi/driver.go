// Package pi runs a route through the Pi coding agent over RPC; Pi is a runner, so Agent reports the agent it runs.
package pi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Options tune one driver; every field may be empty.
type Options struct {
	CodeModeExt  string
	HealthWait   time.Duration
	KeyEnv       string
	RunRoot      string
	SessionDir   string
	PoolRun      PoolRunFunc
	PoolSteer    PoolSteerFunc
	IPC          IPCHandlers
	Facts        func(route.ModelID) PoolModelFacts
	Instructions []string
	HookBin      string
}

// hookBin omits hooks when tools are off.
func (d *Driver) hookBin(spec subagents.LaunchSpec) string {
	if !spec.Tools {
		return ""
	}
	return d.opts.HookBin
}

// Driver launches Pi for one agent.
type Driver struct {
	agent route.AgentID
	bin   string
	opts  Options
}

var _ subagents.Driver = (*Driver)(nil)

// New builds a driver for agent that runs the Pi binary at bin.
func New(agent route.AgentID, bin string, opts Options) (*Driver, error) {
	if !agent.Valid() {
		return nil, fmt.Errorf("pi: %q is not an agent", agent)
	}
	if bin == "" {
		return nil, errors.New("pi: no binary path")
	}
	return &Driver{agent: agent, bin: bin, opts: opts}, nil
}

// Agent reports the agent Pi runs for, never pi.
func (d *Driver) Agent() route.AgentID { return d.agent }

// Runners reports the one runner this driver is.
func (d *Driver) Runners() []route.Runner { return []route.Runner{route.RunnerPi} }

// Abilities is empty: Pi is the runner of the harness's code-mode implementation, with no native feature.
func (d *Driver) Abilities() []subagents.AbilityRow { return nil }

// Version returns the first trimmed version line from stdout or, for some builds, stderr.
func (d *Driver) Version(ctx context.Context) (string, error) {
	res, err := proc.Run(ctx, proc.Spec{Name: d.bin, Args: []string{"--version"}, Env: append(os.Environ(), "PI_OFFLINE=1")})
	if err != nil {
		return "", fmt.Errorf("pi version: %w", err)
	}
	out := strings.TrimSpace(string(res.Stdout))
	if out == "" {
		out = strings.TrimSpace(string(res.Stderr))
	}
	line, _, _ := strings.Cut(out, "\n")
	return line, nil
}

// Start prepares and launches Pi; setup faults return errors and run faults arrive in the Completion.
func (d *Driver) Start(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	if canUsePool(d, spec) {
		return startPooled(ctx, spec, d.opts.PoolRun, d.opts.PoolSteer, resolveAbilities(spec.Abilities, d.opts.CodeModeExt)), nil
	}
	keyEnv := keyEnvName(d.opts.KeyEnv, spec.Env)
	var facts PoolModelFacts
	if d.opts.Facts != nil {
		facts = d.opts.Facts(spec.Route.Model)
	}
	models, err := modelsJSON(spec.Route, keyEnv, facts)
	if err != nil {
		return nil, err
	}
	if err := waitHealthy(ctx, spec.Route.Endpoint, d.opts.HealthWait); err != nil {
		return d.failed(spec, status.ErrTransient, err.Error()), nil
	}
	dir, ext, err := d.prepareRunDir(&spec, models)
	if err != nil {
		return nil, err
	}
	if spec.SessionID == "" && d.opts.SessionDir != "" {
		if spec.SessionID, err = newSessionID(); err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
	}
	cmd := exec.Command(d.bin, d.buildArgv(spec, ext)...)
	cmd.Dir = spec.Workdir
	cmd.Env = append(append([]string{}, spec.Env...), "PI_CODING_AGENT_DIR="+dir, "PI_OFFLINE=1", "PI_SKIP_VERSION_CHECK=1")
	if code, bound := codeAbility(spec.Abilities); bound {
		cmd.Env = append(cmd.Env, "CODEMODE="+codeModeName(code))
	}
	s, err := launch(ctx, cmd, dir, spec, resolveAbilities(spec.Abilities, d.opts.CodeModeExt), d.opts.IPC)
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return s, nil
}

// prepareRunDir writes the private per-run directory, optional system prompt file, and handback extension.
func (d *Driver) prepareRunDir(spec *subagents.LaunchSpec, models []byte) (string, string, error) {
	dir, err := writeRunDir(d.opts.RunRoot, models, settingsJSON(*spec, d.opts.CodeModeExt))
	if err != nil {
		return "", "", err
	}
	if err := writeSystemPromptFile(dir, spec); err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	ext, err := writeHandbackExt(dir, *spec, d.hookBin(*spec))
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", "", err
	}
	return dir, ext, nil
}

// failed is a session that is already over, for a fault found before Pi started.
func (d *Driver) failed(spec subagents.LaunchSpec, kind status.ErrorKind, msg string) *session {
	s := &session{events: make(chan subagents.StreamMsg), done: make(chan struct{}), closed: make(chan struct{})}
	s.comp = subagents.Completion{Trace: spec.Trace, Status: status.DispatchFailed, ErrorKind: kind, Error: msg,
		Route: spec.Route, Budget: spec.Budget, Abilities: resolveAbilities(spec.Abilities, d.opts.CodeModeExt), At: time.Now()}
	close(s.events)
	close(s.done)
	return s
}
