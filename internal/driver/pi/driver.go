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
	CodeModeExt string                             // optional custom code-mode extension; empty uses Pi's builtin:codemode
	HealthWait  time.Duration                      // how long Start waits for the endpoint to answer; 0 tries once
	KeyEnv      string                             // name of the credential variable in LaunchSpec.Env; empty picks the first key-like name
	RunRoot     string                             // parent of the private per-run directories; empty uses the system temp dir
	SessionDir  string                             // where a named session persists; empty runs every session ephemeral
	PoolRun     PoolRunFunc                        // optional warm Pi RPC worker pool client hosted by the proxy daemon
	Facts       func(route.ModelID) PoolModelFacts // catalog facts for a cold run's models.json; nil means none
	// Instructions are files appended to a tools-on leaf's system prompt; named files keep --no-context-files.
	Instructions []string
	HookBin      string // the installed .hookd; a tools-on leaf sends its tool calls through it, "" sends none
}

// hookBin is the hook binary for spec: none with tools off, where an extension would turn --no-tools into
// --no-builtin-tools and there is no call to hook.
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

// Version runs `pi --version` and returns its trimmed first line.
func (d *Driver) Version(ctx context.Context) (string, error) {
	res, err := proc.Run(ctx, proc.Spec{Name: d.bin, Args: []string{"--version"}, Env: append(os.Environ(), "PI_OFFLINE=1")})
	if err != nil {
		return "", fmt.Errorf("pi version: %w", err)
	}
	out := strings.TrimSpace(string(res.Stdout))
	if out == "" {
		out = strings.TrimSpace(string(res.Stderr)) // some builds print the version on stderr
	}
	line, _, _ := strings.Cut(out, "\n")
	return line, nil
}

// Start waits for the endpoint, writes the private agent dir and launches Pi; setup faults are errors, run faults
// arrive in the Completion.
func (d *Driver) Start(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	reviewer := spec.Role == subagents.RoleReviewer
	if reviewer {
		spec.ReadOnly, spec.Tools, spec.Abilities, spec.SessionID = true, false, nil, ""
	} else if canUsePool(d, spec) {
		return startPooled(ctx, spec, d.opts.PoolRun, resolveAbilities(spec.Abilities, d.opts.CodeModeExt)), nil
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
	if reviewer {
		spec.Workdir = dir
	} else if spec.SessionID == "" && d.opts.SessionDir != "" { // a run that can be continued needs an id of its own
		if spec.SessionID, err = newSessionID(); err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
	}
	cmd := exec.Command(d.bin, d.buildArgv(spec, ext)...)
	cmd.Dir = spec.Workdir
	cmd.Env = append(append([]string{}, spec.Env...), "PI_CODING_AGENT_DIR="+dir, "PI_OFFLINE=1", "PI_SKIP_VERSION_CHECK=1")
	if code, bound := codeAbility(spec.Abilities); bound {
		mode := "on"
		if code == subagents.AbilityCodeOnly {
			mode = "only"
		}
		cmd.Env = append(cmd.Env, "CODEMODE="+mode)
	}
	s, err := launch(ctx, cmd, dir, spec, resolveAbilities(spec.Abilities, d.opts.CodeModeExt))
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
	ext, err := writeHandbackExt(dir, spec.OutputSchema, d.hookBin(*spec))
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
