package claude

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/paths/pathstest"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

const fakeToken = "blurfle-oat-mash-qwertyuiop"

type anthropicArgsCase struct {
	name     string
	args     []string
	mode     string
	keyName  string
	rest     []string
	wantErr  string // exact error text; "*" means any error
	noEchoOf string // the error must not contain this
}

func TestParseAnthropicArgs(t *testing.T) {
	cases := []anthropicArgsCase{
		{"--oauth takes no value", []string{"--oauth", "-p", "hi"}, authOAuth, oauthKey, []string{"-p", "hi"}, "", ""},
		{"--x-api-key takes no value", []string{"--x-api-key", "-p", "hi"}, authAPIKey, defaultAPIKeyName, []string{"-p", "hi"}, "", ""},
		{"named --oauth", []string{"--oauth=MY_TOKEN"}, authOAuth, "MY_TOKEN", nil, "", ""},
		{"named --x-api-key", []string{"--x-api-key=WORK_KEY"}, authAPIKey, "WORK_KEY", nil, "", ""},
		{"double dash ends flags", []string{"--", "--oauth"}, authLogin, "", []string{"--oauth"}, "", ""},
		{"oauth with x-api-key", []string{"--oauth", "--x-api-key"}, "", "", nil, "*", ""},
		{"named x-api-key with oauth", []string{"--x-api-key=A", "--oauth=B"}, "", "", nil, "*", ""},
		{"oauth with profile", []string{"--oauth", "--profile", "anthropic"}, "", "", nil, "*", ""},
		{"repeated --oauth", []string{"--oauth", "--oauth"}, "", "", nil, "--oauth given more than once; pass it a single time", ""},
		{"repeated --x-api-key", []string{"--x-api-key", "--x-api-key"}, "", "", nil, "--x-api-key given more than once; pass it a single time", ""},
	}
	// A non-env-shaped value is refused without being echoed; credential shapes are checked live, never held here.
	for _, flag := range []string{"--oauth", "--x-api-key"} {
		for _, bad := range []string{fakeToken, "q8ZtR3vLx9Kp2wN7mBcY4hJs6dFgA1eW", "has space", "9LEAD", "a-b", ""} {
			cases = append(cases, anthropicArgsCase{"refuses " + flag + "=" + bad, []string{flag + "=" + bad}, "", "", nil, "*", bad})
		}
	}
	for _, c := range cases {
		t.Run(c.name, c.run)
	}
}

func (c anthropicArgsCase) refused(t *testing.T, err error) {
	if err == nil || (c.wantErr != "*" && err.Error() != c.wantErr) || (c.noEchoOf != "" && strings.Contains(err.Error(), c.noEchoOf)) {
		t.Fatalf("err = %v, want %q (never echoing %q)", err, c.wantErr, c.noEchoOf)
	}
}

func (c anthropicArgsCase) run(t *testing.T) {
	o, rest, err := parseAnthropicArgs(c.args)
	if c.wantErr != "" {
		c.refused(t, err)
		return
	}
	if err != nil || o.Mode != c.mode || o.Name != c.keyName || !slices.Equal(rest, c.rest) {
		t.Errorf("%+v rest %q err %v; want mode %q name %q rest %q", o, rest, err, c.mode, c.keyName, c.rest)
	}
}

