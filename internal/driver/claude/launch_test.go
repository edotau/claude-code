package claude

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/paths/pathstest"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// TestMain runs in the hermetic host (hosttest), so an inherited COWORKER_OVERLAY or HARNESS_* pin never steers a plan.
func TestMain(m *testing.M) { os.Exit(hosttest.Main(m)) }

// hermetic isolates config, pins and seams; userProviders is an optional vault overlay/providers document.
func hermetic(t *testing.T, userProviders string) {
	t.Helper()
	for _, kv := range os.Environ() { // the launching shell's own session env must not steer the plan
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "ANTHROPIC_") || strings.HasPrefix(k, "CLAUDE_") || strings.HasPrefix(k, "HARNESS_") {
			t.Setenv(k, "")
		}
	}
	hosttest.HermeticEnv(t)
	vault.DisableSyncForTests()
	t.Setenv("HARNESS_VAULT_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if userProviders != "" {
		vaulttest.Put(t, vault.Overlay, "providers", userProviders)
	}
	oldFind, oldSelf := findClaude, selfBinary
	findClaude = func() (string, error) { return "/opt/claude", nil }
	selfBinary = func() (string, error) { return "/opt/bin/claude-code", nil }
	t.Cleanup(agent.StubRouter("http://127.0.0.1:4000"))
	stubMint(t, func(context.Context, []string, int) (string, error) { return "cct_HERMETIC", nil })
	t.Cleanup(func() { findClaude, selfBinary = oldFind, oldSelf })
}

func TestConfigDirEnvIsDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for dir, want := range map[string]bool{"": false, filepath.Join(home, ".claude"): true,
		filepath.Join(home, ".claude") + "/": true, filepath.Join(home, "wt"): false} {
		t.Setenv("CLAUDE_CONFIG_DIR", dir)
		if got := configDirEnvIsDefault(); got != want {
			t.Errorf("CLAUDE_CONFIG_DIR=%q: got %v, want %v", dir, got, want)
		}
	}
}

// gwProviders is a direct (non-router) anthropic-protocol gateway keyed by TEST_GW_KEY.
const gwProviders = `{"fallback": [], "providers": {"anthropic": {"gw": {"protocol": "anthropic", "base_url": "https://gw.example/anthropic",
	"auth": {"type":"key", "env": "TEST_GW_KEY"}, "headers": {"X-B": "2", "X-A": "1"},
	"models": {"opus": "claude-opus-4-6", "haiku": "claude-haiku-4-5"}}}}}`

// The built-in /model rows ship as-is: a launch env carries no ANTHROPIC_DEFAULT_*_MODEL_DESCRIPTION of ours.
func TestClaudeLaunchSetsNoModelDescriptions(t *testing.T) {
	hermetic(t, gwProviders)
	t.Setenv("TEST_GW_KEY", fakeToken)
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "gw"}, []string{"-p", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	for k := range p.Set {
		if strings.HasPrefix(k, "ANTHROPIC_DEFAULT_") && strings.HasSuffix(k, "_MODEL_DESCRIPTION") {
			t.Errorf("launch env sets %s", k)
		}
	}
}

// Direct route: the provider's own base URL, sorted headers and apiKeyHelper overlay; the key never enters the plan.
func TestClaudeDirectLaunchPlan(t *testing.T) {
	hermetic(t, gwProviders)
	t.Setenv("TEST_GW_KEY", fakeToken)
	before, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "gw"}, []string{"-p", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"ANTHROPIC_BASE_URL": "https://gw.example/anthropic", "ANTHROPIC_CUSTOM_HEADERS": "X-A: 1\nX-B: 2",
		"ANTHROPIC_DEFAULT_OPUS_MODEL": "claude-opus-4-6", "ANTHROPIC_DEFAULT_HAIKU_MODEL": "claude-haiku-4-5",
		"MAX_THINKING_TOKENS": "31999", "CLAUDE_CODE_DISABLE_ADAPTIVE_THINKING": "1",
		"CLAUDE_CODE_API_KEY_HELPER_TTL_MS": "300000", providers.EnvSessionProfile: "gw"}
	assertDirectLaunchEnv(t, p, want)
	if !slices.Contains(p.Unset, oauthKey) || !slices.Equal(p.Argv, []string{"--settings", overlayFile(p).Path, "-p", "hi"}) {
		t.Errorf("unset %q argv %q", p.Unset, p.Argv)
	}
	if !strings.Contains(string(overlayFile(p).Data), `"/opt/bin/claude-code resolve --secret --profile gw"`) {
		t.Errorf("overlay %s", overlayFile(p).Data)
	}
	var buf bytes.Buffer
	p.Print(&buf)
	if strings.Contains(buf.String()+string(overlayFile(p).Data)+strings.Join(p.Argv, " "), fakeToken) {
		t.Errorf("the key reached the plan:\n%s", buf.String())
	}
	after, err := providers.Load()
	if err != nil || !reflect.DeepEqual(before.Providers["gw"], after.Providers["gw"]) {
		t.Errorf("registry provider mutated by the launch: %v", err)
	}
}

func assertDirectLaunchEnv(t *testing.T, p agent.Plan, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if p.Set[k] != v {
			t.Errorf("%s = %q, want %q", k, p.Set[k], v)
		}
	}
}

// Routed route: an openai-protocol profile goes through the loopback router, carrying only the agent header.
func TestClaudeRoutedLaunchPlan(t *testing.T) {
	hermetic(t, `{"providers": {"openai": {"ollama": {"protocol": "openai", "base_url": "http://127.0.0.1:11434/v1",
		"auth": {"type": "none"}, "models": {"opus": "qwen3-coder", "sonnet": "qwen3-coder", "haiku": "qwen3-coder"}}}}}`)
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "ollama"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:4000/p/ollama", "ANTHROPIC_DEFAULT_OPUS_MODEL": "qwen3-coder",
		"ANTHROPIC_CUSTOM_HEADERS": "X-Claude-Code-Agent: claude", "CLAUDE_CODE_DISABLE_1M_CONTEXT": "1", providers.EnvSessionProfile: "ollama"}
	for k, v := range want {
		if p.Set[k] != v {
			t.Errorf("%s = %q, want %q", k, p.Set[k], v)
		}
	}
	if m := p.Set["ANTHROPIC_MODEL"]; m != "qwen3-coder" {
		t.Errorf("ANTHROPIC_MODEL = %q, want the profile's default id", m)
	}
	if !strings.Contains(string(overlayFile(p).Data), "claude-code resolve --secret --proxy") || !regexp.MustCompile(`overlay-ollama-proxy-[0-9a-f]{12}\.json$`).MatchString(overlayFile(p).Path) {
		t.Errorf("overlay %s at %s", overlayFile(p).Data, overlayFile(p).Path)
	}
}

// A headless dispatch's identity rides the proxy headers so the proxy's credential mint applies it.
func TestClaudeRoutedLaunchCarriesIdentity(t *testing.T) {
	hermetic(t, `{"providers": {"openai": {"ollama": {"protocol": "openai", "base_url": "http://127.0.0.1:11434/v1",
		"auth": {"type": "none"}, "models": {"opus": "qwen3-coder", "sonnet": "qwen3-coder", "haiku": "qwen3-coder"}}}}}`)
	ctx := providers.WithIdentity(context.Background(), providers.IdentityHeadless)
	p, err := claudePlan(ctx, agent.LaunchOptions{Provider: "ollama"}, []string{"-p", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := p.Set["ANTHROPIC_CUSTOM_HEADERS"], "X-Claude-Code-Agent: claude\nX-Claude-Code-Identity: headless"; got != want {
		t.Errorf("headers = %q, want %q", got, want)
	}
}

// Print masks credential-named env values and leaves a plain quoted argv value readable.
func TestClaudePlanPrintRedactsSecrets(t *testing.T) {
	hermetic(t, gwProviders)
	t.Setenv("TEST_GW_KEY", fakeToken)
	const quoted = "blurfle-quoted-argv-mash"
	args := []string{"-p", `{"x-key" = "` + quoted + `"}`}
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "gw"}, args)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	p.Print(&buf)
	out := buf.String()
	if strings.Contains(out, fakeToken) {
		t.Errorf("Print leaked the credential-named value:\n%s", out)
	}
	for _, w := range []string{
		`"` + quoted + `"`, "set      ANTHROPIC_CUSTOM_HEADERS=<redacted>", "ANTHROPIC_DEFAULT_OPUS_MODEL=claude-opus-4-6",
	} {
		if !strings.Contains(out, w) {
			t.Errorf("Print missing %q:\n%s", w, out)
		}
	}
}

func TestClaudeAnthropicDefaultOmitsBaseURL(t *testing.T) {
	hermetic(t, `{"fallback": []}`)
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "anthropic"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Set["ANTHROPIC_BASE_URL"]; ok {
		t.Error("api.anthropic.com should not be pinned as ANTHROPIC_BASE_URL")
	}
	if len(p.Warnings) == 0 {
		t.Error("expected a missing-credential warning")
	}
}

