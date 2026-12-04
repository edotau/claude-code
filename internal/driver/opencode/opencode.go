package opencode

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/routing/catalog"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/agent/wire"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// opencode generates provider config and projects rules, commands, plugin and menu for interactive runs.
func opencode(p *providers.Provider, dialect, base, model, cred string, routed bool, h *agent.Headless) ([]string, []string, error) {
	id, err := agentconfig.OwnedID(p)
	if err != nil {
		return nil, nil, err
	}
	npm, options, env := opencodeProviderOptions(p, dialect, base, cred)
	def := id + "/" + model
	if p.Preset == providers.PresetDatabricks {
		if env, def, err = opencodeDatabricks(p, id, dialect, base, model, cred, routed, env); err != nil {
			return env, nil, err
		}
	} else {
		menu := opencodeModels(p, model, h)
		if routed && dialect == providers.ProtocolAnthropic {
			opencodeDisableToolStreaming(menu)
		}
		body, err := json.Marshal(map[string]any{
			"$schema": "https://opencode.ai/config.json", "model": def,
			"provider": map[string]any{id: map[string]any{"npm": npm, "name": "claude-code", "options": options, "models": menu}},
		})
		if err != nil {
			return nil, nil, err
		}
		env = append(modelsDefined(env), opencodeConfigEnv+"="+string(body))
	}
	if env, err = harnessConfig(env, h); err != nil {
		return nil, nil, err
	}
	if h == nil {
		return env, nil, nil
	}
	return denyToolsOff(env, *h), opencodeArgv(def, *h, env), nil
}

func opencodeProviderOptions(p *providers.Provider, dialect, base, cred string) (string, map[string]any, []string) {
	npm, url := "@ai-sdk/openai-compatible", base
	// Native SDKs keep provider-specific state (Gemini 3 thought signatures) the openai-compatible shim drops.
	switch dialect {
	case providers.ProtocolAnthropic:
		npm, url = "@ai-sdk/anthropic", base+"/v1"
	case providers.ProtocolGemini:
		npm, url = "@ai-sdk/google", base+"/v1beta"
	}
	var env []string
	if cred != "" {
		env = append(env, openCodeKeyEnv+"="+cred)
	}
	native := dialect == providers.ProtocolAnthropic || (dialect == providers.ProtocolGemini && agent.IsGateway(base))
	return npm, providerOptions(p, cred, url, native), env
}

func opencodeDisableToolStreaming(menu map[string]any) {
	// the router cannot relay fine-grained tool streaming
	for id, m := range menu {
		if entry, ok := m.(map[string]any); ok {
			menu[id] = claudeEntry(entry)
		}
	}
}

// interactivePlugin writes interactive guards; failures abort launch to keep guards fail-closed.
func interactivePlugin(h *agent.Headless) (string, error) {
	if h != nil {
		return "", nil
	}
	_, major, err := opencodeVersion()
	if err != nil {
		return "", err
	}
	return writePluginFor(major, true)
}

// harnessConfig writes the guard plugin and merges the harness config into env; a V2 TUI adds a proof.
func harnessConfig(env []string, h *agent.Headless) ([]string, error) {
	_, major, err := opencodeVersion()
	if err != nil {
		return nil, err
	}
	url, err := interactivePlugin(h)
	if err != nil {
		return nil, err
	}
	proof := pluginProof{}
	if h == nil && major >= 2 {
		if proof, err = newPluginProof(); err != nil {
			return nil, err
		}
	}
	return mutateOpencodeConfigEnv(env, false, opencodeHarnessWith(h, url, proof))
}

// opencodeHarnessWith builds per-launch instructions, commands, tools-off policy and the guard plugin URL.
func opencodeHarnessWith(h *agent.Headless, url string, proof pluginProof) func(map[string]any) {
	return func(cfg map[string]any) {
		if m, _ := cfg["model"].(string); m != "" {
			// else the overlay file's table cell (title calls) leaves this profile
			cfg["small_model"] = m
		}
		opencodeRulesOn(cfg)
		if h == nil || h.Tools {
			opencodeSkillsOn(cfg, h)
		}
		if h == nil { // headless runs never invoke interactive slash commands
			opencodeCommandsOn(cfg)
		}
		if h != nil && !h.Tools {
			opencodeToolsOff(cfg)
		}
		if url != "" {
			// interactive V2: StartLaunch checks the proof before the TUI runs
			_, major, _ := opencodeVersion()
			addPluginFor(major, cfg, url, proof)
		}
	}
}

// opencodeModels is the model menu: the requested model, plus every alias for an interactive launch.
func opencodeModels(p *providers.Provider, model string, h *agent.Headless) map[string]any {
	menu := map[string]any{model: map[string]any{"name": model}}
	if h == nil {
		for _, alias := range models.AliasNames {
			if id := models.Strip1M(p.Models[alias]); id != "" {
				menu[id] = map[string]any{"name": id}
			}
		}
		if p.Provider == "github" {
			// Saved history must not re-enable a disabled Copilot model.
			return menu
		}
		saved, err := catalog.PickerModels(p)
		if err != nil {
			fmt.Fprintln(agentconfig.CatalogWarn, "opencode:", err)
		}
		for _, m := range saved {
			if _, exists := menu[m.ID]; !exists {
				menu[m.ID] = map[string]any{"name": cmp.Or(m.Name, m.ID) + " · " + p.Name}
			}
		}
	}
	return menu
}

