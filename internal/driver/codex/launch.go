// Package codex runs the vendor CLI without selecting routes or resolving credentials.
package codex

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Driver keeps vendor configuration explicit rather than consulting harness state.
type Driver struct {
	binary string
	config []string
}

var _ subagents.Driver = (*Driver)(nil)

// New accepts non-secret TOML key=value overrides in the order Codex should apply them.
func New(binary string, config ...string) *Driver {
	return &Driver{binary: binary, config: append([]string(nil), config...)}
}

func (d *Driver) Agent() route.AgentID    { return "codex" }
func (d *Driver) Runners() []route.Runner { return []route.Runner{route.RunnerCLI} }

// The binary lists multi_agent_v2, but its complete fan-out enabling configuration is not live-verified.
func (d *Driver) Abilities() []subagents.AbilityRow {
	return []subagents.AbilityRow{{Ability: subagents.AbilityFanOut,
		Switch:  subagents.Switch{Kind: subagents.SwitchConfigKey, Name: "features.multi_agent_v2", Value: "true"},
		Runners: d.Runners(), Verified: false}}
}

func (d *Driver) Version(ctx context.Context) (string, error) {
	result, err := proc.Run(ctx, proc.Spec{Name: d.binary, Args: []string{"--version"}})
	if err != nil {
		return "", fmt.Errorf("codex version: %w", err)
	}
	return strings.TrimSpace(string(result.Stdout)), nil
}

func (d *Driver) Start(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args, stdin := d.arguments(spec)
	schema, err := outputSchemaFile(spec.OutputSchema)
	if err != nil {
		return nil, err
	}
	if schema != "" {
		args = append([]string{"exec", "--output-schema", schema}, args[1:]...)
	}
	cmd := exec.CommandContext(context.WithoutCancel(ctx), d.binary, args...)
	cmd.Dir, cmd.Stdin = spec.Workdir, stdin
	// A non-nil empty slice prevents exec from inheriting the parent environment when Env is nil.
	_, cmd.Env = extractModelCatalog(spec.Env)
	proc.PrepareGroup(cmd)
	cmd.WaitDelay = 2 * time.Second
	h := newSession(cmd, spec)
	cmd.Stdout, cmd.Stderr = &lineWriter{session: h}, io.Discard
	h.notes()
	if err := cmd.Start(); err != nil {
		if schema != "" {
			_ = os.Remove(schema)
		}
		return nil, fmt.Errorf("start codex: %w", err)
	}
	go h.watch(ctx)
	go func() {
		if schema != "" {
			defer func() { _ = os.Remove(schema) }()
		}
		h.run()
	}()
	return h, nil
}

func outputSchemaFile(schema []byte) (string, error) {
	if len(schema) == 0 {
		return "", nil
	}
	schema, err := strictSchema(schema)
	if err != nil {
		return "", fmt.Errorf("codex output schema: %w", err)
	}
	f, err := os.CreateTemp("", "codex-schema-*.json")
	if err != nil {
		return "", fmt.Errorf("codex output schema: %w", err)
	}
	_, writeErr := f.Write(schema)
	closeErr := f.Close()
	if writeErr != nil || closeErr != nil {
		_ = os.Remove(f.Name())
		if writeErr != nil {
			return "", fmt.Errorf("write codex output schema: %w", writeErr)
		}
		return "", fmt.Errorf("close codex output schema: %w", closeErr)
	}
	return f.Name(), nil
}

func (d *Driver) arguments(spec subagents.LaunchSpec) ([]string, io.Reader) {
	// The harness writes codex's hook file (agents sync), so a dispatch runs it without codex's per-hook review.
	args := []string{"exec", "--json", "--skip-git-repo-check", "--dangerously-bypass-hook-trust"}
	if spec.Workdir != "" {
		args = append(args, "-C", spec.Workdir)
	}
	args = append(args, d.settings(spec)...)
	if spec.SessionID != "" {
		args = append(args, "resume")
	}
	for _, image := range spec.Attach {
		args = append(args, "--image", image)
	}
	args = append(args, "--")
	if spec.SessionID != "" {
		args = append(args, spec.SessionID)
	}
	prompt := spec.Prompt
	// Inline instructions avoid silently dropping SystemPrompt and keep large prompts off argv.
	if spec.SystemPrompt != "" {
		prompt = spec.SystemPrompt + "\n\n" + prompt
	}
	if len(prompt) > 100*1024 {
		return append(args, "-"), strings.NewReader(prompt)
	}
	return append(args, prompt), nil
}