func TestClaudePassthrough(t *testing.T) {
	hermetic(t, "")
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "ultra"}, []string{"--resume"})
	if err != nil {
		t.Fatal(err)
	}
	if hasKeyHelper(p) {
		t.Errorf("passthrough must not set an apiKeyHelper: %q %s", p.Argv, overlayFile(p).Data)
	}
	// Interactive: the setup-token is withheld so Remote Control sees the /login credential.
	if !slices.Contains(p.Unset, oauthKey) || p.Set[oauthKey] != "" {
		t.Error("interactive passthrough must withhold CLAUDE_CODE_OAUTH_TOKEN")
	}
	t.Setenv(oauthKey, "blurfle-oat-test")
	h, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "ultra"}, []string{"-p", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(h.Unset, oauthKey) {
		t.Error("headless passthrough must keep CLAUDE_CODE_OAUTH_TOKEN")
	}
	assertEntrypointUnset(t, p, h)
	// The built-in fallback does not route a login: a loopback base URL would disable Remote Control.
	if _, ok := p.Set["ANTHROPIC_BASE_URL"]; ok || p.Set["ANTHROPIC_CUSTOM_HEADERS"] != "" {
		t.Errorf("passthrough must launch direct: base %q headers %q", p.Set["ANTHROPIC_BASE_URL"], p.Set["ANTHROPIC_CUSTOM_HEADERS"])
	}
	t.Run("reject vendor login", testClaudeRejectsVendorLogin)
}

func assertEntrypointUnset(t *testing.T, interactive, headless agent.Plan) {
	t.Helper()
	if !slices.Contains(headless.Unset, "CLAUDE_CODE_ENTRYPOINT") || slices.Contains(interactive.Unset, "CLAUDE_CODE_ENTRYPOINT") {
		t.Error("headless must drop CLAUDE_CODE_ENTRYPOINT, interactive must keep it")
	}
}

func testClaudeRejectsVendorLogin(t *testing.T) {
	t.Helper()
	if _, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "chatgpt"}, nil); err == nil || !strings.Contains(err.Error(), "claude-code codex") {
		t.Errorf("a vendor-login provider must not back Claude Code: %v", err)
	}
}

// --model takes an alias (the alias's own resolution, so pins apply), a version or a wire id
func TestClaudeModelFlag(t *testing.T) {
	hermetic(t, `{"providers": {"openai": {"ollama": {"protocol": "openai", "base_url": "http://127.0.0.1:11434/v1", "auth": {"type": "none"},
		"models": {"opus": "qwen3-coder", "sonnet": "qwen3-sonnet", "haiku": "qwen3-haiku"}}}}}`)
	for _, tc := range []struct {
		name string
		o    agent.LaunchOptions
		want map[string]string
	}{
		{"alias keeps the alias's own model", agent.LaunchOptions{Provider: "ollama", Model: "sonnet"},
			map[string]string{"ANTHROPIC_MODEL": "qwen3-sonnet", "ANTHROPIC_DEFAULT_OPUS_MODEL": "qwen3-coder"}},
		{"verb alias with a wire id fills that alias", agent.LaunchOptions{Provider: "ollama", Alias: "sonnet", Model: "qwen3:30b"},
			map[string]string{"ANTHROPIC_MODEL": "qwen3:30b", "ANTHROPIC_DEFAULT_SONNET_MODEL": "qwen3:30b", "ANTHROPIC_DEFAULT_OPUS_MODEL": "qwen3-coder"}},
		{"bare wire id fills opus", agent.LaunchOptions{Provider: "ollama", Model: "qwen3-x"},
			map[string]string{"ANTHROPIC_MODEL": "qwen3-x", "ANTHROPIC_DEFAULT_OPUS_MODEL": "qwen3-x"}},
		{"a family overrides the verb alias", agent.LaunchOptions{Provider: "ollama", Alias: "haiku", Model: "claude-sonnet-5-5"},
			map[string]string{"ANTHROPIC_MODEL": "claude-sonnet-5-5", "ANTHROPIC_DEFAULT_HAIKU_MODEL": "qwen3-haiku"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, err := claudePlan(context.Background(), tc.o, nil)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tc.want {
				if p.Set[k] != v {
					t.Errorf("%s = %q, want %q (set %d)", k, p.Set[k], v, len(p.Set))
				}
			}
			if p.Set[providers.EnvSessionProfile] != "ollama" {
				t.Errorf("%s = %q, want ollama", providers.EnvSessionProfile, p.Set[providers.EnvSessionProfile])
			}
		})
	}
}

// A refusal reaches the user as a usage error without the route prefix.
func TestAcceptLaunchModelRefusal(t *testing.T) {
	hermetic(t, `{}`)
	cold := &providers.Provider{Name: "cold", Preset: providers.PresetDatabricks, Host: "https://cold.example.com"}
	err := acceptLaunchModel(cold, "zeta-8")
	var u *agent.UsageError
	if !errors.As(err, &u) || !strings.HasPrefix(err.Error(), "--model zeta-8: zeta-8: cold has no fresh listing") {
		t.Fatalf("err = %v, want the refusal without the route prefix", err)
	}
}

// A prefixed --model is refused as usage with the model named once, not "--model x: model x: ...".
func TestAcceptLaunchModelPrefixNamedOnce(t *testing.T) {
	hermetic(t, `{}`)
	err := acceptLaunchModel(&providers.Provider{Name: "cold", Preset: providers.PresetDatabricks}, "auto:opus")
	if _, ok := errors.AsType[*agent.UsageError](err); !ok || strings.Count(fmt.Sprint(err), "auto:opus") != 1 {
		t.Fatalf("err = %v, want one usage refusal naming auto:opus once", err)
	}
}

// The overlay is shared across sessions, so a scratch build must not become every session's apiKeyHelper.
func TestHelperBinPrefersInstalled(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	if got := helperBin("/tmp/scratch/claude-code"); got != "/tmp/scratch/claude-code" {
		t.Errorf("nothing installed: %q", got)
	}
	bin := filepath.Join(dir, "bin", "claude-code")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := helperBin("/tmp/scratch/claude-code"); got != bin {
		t.Errorf("installed binary must win: %q", got)
	}
}

// Every launch, routed or direct, exports CLAUDE_PROFILE so the session's statusline stays on its own provider.
func TestLaunchExportsHarnessProvider(t *testing.T) {
	hermetic(t, `{"fallback": [], "providers": {"anthropic": {"gw": {"protocol": "anthropic", "base_url": "https://gw.example/anthropic",
		"auth": {"type":"key", "env": "TEST_GW_KEY"}, "models": {"opus": "claude-opus-4-6"}}},
		"openai": {"ollama": {"protocol": "openai", "base_url": "http://127.0.0.1:11434/v1", "auth": {"type": "none"},
		"models": {"opus": "qwen3-coder", "sonnet": "qwen3-coder", "haiku": "qwen3-coder"}}}}}`)
	t.Setenv("TEST_GW_KEY", "secret-value")
	for _, name := range []string{"gw", "ollama"} { // direct, routed
		p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: name}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Set[providers.EnvSessionProfile]; got != name {
			t.Errorf("%s: %s = %q, want %q", name, providers.EnvSessionProfile, got, name)
		}
	}
}

