package pi

import (
	"cmp"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
)

// providerName is the one provider models.json declares; the run has exactly one route.
const providerName = "run"

// noKey is the placeholder apiKey for an endpoint whose launch env carries no key variable.
const noKey = "none"

var piAPI = map[route.Wire]string{
	route.WireAnthropic: "anthropic-messages",
	route.WireOpenAI:    "openai-completions",
	route.WireResponses: "openai-responses",
	route.WireGemini:    "google-generative-ai",
}

// modelsJSON names the endpoint and the key variable by NAME; the key value never enters a file.
func modelsJSON(r route.Resolved, keyEnv string, facts PoolModelFacts) ([]byte, error) {
	api, ok := piAPI[r.Wire]
	if !ok {
		return nil, fmt.Errorf("pi: wire %q has no Pi api", r.Wire)
	}
	if r.Endpoint == "" {
		return nil, fmt.Errorf("pi: route %s has no endpoint", r.ID())
	}
	base := normalizeEndpoint(r.Wire, r.Endpoint)
	key := noKey
	if keyEnv != "" {
		key = "$" + keyEnv
	}
	facts.ContextWindow = cmp.Or(r.ContextWindow, facts.ContextWindow)
	facts.MaxTokens = cmp.Or(r.MaxOutput, facts.MaxTokens)
	model := poolModel(r.Wire, string(r.Model), facts) // the cold run sends what the warm pool would for this model
	model.Reasoning = r.Effort != ""
	prov := poolProviderJSON{BaseURL: base, API: api, APIKey: key, Models: []poolModelJSON{model}}
	return json.MarshalIndent(poolDocJSON{Schema: poolModelsSchema, Providers: map[string]poolProviderJSON{providerName: prov}}, "", " ")
}

// normalizeEndpoint prevents doubled version or leaf wire segments in Pi's provider baseUrl.
func normalizeEndpoint(wire route.Wire, endpoint string) string {
	base := strings.TrimRight(strings.TrimSpace(endpoint), "/")
	switch wire {
	case route.WireGemini: // Pi sets an empty apiVersion when baseUrl is given
		if !strings.HasSuffix(base, "/v1beta") && !strings.HasSuffix(base, "/v1") {
			base += "/v1beta"
		}
	case route.WireResponses:
		for strings.HasSuffix(base, "/responses") {
			base = strings.TrimSuffix(base, "/responses")
		}
	case route.WireOpenAI:
		for strings.HasSuffix(base, "/chat/completions") {
			base = strings.TrimSuffix(base, "/chat/completions")
		}
	case route.WireAnthropic:
		base = strings.TrimSuffix(base, "/v1/messages")
		base = strings.TrimSuffix(base, "/messages")
	}
	return base
}

// keyEnvName picks the credential variable's name from the launch env: the override, else the first key-like name.
func keyEnvName(override string, env []string) string {
	if override != "" {
		return override
	}
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		for _, suf := range []string{"_API_KEY", "_AUTH_TOKEN", "_TOKEN"} {
			if strings.HasSuffix(name, suf) {
				return name
			}
		}
	}
	return ""
}

// writeRunDir makes the private agent directory holding this run's models.json and optional settings.json.
func writeRunDir(root string, models, settings []byte) (string, error) {
	dir, err := os.MkdirTemp(root, "pi-run-")
	if err != nil {
		return "", fmt.Errorf("pi: run dir: %w", err)
	}
	if err := fsx.WriteAtomicNoSync(filepath.Join(dir, "models.json"), models, 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("pi: write models.json: %w", err)
	}
	if len(settings) > 0 {
		if err := fsx.WriteAtomicNoSync(filepath.Join(dir, "settings.json"), settings, 0o600); err != nil {
			_ = os.RemoveAll(dir)
			return "", fmt.Errorf("pi: write settings.json: %w", err)
		}
	}
	return dir, nil
}

// silentWait is how long Pi waits on a quiet request: models reason unseen for minutes, and the dispatch has a limit.
const silentWait = 20 * time.Minute

// settingsJSON holds Pi's idle limit, and its built-in codemode when that ability runs without a custom extension.
func settingsJSON(spec subagents.LaunchSpec, customExt string) []byte {
	doc := map[string]any{"httpIdleTimeoutMs": silentWait.Milliseconds()}
	if code, bound := codeAbility(spec.Abilities); bound && customExt == "" {
		mode := "on"
		if code == subagents.AbilityCodeOnly {
			mode = "only"
		}
		doc["codemode"] = map[string]any{"mode": mode}
	}
	raw, _ := json.Marshal(doc)
	return append(raw, '\n')
}

// isolation is Pi's own lockdown: nothing discovered from the work dir or the user's home.
var isolation = []string{"--no-context-files", "--no-mcp", "--no-approve", "--no-extensions", "--no-skills",
	"--no-prompt-templates", "--no-themes"}

// codeAbility returns the harness code-mode plan, if one is bound, as the strongest ask (code_only over code_mode).
func codeAbility(plans []subagents.AbilityPlan) (subagents.Ability, bool) {
	found, which := false, subagents.AbilityCodeMode
	for _, p := range plans {
		if (p.Ability != subagents.AbilityCodeMode && p.Ability != subagents.AbilityCodeOnly) || (p.Used != subagents.ViaHarness && p.Used != "") {
			continue
		}
		found = true
		if p.Ability == subagents.AbilityCodeOnly {
			which = subagents.AbilityCodeOnly
		}
	}
	return which, found
}

