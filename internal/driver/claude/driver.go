// Package claude drives the vendor Claude Code CLI headless over stream-json.
package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// stdinThreshold is the prompt size above which the prompt goes on stdin, not argv.
const stdinThreshold = 100 * 1024

// readOnlyDenied are the file-editing tools a read-only dispatch withholds; Bash stays, so reads keep working.
var readOnlyDenied = []string{"Edit", "Write", "NotebookEdit"}

// Driver launches the vendor binary it was constructed with; it never searches PATH.
type Driver struct{ bin string }

var _ subagents.Driver = (*Driver)(nil)

// New returns a driver for the vendor binary at bin.
func New(bin string) *Driver { return &Driver{bin: bin} }

// Agent reports claude.
func (d *Driver) Agent() route.AgentID { return route.AgentClaude }

// Runners reports the one-shot CLI runner.
func (d *Driver) Runners() []route.Runner { return []route.Runner{route.RunnerCLI} }

// Abilities lists the native rows of the catalog; fan_out verified live 2026-12-12 (one leaf, two subagents).
func (d *Driver) Abilities() []subagents.AbilityRow {
	cli := []route.Runner{route.RunnerCLI}
	return []subagents.AbilityRow{
		{
			Ability: subagents.AbilityFanOut, Runners: cli, Verified: true,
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

// Start launches one headless run; spec.Live uses bidirectional stream-json stdin so Steer and graceful Interrupt work.
func (d *Driver) Start(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args, env, err := buildArgs(spec)
	if err != nil {
		return nil, err
	}
	if !spec.Live && len(spec.Prompt) <= stdinThreshold {
		args = append(args, "--", spec.Prompt)
	}
	cmd, stdin, out, stderr, err := d.startOnce(spec, args, env)
	if errors.Is(err, fs.ErrNotExist) {
		// The vendor updater swaps the symlink non-atomically; the new target appears within moments.
		time.Sleep(startRetryDelay)
		cmd, stdin, out, stderr, err = d.startOnce(spec, args, env)
	}
	if err != nil {
		return nil, err
	}
	var ctrl *controller
	if stdin != nil {
		ctrl = newController(stdin)
		if spec.Prompt != "" {
			if err := ctrl.SendMessage(ctx, spec.Prompt); err != nil {
				_ = ctrl.Close(err)
				_ = proc.SignalGroup(cmd.Process, true)
				_ = out.Close()
				_ = cmd.Wait()
				return nil, fmt.Errorf("send initial prompt: %w", err)
			}
		}
	}
	return newSession(ctx, spec, cmd, out, stderr, ctrl), nil
}

// startRetryDelay is the one pause before re-resolving a binary that vanished mid-update (H8 caps it at 200 ms).
const startRetryDelay = 100 * time.Millisecond

// startOnce resolves d.bin's symlink to its current target and starts it; an exec.Cmd cannot be started twice.
func (d *Driver) startOnce(spec subagents.LaunchSpec, args, env []string) (*exec.Cmd, io.WriteCloser, io.ReadCloser, *tailBuffer, error) {
	bin := d.bin
	if target, err := filepath.EvalSymlinks(bin); err == nil {
		bin = target
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir, cmd.Env = spec.Workdir, env
	var stdin io.WriteCloser
	var err error
	if spec.Live {
		stdin, err = cmd.StdinPipe()
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("claude stdin pipe: %w", err)
		}
	} else if len(spec.Prompt) > stdinThreshold {
		cmd.Stdin = strings.NewReader(spec.Prompt)
	}
	proc.PrepareGroup(cmd)
	cmd.WaitDelay = killGrace
	stderr := &tailBuffer{max: 2048}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("claude stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("start claude: %w", err)
	}
	return cmd, stdin, out, stderr, nil
}

// buildArgs maps the spec to flags; env is a copy, non-nil so an empty Env stays empty instead of inheriting.
func buildArgs(spec subagents.LaunchSpec) (args, env []string, err error) {
	args = []string{"-p", "--output-format", "stream-json", "--verbose", "--include-partial-messages"}
	if spec.Live {
		args = append(args, "--input-format", "stream-json")
	}
	if spec.Route.Model != "" {
		args = append(args, "--model", string(spec.Route.Model))
	}
	if effort := claudeEffortFlag(spec.Route.Effort); effort != "" {
		args = append(args, "--effort", effort)
	}
	if spec.SystemPrompt != "" {
		args = append(args, "--append-system-prompt", spec.SystemPrompt)
	}
	if spec.SessionID != "" {
		args = append(args, "--resume", spec.SessionID)
	}
	if len(spec.OutputSchema) > 0 {
		args = append(args, "--json-schema", string(spec.OutputSchema))
	}
	args = appendClaudeToolFlags(args, spec)
	env = make([]string, 0, len(spec.Env)+2)
	for _, kv := range spec.Env {
		if strings.HasPrefix(kv, "CLAUDE_CODE_ENTRYPOINT=") {
			continue // a nested CLI launch from Claude Desktop ignores ANTHROPIC_AUTH_TOKEN when this var stays set
		}
		env = append(env, kv)
	}
	settingsEnv := map[string]string{}
	args, env = applyClaudeAbilities(args, env, settingsEnv, spec.Abilities)
	snapshot, err := leafSnapshot(settingsEnv)
	if err != nil {
		return nil, nil, err
	}
	return append(args, "--settings", snapshot), append(env, assets.SettingsEnv+"="+snapshot), nil
}

func appendClaudeToolFlags(args []string, spec subagents.LaunchSpec) []string {
	if !spec.Tools {
		return append(args, "--tools", "")
	}
	if len(spec.AllowedTools) > 0 {
		args = append(args, "--allowed-tools", strings.Join(spec.AllowedTools, ","))
	}
	denied := withoutFanOutTool(spec.DisallowedTools, spec.Abilities)
	if spec.ReadOnly {
		denied = append(slices.Clone(denied), readOnlyDenied...)
		args = append(args, "--permission-mode", "plan")
	}
	if len(denied) > 0 {
		args = append(args, "--disallowed-tools", strings.Join(denied, ","))
	}
	return args
}

// withoutFanOutTool lifts the roster's Agent disallow when native fan_out applied; --allowedTools alone cannot.
func withoutFanOutTool(denied []string, plans []subagents.AbilityPlan) []string {
	for _, plan := range plans {
		if plan.Agent == route.AgentClaude && plan.Applied && plan.Ability == subagents.AbilityFanOut && plan.Switch != nil {
			return slices.DeleteFunc(slices.Clone(denied), func(t string) bool { return t == plan.Switch.Value })
		}
	}
	return denied
}

func applyClaudeAbilities(args, env []string, settingsEnv map[string]string, plans []subagents.AbilityPlan) ([]string, []string) {
	for _, plan := range plans {
		if plan.Agent != route.AgentClaude || !plan.Applied || plan.Switch == nil {
			continue
		}
		switch plan.Switch.Kind {
		case subagents.SwitchSettingsEnv:
			settingsEnv[plan.Switch.Name] = plan.Switch.Value
			if plan.Ability == subagents.AbilityCodeMode {
				env = append(env, "CODEMODE=on")
			}
		case subagents.SwitchEnv:
			env = append(env, plan.Switch.Name+"="+plan.Switch.Value)
		case subagents.SwitchTool:
			args = append(args, "--"+plan.Switch.Name, plan.Switch.Value)
		}
	}
	return args, env
}

// leafSnapshot gives a dispatched leaf the same frozen settings as an interactive launch (vendorcfg.ClaudeSnapshot),
// its own ability env merged on top; the user settings.json no longer carries the template's keys.
func leafSnapshot(settingsEnv map[string]string) (string, error) {
	var over []byte
	if len(settingsEnv) > 0 {
		var err error
		if over, err = json.Marshal(map[string]any{"env": settingsEnv}); err != nil {
			return "", err
		}
	}
	snapshot, err := vendorcfg.ClaudeSnapshot(over, false)
	if err != nil {
		return "", fmt.Errorf("claude settings snapshot: %w", err)
	}
	return snapshot, nil
}

// claudeEffortFlag clamps minimal to low because claude --effort accepts low|medium|high|xhigh|max.
func claudeEffortFlag(effort route.Effort) string {
	switch effort {
	case "":
		return ""
	case route.EffortMinimal:
		return string(route.EffortLow)
	default:
		return string(effort)
	}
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
