// Package gemini runs the agy CLI headless as the gemini agent's cli runner.
package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// toolLessPreamble is the only tools-off switch agy has: print mode has no flag that removes its tools.
const toolLessPreamble = "Answer from the text below only. Do not call any tools.\n"

// Driver runs one agy binary; it holds no route, vault or credential state.
type Driver struct {
	bin string
}

// New returns a driver for the agy binary at bin.
func New(bin string) *Driver { return &Driver{bin: bin} }

// Agent reports gemini.
func (d *Driver) Agent() route.AgentID { return route.AgentGemini }

// Runners reports the cli runner only.
func (d *Driver) Runners() []route.Runner { return []route.Runner{route.RunnerCLI} }

// Abilities is empty: no native gemini ability is recorded.
func (d *Driver) Abilities() []subagents.AbilityRow { return nil }

// Version runs agy --version and returns its first line.
func (d *Driver) Version(ctx context.Context) (string, error) {
	res, err := proc.Run(ctx, proc.Spec{Name: d.bin, Args: []string{"--version"}})
	if err != nil {
		return "", fmt.Errorf("gemini: version: %w", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(res.Stdout)), "\n")
	if line == "" {
		return "", fmt.Errorf("gemini: version: %s printed nothing", d.bin)
	}
	return line, nil
}

// Start launches agy in its own process group and returns once the child runs; events stream from Events.
func (d *Driver) Start(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	stdin, err := stdinLine(spec)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), d.bin, append(projectArgs(spec), Argv(spec)...)...)
	cmd.Dir, cmd.Env, cmd.Stdin = spec.Workdir, spec.Env, bytes.NewReader(stdin)
	return startSession(ctx, cmd, spec)
}

// harnessAppDataDir keeps harness runs' conversations under ~/.gemini/claude-code, out of Antigravity's own list.
const harnessAppDataDir = "claude-code"

// Argv is agy's headless argv; the prompt rides stdin so argv never holds it and size never hits E2BIG.
func Argv(spec subagents.LaunchSpec) []string {
	argv := []string{
		"--app_data_dir=" + harnessAppDataDir, "--input-format", "stream-json", "--output-format", "stream-json",
	}
	modelFlag := ""
	if spec.Route.Model != "" {
		modelFlag = agyModelFlag(spec)
		argv = append(argv, "--model", modelFlag)
	}
	if effort := agyEffortFlag(spec.Route.Effort); effort != "" && agySupportsEffort(modelFlag) {
		argv = append(argv, "--effort", effort)
	}
	if spec.SessionID != "" {
		argv = append(argv, "--conversation", spec.SessionID)
	}
	if len(spec.OutputSchema) > 0 {
		argv = append(argv, "--json-schema", string(spec.OutputSchema))
	}
	if spec.Tools {
		argv = append(argv, "--dangerously-skip-permissions")
		if spec.ReadOnly {
			argv = append(argv, "--mode", "plan")
		}
	} else {
		argv = append(argv, "--disable-slash-commands")
	}
	return append(argv, "-p=")
}

// agySupportsEffort reports false for built-in picker labels that reject --effort (Orchestrator or baked tiers).
func agySupportsEffort(modelFlag string) bool {
	if strings.HasPrefix(modelFlag, "Orchestrator (") || strings.HasPrefix(modelFlag, "gemini-pro-orchestrator") ||
		strings.HasSuffix(modelFlag, ")") {
		return false
	}
	if strings.HasPrefix(modelFlag, "claude-opus-5-5-") || strings.HasPrefix(modelFlag, "claude-sonnet-5-5-") ||
		strings.HasPrefix(modelFlag, "gemini-4-") {
		for _, suffix := range []string{"-low", "-medium", "-high", "-xhigh"} {
			if strings.HasSuffix(modelFlag, suffix) {
				return false
			}
		}
	}
	return true
}

// agyEffortFlag clamps minimal to low because agy accepts none|low|medium|high|xhigh|max.
func agyEffortFlag(effort route.Effort) string {
	switch effort {
	case "":
		return ""
	case route.EffortMinimal:
		return string(route.EffortLow)
	default:
		return string(effort)
	}
}

// agyModelFlag maps catalog model IDs to direct single-model agy slugs when agy runs on its own sign-in.
func agyModelFlag(spec subagents.LaunchSpec) string {
	m := string(spec.Route.Model)
	if spec.Route.Provider != route.ProviderGoogle || spec.Route.ViaProxy || hasGatewayURL(spec.Env) {
		return vendorcfg.AgyGatewayModel(m)
	}
	switch m {
	case "claude-opus-5-5", "claude-sonnet-5-5":
		return m + agyTierSuffix(spec.Route.Effort, false)
	case "gemini-4-carbon":
		return "gemini-4-carbon" + agyTierSuffix(spec.Route.Effort, false)
	case "gemini-4-carbon-high":
		return "gemini-4-carbon-high"
	case "gemini-4-neon":
		return "gemini-4-neon" + agyTierSuffix(spec.Route.Effort, true)
	case "gemini-4-hydrogen":
		return "gemini-4-hydrogen" + agyTierSuffix(spec.Route.Effort, true)
	case "gemini-3-8-flash":
		return "gemini-4-neon-low"
	case "gemini-4-argon":
		return "gemini-pro-orchestrator-argon"
	default:
		return m
	}
}

func agyTierSuffix(effort route.Effort, allowXHigh bool) string {
	switch effort {
	case route.EffortLow, route.EffortMinimal:
		return "-low"
	case route.EffortMedium:
		return "-medium"
	case route.EffortXHigh:
		if allowXHigh {
			return "-xhigh"
		}
		return "-high"
	default:
		return "-high"
	}
}

func hasGatewayURL(env []string) bool {
	return slices.ContainsFunc(env, func(kv string) bool {
		v, ok := strings.CutPrefix(kv, "AGY_LLM_GATEWAY_URL=")
		return ok && v != ""
	})
}

// stdinLine is the one NDJSON user message agy's stream-json input reads per turn.
func stdinLine(spec subagents.LaunchSpec) ([]byte, error) {
	content := spec.Prompt
	if spec.SystemPrompt != "" {
		content = spec.SystemPrompt + "\n\n" + content
	}
	if !spec.Tools {
		content = toolLessPreamble + content
	}
	line, err := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": content}})
	if err != nil {
		return nil, fmt.Errorf("gemini: encode prompt: %w", err)
	}
	return append(line, '\n'), nil
}
