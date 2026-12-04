// Package claude drives the vendor Claude Code CLI headless over stream-json.
package claude

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// stdinThreshold is the prompt size above which the prompt goes on stdin, not argv.
const stdinThreshold = 100 * 1024

// Driver launches the vendor binary it was constructed with; it never searches PATH.
type Driver struct{ bin string }

var _ subagents.Driver = (*Driver)(nil)

// New returns a driver for the vendor binary at bin.
func New(bin string) *Driver { return &Driver{bin: bin} }

// Agent reports claude.
func (d *Driver) Agent() route.AgentID { return route.AgentClaude }

// Runners reports the one-shot CLI runner.
func (d *Driver) Runners() []route.Runner { return []route.Runner{route.RunnerCLI} }

// Abilities lists the native rows of the catalog; fan_out is unverified.
func (d *Driver) Abilities() []subagents.AbilityRow {
	cli := []route.Runner{route.RunnerCLI}
	return []subagents.AbilityRow{
		{
			Ability: subagents.AbilityFanOut, Runners: cli, Verified: false,
			Switch: subagents.Switch{Kind: subagents.SwitchTool, Name: "allowedTools", Value: "Agent"},
		},
		{
			Ability: subagents.AbilityCodeMode, Runners: cli, DirectOnly: true,
			Switch: subagents.Switch{Kind: subagents.SwitchSettingsEnv, Name: "CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", Value: "on"},
		},
	}
}

// Version runs the binary's --version and returns its trimmed output.
func (d *Driver) Version(ctx context.Context) (string, error) {
	out, err := exec.CommandContext(ctx, d.bin, "--version").Output()
	if err != nil {
		return "", fmt.Errorf("claude --version: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// Start launches one headless run with exactly spec.Env plus any applied settings_env ability.
func (d *Driver) Start(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args, env := buildArgs(spec)
	var stdin io.Reader
	if len(spec.Prompt) > stdinThreshold {
		stdin = strings.NewReader(spec.Prompt)
	} else {
		args = append(args, "--", spec.Prompt)
	}
	cmd := exec.Command(d.bin, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = spec.Workdir, env, stdin
	groupAttr(cmd)
	stderr := &tailBuffer{max: 2048}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("claude stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start claude: %w", err)
	}
	return newSession(ctx, spec, cmd, out, stderr), nil
}

// buildArgs maps the spec to flags; env is a copy, non-nil so an empty Env stays empty instead of inheriting.
func buildArgs(spec subagents.LaunchSpec) (args, env []string) {
	args = []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages"}
	if spec.Route.Model != "" {
		args = append(args, "--model", string(spec.Route.Model))
	}
	if spec.SystemPrompt != "" {
		args = append(args, "--system-prompt", spec.SystemPrompt)
	}
	if spec.SessionID != "" {
		args = append(args, "--resume", spec.SessionID)
	}
	if !spec.Tools {
		args = append(args, "--tools", "")
	}
	env = append([]string{}, spec.Env...)
	for _, plan := range spec.Abilities {
		if plan.Agent != route.AgentClaude || !plan.Applied || plan.Switch == nil {
			continue
		}
		switch plan.Switch.Kind {
		case subagents.SwitchSettingsEnv, subagents.SwitchEnv:
			env = append(env, plan.Switch.Name+"="+plan.Switch.Value)
		case subagents.SwitchTool:
			args = append(args, "--"+plan.Switch.Name, plan.Switch.Value)
		}
	}
	return args, env
}

// tailBuffer keeps the last max bytes written, for error text.
type tailBuffer struct {
	max int
	buf bytes.Buffer
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf.Write(p)
	if over := t.buf.Len() - t.max; over > 0 {
		t.buf.Next(over)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return strings.TrimSpace(t.buf.String()) }
