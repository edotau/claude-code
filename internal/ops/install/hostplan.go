package install

import (
	"fmt"
	"path/filepath"
	"strings"
)

// HostAdapter declares an external host's supported setup surfaces; registration is one explicit table entry.
type HostAdapter struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	RegistrationAPI string `json:"registration_api,omitempty"`
	ProviderPaths   bool   `json:"provider_paths"`
	Registration    string `json:"registration"`
}

// HostAdapters returns independent metadata for the supported host handoffs without loading plugins.
func HostAdapters() []HostAdapter {
	return []HostAdapter{
		{ID: "t3", Name: "T3 Code", RegistrationAPI: "t3_mcp_server_update", ProviderPaths: true,
			Registration: "Use the supported MCP API with name=mcp.name and server={command,args,env,enabled:true}. " +
				"Select the intended environment/project scope. Inspect the existing harness entry first; retain foreign " +
				"settings and secret references. claude-code configure t3 --apply does this. Do not edit T3 settings.json."},
		{ID: "mcp", Name: "Generic MCP host",
			Registration: "Map the canonical stdio MCP spec through the host's documented API or settings UI. " +
				"Discover its schema and scope first; merge only the harness entry and retain foreign settings and secrets."},
	}
}

func bootstrapHost(id string) (HostAdapter, error) {
	if id == "" {
		id = "t3"
	}
	var names []string
	for _, host := range HostAdapters() {
		if id == host.ID {
			return host, nil
		}
		names = append(names, host.ID)
	}
	return HostAdapter{}, fmt.Errorf("unknown bootstrap host %q (want %s)", id, strings.Join(names, "|"))
}

// HostEntrypoint is a local launcher recommendation, not a claim about a host's selected provider instance.
type HostEntrypoint struct {
	Name   string `json:"name"`
	Path   string `json:"path"`
	Status Status `json:"status"`
	Use    string `json:"use"`
	Detail string `json:"detail,omitempty"`
}

func bootstrapEntrypoints(m BootstrapMachine, host HostAdapter) []HostEntrypoint {
	out := []HostEntrypoint{}
	if !host.ProviderPaths {
		return out
	}
	cc, dir := filepath.Join(m.BinDir, "claude-code"), filepath.Join(m.BinDir, "host")
	uses := map[string]string{
		"claude":        "Native Claude login; preserves host CLI flags.",
		"codex":         "Native Codex login; preserves app-server protocol.",
		"opencode":      "Native OpenCode login; preserves serve protocol.",
		"pi":            "Pi runner entry point; retain host RPC arguments.",
		"codex-unified": "Optional unified native ChatGPT and Databricks app-server; requires an enabled route.",
	}
	for _, name := range []string{"claude", "codex", "opencode", "pi", "codex-unified"} {
		step := inspectSetupShim(name, filepath.Join(dir, name), cc)
		out = append(out, HostEntrypoint{Name: name, Path: step.Path, Status: step.Status, Use: uses[name], Detail: step.Reason})
	}
	for _, step := range inspectHostDirectory(dir, cc) {
		name := strings.TrimPrefix(step.Name, "host/")
		if _, known := uses[name]; known {
			continue
		}
		out = append(out, HostEntrypoint{Name: name, Path: step.Path, Status: step.Status, Detail: step.Reason,
			Use: "Existing routed entry point; select only for the intended provider/profile and a supported host protocol."})
	}
	return out
}

// BootstrapCommand is a reviewable argv vector; the plan never executes it or launches paid inference.
type BootstrapCommand struct {
	Phase   string            `json:"phase"`
	Summary string            `json:"summary"`
	Command string            `json:"command"`
	Args    []string          `json:"args"`
	Env     map[string]string `json:"env"`
}

func bootstrapCommands(m BootstrapMachine) []BootstrapCommand {
	cc, env := filepath.Join(m.BinDir, "claude-code"), bootstrapEnvironment(m)
	return []BootstrapCommand{
		{Phase: "local", Summary: "Preview shared projections after core installation; reads the installed config checkout.",
			Command: cc, Args: []string{"agents", "sync", "--dry-run", "--format", "json"}, Env: env},
		{Phase: "local", Summary: "Apply reviewed local projections through existing sync; external hosts are separate.",
			Command: cc, Args: []string{"agents", "sync"}, Env: bootstrapEnvironment(m)},
		{Phase: "verify", Summary: "Inspect local instructions, hooks, MCP configs and launcher reachability.",
			Command: cc, Args: []string{"doctor", "agent-setup"}, Env: bootstrapEnvironment(m)},
		{Phase: "verify", Summary: "Inspect the local context database without upgrading it.",
			Command: cc, Args: []string{"doctor", "ctxstore"}, Env: bootstrapEnvironment(m)},
		{Phase: "verify", Summary: "Inspect core hook and mod wiring.",
			Command: cc, Args: []string{"doctor", "hooks", "mods"}, Env: bootstrapEnvironment(m)},
	}
}

// BootstrapAction identifies work that belongs to the core installer, host API, user or a new running session.
type BootstrapAction struct {
	Phase  string `json:"phase"`
	Method string `json:"method"`
	Detail string `json:"detail"`
}

func bootstrapActions(m BootstrapMachine, host HostAdapter) []BootstrapAction {
	actions := []BootstrapAction{
		{Phase: "core", Method: "existing-installer", Detail: "Resolve failed prerequisites using bootstrap.sh or " +
			"make install from the source checkout. Keep existing settings and vault; acquire native CLIs and " +
			"authenticate through their supported flows. This plan has installed nothing."},
		{Phase: "host", Method: host.RegistrationAPI, Detail: host.Registration},
		{Phase: "host", Method: "manual", Detail: "Ensure the host process sees this machine's home, config and " +
			"native CLI PATH. Absolute MCP command paths avoid shell lookup; they do not repair a GUI process's PATH. " +
			"Recompute this plan on each remote/WSL machine; do not copy local paths there."},
		{Phase: "session", Method: "manual", Detail: "Reconnect the harness MCP server or start a fresh host session. " +
			"Verify initialize and tools/list, then a read-only harness tool. Existing sessions retain their launch " +
			"environment. Local file checks do not prove host selection, a live MCP connection or model inference."},
	}
	if actions[1].Method == "" {
		actions[1].Method = "manual"
	}
	if host.ProviderPaths {
		actions = append(actions, BootstrapAction{Phase: "host", Method: "manual",
			Detail: "Inspect provider instances in the host UI and select a healthy provider_entrypoints path for " +
				"each intended instance. Preserve model IDs, login, arguments and routing choices. No supported " +
				"provider-settings API is assumed; native hooks and protocols differ by vendor."})
	}
	if m.BinDir != filepath.Join(m.Home, ".claude", "bin") || m.Root != m.ConfigDir {
		actions = append(actions, BootstrapAction{Phase: "local", Method: "manual", Detail: "Custom layout: the MCP " +
			"spec uses the selected paths, but shared sync reads the installed config checkout and generates host " +
			"launchers only under $HOME/.claude/bin. Review skipped projections; do not treat absent launchers as installed."})
	}
	return actions
}