// shellHiddenEnv are the route credential names a dispatch sets; they stay out of the commands codex runs.
var shellHiddenEnv = []string{"OPENAI_API_KEY", "CLAUDE_CODE_DISPATCH_TOKEN"}

// proxyProvider names the inline Codex provider table when a dispatch routes to an explicit endpoint.
const proxyProvider = "claude-code"

func (d *Driver) settings(spec subagents.LaunchSpec) []string {
	var args []string
	if spec.Route.Endpoint != "" {
		args = append(args, endpointSettings(spec.Route.Endpoint)...)
	}
	if cat, _ := extractModelCatalog(spec.Env); cat != "" {
		args = append(args, "-c", "model_catalog_json="+strconv.Quote(cat))
	}
	for _, override := range d.config {
		args = append(args, "-c", override)
	}
	if spec.Route.Model != "" {
		model := string(spec.Route.Model)
		if !spec.Route.ViaProxy {
			model = spec.Route.DisplayModel()
		}
		args = append(args, "-m", model)
	}
	if spec.Route.Effort != "" {
		effort := spec.Route.Effort
		if effort == route.EffortMinimal {
			effort = route.EffortLow
		}
		args = append(args, "-c", "model_reasoning_effort="+strconv.Quote(string(effort)))
	}
	if gate := scanGateFromEnv(spec.Env); gate != "" {
		args = append(args, "-c", "shell_environment_policy.set.SCAN_GATE="+strconv.Quote(gate))
	}
	// Codex's "core" policy trims what its commands see; a leaf's shell needs the harness env, minus credentials.
	args = append(args, "-c", `shell_environment_policy.inherit="all"`)
	for _, name := range shellHiddenEnv {
		args = append(args, "-c", "shell_environment_policy.filters."+name+`="exclude"`)
	}
	if !spec.Tools {
		args = append(args, "--sandbox", "read-only")
	}
	for _, plan := range spec.Abilities {
		if plan.Applied && plan.Switch != nil && plan.Switch.Kind == subagents.SwitchConfigKey {
			args = append(args, "-c", plan.Switch.Name+"="+plan.Switch.Value)
		}
	}
	return args
}

// modelCatalogEnv carries the verified model_catalog_json path from PrepareDispatchHop into headless codex.
const modelCatalogEnv = "CLAUDE_CODE_CODEX_MODEL_CATALOG"

func extractModelCatalog(env []string) (string, []string) {
	child := make([]string, 0, len(env))
	var path string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, modelCatalogEnv+"="); ok {
			path = strings.TrimSpace(v)
			continue
		}
		child = append(child, kv)
	}
	return path, child
}

// scanGateFromEnv extracts SCAN_GATE (or CLAUDE_CODE_SCAN_GATE) from a child environment slice.
func scanGateFromEnv(env []string) string {
	var alt string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "SCAN_GATE="); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
		if v, ok := strings.CutPrefix(kv, "CLAUDE_CODE_SCAN_GATE="); ok && strings.TrimSpace(v) != "" {
			alt = strings.TrimSpace(v)
		}
	}
	return alt
}

// endpointSettings points Codex at a routed base URL via -c overrides so config.toml is never mutated.
func endpointSettings(endpoint string) []string {
	base := normalizeBaseURL(endpoint)
	key := "model_providers." + proxyProvider
	return []string{
		"-c", "model_provider=" + strconv.Quote(proxyProvider),
		"-c", key + ".name=" + strconv.Quote(proxyProvider),
		"-c", key + ".base_url=" + strconv.Quote(base),
		"-c", key + ".wire_api=" + strconv.Quote("responses"),
		"-c", key + ".env_key=" + strconv.Quote("OPENAI_API_KEY"),
	}
}

// normalizeBaseURL strips trailing slashes and /responses segments, which Codex appends itself.
func normalizeBaseURL(endpoint string) string {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	for strings.HasSuffix(base, "/responses") {
		base = strings.TrimSuffix(base, "/responses")
	}
	return base
}

func (h *session) notes() {
	if h.spec.Live {
		h.emit(subagents.StreamMsg{Kind: subagents.StreamStatus, Text: "codex exec is one-shot; Live does not enable steering"})
	}
}