// planFor parses args as the anthropic verb does and resolves the plan with secret.
func planFor(t *testing.T, secret string, args ...string) agent.Plan {
	t.Helper()
	o, rest, err := parseAnthropicArgs(args)
	if err != nil {
		t.Fatal(err)
	}
	p, err := anthropicPlan(context.Background(), o, rest, secret)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// printed is Plan.Print plus argv and overlay: every place a secret could surface.
func printed(p agent.Plan) string {
	var buf bytes.Buffer
	p.Print(&buf)
	return buf.String() + string(overlayFile(p).Data) + strings.Join(p.Argv, " ")
}

// Login mode launches on the ultra profile and sets no oauth key.
func TestAnthropicLoginPlan(t *testing.T) {
	hermetic(t, "")
	t.Setenv(oauthKey, "")
	p := planFor(t, "")
	if got := p.Set["CLAUDE_PROFILE"]; got != "ultra" {
		t.Errorf("CLAUDE_PROFILE = %q, want ultra", got)
	}
	if v, ok := p.Set[oauthKey]; ok && v != "" {
		t.Errorf("login mode must not set %s", oauthKey)
	}
}

// --oauth: the vault token rides CLAUDE_CODE_OAUTH_TOKEN, no apiKeyHelper, and Print masks it.
func TestAnthropicOAuthLaunchPlan(t *testing.T) {
	hermetic(t, "")
	vaulttest.Secret(t, oauthKey, fakeToken)
	if got := providers.StoredSecret(oauthKey); got != fakeToken {
		t.Fatalf("vault read %q", got)
	}
	p := planFor(t, fakeToken, "--oauth", "--print-env")
	if p.Set[oauthKey] != fakeToken || p.Set[providers.EnvSessionProfile] != "ultra" {
		t.Errorf("set %d", len(p.Set))
	}
	if hasKeyHelper(p) {
		t.Errorf("a login profile must not set an apiKeyHelper: %q", p.Argv)
	}
	out := printed(p)
	if strings.Contains(out, fakeToken) || !strings.Contains(out, oauthKey+"=<redacted>") {
		t.Errorf("token not masked:\n%s", out)
	}
}

// --x-api-key=NAME: the named key is carried directly as ANTHROPIC_API_KEY; the registry entry stays untouched.
func TestAnthropicNamedAPIKeyLaunchPlan(t *testing.T) {
	hermetic(t, "")
	before, err := providers.Load()
	if err != nil {
		t.Fatal(err)
	}
	p := planFor(t, fakeToken, "--x-api-key=WORK_KEY")
	if p.Set["ANTHROPIC_API_KEY"] != fakeToken || p.Set[providers.EnvSessionProfile] != "anthropic" {
		t.Errorf("set %d", len(p.Set))
	}
	if hasKeyHelper(p) {
		t.Errorf("a named key drops the apiKeyHelper overlay: %q %s", p.Argv, overlayFile(p).Data)
	}
	if _, ok := p.Set["CLAUDE_CODE_API_KEY_HELPER_TTL_MS"]; ok {
		t.Error("helper TTL must be dropped with the helper")
	}
	if out := printed(p); strings.Contains(out, fakeToken) {
		t.Errorf("Print leaked the key:\n%s", out)
	}
	after, err := providers.Load()
	if err != nil || after.Providers["anthropic"].Auth.Env != before.Providers["anthropic"].Auth.Env {
		t.Errorf("registry anthropic auth env mutated: %v", err)
	}
}

// Bare --x-api-key keeps the registry's ANTHROPIC_API_KEY apiKeyHelper overlay and never embeds the key in it.
func TestAnthropicDefaultAPIKeyLaunchPlan(t *testing.T) {
	hermetic(t, "")
	p := planFor(t, fakeToken, "--x-api-key")
	if p.Set[providers.EnvSessionProfile] != "anthropic" || p.Set["ANTHROPIC_API_KEY"] != "" {
		t.Errorf("set %d", len(p.Set))
	}
	if !slices.Contains(p.Argv, "--settings") || !strings.Contains(string(overlayFile(p).Data), "apiKeyHelper") {
		t.Errorf("bare --x-api-key should use the apiKeyHelper overlay: %q", p.Argv)
	}
	if out := printed(p); strings.Contains(out, fakeToken) {
		t.Errorf("overlay or Print embeds the key:\n%s", out)
	}
}

func TestAnthropicModelPicksMainTier(t *testing.T) {
	vaulttest.Use(t)
	hermetic(t, "")
	cases := map[string]string{"": models.Opus, "sonnet-5": models.Sonnet, "haiku": models.Haiku, "claude-opus-5": models.Opus}
	for model, alias := range cases {
		args := []string{}
		if model != "" {
			args = []string{"--model", model}
		}
		o, rest, err := parseAnthropicArgs(args)
		if err != nil {
			t.Fatal(err)
		}
		p, err := anthropicPlan(context.Background(), o, rest, "")
		if err != nil {
			t.Fatalf("%q: %v", model, err)
		}
		got := p.Set["ANTHROPIC_MODEL"]
		if model == "" && !strings.Contains(got, "opus") {
			t.Errorf("no --model: ANTHROPIC_MODEL %q, want the default opus id", got)
		}
		if model != "" && !strings.Contains(got, alias) {
			t.Errorf("--model %q: ANTHROPIC_MODEL %q, want family %q", model, got, alias)
		}
	}
}

// TestAnthropicSecret: a missing key names `vault set` off a TTY (go test has none) and never prompts.
func TestAnthropicSecret(t *testing.T) {
	vaulttest.Use(t)
	vaulttest.Secret(t, "WORK_KEY", fakeToken)
	t.Setenv("MISSING_KEY_FOR_TEST", "")
	t.Setenv(absentKey, "")
	t.Run("missing off TTY names vault set", secretMissingOffTTY)
	t.Run("reads the vault", secretReadsVault)
	t.Run("missing names the key", secretMissingNamesKey)
}

const absentKey = "NOPE_ABSENT_KEY_XYZ"

func secretMissingOffTTY(t *testing.T) {
	const want = "claude-code vault set secrets MISSING_KEY_FOR_TEST"
	for _, o := range []anthropicOptions{{Mode: authOAuth}, {Mode: authAPIKey}, {Mode: authOAuth, PrintEnv: true}} {
		o.Name = "MISSING_KEY_FOR_TEST"
		if _, err := anthropicSecret(o, failStore); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%+v: err = %v", o, err)
		}
	}
}

func secretReadsVault(t *testing.T) {
	o := anthropicOptions{Mode: authOAuth, Name: "WORK_KEY"}
	if v, err := anthropicSecret(o, failStore); err != nil || v != fakeToken {
		t.Errorf("oauth: %q %v", v, err)
	}
	o.Mode = authAPIKey
	if v, err := anthropicSecret(o, failStore); err != nil || v != fakeToken {
		t.Errorf("api key: %q %v", v, err)
	}
}

// A validated env-shaped name may appear in the "not in the vault" error; PrintEnv avoids any prompt.
func secretMissingNamesKey(t *testing.T) {
	_, err := anthropicSecret(anthropicOptions{Mode: authOAuth, Name: absentKey, PrintEnv: true}, failStore)
	if err == nil || !strings.Contains(err.Error(), absentKey+" is not in the vault") {
		t.Fatalf("err = %v", err)
	}
}

// failStore stands in for the vault verb; the tests never reach a real store.
func failStore(string) int { return 1 }

func TestRunSetupTokenScrubsVaultKey(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("HARNESS_VAULT_KEY", "setup-secret")
	t.Setenv("DISPLAY", ":7")
	out := filepath.Join(t.TempDir(), "env")
	pathstest.FakeNativeClaude(t, `echo "key=$HARNESS_VAULT_KEY display=$DISPLAY" > `+out)
	runSetupToken()
	got, err := os.ReadFile(out)
	if err != nil || strings.Contains(string(got), "setup-secret") || !strings.Contains(string(got), "display=:7") {
		t.Fatalf("setup-token env (err=%v): %q; want no vault key, DISPLAY kept", err, got)
	}
}