// A shell ANTHROPIC_MODEL/BASE_URL beats the vault model pin and survives the wipe; credentials are still scrubbed.
func TestClaudeShellEndpointBeatsVault(t *testing.T) {
	hermetic(t, `{"fallback": [], "providers": {"anthropic": {"gw": {"protocol": "anthropic", "base_url": "https://gw.example/anthropic",
		"auth": {"type":"key", "env": "TEST_GW_KEY"}, "models": {"opus": "claude-opus-4-6"}}}}}`)
	t.Setenv("TEST_GW_KEY", "k")
	if err := vault.SetAgentRecord("claude", vault.AgentRecord{Model: "opus"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_MODEL", "shell-model")
	t.Setenv("ANTHROPIC_BASE_URL", "https://shell.example")
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "gw"}, []string{"-p", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	env := p.Env([]string{"ANTHROPIC_MODEL=shell-model", "ANTHROPIC_BASE_URL=https://shell.example", "ANTHROPIC_AUTH_TOKEN=stale"})
	for _, w := range []string{"ANTHROPIC_MODEL=shell-model", "ANTHROPIC_BASE_URL=https://shell.example"} {
		if !slices.Contains(env, w) {
			t.Errorf("env lost %s: %d", w, len(env))
		}
	}
	if slices.Contains(env, "ANTHROPIC_AUTH_TOKEN=stale") {
		t.Error("credential survived the scrub")
	}
}

func TestClaudeShellEndpointDropsInheritedOAuth(t *testing.T) {
	hermetic(t, "")
	t.Setenv("ANTHROPIC_BASE_URL", "https://shell.example")
	t.Setenv(oauthKey, "test-inherited-oauth")
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "ultra"}, []string{"-p", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	env := p.Env(os.Environ())
	if !slices.Contains(env, "ANTHROPIC_BASE_URL=https://shell.example") {
		t.Fatal("foreign shell endpoint was not preserved")
	}
	for _, kv := range env {
		if strings.HasPrefix(kv, oauthKey+"=") {
			t.Fatal("inherited OAuth token reached the foreign endpoint child environment")
		}
	}
}

func TestClaudeShellEndpointGetsNoProfileCredential(t *testing.T) {
	hermetic(t, `{"fallback": [], "providers": {"anthropic": {"gw": {"protocol": "anthropic", "base_url": "https://gw.example/anthropic",
		"auth": {"type":"key", "env": "TEST_GW_KEY"}, "models": {"opus": "claude-opus-4-6"}}}}}`)
	t.Setenv("TEST_GW_KEY", "k")
	t.Setenv("ANTHROPIC_BASE_URL", "https://shell.example")
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "gw"}, []string{"-p", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	if hasKeyHelper(p) {
		t.Errorf("foreign ANTHROPIC_BASE_URL still gets the profile apiKeyHelper: argv %q overlay %s", p.Argv, overlayFile(p).Data)
	}
	if _, ok := p.Set["ANTHROPIC_CUSTOM_HEADERS"]; ok {
		t.Error("foreign ANTHROPIC_BASE_URL still gets the harness headers")
	}
	if !sameEndpoint("https://GW.example/anthropic/", "https://gw.example/anthropic") || sameEndpoint("https://gw.example:8443", "https://gw.example") {
		t.Error("sameEndpoint must ignore host case and a trailing slash, but not a port")
	}
}

// TestAnthropicOAuthWithheldFromShellEndpoint: --oauth must not inject the vault token for a foreign shell base URL.
func TestAnthropicOAuthWithheldFromShellEndpoint(t *testing.T) {
	hermetic(t, `{"fallback": [], "providers": {"anthropic": {"ultra": {"protocol": "anthropic", "provider": "anthropic",
		"base_url": "https://api.anthropic.com", "auth": {"type":"cli"}, "models": {"opus": "claude-opus-4-6"}}}}}`)
	t.Setenv("ANTHROPIC_BASE_URL", "https://shell.example")
	o, rest, err := parseAnthropicArgs([]string{"--oauth", "-p", "hi"})
	if err != nil {
		t.Fatal(err)
	}
	p, err := anthropicPlan(context.Background(), o, rest, "vault-oauth-token")
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range p.Set {
		if v == "vault-oauth-token" {
			t.Fatalf("vault OAuth token sent to a foreign shell endpoint under %s", k)
		}
	}
}

// TestKeepShellEndpointDefaultBase: a shell base equal to the default Anthropic endpoint is not foreign.
func TestKeepShellEndpointDefaultBase(t *testing.T) {
	for _, tc := range []struct {
		base    string
		foreign bool
	}{{"https://api.anthropic.com", false}, {"https://API.anthropic.com/", false}, {"https://shell.example", true}} {
		t.Setenv("ANTHROPIC_BASE_URL", tc.base)
		plan := agent.Plan{Set: map[string]string{}, Files: []agent.LaunchFile{{Path: "/tmp/ov.json"}}, Argv: []string{"--settings", "/tmp/ov.json"}}
		keepShellEndpoint(context.Background(), &plan, agent.LaunchOptions{})
		if plan.ForeignBase != tc.foreign || (len(plan.Files) == 0) != tc.foreign {
			t.Errorf("base %q: ForeignBase=%v files=%v, want foreign=%v", tc.base, plan.ForeignBase, plan.Files, tc.foreign)
		}
	}
}

// TestKeepShellEndpointInheritedProxyBase: an enclosing session's /p/<other> base never displaces this launch's own.
func TestKeepShellEndpointInheritedProxyBase(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:18765/p/prod")
	plan := agent.Plan{Set: map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:18765/p/dev"}, Files: []agent.LaunchFile{{Path: "/tmp/ov.json"}},
		Argv: []string{"--settings", "/tmp/ov.json"}}
	keepShellEndpoint(context.Background(), &plan, agent.LaunchOptions{})
	if plan.ForeignBase || len(plan.Files) == 0 || plan.Set["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:18765/p/dev" {
		t.Errorf("inherited proxy base won: foreign=%v files=%v set=%q", plan.ForeignBase, plan.Files, plan.Set["ANTHROPIC_BASE_URL"])
	}
	if slices.Contains(plan.Keep, "ANTHROPIC_BASE_URL") {
		t.Error("inherited proxy base kept through the scrub")
	}
}

// TestKeepShellEndpointDispatchTaggedBase: a launch under a /d/<id>-tagged parent base keeps its proxy credential.
func TestKeepShellEndpointDispatchTaggedBase(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:18765/d/20261113T222949.044-claude/p/dev")
	plan := agent.Plan{Set: map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:18765/p/dev"}, Files: []agent.LaunchFile{{Path: "/tmp/ov.json"}},
		Argv: []string{"--settings", "/tmp/ov.json"}}
	keepShellEndpoint(context.Background(), &plan, agent.LaunchOptions{})
	if plan.ForeignBase || len(plan.Files) == 0 || slices.Contains(plan.Keep, "ANTHROPIC_BASE_URL") {
		t.Errorf("tagged parent base read as foreign: foreign=%v files=%v keep=%v", plan.ForeignBase, plan.Files, plan.Keep)
	}
}

// TestKeepShellEndpointOtherPortProxyBase: a loopback /p/ base on another port is the user's override, not inherited.
func TestKeepShellEndpointOtherPortProxyBase(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:9999/p/prod")
	plan := agent.Plan{Set: map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:18765/p/dev"}, Files: []agent.LaunchFile{{Path: "/tmp/ov.json"}},
		Argv: []string{"--settings", "/tmp/ov.json"}}
	keepShellEndpoint(context.Background(), &plan, agent.LaunchOptions{})
	if !plan.ForeignBase || len(plan.Files) != 0 || !slices.Contains(plan.Keep, "ANTHROPIC_BASE_URL") {
		t.Errorf("other-port base overridden: foreign=%v files=%v keep=%v", plan.ForeignBase, plan.Files, plan.Keep)
	}
}

// TestClaudePlanReadsRunSnapshot: a plan decides the shell endpoint from its run snapshot, not the process env.
func TestClaudePlanReadsRunSnapshot(t *testing.T) {
	hermetic(t, gwProviders)
	for _, tc := range []struct {
		name, ambient, run string
		foreign            bool
	}{
		{"snapshot base is foreign", "", "https://shell.example", true},
		{"ambient base is not the run's", "https://shell.example", "", false},
	} {
		t.Setenv("ANTHROPIC_BASE_URL", tc.ambient)
		ctx := proc.WithValues(context.Background(), proc.Values{"ANTHROPIC_BASE_URL": tc.run})
		p, err := claudePlan(ctx, agent.LaunchOptions{Provider: "gw"}, nil)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if p.ForeignBase != tc.foreign || slices.Contains(p.Keep, "ANTHROPIC_BASE_URL") != tc.foreign {
			t.Errorf("%s: ForeignBase=%v keep=%v, want foreign=%v", tc.name, p.ForeignBase, p.Keep, tc.foreign)
		}
	}
}

func overlayFile(p agent.Plan) agent.LaunchFile {
	if len(p.Files) == 0 {
		return agent.LaunchFile{}
	}
	return p.Files[0]
}

// TestKeepShellEndpointSessionProxyBaseToFirstParty
func TestKeepShellEndpointSessionProxyBaseToFirstParty(t *testing.T) {
	t.Setenv("CLAUDE_PROFILE", "prod")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:18765/p/prod")
	orig := readProxyState
	readProxyState = func() (proxy.State, error) { return proxy.State{Port: 18765}, nil }
	t.Cleanup(func() { readProxyState = orig })
	plan := agent.Plan{Set: map[string]string{}, Files: []agent.LaunchFile{{Path: "/tmp/ov.json"}}, Argv: []string{"--settings", "/tmp/ov.json"}}
	keepShellEndpoint(context.Background(), &plan, agent.LaunchOptions{})
	if plan.ForeignBase || len(plan.Files) == 0 || slices.Contains(plan.Keep, "ANTHROPIC_BASE_URL") {
		t.Errorf("session proxy base kept: foreign=%v files=%v keep=%v", plan.ForeignBase, plan.Files, plan.Keep)
	}
}

// A nested claude whose shell base is a scoped proxy (not the shared port) keeps its credential.
func TestKeepShellEndpointScopedProxyBaseKeepsCredential(t *testing.T) {
	orig := listScopes
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	port := ln.Addr().(*net.TCPAddr).Port
	t.Setenv("ANTHROPIC_BASE_URL", fmt.Sprintf("http://127.0.0.1:%d/p/qa", port))
	start, _ := proc.StartTime(os.Getpid())
	listScopes = func() ([]proxy.Scope, error) { return []proxy.Scope{{Port: port, PID: os.Getpid(), Start: start}}, nil }
	t.Cleanup(func() { listScopes = orig })
	plan := agent.Plan{Set: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "tok", "ANTHROPIC_BASE_URL": "http://127.0.0.1:18765/p/qa"}}
	keepShellEndpoint(context.Background(), &plan, agent.LaunchOptions{})
	if plan.ForeignBase || plan.Set["CLAUDE_CODE_OAUTH_TOKEN"] != "tok" {
		t.Errorf("scoped base dropped credential: foreign=%v set=%v", plan.ForeignBase, plan.Set)
	}
	if scopeAlive(proxy.Scope{Port: port, PID: os.Getpid(), Start: "other"}) || scopeAlive(proxy.Scope{Port: port, PID: 1 << 30}) {
		t.Error("a changed start time or unprobeable pid must read as stale")
	}
	ln.Close()
	if !closedPortReadsStale(t, port, start) {
		t.Error("a closed listener must read as stale")
	}
}

// closedPortReadsStale retries fresh closed ports: a parallel test may rebind one; a dial-blind check fails all.
func closedPortReadsStale(t *testing.T, port int, start string) bool {
	for range 5 {
		if !scopeAlive(proxy.Scope{Port: port, PID: os.Getpid(), Start: start}) {
			return true
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port = ln.Addr().(*net.TCPAddr).Port
		ln.Close()
	}
	return false
}

// From a direct Databricks session (serving route, no proxy) an ultra launch drops that base and keeps its own login.
func TestKeepShellEndpointSessionRouteBaseToFirstParty(t *testing.T) {
	hermetic(t, `{"providers":{"databricks":{"qa":{"preset":"databricks","host":"https://qa.cloud.databricks.com","auth":{"type":"pat"}}}}}`)
	t.Setenv("CLAUDE_PROFILE", "qa")
	t.Setenv("ANTHROPIC_BASE_URL", "https://qa.cloud.databricks.com/serving-endpoints/anthropic/")
	plan := agent.Plan{Set: map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "tok"}}
	keepShellEndpoint(context.Background(), &plan, agent.LaunchOptions{})
	if plan.ForeignBase || plan.Set["CLAUDE_CODE_OAUTH_TOKEN"] == "" || slices.Contains(plan.Keep, "ANTHROPIC_BASE_URL") {
		t.Errorf("session route base kept: foreign=%v token=%v keep=%v", plan.ForeignBase, plan.Set["CLAUDE_CODE_OAUTH_TOKEN"] != "", plan.Keep)
	}
}

// An interactive plan carries the record's effort, launch.args and launch.env; a typed --effort replaces the record's.
func TestClaudeInteractiveRendersRecord(t *testing.T) {
	const dbx = `{"providers":{"databricks":{"qa":{"preset":"databricks","host":"https://qa.cloud.databricks.com","auth":{"type":"pat"}}}}}`
	rec := vault.AgentRecord{Effort: "high", Launch: &vault.AgentLaunch{Env: []string{"FOO_LAUNCH=1",
		"ANTHROPIC_SMALL_FAST_MODEL=elsewhere"}, Args: []string{"--launch-arg"}}}
	t.Setenv("WORKTREE_MODE", "off") // the record, not the quick lane, is under test
	for _, prof := range []string{"ultra", "qa"} {
		hermetic(t, dbx)
		plan := func(args ...string) agent.Plan {
			p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: prof}, args)
			if err != nil {
				t.Fatal(err)
			}
			return p
		}
		checkArgv(t, prof+" no record", plan().Argv, nil, []string{"--effort", "--launch-arg"})
		if err := vault.SetAgentRecord("claude", rec); err != nil {
			t.Fatal(err)
		}
		p := plan()
		checkArgv(t, prof+" record", p.Argv, []string{"--launch-arg --effort high"}, []string{"--permission"})
		if p.Set["FOO_LAUNCH"] != "1" || p.Set["ANTHROPIC_SMALL_FAST_MODEL"] != "" {
			t.Errorf("%s: set %d, want FOO_LAUNCH=1 and no wiped launch.env name", prof, len(p.Set))
		}
		checkArgv(t, prof+" typed", plan("--effort=low").Argv, []string{"--launch-arg --effort=low"}, []string{"--effort high"})
		checkArgv(t, prof+" prompt", plan("--", "--effort").Argv, []string{"--effort high -- --effort"}, nil)
		checkArgv(t, prof+" headless", plan("--print").Argv, nil, []string{"--effort", "--launch-arg"})
	}
}

