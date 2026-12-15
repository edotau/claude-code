// Package copilot drives GitHub Copilot through its Go SDK; no other package imports the SDK.
package copilot

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	sdk "github.com/github/copilot-sdk/go"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

// fleetMethod is the SDK call that starts fleet orchestration; it names the fan_out rpc switch.
const fleetMethod = "session.fleet.start"

// Driver runs Copilot sessions through the SDK against one CLI binary.
type Driver struct {
	cliPath string
}

// NewDriver returns a driver that launches the Copilot CLI at cliPath.
func NewDriver(cliPath string) *Driver { return &Driver{cliPath: cliPath} }

// Agent reports copilot.
func (d *Driver) Agent() route.AgentID { return route.AgentCopilot }

// Runners lists the sdk and cli runners.
func (d *Driver) Runners() []route.Runner { return []route.Runner{route.RunnerSDK, route.RunnerCLI} }

// Abilities declares the native fan_out switch; Verified is flipped only after a live fleet prompt ran.
func (d *Driver) Abilities() []subagents.AbilityRow {
	return []subagents.AbilityRow{{
		Ability:  subagents.AbilityFanOut,
		Switch:   subagents.Switch{Kind: subagents.SwitchRPC, Name: fleetMethod, Value: "start"},
		Runners:  []route.Runner{route.RunnerSDK},
		Verified: false,
	}}
}