// opencodeToolsOff is the tools-off config: every tool denied and every MCP server the overlay configures disabled.
func opencodeToolsOff(cfg map[string]any) {
	// every tool, incl. task subagents and websearch — parity with claude --tools ""
	cfg["permission"] = "deny"
	if mcp := opencodeMCPOff(); len(mcp) > 0 {
		// opencode starts every MCP server even when no tool can run (~9 s for chrome-devtools)
		cfg["mcp"] = mcp
	}
}

// opencodeMCPOff disables each overlay MCP server; 2.x gets {servers: {name: def+disabled:true}}; nil if unrenderable.
func opencodeMCPOff() map[string]any {
	_, body, _, _, err := agentconfig.OpencodeOverlayRendered(opencodeOverlayModels)
	if err != nil {
		return nil
	}
	var doc struct {
		MCP map[string]json.RawMessage `json:"mcp"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	servers := mcpServers(doc.MCP)
	if len(servers) == 0 {
		return nil
	}
	v2 := opencodeIsV2()
	off := make(map[string]any, len(servers))
	for name, raw := range servers {
		if !v2 {
			off[name] = map[string]any{"enabled": false}
			continue
		}
		// V2 drops a server entry without type and command, so the disabled entry carries the whole definition
		entry := map[string]any{}
		_ = json.Unmarshal(raw, &entry)
		delete(entry, "enabled")
		entry["disabled"] = true
		off[name] = entry
	}
	if v2 {
		return map[string]any{"servers": off}
	}
	return off
}

// mcpServers is each server definition in an mcp block: V2's `servers` map when present, else V1 top-level entries.
func mcpServers(mcp map[string]json.RawMessage) map[string]json.RawMessage {
	var native map[string]json.RawMessage
	if mcpIsV2(mcp) && json.Unmarshal(mcp["servers"], &native) == nil {
		return native
	}
	servers := make(map[string]json.RawMessage, len(mcp))
	for name, raw := range mcp {
		// V1 entries are objects; a scalar (V2's timeout) is a setting, not a server
		if json.Valid(raw) && strings.HasPrefix(strings.TrimSpace(string(raw)), "{") {
			servers[name] = raw
		}
	}
	return servers
}

// mcpIsV2 is true when mcp's `servers` is a map of server objects, not a V1 server definition named "servers".
func mcpIsV2(mcp map[string]json.RawMessage) bool {
	var probe map[string]any
	if json.Unmarshal(mcp["servers"], &probe) != nil || probe == nil {
		return false
	}
	// a V1 server definition carries type/command/url scalars; a V2 container holds only objects
	for _, v := range probe {
		if _, ok := v.(map[string]any); !ok {
			return false
		}
	}
	return true
}

// opencodeRun is `opencode run --format json` for h; a non-empty model adds -m (opencode's provider/model form).
func opencodeRun(model string, h agent.Headless) (env, argv []string) {
	env, _ = mutateOpencodeConfigEnv(nil, true, func(cfg map[string]any) {
		if h.Tools {
			opencodeSkillsOn(cfg, &h)
		} else {
			opencodeToolsOff(cfg)
		}
	})
	return denyToolsOff(env, h), opencodeArgv(model, h, env)
}

// denyToolsOff pins the tools-off permission env: an inherited value would override the deny.
func denyToolsOff(env []string, h agent.Headless) []string {
	// opencode 2 ignores the env; its config carries the deny
	if !h.Tools && !opencodeIsV2() {
		return append(env, opencodePermissionEnv+`="deny"`)
	}
	return env
}

// opencodeHead is the argv before --session: 2.x needs lowercase levels, --standalone, no --dir, effort inside -m.
func opencodeHead(model string, h agent.Headless, env []string, v2 bool) []string {
	argv := []string{"run", "--format", "json", "--print-logs", "--log-level", "ERROR"}
	if v2 {
		argv = []string{"run", "--standalone", "--format", "json", "--print-logs", "--log-level", "error"}
		if model == "" && h.Effort != "" {
			// 2.x carries effort only inside -m, so name the model the child's inline config picks
			model = opencodeConfiguredModel(env)
		}
		model = withVariant(model, h.Effort)
	}
	if model != "" {
		argv = append(argv, "-m", model)
	}
	if h.WorkDir != "" && !v2 {
		argv = append(argv, "--dir", h.WorkDir)
	}
	return argv
}

// opencodeArgv is the `opencode run` argv for h; model "" leaves -m to env's inline config, else opencode's own.
func opencodeArgv(model string, h agent.Headless, env []string) []string {
	v2 := opencodeIsV2()
	argv := opencodeHead(model, h, env, v2)
	if h.SessionID != "" {
		argv = append(argv, "--session", h.SessionID)
	} else {
		// an explicit title skips opencode's extra title-model call
		argv = append(argv, "--title", opencodeTitle(h.Prompt))
	}
	if h.Effort != "" && !v2 {
		argv = append(argv, "--variant", h.Effort)
	}
	if h.Autonomous {
		argv = append(argv, "--auto")
	}
	for _, p := range h.Attach {
		argv = append(argv, "-f", p)
	}
	if len(h.Attach) > 0 {
		// -f is variadic: without "--", opencode reads the prompt as another file path.
		return append(append(argv, "--"), h.Prompt)
	}
	return append(argv, positional(h.Prompt)...)
}

// opencodeTitle is the session title: "opencode: " plus the prompt's first 40 runes on one line.
func opencodeTitle(prompt string) string {
	line := textutil.TruncateRunes(strings.Join(strings.Fields(prompt), " "), 40)
	return strings.TrimSpace("opencode: " + line)
}

// opencodeCopilotTarget resolves the pin-aware opus route on opencode's own github-copilot login, if registered.
func opencodeCopilotTarget(reg *providers.Registry) (providers.Target, string, bool) {
	if !OpencodeCopilotLoginPresent() {
		return providers.Target{}, "", false
	}
	p, ok := reg.LoginProfile("github", "copilot")
	if !ok {
		return providers.Target{}, "", false
	}
	return providers.Target{Provider: p, Model: p.Models[models.Opus]}, "opencode's own GitHub Copilot login (opencode auth login)", true
}

// OpencodeCopilotLoginPresent checks opencode's stored github-copilot login (auth.json).
func OpencodeCopilotLoginPresent() bool {
	return slices.Contains(listOpencodeLogins(), "github-copilot")
}

// opencodeCopilotModelIDs resolves pin-aware sonnet/haiku IDs under github-copilot; false if either alias is missing.
func opencodeCopilotModelIDs(reg *providers.Registry) (main, small string, ok bool) {
	p, found := reg.LoginProfile("github", "copilot")
	if !found {
		return "", "", false
	}
	main = aliasModelID(reg, p, models.Sonnet)
	small = aliasModelID(reg, p, models.Haiku)
	return main, small, main != "" && small != ""
}

// aliasModelID is alias's pin-resolved wire model id for p; "auto" becomes p.OpencodeFallback when set.
func aliasModelID(reg *providers.Registry, p *providers.Provider, alias string) string {
	rec := vault.GetAgentRecord("claude")
	spec := cmp.Or(providers.SessionPin(reg, rec.Aliases[strings.ToLower(alias)]), providers.SessionPin(reg, rec.Model), p.Models[alias])
	if spec == "" {
		return ""
	}
	return opencodeModel(p, p.WireModel(providers.PlainTarget(p, spec).Model))
}

// opencodeModel swaps Copilot's "auto" router id (absent from opencode's catalog) for p.OpencodeFallback.
func opencodeModel(p *providers.Provider, id string) string {
	if id == "auto" && p.OpencodeFallback != "" {
		return p.OpencodeFallback
	}
	return id
}

// OwnLogin is opencode's own-login profile: the free Zen catalog then the paid ladder, as the old unset pin.
const OwnLogin = "zen-free"

const opencodeConfigEnv = "OPENCODE_CONFIG_CONTENT"

const opencodePermissionEnv = "OPENCODE_PERMISSION"

// opencodeNoModelsFetch skips opencode's startup models.dev fetch; set only when the inline config defines the models.
const opencodeNoModelsFetch = "OPENCODE_DISABLE_MODELS_FETCH"

// opencodeNoExternalSkills stops V1's ~/.claude and ~/.agents scan; V2 uses OPENCODE_DISABLE_CLAUDE_CODE_SKILLS.
const (
	opencodeNoExternalSkills   = "OPENCODE_DISABLE_EXTERNAL_SKILLS"
	opencodeNoClaudeCodeSkills = "OPENCODE_DISABLE_CLAUDE_CODE_SKILLS"
	opencodeCLIConfigEnv       = "OPENCODE_CLI_CONFIG_CONTENT"
)

// modelsDefined adds opencodeNoModelsFetch=1 unless the user's shell already sets it (their value wins).
func modelsDefined(env []string) []string {
	if _, set := os.LookupEnv(opencodeNoModelsFetch); set {
		return env
	}
	return append(env, opencodeNoModelsFetch+"=1")
}

// mutateOpencodeConfigEnv edits each inline config (appending if absent); lenient replaces unreadable blocks.
func mutateOpencodeConfigEnv(env []string, lenient bool, fn func(map[string]any)) ([]string, error) {
	found := false
	env = slices.Clone(env)
	for i, kv := range env {
		body, ok := strings.CutPrefix(kv, opencodeConfigEnv+"=")
		if !ok {
			continue
		}
		found = true
		out, err := mutateConfigJSON(body, lenient, fn)
		if err != nil {
			return nil, err
		}
		env[i] = opencodeConfigEnv + "=" + out
	}
	if found {
		return env, nil
	}
	out, err := mutateConfigJSON("{}", false, fn)
	if err != nil {
		return nil, err
	}
	return append(env, opencodeConfigEnv+"="+out), nil
}

// mutateConfigJSON applies fn to the JSON object in body; unreadable JSON is an error unless lenient (then empty).
func mutateConfigJSON(body string, lenient bool, fn func(map[string]any)) (string, error) {
	var cfg map[string]any
	if err := json.Unmarshal([]byte(body), &cfg); err != nil && !lenient {
		return "", err
	}
	// unreadable (lenient) or JSON null
	if cfg == nil {
		cfg = map[string]any{}
	}
	fn(cfg)
	if opencodeIsV2() {
		v2Config(cfg)
	}
	out, err := json.Marshal(cfg)
	return string(out), err
}

// opencodeOverlayModels selects github-copilot/ cells for copilot-only dispatches, else the table's opencode cells.
func opencodeOverlayModels() (mainModel, smallModel string, ok bool) {
	if !OpencodeOwnLoginPresent() && OpencodeCopilotLoginPresent() {
		if reg, err := providers.Load(); err == nil && reg != nil {
			if m, s, found := opencodeCopilotModelIDs(reg); found {
				return "github-copilot/" + m, "github-copilot/" + s, true
			}
		}
	}
	return router.OpencodeTableModels()
}

type opencodeEngine struct{ agent.BaseEngine }

// opencodeBase adds github to its login families: that profile's Auth.Login names copilot, yet opencode has its own.
func opencodeBase() agent.BaseEngine {
	return agent.NewBaseEngine("opencode").WithRouteCaps(agent.RouteCaps{
		LoginProviders:  []string{"github"},
		ResolveFallback: func(_ context.Context, reg *providers.Registry) agent.RouteInfo { return describeOpenCodeRoute(reg) },
		RequireFallback: true,
	})
}

var _ agent.HeadlessDriver = opencodeEngine{}

func (opencodeEngine) After(p *agent.CLIPrep, req agent.RunOptions) {
	if req.SystemPrompt != "" {
		p.Env, p.Argv = opencodeSystemPrompt(p.Env, p.Argv, req.SystemPrompt)
	}
}

func (e opencodeEngine) Exec(ctx context.Context, p agent.CLIPrep, req agent.RunOptions, sink wire.Sink) (wire.Result, error) {
	if err := agent.CheckCapabilities(e.Name(), req); err != nil {
		return p.Result, err
	}
	if err := refuseToolsOffEnv(req); err != nil {
		return p.Result, err
	}
	bin, err := e.Bin()
	if err != nil {
		return p.Result, err
	}
	return (hubDispatch{agent: e.Name()}).runStream(ctx, bin, p, req, sink)
}

// RenderSettings applies launch env and the run-only effort: --variant on 1.x, the -m model's #variant on 2.x.
func (e opencodeEngine) RenderSettings(ctx context.Context, s agent.Settings, env, argv []string) ([]string, []string, []string, func(), error) {
	env, argv, emulated, cleanup, err := e.BaseEngine.RenderSettings(ctx, s, env, argv)
	if err != nil {
		return env, argv, emulated, cleanup, err
	}
	return env, effortArgv(argv, s.Effort, env), emulated, cleanup, nil
}

var _ agent.LaunchStarter = opencodeEngine{}

// StartLaunch proves an interactive V2 launch's plugin first and attaches the TUI (--server); no proof keeps exec.
func (e opencodeEngine) StartLaunch(ctx context.Context, env, argv []string) ([]string, []string, func(), error) {
	proof := proofFromEnv(env)
	if proof.path == "" {
		return nil, nil, nil, nil
	}
	bin, err := e.Bin()
	if err != nil {
		return nil, nil, nil, err
	}
	req := agent.RunOptions{WorkDir: launchDir(argv)}
	base, password, stop, err := servePluginGate(ctx, bin, env, req, proof)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("opencode: launch refused: %w", err)
	}
	return append(slices.Clone(env), opencodeServerPasswordEnv+"="+password), append([]string{"--server", base}, argv...), stop, nil
}

// proofFromEnv is the V2 plugin proof the launch config carries; zero when it has none.
func proofFromEnv(env []string) pluginProof {
	var found pluginProof
	_, _ = mutateOpencodeConfigEnv(env, true, func(cfg map[string]any) {
		list, _ := cfg["plugins"].([]any)
		for _, it := range list {
			entry, _ := it.(map[string]any)
			opts, _ := entry["options"].(map[string]any)
			pr, _ := opts["proof"].(map[string]any)
			path, _ := pr["path"].(string)
			nonce, _ := pr["nonce"].(string)
			if path != "" && nonce != "" {
				found = pluginProof{path: path, nonce: nonce}
			}
		}
	})
	return found
}

// tuiValueFlags are the opencode TUI options whose next argument is their value, never the project positional.
var tuiValueFlags = map[string]bool{
	"-m": true, "--model": true, "-s": true, "--session": true, "-p": true, "--prompt": true, "--agent": true,
	"--port": true, "--hostname": true, "--log-level": true, "--variant": true, "--server": true, "--mdns-domain": true,
}

// launchDir is the TUI's project positional when it is an existing directory, else "" for the working directory.
func launchDir(argv []string) string {
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "--":
			if i+1 < len(argv) {
				return existingDir(argv[i+1])
			}
			return ""
		case strings.HasPrefix(a, "-"):
			if tuiValueFlags[a] || clusterTakesNext(a) {
				i++
			}
		default:
			return existingDir(a)
		}
	}
	return ""
}

// clusterTakesNext reports whether a short-option cluster such as -cm ends in a value flag with no attached value.
func clusterTakesNext(a string) bool {
	if len(a) < 3 || a[1] == '-' || strings.Contains(a, "=") {
		return false
	}
	for j := 1; j < len(a); j++ {
		if tuiValueFlags["-"+string(a[j])] {
			return j == len(a)-1
		}
	}
	return false
}

// existingDir is p when it names a directory, else "".
func existingDir(p string) string {
	if st, err := os.Stat(p); err == nil && st.IsDir() {
		return p
	}
	return ""
}

// opencodeChild loads the plugin and hook host over env/argv and builds the child; stop ends a V2 gate's server.
func opencodeChild(ctx context.Context, name, bin string, env, argv []string, prompt string, req agent.RunOptions) (*exec.Cmd, *retry.TailBuffer, *hookHost, func(failed bool), error) {
	if err := agent.CheckCapabilities(name, req); err != nil {
		return nil, nil, nil, nil, err
	}
	_, major, err := opencodeVersion()
	if err != nil {
		return nil, nil, nil, nil, retry.Fatal(name, err)
	}
	env, proof, plugged, err := opencodeApplyPluginFor(major, env, req)
	if err != nil {
		return nil, nil, nil, nil, retry.Fatal(name, err)
	}
	host := newHookHost(req)
	env = withHostedMarker(env, host)
	if plugged {
		// the plugin blocks for real; the host's copies would double-run them
		host.dropPlugin()
	}
	argv, err = host.before(argv, prompt)
	if err != nil {
		return nil, nil, nil, nil, retry.Fatal(name, err)
	}
	stop := func(bool) {}
	if proof.path != "" {
		// V2 only warns on a failed plugin load, so the run attaches to a server whose guard proved itself first
		var url, password, sid string
		if url, password, sid, stop, err = gatedServe(ctx, bin, env, req, proof); err != nil {
			return nil, nil, nil, nil, retry.Fatal(name, err)
		}
		argv, env = serverArgv(argv, url), append(slices.Clone(env), opencodeServerPasswordEnv+"="+password)
		if sid != "" { // a warm pair session: the run continues it on the session's model, location and env
			argv = sessionArgv(argv, sid)
		}
	}
	cmd, tail := agent.ChildCmd(ctx, bin, argv, env, req.WorkDir, "", req.KeepEnv, true)
	return cmd, tail, host, stop, nil
}

func (opencodeEngine) Login(_ context.Context, p *providers.Provider, model string, h *agent.Headless) (env, argv []string, err error) {
	if p.Provider != "github" {
		return nil, nil, errors.New("opencode: no subscription sign-in support")
	}
	if !OpencodeCopilotLoginPresent() {
		return nil, nil, errors.New("opencode: no GitHub Copilot login in opencode's stored logins; run `opencode auth login` and choose GitHub Copilot")
	}
	// interactive runs plain on its own login; headless pins -m
	if h == nil {
		return nil, nil, agent.ErrOwnLogin
	}
	if _, _, err := opencodeVersion(); err != nil {
		return nil, nil, err
	}
	env, argv = opencodeRun("github-copilot/"+opencodeModel(p, model), *h)
	return env, argv, nil
}

func (opencodeEngine) Wire(ctx context.Context, r agent.WireRoute, h *agent.Headless) (env, argv []string, err error) {
	return opencode(r.Provider, r.Dialect, r.Base, r.Model, r.Cred, r.Routed, h)
}

var _ agent.Authenticator = opencodeEngine{}

// AuthStatus is opencode's stored `opencode auth login` providers; a failed probe sets Err, never reads as logged out.
func (opencodeEngine) AuthStatus() providers.AuthState {
	names, err := opencodeLoginsErr()
	if len(names) == 0 {
		return providers.AuthState{Err: err}
	}
	return providers.AuthState{
		Present: true, Source: "opencode auth login: " + strings.Join(names, ", "), Method: providers.AuthCLI, Err: err,
	}
}

func (opencodeEngine) Plan(context.Context, providers.AuthState) providers.Subscription {
	return providers.Subscription{}
}

// Verify is presence-only: a probe error with no stored login is transient, not NeedsLogin.
func (e opencodeEngine) Verify(context.Context) (providers.AuthVerdict, string) {
	st := e.AuthStatus()
	switch {
	case st.Present:
		return providers.VerdictOK, st.Source
	case st.Err != nil:
		return providers.VerdictTransient, st.Err.Error()
	}
	return providers.VerdictNeedsLogin, ""
}

// PreRoute prefers opencode's own login (Go/Zen, else github-copilot) ahead of a session provider that could serve it.
func (opencodeEngine) PreRoute(_ context.Context, reg *providers.Registry, explicit bool) (providers.Target, string, bool, error) {
	if explicit {
		return providers.Target{}, "", false, nil
	}
	// opencode's own Go/Zen credential: launch plain on its own config
	if OpencodeOwnLoginPresent() {
		return providers.Target{}, "", true, agent.ErrOwnLogin
	}
	if gt, gnote, ok := opencodeCopilotTarget(reg); ok {
		return gt, gnote, true, nil
	}
	return providers.Target{}, "", false, nil
}

// LaunchEnv points every opencode launch at the tracked overlay; each error is a notice and opencode runs without it.
func (opencodeEngine) LaunchEnv() []string {
	env, err := opencodeCredential("opencode")
	var missing missingCredError
	// no login and no key is the Databricks-pinned norm, not news
	if err != nil && !errors.As(err, &missing) {
		fmt.Fprintln(agent.NoticeOut, "opencode:", err)
	}
	cfg, tui, err := agentconfig.WriteOpencodeOverlay(opencodeOverlayModels)
	if err != nil {
		fmt.Fprintln(agent.NoticeOut, "opencode: overlay:", err)
		return env
	}
	env = append(env, "OPENCODE_CONFIG="+cfg)
	v2 := opencodeIsV2()
	if v2 {
		if raw, rerr := os.ReadFile(tui); rerr == nil {
			if body := compactJSON(raw); body != "" {
				env = append(env, opencodeCLIConfigEnv+"="+body)
			}
		}
	} else {
		env = append(env, "OPENCODE_TUI_CONFIG="+tui)
	}
	if len(agentconfig.OpencodeSkillRoots("")) > 0 {
		if v2 {
			env = append(env, opencodeNoClaudeCodeSkills+"=1")
		} else {
			env = append(env, opencodeNoExternalSkills+"=1")
		}
	}
	return env
}

// compactJSON strips whitespace from raw JSON for a single-line env var without HTML-escaping; "" if invalid.
func compactJSON(raw []byte) string {
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return ""
	}
	return buf.String()
}

func (opencodeEngine) Presence(_ context.Context, c router.Cell) error {
	if id, _, found := strings.Cut(c.Model, "/"); found {
		_, err := opencodeCredential(id)
		return err
	}
	return nil
}

// OwnLogin uses stored login/config with argv only, adding inline config when tools are off.
func (opencodeEngine) OwnLogin(_ context.Context, h agent.Headless) (env, argv []string, err error) {
	if err := agent.CheckPrompt(h); err != nil {
		return nil, nil, err
	}
	if _, _, err := opencodeVersion(); err != nil {
		return nil, nil, err
	}
	env, argv = opencodeRun("", h)
	if cred, err := opencodeCredential("opencode"); err == nil {
		// the vault key when opencode stores no login of its own
		env = append(env, cred...)
	}
	// prepare's RenderSettings adds the launch env
	return env, argv, nil
}

func (opencodeEngine) Render(_ context.Context, _ *providers.Registry, _ providers.Selection, _ string, o agentconfig.RenderOptions, out io.Writer) (bool, error) {
	return renderOpenCodeOverlay(o, out)
}

func (opencodeEngine) RouteDetail(ctx context.Context) (string, bool) {
	reg, sel, selErr, ok := agent.LoadSelection()
	if !ok {
		return "", false
	}
	return opencodeRouteDetail(ctx, reg, sel, selErr), true
}

// opencodeSystemAgent is the custom agent whose prompt carries --system-prompt for opencode.
const opencodeSystemAgent = "harness-system"

// opencodeSystemPrompt merges a primary agent carrying --system-prompt into inline config and selects it with --agent.
func opencodeSystemPrompt(env, argv []string, prompt string) ([]string, []string) {
	env, _ = mutateOpencodeConfigEnv(env, true, func(cfg map[string]any) {
		agents, _ := cfg["agent"].(map[string]any)
		if agents == nil {
			agents = map[string]any{}
		}
		agents[opencodeSystemAgent] = map[string]any{"mode": "primary", "prompt": prompt}
		cfg["agent"] = agents
	})
	if len(argv) > 0 && argv[0] == "run" {
		argv = append([]string{"run", "--agent", opencodeSystemAgent}, argv[1:]...)
	}
	return env, argv
}

// opencodeAPIKeyEnv is the vault key a launch passes as env when opencode holds no stored `opencode` login.
const opencodeAPIKeyEnv = "OPENCODE_API_KEY"

// openCodeKeyEnv carries the credential (never argv); the config text names the variable, not the secret.
const openCodeKeyEnv = "HARNESS_OPENCODE_API_KEY"

// positional guards a dash-led prompt from flag parsing.
func positional(prompt string) []string {
	if strings.HasPrefix(prompt, "-") {
		return []string{"--", prompt}
	}
	return []string{prompt}
}

// OpencodeCredID maps a model's provider prefix to the opencode credential serving it; Go and Zen share `opencode`.
func OpencodeCredID(prefix string) string {
	if prefix == "opencode-go" {
		return "opencode"
	}
	return prefix
}

// opencodeCredential uses stored login then the opencode vault key via env only; missing credentials are errors.
func opencodeCredential(prefix string) (env []string, err error) {
	id := OpencodeCredID(prefix)
	logins, lerr := opencodeLoginsErr()
	if slices.Contains(logins, id) {
		return nil, nil
	}
	key, verr := opencodeVaultKey(id)
	if key != "" {
		return []string{opencodeAPIKeyEnv + "=" + key}, nil
	}
	// a locked or corrupt vault is not "no key"
	if verr != nil {
		return nil, fmt.Errorf("opencode: %s could not be read from the vault: %w", opencodeAPIKeyEnv, verr)
	}
	// a failed probe is not "no login": say so rather than sending the user to re-login
	if lerr != nil {
		return nil, fmt.Errorf("opencode logins could not be read: %w", lerr)
	}
	if id == "opencode" {
		return nil, missingCredError(fmt.Sprintf("opencode has no opencode login (opencode auth login) and no %s in the vault", opencodeAPIKeyEnv))
	}
	return nil, missingCredError(fmt.Sprintf("opencode has no %s login (opencode auth login)", id))
}

// missingCredError is opencodeCredential's plain no-login, no-key answer, as opposed to a failed read.
type missingCredError string

func (e missingCredError) Error() string { return string(e) }

// opencodeVaultKey is the vault's opencode API key for the `opencode` credential id, else ""; err is a failed read.
func opencodeVaultKey(id string) (string, error) {
	if id != "opencode" {
		return "", nil
	}
	v, _, err := vault.Lookup(opencodeAPIKeyEnv)
	return strings.TrimSpace(v), err
}

// ownLoginTTL bounds how long OpencodeOwnLoginPresent reuses an answer: one launch's route calls, not a later edit
const ownLoginTTL = 2 * time.Second

// ownLoginKeep keeps an answer for ownLoginTTL and a failed probe not at all.
func ownLoginKeep(_ bool, err error) time.Duration {
	if err != nil {
		return -1
	}
	return ownLoginTTL
}

// ownLoginKey is the auth state and key env an OpencodeOwnLoginPresent answer was computed under.
type ownLoginKey struct{ key, env string }

// InvalidateOpencodeAuth drops it; a probe in flight then is not kept
var ownLogin = paths.NewMemo[ownLoginKey, bool]("opencode.ownlogin")

// OpencodeOwnLoginPresent checks stored Go/Zen login or vault key, reusing the answer for ownLoginTTL.
func OpencodeOwnLoginPresent() bool {
	_, key := opencodeAuthKeys()
	ok, _ := ownLogin.Do(ownLoginKey{key, os.Getenv(opencodeAPIKeyEnv)}, ownLoginKeep,
		func() (bool, error) {
			_, err := opencodeCredential("opencode-go")
			if err != nil && !errors.As(err, new(missingCredError)) {
				// an unreadable login or vault is not an answer: do not keep it
				return false, err
			}
			return err == nil, nil
		})
	return ok
}

// nativeWebOff denies opencode's native web tools so a Databricks row's web use goes through the web_search MCP.
func nativeWebOff() map[string]any {
	return map[string]any{"webfetch": "deny", "websearch": "deny"}
}

// refuseToolsOffEnv refuses --env setting a name a toolless run's config owns: --env goes last and would replace it.
func refuseToolsOffEnv(req agent.RunOptions) error {
	if req.Tools {
		return nil
	}
	for _, kv := range req.Env {
		if k, _, _ := strings.Cut(kv, "="); k == opencodePermissionEnv || k == opencodeConfigEnv {
			return retry.Fatal("opencode", fmt.Errorf("--env %s: the tools-off config owns it; drop it from --env", k))
		}
	}
	return nil
}

// flagsOnly is argv up to the "--" separator: a prompt after it is data, never a flag.
func flagsOnly(argv []string) []string {
	if i := slices.Index(argv, "--"); i >= 0 {
		return argv[:i]
	}
	return argv
}

func init() {
	agent.Register(agent.Agent{Row: row, Driver: opencodeEngine{opencodeBase()},
		Hub: &agent.Hub{Start: HubStart, Dispatch: newHubDispatch,
			OwnPlan: func(id string) bool { return OpencodeCredID(id) == "opencode" }},
		Redactors: map[string]func(string) string{"OPENCODE_CONFIG_CONTENT": redactConfig}})
}

// row is opencode's roster entry: binary, dialects, capabilities, events and launch hints.
var row = agent.Schema{Name: "opencode", CLI: agent.CLI{
	Flags:       []string{"--format", "--session", "--title", "--auto", "--agent", "--print-logs", "--log-level", "--standalone"},
	LegacyFlags: []string{"--dir", "--variant"}, // 1.x only: 2.x takes the cwd and carries effort inside -m
	HelpArgv:    []string{"run", "--help"},
	Carry:       true,
	ScopedProxy: true,
	Binary:      "opencode", Dialects: []string{providers.ProtocolAnthropic, providers.ProtocolGemini, providers.ProtocolOpenAI},
	RouterSuffix: map[string]string{providers.ProtocolAnthropic: "", providers.ProtocolGemini: "/" + providers.ProtocolGemini,
		providers.ProtocolOpenAI: "/" + providers.ProtocolOpenAI, providers.ProtocolResponses: "/" + providers.ProtocolResponses},
	MaxVersion: "2.x", MaxReason: "3.x is untested with the harness opencode route",
	Caps: agent.Caps{Model: agent.Native, Provider: agent.Native, Effort: agent.Native, WorkDir: agent.Native, SessionID: agent.Native,
		Tools: agent.Native, Autonomous: agent.Native, Direct: agent.Native, Env: agent.Native,
		SystemPrompt: agent.Native, AppendSystemPrompt: agent.Emulated, OutputSchema: agent.Emulated, Persona: agent.Emulated},
	Events:       []string{wire.EventStart, wire.EventText, wire.EventToolUse, wire.EventToolResult, wire.EventRetry, wire.EventResult, wire.EventError},
	ResumeFormat: "opencode run --session %s", ModelsArgv: []string{"models"}, ReadNeedsTools: true,
	PromptVia: agent.PromptArgv, OwnLoginProfile: OwnLogin, PinIDs: providers.RouteOpencodeSubIDs, DirFlag: true, Hub: true, LoginArgv: []string{"opencode", "auth", "login"},
	ConfigureHint: "run `opencode auth login` and pick opencode Go or GitHub Copilot",
	CatalogUsage:  "model menu: list|add|remove|import|reset|check|sync",
	CatalogHint:   "Serving-only discovery: claude-code opencode catalog sync --profile P",
}}

// describeOpenCodeRoute: 1) opencode's own login (Go plan); 2) opencode's GitHub Copilot login; 3) none.
func describeOpenCodeRoute(reg *providers.Registry) agent.RouteInfo {
	if OpencodeOwnLoginPresent() {
		return agent.RouteInfo{Agent: "opencode", Route: agent.RouteOwnLogin, Provider: "opencode-go",
			Reason: "opencode's own opencode login (Go plan; OPENCODE_API_KEY from the vault when no stored login)", OK: true}
	}
	if OpencodeCopilotLoginPresent() {
		if p, ok := reg.LoginProfile("github", "copilot"); ok {
			if main, _, mok := opencodeCopilotModelIDs(reg); mok {
				return agent.RouteInfo{Agent: "opencode", Route: agent.RouteCopilotLogin, Provider: p.Name, Model: main,
					Reason: "opencode's own GitHub Copilot login (opencode auth login)", OK: true}
			}
			return agent.RouteInfo{Agent: "opencode", Route: agent.RouteCopilotLogin, Provider: p.Name,
				Reason: "opencode's own GitHub Copilot login, but no sonnet/haiku model configured for github-copilot"}
		}
	}
	return agent.RouteInfo{Agent: "opencode", Route: agent.RouteNone, Reason: "no route for opencode: " + row.CLI.ConfigureHint}
}

// opencodeRouteDetail reports configure restore routes, files and login booleans, never credentials.
func opencodeRouteDetail(ctx context.Context, reg *providers.Registry, sel providers.Selection, selErr error) string {
	own := OpencodeOwnLoginPresent()
	opencodeLogin := own || OpencodeCopilotLoginPresent()
	copilotCLILogin := agent.SchemaFor("copilot").LoginPresent()
	// a pinned profile is what a launch uses, as cli.go does
	pin, err := agent.PinnedProfile(ctx, "opencode")
	switch {
	case err != nil:
		selErr = err
	case pin != "":
		sel, selErr = providers.Select(reg, pin)
	// opencode's own Go/Zen credential serves the routed opencode dispatches, whatever the session provider
	case own:
		return fmt.Sprintf("provider=opencode-go dispatch=%s opencode_login=true copilot_cli_login=%v", agent.RouteOwnLogin, copilotCLILogin)
	}
	if selErr != nil {
		return fmt.Sprintf("opencode_login=%v copilot_cli_login=%v (%v)", opencodeLogin, copilotCLILogin, selErr)
	}
	target, _, err := agent.SchemaFor("opencode").ResolveTarget(ctx, agent.RunOptions{}, reg, sel, pin != "")
	if err != nil || target.Provider == nil {
		return fmt.Sprintf("opencode_login=%v copilot_cli_login=%v (%v)", opencodeLogin, copilotCLILogin, errText(err))
	}
	// the overlay, not opencode's own config
	file := filepath.Join(paths.StateDir(), "opencode", "opencode.json")
	if target.Provider.Provider != "github" {
		return fmt.Sprintf("provider=%s file=%s opencode_login=%v copilot_cli_login=%v", target.Provider.Name, file, opencodeLogin, copilotCLILogin)
	}
	mainID, smallID, ok := opencodeCopilotModelIDs(reg)
	if !ok {
		return fmt.Sprintf("provider=%s file=%s (no sonnet/haiku model configured) opencode_login=%v copilot_cli_login=%v", target.Provider.Name, file, opencodeLogin, copilotCLILogin)
	}
	// opus/sonnet/haiku here are github-copilot's own table (configure github), separate from COPILOT_MODEL.
	opusID := target.Provider.Models[models.Opus]
	return fmt.Sprintf("provider=%s model=github-copilot/%s small_model=github-copilot/%s opus/sonnet/haiku=%s/%s/%s file=%s opencode_login=%v copilot_cli_login=%v",
		target.Provider.Name, mainID, smallID, opusID, mainID, smallID, file, opencodeLogin, copilotCLILogin)
}

// errText is err's message, or "" for nil.
func errText(err error) string {
	if err != nil {
		return err.Error()
	}
	return ""
}

// withVariant is model with effort as its `#variant` suffix (opencode 2's -m form); "" or an existing variant stays.
func withVariant(model, effort string) string {
	if model == "" || effort == "" || strings.Contains(model, "#") {
		return model
	}
	return model + "#" + effort
}

// opencodeConfiguredModel is the model opencode picks without -m: env's inline config, else the overlay's cell.
func opencodeConfiguredModel(env []string) string {
	for _, kv := range slices.Backward(env) {
		body, ok := strings.CutPrefix(kv, opencodeConfigEnv+"=")
		if !ok {
			continue
		}
		var cfg struct {
			Model string `json:"model"`
		}
		if json.Unmarshal([]byte(body), &cfg) == nil && cfg.Model != "" {
			return cfg.Model
		}
	}
	if m, _, ok := opencodeOverlayModels(); ok {
		return m
	}
	return ""
}

// effortArgv adds the run effort: the model's #variant on 2.x, --variant on 1.x (unless argv already has one).
func effortArgv(argv []string, effort string, env []string) []string {
	if effort == "" || len(argv) == 0 || argv[0] != "run" {
		return argv
	}
	if opencodeIsV2() {
		return v2EffortArgv(argv, effort, env)
	}
	if slices.Contains(flagsOnly(argv), "--variant") {
		return argv
	}
	return slices.Insert(slices.Clone(argv), 1, "--variant", effort)
}

// v2EffortArgv suffixes #effort onto -m, --model or --model=; with none, -m names the configured model.
func v2EffortArgv(argv []string, effort string, env []string) []string {
	for i, a := range flagsOnly(argv) {
		if m, ok := strings.CutPrefix(a, "--model="); ok {
			argv = slices.Clone(argv)
			argv[i] = "--model=" + withVariant(m, effort)
			return argv
		}
		if (a == "-m" || a == "--model") && i+1 < len(argv) {
			argv = slices.Clone(argv)
			argv[i+1] = withVariant(argv[i+1], effort)
			return argv
		}
	}
	if m := withVariant(opencodeConfiguredModel(env), effort); m != "" {
		return slices.Insert(slices.Clone(argv), 1, "-m", m)
	}
	return argv
}