// Bare `anthropic` (no --profile) goes through claudePlan(), so a refused record is a warning there too.
func TestAnthropicRendersRecord(t *testing.T) {
	hermetic(t, "")
	if err := vault.SetAgentRecord("claude", vault.AgentRecord{Effort: "high"}); err != nil {
		t.Fatal(err)
	}
	p, err := anthropicPlan(context.Background(), anthropicOptions{}, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	checkArgv(t, "anthropic", p.Argv, []string{"--effort high"}, nil)
	if err := vault.SetAgentRecord("claude", vault.AgentRecord{Effort: "turbo"}); err != nil {
		t.Fatal(err)
	}
	if p, err = anthropicPlan(context.Background(), anthropicOptions{}, nil, ""); err != nil {
		t.Fatal(err)
	}
	checkArgv(t, "refused record", p.Argv, nil, []string{"--effort"})
	if !slices.ContainsFunc(p.Warnings, func(w string) bool { return strings.Contains(w, "stored agent settings not applied") }) {
		t.Errorf("refused record: warnings %q, want the not-applied notice", p.Warnings)
	}
}

// An invalid stored record on an interactive launch applies the built-ins with exactly one notice, even in --print-env.
func TestClaudeInteractiveRefusedRecordOneNotice(t *testing.T) {
	hermetic(t, "")
	if err := vault.SetAgentRecord("claude", vault.AgentRecord{Effort: "turbo"}); err != nil {
		t.Fatal(err)
	}
	var notices bytes.Buffer
	orig := agent.NoticeOut
	agent.NoticeOut = &notices
	t.Cleanup(func() { agent.NoticeOut = orig })
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "ultra"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkArgv(t, "refused record", p.Argv, nil, []string{"--effort"})
	var shown bytes.Buffer
	p.Print(&shown)
	const want = "stored agent settings not applied: "
	if n := strings.Count(notices.String(), want) + strings.Count(shown.String(), want); n != 1 {
		t.Errorf("notice shown %d times (stderr %q, print-env %q), want once", n, notices.String(), shown.String())
	}
	if len(p.Warnings) != 1 || !strings.HasPrefix(p.Warnings[0], "claude "+want) || !strings.HasSuffix(p.Warnings[0], "; built-in defaults used") {
		t.Errorf("warnings %q, want one launchSettings-shaped notice", p.Warnings)
	}
}

// armDBX is two workspaces behind a fallback ladder, so a dev launch goes through the loopback proxy.
const armDBX = `{"fallback":["qa"],"providers":{"databricks":{
	"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"pat"}},
	"qa":{"preset":"databricks","host":"https://qa.cloud.databricks.com","auth":{"type":"pat"}}}}}`

// A proxied child holds a session token bound to this pid, never the secret: unarmed {dev, fallback qa}, armed {dev}.
func TestClaudeProxyCarriesSessionToken(t *testing.T) {
	hermetic(t, armDBX)
	const tok = "cct_ARM_TEST"
	var minted []string
	stubMint(t, func(_ context.Context, profiles []string, pid int) (string, error) {
		minted = append(minted, strings.Join(profiles, ","))
		if pid != os.Getpid() {
			t.Errorf("token bound to pid %d, want this process %d", pid, os.Getpid())
		}
		return tok, nil
	})
	for _, c := range []struct{ name, overlay, mint string }{
		{"unarmed", "", "dev,qa"},
		{"armed", `{"provider":"databricks","profile":"dev"}`, "dev"},
	} {
		t.Setenv("COWORKER_OVERLAY", c.overlay)
		agent.ResetSessionTokens()
		minted = nil
		p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "dev"}, []string{"-p", "hi"})
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Set[ProxyKeyEnv]; got != tok || !slices.Equal(minted, []string{c.mint}) {
			t.Errorf("%s: %s is the minted token = %v (len %d), mints %v, want [%s]", c.name, ProxyKeyEnv, got == tok,
				len(got), minted, c.mint)
		}
		assertProxiedNoSecret(t, c.name, p)
	}
}