// resolveAbilities marks each harness code-mode plan applied; Pi uses CodeModeExt when set, else builtin:codemode.
func resolveAbilities(plans []subagents.AbilityPlan, _ string) []subagents.AbilityPlan {
	out := make([]subagents.AbilityPlan, len(plans))
	for i, p := range plans {
		out[i] = p
		if (p.Ability == subagents.AbilityCodeMode || p.Ability == subagents.AbilityCodeOnly) && (p.Used == subagents.ViaHarness || p.Used == "") {
			out[i].Applied, out[i].Reason = true, ""
		}
	}
	return out
}

// newSessionID is a random UUID (version 4): Pi takes any id and keeps the session file under it.
func newSessionID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("pi: session id: %w", err)
	}
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// promptFor prepares a prompt for Pi RPC: leading `/` is prefixed so Pi does not treat user text as a slash command,
// and runs with tools are told their working directory so models do not search from the filesystem root.
func promptFor(spec subagents.LaunchSpec) string {
	p := spec.Prompt
	if strings.HasPrefix(strings.TrimLeft(p, " \t"), "/") {
		p = "Task:\n" + p
	}
	if !spec.Tools || spec.Workdir == "" {
		return p
	}
	return p + "\n\nWorking directory: " + spec.Workdir +
		". Relative paths resolve against it; search inside it, never from the filesystem root."
}

// instructionArgs appends each existing file by path; Pi would take a missing path as literal prompt text.
func instructionArgs(files []string) []string {
	var argv []string
	for _, f := range files {
		if info, err := os.Stat(f); err == nil && info.Mode().IsRegular() {
			argv = append(argv, "--append-system-prompt", f)
		}
	}
	return argv
}

// inlineSystemMax is the largest SystemPrompt passed inline on argv; larger prompts ride a private temp file.
const inlineSystemMax = 4096

// writeSystemPromptFile writes long system prompts to dir/system.md so cold runs avoid large argv strings.
func writeSystemPromptFile(dir string, spec *subagents.LaunchSpec) error {
	if len(spec.SystemPrompt) <= inlineSystemMax {
		return nil
	}
	path := filepath.Join(dir, "system.md")
	if err := fsx.WriteAtomicNoSync(path, []byte(spec.SystemPrompt), 0o600); err != nil {
		return fmt.Errorf("pi: write system.md: %w", err)
	}
	spec.SystemPrompt = path
	return nil
}

func disallowsWrite(spec subagents.LaunchSpec) bool {
	return spec.ReadOnly || disallowsWriteTools(spec.DisallowedTools)
}

func disallowsWriteTools(disallowed []string) bool {
	for _, t := range disallowed {
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "write", "edit", "multiedit", "notebookedit":
			return true
		}
	}
	return false
}

// buildArgv is the whole Pi command line; the prompt goes over RPC stdin, never argv.
func (d *Driver) buildArgv(spec subagents.LaunchSpec, handbackExt string) []string {
	argv := append([]string{"--mode", "rpc"}, isolation...)
	argv = append(argv, "--provider", providerName, "--model", string(spec.Route.Model))
	if spec.Route.Effort != "" {
		argv = append(argv, "--thinking", string(spec.Route.Effort))
	}
	if spec.SessionID != "" && d.opts.SessionDir != "" { // Start names every run's session when a directory is set
		argv = append(argv, "--session-dir", d.opts.SessionDir, "--session-id", spec.SessionID)
	} else {
		argv = append(argv, "--no-session")
	}
	if spec.SystemPrompt != "" {
		argv = append(argv, "--append-system-prompt", spec.SystemPrompt)
	}
	if spec.Tools {
		argv = append(argv, instructionArgs(d.opts.Instructions)...)
	}
	if handbackExt != "" {
		argv = append(argv, "-e", handbackExt)
	}
	return appendToolArgv(argv, spec, d.opts.CodeModeExt, handbackExt != "")
}

func appendToolArgv(argv []string, spec subagents.LaunchSpec, customExt string, hasExt bool) []string {
	code, bound := codeAbility(spec.Abilities)
	tools, constrained := effectiveColdTools(spec)
	switch {
	case bound && customExt != "":
		argv = append(argv, "-e", customExt)
		if code == subagents.AbilityCodeOnly || (spec.Tools && constrained && len(tools) == 0) {
			return append(argv, "--no-builtin-tools")
		}
		if spec.Tools && constrained {
			return append(argv, "--tools", strings.Join(tools, ","))
		}
		return argv
	case bound && spec.Tools && constrained:
		argv = append(argv, "-e", "builtin:codemode")
		if len(tools) == 0 {
			return append(argv, "--tools", "codemode")
		}
		return append(argv, "--tools", strings.Join(append(tools, "codemode"), ","))
	case bound:
		return append(argv, "-e", "builtin:codemode", "--tools", "+codemode")
	case !spec.Tools, constrained && len(tools) == 0:
		if hasExt { // --no-tools would also disable the handback extension tool
			return append(argv, "--no-builtin-tools")
		}
		return append(argv, "--no-tools")
	case constrained:
		return append(argv, "--tools", strings.Join(tools, ","))
	default:
		return argv
	}
}

func effectiveColdTools(spec subagents.LaunchSpec) ([]string, bool) {
	readOnly := disallowsWrite(spec)
	allowed, hasAllowed := piAllowedTools(spec.AllowedTools)
	if !hasAllowed {
		if readOnly {
			return []string{"read", "bash", "grep", "find", "ls"}, true
		}
		return nil, false
	}
	var out []string
	for _, t := range allowed {
		if t == "codemode" || (readOnly && (t == "write" || t == "edit")) {
			continue
		}
		out = append(out, t)
	}
	return out, true
}