// Version runs `<cli> --version` in its own process group and returns the first line.
func (d *Driver) Version(ctx context.Context) (string, error) {
	res, err := proc.Run(ctx, proc.Spec{Name: d.cliPath, Args: []string{"--version"}})
	if err != nil {
		return "", fmt.Errorf("copilot version: %w", err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(string(res.Stdout)), "\n")
	return strings.TrimSpace(line), nil
}

// Start opens an SDK or CLI session on spec.Env, sends the prompt and returns the live handle.
func (d *Driver) Start(ctx context.Context, spec subagents.LaunchSpec) (subagents.SessionHandle, error) {
	if spec.Route.Runner == route.RunnerCLI {
		return d.startCLI(ctx, spec)
	}
	client, closeBridge, err := d.startClient(ctx, spec)
	if err != nil {
		if !fleetBound(spec.Abilities) {
			return d.startCLI(ctx, spec)
		}
		return nil, err
	}
	h := newHandle(client, spec)
	h.closeBridge = closeBridge
	session, err := openSession(ctx, client, spec)
	if err != nil {
		_ = h.Close()
		return nil, err
	}
	h.attach(session)
	if err := h.send(ctx, spec); err != nil {
		_ = h.Close()
		return nil, err
	}
	return h, nil
}

// openSession continues the session spec names, or creates one; a resume takes the same settings as a new session.
func openSession(ctx context.Context, client *sdk.Client, spec subagents.LaunchSpec) (*sdk.Session, error) {
	cfg := sessionConfig(spec)
	if spec.SessionID == "" {
		session, err := client.CreateSession(ctx, cfg)
		if err != nil {
			return nil, fmt.Errorf("copilot create session: %w", err)
		}
		return session, nil
	}
	session, err := client.ResumeSession(ctx, spec.SessionID, &sdk.ResumeSessionConfig{
		Model: cfg.Model, ReasoningEffort: cfg.ReasoningEffort, WorkingDirectory: cfg.WorkingDirectory,
		Streaming: cfg.Streaming, OnPermissionRequest: cfg.OnPermissionRequest, Provider: cfg.Provider,
		AvailableTools: cfg.AvailableTools, SystemMessage: cfg.SystemMessage,
	})
	if err != nil {
		return nil, fmt.Errorf("copilot resume session %s: %w", spec.SessionID, err)
	}
	return session, nil
}

// newClient builds the SDK client; the SDK panics on a bad option set, so that becomes an error.
func (d *Driver) newClient(spec subagents.LaunchSpec, args ...string) (c *sdk.Client, err error) {
	defer func() {
		if r := recover(); r != nil {
			c, err = nil, fmt.Errorf("copilot client: %v", r)
		}
	}()
	if d.cliPath == "" {
		return nil, errors.New("copilot client: empty cli path")
	}
	env := append([]string{}, spec.Env...)
	return sdk.NewClient(&sdk.ClientOptions{
		Connection:       sdk.StdioConnection{Path: d.cliPath, Args: args},
		WorkingDirectory: spec.Workdir,
		Env:              env,
	}), nil
}

// sessionConfig maps the launch spec onto an SDK session; tools off means an empty allow-list.
func sessionConfig(spec subagents.LaunchSpec) *sdk.SessionConfig {
	stream := true
	cfg := &sdk.SessionConfig{
		Model:                 sessionModel(spec),
		ReasoningEffort:       string(spec.Route.Effort),
		WorkingDirectory:      spec.Workdir,
		Streaming:             &stream,
		OnPermissionRequest:   permissionHandler(denyRules(spec), spec.ReadOnly),
		TrustWorkingDirectory: sdk.WorkingDirectoryTrustSession,
		Provider:              envProvider(spec.Env),
	}
	if !spec.Tools {
		cfg.AvailableTools = []string{}
	}
	if spec.SystemPrompt != "" {
		cfg.SystemMessage = &sdk.SystemMessageConfig{Mode: "append", Content: spec.SystemPrompt}
	}
	return cfg
}

// denyRules parses the deny flags the dispatch overlay put in spec.Env.
func denyRules(spec subagents.LaunchSpec) vendorcfg.CopilotDeny {
	flags, _ := extractDenyFlags(spec.Env)
	return vendorcfg.ParseCopilotDeny(flags)
}

// sessionModel is the id Copilot's own catalog lists (dotted) on its native route, else the route's wire id.
func sessionModel(spec subagents.LaunchSpec) string {
	if spec.Route.Model == "" {
		return ""
	}
	if !spec.Route.ViaProxy && envValue(spec.Env, "COPILOT_PROVIDER_BASE_URL") == "" {
		return spec.Route.DisplayModel()
	}
	return string(spec.Route.Model)
}

// envValue is the last value env gives key; "" when unset.
func envValue(env []string, key string) string {
	val := ""
	for _, kv := range env {
		if after, ok := strings.CutPrefix(kv, key+"="); ok {
			val = after
		}
	}
	return val
}

// envProvider lifts the COPILOT_PROVIDER_* route into the session: runtime 1.0.121+ ignores them for SDK sessions.
func envProvider(env []string) *sdk.ProviderConfig {
	base := envValue(env, "COPILOT_PROVIDER_BASE_URL")
	if base == "" {
		return nil
	}
	return &sdk.ProviderConfig{
		Type:            envValue(env, "COPILOT_PROVIDER_TYPE"),
		WireAPI:         envValue(env, "COPILOT_PROVIDER_WIRE_API"),
		BaseURL:         base,
		APIKey:          envValue(env, "COPILOT_PROVIDER_API_KEY"),
		BearerToken:     envValue(env, "COPILOT_PROVIDER_BEARER_TOKEN"),
		ModelID:         envValue(env, "COPILOT_PROVIDER_MODEL_ID"),
		WireModel:       envValue(env, "COPILOT_PROVIDER_WIRE_MODEL"),
		MaxPromptTokens: envInt(env, "COPILOT_PROVIDER_MAX_PROMPT_TOKENS"),
		MaxOutputTokens: envInt(env, "COPILOT_PROVIDER_MAX_OUTPUT_TOKENS"),
	}
}

// envInt reads a positive integer from env; anything else is 0, which the SDK treats as unset.
func envInt(env []string, key string) int {
	n, err := strconv.Atoi(envValue(env, key))
	if err != nil || n < 0 {
		return 0
	}
	return n
}