// assertProxiedNoSecret: p routes /p/dev through the resolve --proxy helper and no env value holds the router secret.
func assertProxiedNoSecret(t *testing.T, name string, p agent.Plan) {
	t.Helper()
	secret, err := proxy.ClientSecret()
	if err != nil {
		t.Fatal(err)
	}
	helper := string(overlayFile(p).Data)
	if base := p.Set["ANTHROPIC_BASE_URL"]; base != "http://127.0.0.1:4000/p/dev" || !strings.Contains(helper, "resolve --secret --proxy") {
		t.Errorf("%s: base = %q, overlay %s; want /p/dev and the resolve --secret --proxy helper", name, base, helper)
	}
	for k, v := range p.Set {
		if strings.Contains(v, secret) {
			t.Errorf("%s: %s carries the router secret", name, k)
		}
	}
}

// An alias on another profile widens an unarmed token to that profile; armed, the token stays on the confined one.
func TestClaudeProxyTokenCoversAliasProfiles(t *testing.T) {
	hermetic(t, strings.Replace(armDBX, `"fallback":["qa"]`, `"fallback":[]`, 1)) // qa is reachable only as an alias
	var minted []string
	stubMint(t, func(_ context.Context, profiles []string, _ int) (string, error) {
		minted = append(minted, strings.Join(profiles, ","))
		return "cct_SCOPED", nil
	})
	reg, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	dev := reg.Providers["dev"]
	sel := providers.Selection{Provider: dev, Aliases: map[string]providers.Target{
		models.Opus: {Provider: dev, Model: "databricks-claude-opus-5-5"},
		"sonnet":    {Provider: reg.Providers["qa"], Model: "databricks-claude-sonnet-5"},
	}}
	for _, c := range []struct{ name, overlay, mint string }{
		{"unarmed", "", "dev,qa"},
		{"armed", `{"provider":"databricks","profile":"dev"}`, "dev"},
	} {
		t.Setenv("COWORKER_OVERLAY", c.overlay)
		agent.ResetSessionTokens()
		minted = nil
		plan := agent.Plan{Set: map[string]string{}}
		if _, _, err := configureClaudeProxy(t.Context(), sel, dev, false, "/opt/bin/claude-code", &plan); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(minted, []string{c.mint}) || plan.Set[ProxyKeyEnv] != "cct_SCOPED" {
			t.Errorf("%s: mints %v, token set %v; want [%s]", c.name, minted, plan.Set[ProxyKeyEnv] != "", c.mint)
		}
	}
}

// A confinement carried in the launch context (no process env) fences the token like the env one does.
func TestClaudeProxyTokenFencedByContextOverlay(t *testing.T) {
	hermetic(t, armDBX)
	var minted []string
	stubMint(t, func(_ context.Context, profiles []string, _ int) (string, error) {
		minted = append(minted, strings.Join(profiles, ","))
		return "cct_SCOPED", nil
	})
	reg, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	ctx := proc.WithValues(t.Context(), proc.Values{"COWORKER_OVERLAY": `{"provider":"databricks","profile":"dev"}`})
	if _, err := proxyToken(ctx, "http://127.0.0.1:1", providers.Selection{Provider: reg.Providers["dev"]}); err != nil || !slices.Equal(minted, []string{"dev"}) {
		t.Fatalf("confined to dev: mints %v, err %v; want [dev]", minted, err)
	}
	if _, err := proxyToken(ctx, "http://127.0.0.1:1", providers.Selection{Provider: reg.Providers["qa"]}); err == nil || len(minted) != 1 {
		t.Fatalf("confined to dev, qa asked: mints %v, err %v; want a refusal and no mint", minted, err)
	}
}

// A failed mint aborts the launch; the child is never handed the router secret instead.
func TestClaudeProxyMintFailureAbortsLaunch(t *testing.T) {
	hermetic(t, armDBX)
	stubMint(t, func(context.Context, []string, int) (string, error) {
		return "", errors.New("too many live session tokens")
	})
	_, err := claudePlan(t.Context(), agent.LaunchOptions{Provider: "dev"}, []string{"-p", "hi"})
	if err == nil || !strings.Contains(err.Error(), "too many live session tokens") {
		t.Fatalf("claudePlan err = %v, want the mint failure", err)
	}
}

// A Databricks launch never had Remote Control, so it does not warn about losing it, interactive or headless.
func TestClaudeDatabricksLaunchSkipsRemoteControlWarning(t *testing.T) {
	hermetic(t, armDBX)
	const warn = "Remote Control is unavailable through the proxy; launch a direct login session to keep it"
	for _, tc := range []struct {
		args []string
		want bool
	}{{nil, false}, {[]string{"-p", "hi"}, false}} {
		p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "dev"}, tc.args)
		if err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(p.Warnings, warn); got != tc.want {
			t.Errorf("args %q: warned = %v, want %v (warnings %q)", tc.args, got, tc.want, p.Warnings)
		}
	}
}

// The auto-mode classifier is pinned to the profile's Sonnet, never Opus or Fable; an ignored Sonnet 5.5 is not.
func TestAutoModeModelNeverAboveSonnet(t *testing.T) {
	hermetic(t, `{"providers": {"databricks": {"dbx": {"preset": "databricks", "host": "https://example.cloud.databricks.com",
		"auth": {"type": "none"}}},
		"anthropic": {"old": {"protocol": "anthropic", "base_url": "https://gw.example/anthropic", "auth": {"type": "none"},
		"models": {"opus": "claude-opus-5-5", "sonnet": "claude-sonnet-4-6", "haiku": "claude-haiku-5-5"}},
		"new": {"protocol": "anthropic", "base_url": "https://gw2.example/anthropic", "auth": {"type": "none"},
		"models": {"opus": "claude-opus-5-5", "sonnet": "claude-sonnet-5-5", "haiku": "claude-haiku-5-5"}}}}}`)
	for profile, want := range map[string]string{
		"dbx": "",                  // Sonnet 5.5 is ignored; the proxy swaps Claude Code's default Sonnet 5 to the profile's Sonnet
		"old": "claude-sonnet-4-6", // a usable Sonnet is pinned
		"new": "claude-haiku-5-5",  // Sonnet 5.5 ignored, default unserved on a gateway: Haiku, never Opus
	} {
		sel, err := providers.Select(mustRegistry(t), profile)
		if err != nil {
			t.Fatal(err)
		}
		plan := agent.Plan{Set: map[string]string{}}
		setModelAliasEnv(&plan, sel)
		got := plan.Set["CLAUDE_CODE_AUTO_MODE_MODEL"]
		if got != want {
			t.Errorf("%s: auto-mode model = %q, want %q", profile, got, want)
		}
		if got == "" && !slices.Contains(plan.Unset, "CLAUDE_CODE_AUTO_MODE_MODEL") {
			t.Errorf("%s: an inherited auto-mode model is not unset", profile)
		}
	}
}

// stubMint swaps agent.MintSession for mint over an empty session-token cache, restoring both after t.
func stubMint(t *testing.T, mint func(context.Context, []string, int) (string, error)) {
	orig := agent.MintSession
	agent.MintSession = mint
	agent.ResetSessionTokens()
	t.Cleanup(func() { agent.MintSession = orig; agent.ResetSessionTokens() })
}

// Armed, every claude launch in one process shares one session token per profile, so a batch never fills the cap.
func TestClaudeArmLaunchesMintOnce(t *testing.T) {
	hermetic(t, armDBX)
	mints := 0
	stubMint(t, func(context.Context, []string, int) (string, error) { mints++; return "cct_ONCE", nil })
	t.Setenv("COWORKER_OVERLAY", `{"provider":"databricks","profile":"dev"}`)
	for range 3 {
		p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "dev"}, []string{"-p", "hi"})
		if err != nil || p.Set[ProxyKeyEnv] != "cct_ONCE" {
			t.Fatalf("armed launch: err %v, session token set %v", err, p.Set[ProxyKeyEnv] != "")
		}
	}
	if mints != 1 {
		t.Errorf("3 armed launches minted %d session tokens, want 1", mints)
	}
}

// Every dev launch goes through /p/dev on a session token, armed or not.
func TestClaudeArmHeadlessAlwaysProxied(t *testing.T) {
	hermetic(t, `{"fallback":[],"providers":{"databricks":{"dev":{"preset":"databricks",
		"host":"https://dev.cloud.databricks.com","auth":{"type":"key","env":"DEV_WS_TOKEN"}}}}}`)
	stubMint(t, func(context.Context, []string, int) (string, error) { return "cct_ARM_dev", nil })
	launch := func(args ...string) agent.Plan {
		p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "dev"}, args)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	const proxied = "http://127.0.0.1:4000/p/dev"
	if p := launch("-p", "hi"); p.Set["ANTHROPIC_BASE_URL"] != proxied || p.Set[ProxyKeyEnv] != "cct_ARM_dev" {
		t.Errorf("unarmed headless base = %q, want %s with the session token", p.Set["ANTHROPIC_BASE_URL"], proxied)
	}
	t.Setenv("COWORKER_OVERLAY", `{"provider":"databricks","profile":"dev"}`)
	p := launch("-p", "hi")
	if p.Set["ANTHROPIC_BASE_URL"] != proxied || p.Set[ProxyKeyEnv] != "cct_ARM_dev" {
		t.Errorf("armed headless: base %q, session token set %v; want /p/dev and the token", p.Set["ANTHROPIC_BASE_URL"], p.Set[ProxyKeyEnv] != "")
	}
	if !strings.Contains(string(overlayFile(p).Data), "resolve --secret --proxy") {
		t.Errorf("armed headless helper %s, want resolve --secret --proxy", overlayFile(p).Data)
	}
	if p := launch(); p.Set["ANTHROPIC_BASE_URL"] != proxied || p.Set[ProxyKeyEnv] != "cct_ARM_dev" {
		t.Errorf("armed interactive base = %q, session token set %v; want %s and the token", p.Set["ANTHROPIC_BASE_URL"], p.Set[ProxyKeyEnv] != "", proxied)
	}
}

// An armed login session routed through the proxy sends the session token, not the router secret, in its own header.
func TestClaudeArmPassthroughHeaderIsSessionToken(t *testing.T) {
	hermetic(t, armDBX)
	const tok = "cct_ARM_TEST"
	stubMint(t, func(context.Context, []string, int) (string, error) { return tok, nil })
	t.Setenv("COWORKER_OVERLAY", `{"provider":"databricks","profile":"dev"}`)
	reg, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	ultra := reg.Providers["ultra"]
	plan := agent.Plan{Set: map[string]string{}}
	if _, _, err := configureClaudeProxy(context.Background(), providers.Selection{Provider: ultra}, ultra, true, "/opt/bin/claude-code", &plan); err != nil {
		t.Fatal(err)
	}
	if hdrs := plan.Set["ANTHROPIC_CUSTOM_HEADERS"]; !strings.Contains(hdrs, proxy.ClientHeader+": "+tok) {
		t.Errorf("armed passthrough: the client header carries the session token = false (headers len %d)", len(hdrs))
	}
}

func TestClaudeBinaryPrefersPATHOverVersions(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	versions := filepath.Join(os.Getenv("HOME"), ".local", "share", "claude", "versions")
	if err := os.MkdirAll(versions, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, version := range []string{"2.0.9", "2.0.14"} {
		if err := os.WriteFile(filepath.Join(versions, version), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := pathstest.FakeVendorOutsideConfig(t, "claude", "")
	t.Setenv("PATH", filepath.Dir(bin))
	got, err := ClaudeBinary()
	if err != nil || got != bin {
		t.Fatalf("ClaudeBinary = %q, %v; want %q", got, err, bin)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(versions, "2.0.14")
	got, err = ClaudeBinary()
	if err != nil || got != want {
		t.Fatalf("without a PATH claude = %q, %v; want %q", got, err, want)
	}
}

func TestClaudeBinarySkipsBinDirLauncher(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	launcher := pathstest.FakeVendor(t, "claude", "")
	t.Setenv("PATH", filepath.Dir(launcher))
	if bin, err := ClaudeBinary(); err == nil || !strings.Contains(err.Error(), "not found on PATH") || bin != "" {
		t.Fatalf("ClaudeBinary = %q, %v; want not found despite the bin/claude launcher", bin, err)
	}
}

func TestClaudeBinaryBinDirOverrideSkipsInstalledVersions(t *testing.T) {
	hosttest.SkipOnWindows(t, "sh scripts, symlinks or errno")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	versions := filepath.Join(os.Getenv("HOME"), ".local", "share", "claude", "versions")
	if err := os.MkdirAll(versions, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(versions, "2.0.14"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(paths.AgentBinDirEnv, t.TempDir())
	if got, err := ClaudeBinary(); err == nil || got != "" {
		t.Fatalf("ClaudeBinary = %q, %v; want error, no fallback to the installed claude", got, err)
	}
}

func TestTakeAsBeatsProfileIdentity(t *testing.T) {
	as, rest, err := providers.TakeAs([]string{"--model", "x", "--as", "sp", "--", "--as", "user"})
	if err != nil || as != providers.IdentitySP {
		t.Fatalf("as=%q err=%v", as, err)
	}
	if len(rest) != 5 || rest[3] != "--as" {
		t.Fatalf("rest=%v", rest)
	}
	// the flag wins over a profile set to user
	if got, _ := providers.ResolveIdentity(providers.IdentityUser, as); got != providers.IdentitySP {
		t.Fatalf("resolved %q", got)
	}
	if _, _, err := providers.TakeAs([]string{"--as=bogus"}); err == nil {
		t.Fatal("bogus accepted")
	}
	if err := agent.ValidateAs("sp", "codex"); err == nil {
		t.Fatal("--as accepted for codex")
	}
}

// `<alias> --help` runs claude's own help; a profile with no model for the alias must not refuse it.
func TestLaunchClaudeHelpSkipsModelLookup(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	pathstest.FakeNativeClaude(t, `[ "$1" = --help ] && echo FAKE-CLAUDE-HELP`)
	code, out, errOut := hosttest.CaptureOutput(t, func() int { return Launch("nosuchalias", []string{"--help"}) })
	if code != 0 || !strings.Contains(out, "FAKE-CLAUDE-HELP") {
		t.Fatalf("Launch(--help) = %d, stdout %q, stderr %q; want 0 and claude's help", code, out, errOut)
	}
}

// Only a lone help flag takes the shortcut; a subcommand's --help goes through to claude.
func TestBareHelpKeepsSubcommandHelp(t *testing.T) {
	for args, want := range map[string]bool{"--help": true, "-h": true, "mcp --help": false, "-p hi --help": false} {
		if got := bareHelp(strings.Fields(args)); got != want {
			t.Errorf("bareHelp(%q) = %v, want %v", args, got, want)
		}
	}
}

// Each served alias is remapped and ANTHROPIC_MODEL is always set; Fable on Databricks is Claude Code's own Fable id.
func TestSessionModelEnvPerProfile(t *testing.T) {
	hermetic(t, `{"providers": {"databricks": {"dbx": {"preset": "databricks", "host": "https://example.cloud.databricks.com",
		"base_url": "https://example.cloud.databricks.com/serving-endpoints/anthropic", "auth": {"type": "none"},
		"models": {"opus": "databricks-claude-opus-5-5", "sonnet": "databricks-claude-sonnet-5-5"}}},
		"anthropic": {"gw": {"protocol": "anthropic", "base_url": "https://gw.example/anthropic", "auth": {"type": "none"},
		"models": {"opus": "claude-opus-4-6", "fable": "claude-fable-5-2"}}}}}`)
	rows := func(profile string) map[string]string {
		sel, err := providers.Select(mustRegistry(t), profile)
		if err != nil {
			t.Fatal(err)
		}
		plan, err := newClaudePlan("claude", agent.LaunchOptions{Provider: profile}, sel, false)
		if err != nil {
			t.Fatal(err)
		}
		return plan.Set
	}
	for profile, want := range map[string][]string{
		"dbx": {"OPUS", "SONNET", "HAIKU", "FABLE"}, "gw": {"OPUS", "FABLE"},
	} {
		got := rows(profile)
		for _, slot := range []string{"FABLE", "OPUS", "SONNET", "HAIKU"} {
			if _, ok := got["ANTHROPIC_DEFAULT_"+slot+"_MODEL"]; ok != slices.Contains(want, slot) {
				t.Errorf("%s %s remap present = %v: %v", profile, slot, ok, got)
			}
		}
		if got["ANTHROPIC_MODEL"] == "" || got["ANTHROPIC_MODEL"] != got["ANTHROPIC_DEFAULT_OPUS_MODEL"] {
			t.Errorf("%s ANTHROPIC_MODEL = %q, want the opus id %q", profile, got["ANTHROPIC_MODEL"], got["ANTHROPIC_DEFAULT_OPUS_MODEL"])
		}
	}
	vaulttest.SetRecord(t, "claude", "aliases.sonnet", "databricks-claude-sonnet-5-5")
	if got := rows("dbx"); got["ANTHROPIC_DEFAULT_SONNET_MODEL"] != "databricks-claude-sonnet-5-5" {
		t.Errorf("sonnet pin: %v", got)
	}
}

// A Databricks Fable launch with a non-Fable pin sends the canonical Fable id, which the proxy routes to Anthropic.
func TestSetMainModelFableOnDatabricksKeepsFable(t *testing.T) {
	dbx := &providers.Provider{Name: "dbx", Preset: providers.PresetDatabricks, Host: "https://x.cloud.databricks.com"}
	sel := providers.Selection{Provider: dbx, Aliases: map[string]providers.Target{
		models.Fable: {Provider: dbx, Model: "databricks-claude-opus-5-5", Pinned: true}}}
	plan := agent.Plan{Set: map[string]string{}}
	if err := setMainModel(&plan, sel, dbx, models.Fable); err != nil {
		t.Fatal(err)
	}
	if got := plan.Set["ANTHROPIC_MODEL"]; got != "claude-fable-5-2" {
		t.Errorf("ANTHROPIC_MODEL = %q, want claude-fable-5-2", got)
	}
}

func mustRegistry(t *testing.T) *providers.Registry {
	t.Helper()
	reg, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// The /model picker lists the profile's served aliases by its ids; Databricks also shows Fable, labelled Anthropic.
func TestClaudeLaunchModelPickerIsTheProfilesLineup(t *testing.T) {
	hermetic(t, `{"providers":{"databricks":{
	"dev":{"preset":"databricks","host":"https://dev.cloud.databricks.com","auth":{"type":"none"}}},
	"anthropic":{"gw":{"protocol":"anthropic","base_url":"https://gw.example/anthropic","auth":{"type":"none"},
	"models":{"opus":"claude-opus-4-6","fable":"claude-fable-5-2"}}}}}`)
	for profile, want := range map[string][]string{
		"dev": {"Opus", "Sonnet", "Haiku", "Fable (Anthropic)"}, "gw": {"Fable", "Opus"},
	} {
		p, err := claudePlan(t.Context(), agent.LaunchOptions{Provider: profile}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			ModelPicker struct {
				Options []struct{ Model, Label string }
				Replace bool `json:"replaceBuiltInOptions"`
			}
		}
		if err := json.Unmarshal(overlayFile(p).Data, &doc); err != nil {
			t.Fatal(err)
		}
		var labels []string
		for _, o := range doc.ModelPicker.Options {
			labels = append(labels, o.Label)
			if o.Model != p.Set["ANTHROPIC_DEFAULT_"+strings.ToUpper(strings.Fields(o.Label)[0])+"_MODEL"] {
				t.Errorf("%s: row %s model %q is not the remap id", profile, o.Label, o.Model)
			}
		}
		slices.Sort(labels)
		slices.Sort(want)
		if !doc.ModelPicker.Replace || !slices.Equal(labels, want) {
			t.Errorf("%s: picker %v replace=%v, want %v", profile, labels, doc.ModelPicker.Replace, want)
		}
	}
}

func TestClaudeArgvFlagsAreDeclared(t *testing.T) {
	t.Setenv("WORKTREE_MODE", "off") // the quick lane's --worktree is not under test
	hermetic(t, gwProviders)
	t.Setenv("TEST_GW_KEY", fakeToken)
	budget := 1.0
	req := agent.RunOptions{BudgetUSD: &budget, NoPersist: true, DebugFile: "log",
		SystemPrompt: "system", AppendSystemPrompt: "append", OutputSchema: "{}", SessionID: "s1",
		Persona: &agent.Schema{Name: "fixture", Prompt: "prompt"}}
	for _, live := range []bool{false, true} {
		for _, tools := range []bool{false, true} {
			req.Tools, req.NoTools = tools, !tools
			argv := append(claudeStreamArgs(req, live), toolArgs(req)...)
			st := agent.Settings{Headless: true, Tools: tools, Effort: "high"}
			_, argv, _, cleanup, err := claudeAgent.RenderSettings(t.Context(), st, nil, argv)
			cleanup()
			if err != nil {
				t.Fatal(err)
			}
			if got := row.CLI.Undeclared(argv); len(got) > 0 {
				t.Errorf("live=%v tools=%v: undeclared %v", live, tools, got)
			}
		}
	}
	p, err := claudePlan(t.Context(), agent.LaunchOptions{Provider: "gw"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := row.CLI.Undeclared(p.Argv); len(got) > 0 {
		t.Errorf("interactive: undeclared %v", got)
	}
}

// hasKeyHelper reports an apiKeyHelper in the plan's --settings layer (the autoMode layer alone is not one).
func hasKeyHelper(p agent.Plan) bool {
	return strings.Contains(string(overlayFile(p).Data), "apiKeyHelper") ||
		slices.ContainsFunc(p.Argv, func(a string) bool { return strings.Contains(a, "apiKeyHelper") })
}

// A launch hands Claude the vault key in env for its hooks; a vendor CLI child built from that env never gets it.
func TestLaunchVaultKeyReachesClaudeNotAgentCLI(t *testing.T) {
	hermetic(t, "")
	t.Setenv("HARNESS_VAULT_KEY", "")
	vaulttest.Keyring(t)
	k, err := vault.EnsureKey()
	if err != nil {
		t.Fatal(err)
	}
	p, err := claudePlan(context.Background(), agent.LaunchOptions{Provider: "anthropic"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := "HARNESS_VAULT_KEY=" + k.Raw()
	env := p.Env(nil)
	if !slices.Contains(env, want) {
		t.Fatal("claude child env lacks the vault key")
	}
	vendor := agent.EnvSpec{Mode: agent.EnvAgent, Base: env}.Environ(context.Background())
	if slices.Contains(vendor, want) {
		t.Fatal("vendor CLI child env kept the vault key")
	}
}

func TestCodemodeSettingsAndRouteCheck(t *testing.T) {
	direct := &providers.Provider{Protocol: providers.ProtocolAnthropic, BaseURL: "https://api.anthropic.com"}
	if err := checkCodemodeRoute(direct, ""); err != nil {
		t.Fatalf("direct refused: %v", err)
	}
	for name, c := range map[string]struct {
		p    *providers.Provider
		base string
	}{
		"proxy":   {direct, "http://127.0.0.1:9"},
		"gateway": {&providers.Provider{Protocol: providers.ProtocolAnthropic, BaseURL: "https://gw.example.com"}, ""},
		"openai":  {&providers.Provider{Protocol: "openai", BaseURL: "https://api.anthropic.com"}, ""},
		"nil":     {nil, ""},
	} {
		if err := checkCodemodeRoute(c.p, c.base); err == nil {
			t.Errorf("%s: want refusal", name)
		}
	}
}

func TestMergeDocUnionsEnv(t *testing.T) {
	doc := mergeDoc(map[string]any{"env": map[string]any{"A": "1"}}, map[string]any{"env": map[string]any{"B": "2"}})
	if env := doc["env"].(map[string]any); env["A"] != "1" || env["B"] != "2" {
		t.Fatalf("env merge %v", env)
	}
}

func TestLastEnvTakesTheLastEntry(t *testing.T) {
	if got := proc.LastEnv([]string{"A=1", "B=2", "A=3"}, "A"); got != "3" {
		t.Fatalf("got %q", got)
	}
}

func TestChildBasePrefersSettingsEnv(t *testing.T) {
	argv := []string{"--settings", `{"env":{"ANTHROPIC_BASE_URL":"https://gw.example"}}`}
	if got := childBase(argv, []string{"ANTHROPIC_BASE_URL=https://api.anthropic.com"}); got != "https://gw.example" {
		t.Fatalf("got %q", got)
	}
	if got := childBase(nil, []string{"ANTHROPIC_BASE_URL=x"}); got != "x" {
		t.Fatalf("got %q", got)
	}
}

func TestHashedOverlayPathByContent(t *testing.T) {
	base := filepath.Join("state", "overlay-qa-proxy.json")
	a, b := hashedOverlayPath(base, []byte("{\"apiKeyHelper\":\"x\"}")), hashedOverlayPath(base, []byte("{}"))
	if a == b || a == base {
		t.Fatalf("different content must get different files: %s %s", a, b)
	}
	if again := hashedOverlayPath(a, []byte("{\"apiKeyHelper\":\"x\"}")); again != a {
		t.Errorf("rehash of a hashed path = %s, want %s", again, a)
	}
}

// TestKeepShellEndpointAskedProfileWins: a dispatch with an asked profile ignores the caller's foreign base.
func TestKeepShellEndpointAskedProfileWins(t *testing.T) {
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:10100/inference/anthropic/proxies/claude-code")
	plan := agent.Plan{Set: map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:18765/p/local"}}
	keepShellEndpoint(context.Background(), &plan, agent.LaunchOptions{Dispatch: true, Provider: "local", Asked: true})
	if plan.ForeignBase || plan.Set["ANTHROPIC_BASE_URL"] != "http://127.0.0.1:18765/p/local" || slices.Contains(plan.Keep, "ANTHROPIC_BASE_URL") {
		t.Errorf("caller's base won: foreign=%v set=%q keep=%v", plan.ForeignBase, plan.Set["ANTHROPIC_BASE_URL"], plan.Keep)
	}
	session := agent.Plan{Set: map[string]string{"ANTHROPIC_BASE_URL": "http://127.0.0.1:18765/p/local"}}
	keepShellEndpoint(context.Background(), &session, agent.LaunchOptions{Dispatch: true, Provider: "local"})
	if !session.ForeignBase { // a session-default profile still yields to the caller's own base
		t.Errorf("session-default profile overrode the caller's base: set=%q", session.Set["ANTHROPIC_BASE_URL"])
	}
}

func TestMergeDocUserOverHarness(t *testing.T) {
	base := map[string]any{
		"autoMode": map[string]any{"allow": []any{"h1"}},
		"theme":    "harness",
	}
	user := map[string]any{
		"autoMode": map[string]any{"allow": []any{"u1"}},
		"theme":    "user",
		"model":    "m",
	}
	got := mergeDoc(base, user)
	want := map[string]any{
		"autoMode": map[string]any{"allow": []any{"h1", "u1"}},
		"theme":    "user",
		"model":    "m",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("mergeDoc = %v, want %v", got, want)
	}
	if base["theme"] != "harness" {
		t.Fatal("base mutated")
	}
}

func TestNormalizeDocCollapses(t *testing.T) {
	doc := map[string]any{"permissions": map[string]any{"allow": []any{"a", "a", "b"}}}
	var changed []string
	got, err := normalizeDoc(doc, &changed)
	if err != nil || len(changed) != 1 {
		t.Fatalf("changed = %v, err = %v", changed, err)
	}
	want := map[string]any{"permissions": map[string]any{"allow": []any{"a", "b"}}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
	var none []string
	if _, _ = normalizeDoc(want, &none); len(none) != 0 {
		t.Fatalf("clean doc reported %v", none)
	}
}

// A shell ANTHROPIC_MODEL wins over the profile default, except one a parent harness session exported.
func TestShellModelKeptOnlyOutsideASession(t *testing.T) {
	hermetic(t, gwProviders)
	for session, kept := range map[string]bool{"": true, "ultra": false} {
		ctx := proc.WithValues(t.Context(), proc.Values{"ANTHROPIC_MODEL": "claude-fable-5-2", providers.EnvSessionProfile: session})
		plan := agent.Plan{Set: map[string]string{"ANTHROPIC_MODEL": "claude-opus-5-5"}}
		keepShellEndpoint(ctx, &plan, agent.LaunchOptions{})
		if got := slices.Contains(plan.Keep, "ANTHROPIC_MODEL"); got != kept {
			t.Errorf("session %q: kept = %v, want %v", session, got, kept)
		}
	}
}

// The run unit's endpoint picks claude's base: empty and direct keep the row's route, proxy takes /p/<row>.
func TestClaudeBaseFollowsUnitEndpoint(t *testing.T) {
	const direct, routed = "https://gw.example/anthropic", "http://127.0.0.1:4000/p/gw"
	for _, c := range []struct{ name, endpoint, base, headers string }{
		{"empty", "", direct, "X-A: 1\nX-B: 2"},
		{"direct", agent.EndpointDirect, direct, "X-A: 1\nX-B: 2"},
		{"url", direct, direct, "X-A: 1\nX-B: 2"},
		{"proxy", agent.EndpointProxy, routed, "X-Claude-Code-Agent: claude"},
	} {
		t.Run(c.name, func(t *testing.T) {
			hermetic(t, gwProviders)
			t.Setenv("TEST_GW_KEY", fakeToken)
			p, err := claudePlan(agent.WithEndpoint(context.Background(), c.endpoint), agent.LaunchOptions{Provider: "gw"}, []string{"-p", "hi"})
			if err != nil {
				t.Fatal(err)
			}
			if got := p.Set["ANTHROPIC_BASE_URL"]; got != c.base {
				t.Errorf("ANTHROPIC_BASE_URL = %q, want %q", got, c.base)
			}
			if got := p.Set["ANTHROPIC_CUSTOM_HEADERS"]; got != c.headers {
				t.Errorf("ANTHROPIC_CUSTOM_HEADERS = %q, want %q", got, c.headers)
			}
		})
	}
}

// laneCheckout chdirs into a temp checkout: a main one (.git dir) or a linked worktree (.git pointer file).
func laneCheckout(t *testing.T, linked bool) {
	t.Helper()
	dir := hosttest.Repo(t)
	if linked {
		wt := filepath.Join(t.TempDir(), "wt")
		hosttest.In(t, dir, "worktree", "add", "-q", "-b", "lane", wt)
		dir = wt
	}
	t.Chdir(dir)
}

func TestLaneModeEnvPrecedence(t *testing.T) {
	hermetic(t, "")
	for _, c := range []struct {
		env, vault string
		want       bool
	}{
		{"", "", true}, {"lanes", "", true}, {"off", "", false}, {"FALSE", "", false}, {"0", "", false},
		{"", "off", false}, {"lanes", "off", true}, {"off", "lanes", false},
	} {
		vaulttest.Put(t, vault.Env, worktreeModeEnv, "") // no previous case's vault value can leak in
		if c.vault != "" {
			vaulttest.Put(t, vault.Env, worktreeModeEnv, c.vault)
		}
		ctx := proc.WithValues(t.Context(), proc.Values{worktreeModeEnv: c.env})
		if got := LaneMode(ctx); got != c.want {
			t.Errorf("env %q vault %q: LaneMode = %v, want %v", c.env, c.vault, got, c.want)
		}
	}
}

func TestInMainCheckout(t *testing.T) {
	laneCheckout(t, false)
	if !inMainCheckout() {
		t.Error("main checkout: inMainCheckout = false")
	}
	laneCheckout(t, true)
	if inMainCheckout() {
		t.Error("linked worktree: inMainCheckout = true")
	}
	t.Chdir(t.TempDir())
	if inMainCheckout() {
		t.Error("no checkout: inMainCheckout = true")
	}
}

func TestLaneArgs(t *testing.T) {
	hermetic(t, "")
	t.Setenv(worktreeModeEnv, "")
	laneCheckout(t, false)
	re := regexp.MustCompile(`^quick-[0-9a-f]{6}$`)
	for _, c := range []struct {
		name string
		o    agent.LaunchOptions
		args []string
		want bool
	}{
		{"interactive", agent.LaunchOptions{}, nil, true},
		{"prompt arg", agent.LaunchOptions{}, []string{"fix it"}, true},
		{"dispatch", agent.LaunchOptions{Dispatch: true}, nil, false},
		{"resumed", agent.LaunchOptions{Resumed: true}, nil, false},
		{"headless", agent.LaunchOptions{}, []string{"-p", "hi"}, false},
		{"print long", agent.LaunchOptions{}, []string{"--print"}, false},
		{"subcommand", agent.LaunchOptions{}, []string{"doctor"}, false},
		{"variadic add-dir operand named subcommand", agent.LaunchOptions{}, []string{"--add-dir", "a", "doctor"}, true},
		{"variadic tools operand named subcommand", agent.LaunchOptions{}, []string{"--tools", "Bash", "doctor"}, true},
		{"session-id then subcommand", agent.LaunchOptions{}, []string{"--session-id", "x", "mcp"}, false},
		{"worktree", agent.LaunchOptions{}, []string{"-w", "x"}, false},
		{"worktree long", agent.LaunchOptions{}, []string{"--worktree", "x"}, false},
		{"worktree =", agent.LaunchOptions{}, []string{"--worktree=x"}, false},
		{"resume", agent.LaunchOptions{}, []string{"-r", "id"}, false},
		{"resume attached", agent.LaunchOptions{}, []string{"-rabc123"}, false},
		{"worktree attached", agent.LaunchOptions{}, []string{"-wfoo"}, false},
		{"continue", agent.LaunchOptions{}, []string{"--continue"}, false},
		{"continue short", agent.LaunchOptions{}, []string{"-c"}, false},
		{"global flag then subcommand", agent.LaunchOptions{}, []string{"--verbose", "mcp", "list"}, false},
		{"resume attached id", agent.LaunchOptions{}, []string{"--verbose", "-rid"}, false},
		{"print attached", agent.LaunchOptions{}, []string{"-phi"}, false},
		{"after --", agent.LaunchOptions{}, []string{"--", "-r", "-w"}, true},
	} {
		got := laneArgs(t.Context(), c.o, c.args)
		if c.want && (len(got) != 2 || got[0] != "--worktree" || !re.MatchString(got[1])) {
			t.Errorf("%s: laneArgs = %v, want --worktree quick-<6 hex>", c.name, got)
		}
		if !c.want && got != nil {
			t.Errorf("%s: laneArgs = %v, want none", c.name, got)
		}
	}
}

func TestLaneArgsDisabledModeAndLinkedCheckout(t *testing.T) {
	hermetic(t, "")
	t.Setenv(worktreeModeEnv, "")
	laneCheckout(t, false)
	off := proc.WithValues(t.Context(), proc.Values{worktreeModeEnv: "off"})
	if got := laneArgs(off, agent.LaunchOptions{}, nil); got != nil {
		t.Errorf("WORKTREE_MODE=off: laneArgs = %v", got)
	}
	laneCheckout(t, true)
	if got := laneArgs(t.Context(), agent.LaunchOptions{}, nil); got != nil {
		t.Errorf("linked worktree: laneArgs = %v", got)
	}
}
