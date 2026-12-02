package databricks

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"

	_ "github.com/edotau/claude-code/internal/driver/codex"
	"github.com/edotau/claude-code/internal/routing/providers"
)

func row(t *testing.T) *providers.Provider {
	t.Helper()
	doc := `{"providers":{"databricks":{"databricks-dev":{"preset":"databricks","host":"https://x.example.com"}}}}`
	reg, _ := providers.Parse([]byte("{}"), []byte(doc))
	p := reg.Providers["databricks-dev"]
	if p == nil || p.BaseURL == "" {
		t.Fatal("row did not expand")
	}
	return p
}

func base(t *testing.T, target string) renderOptions {
	return renderOptions{Target: target, Host: "https://x.example.com", P: row(t), Auth: authHarness, Self: "/bin/cc"}
}

func TestClaudeServingHarness(t *testing.T) {
	r, err := renderConfig(base(t, targetClaude))
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		APIKeyHelper string            `json:"apiKeyHelper"`
		Env          map[string]string `json:"env"`
	}
	if err := json.Unmarshal([]byte(r.Text), &d); err != nil {
		t.Fatal(err)
	}
	if d.APIKeyHelper != "/bin/cc resolve --secret --profile databricks-dev" {
		t.Errorf("helper %q", d.APIKeyHelper)
	}
	checkServingEnv(t, d.Env)
	if strings.Contains(r.Text, "example.cloud") {
		t.Error("serving must have no placeholder host")
	}
}

func checkServingEnv(t *testing.T, env map[string]string) {
	t.Helper()
	if _, ok := env["ANTHROPIC_AUTH_TOKEN"]; ok {
		t.Error("token slot present")
	}
	if m, ok := env["ANTHROPIC_MODEL"]; ok {
		t.Errorf("model %q set without --model", m)
	}
	if env["ANTHROPIC_BASE_URL"] != "https://x.example.com/serving-endpoints/anthropic" ||
		env["CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"] != "1" || env["ANTHROPIC_DEFAULT_HAIKU_MODEL"] != "databricks-claude-haiku-5-5" {
		t.Errorf("env %d", len(env))
	}
}

// TestRenderConfigText pins the rendered text per target: wanted lines present, dropped ones absent.
func TestRenderConfigText(t *testing.T) {
	for _, c := range []struct {
		name, target string
		set          func(*renderOptions)
		want, not    []string
	}{
		{"claude cli --set/--unset", targetClaude, func(o *renderOptions) {
			o.Auth, o.Set, o.Unset = authCLI, []string{"FOO=1"}, []string{"ENABLE_TOOL_SEARCH"}
		}, []string{"https://x.example.com/serving-endpoints/anthropic", `"FOO": "1"`, "databricks auth token --host https://x.example.com",
			"databricks-claude-opus-5-5"}, []string{"ENABLE_TOOL_SEARCH"}},
		{"claude serving keeps 1M", targetClaude, func(*renderOptions) {}, nil, []string{"CLAUDE_CODE_DISABLE_1M_CONTEXT"}},
		{"codex harness", targetCodex, func(o *renderOptions) { o.Set = []string{"model_reasoning_effort=high"} },
			[]string{`base_url = "https://x.example.com/serving-endpoints"`, `model = "databricks-gpt-6-1-sol"`, `command = "/bin/cc"`,
				`args = ["resolve", "--secret", "--profile", "databricks-dev"]`, `model_reasoning_effort = "high"`, "timeout_ms = 5000"}, nil},
		{"codex serving id kept, name says serving", targetCodex, func(o *renderOptions) { o.Model = "databricks-gpt-6-1-sol" },
			[]string{`model = "databricks-gpt-6-1-sol"`, `name = "Databricks serving"`}, nil},
		{"codex unlisted id keeps its prefix", targetCodex, func(o *renderOptions) { o.Model = "databricks-my-custom-gpt" },
			[]string{`model = "databricks-my-custom-gpt"`}, nil},
		{"codex --unset and --model", targetCodex, func(o *renderOptions) { o.Unset, o.Model = []string{"model_provider"}, "gpt-5.5" },
			[]string{`model = "databricks-gpt-5-5"`}, []string{"model_provider ="}},
	} {
		t.Run(c.name, func(t *testing.T) {
			o := base(t, c.target)
			c.set(&o)
			r, err := renderConfig(o)
			if err != nil {
				t.Fatal(err)
			}
			for _, w := range c.want {
				if !strings.Contains(r.Text, w) {
					t.Errorf("missing %q in\n%s", w, r.Text)
				}
			}
			for _, n := range c.not {
				if strings.Contains(r.Text, n) {
					t.Errorf("unexpected %q in\n%s", n, r.Text)
				}
			}
		})
	}
}

// refusal is one renderConfig input that must fail; errHas, when set, must appear in the error.
type refusal struct {
	name, target, errHas string
	set                  func(*renderOptions)
}

func renderRefusals() []refusal {
	model := func(m string) func(*renderOptions) { return func(o *renderOptions) { o.Model = m } }
	setKV := func(kv string) func(*renderOptions) { return func(o *renderOptions) { o.Set = []string{kv} } }
	rs := []refusal{
		{"non-claude model for claude", targetClaude, "router", model("gpt-5.5")},
		{"claude model for codex", targetCodex, "", model("claude-opus-5-5")},
		{"bogus model claude", targetClaude, "", model("bogus-model-xyz")},
		{"bogus model codex", targetCodex, "", model("bogus-model-xyz")},
		{"chat-only id for codex", targetCodex, "Responses", model("databricks-gpt-oss-120b")},
		{"bad host", targetClaude, "", func(o *renderOptions) { o.Host = "http://bad" }},
		{"--set without =", targetClaude, "", setKV("noequals")},
		{"provider env api key", targetClaude, "", func(o *renderOptions) { o.P.Env = map[string]string{"ANTHROPIC_API_KEY": "qZbeganlblgj"} }},
		{"provider env bearer", targetClaude, "", func(o *renderOptions) { o.P.Env = map[string]string{"NOTE": "Bearer qzplmoknij"} }},
		{"provider header bearer", targetClaude, "", func(o *renderOptions) { o.P.Headers = map[string]string{"X-Custom": "Bearer qzplmoknij"} }},
	}
	for _, k := range []string{"OPENAI_API_KEY", "ANTHROPIC_AUTH_TOKEN", "anthropic_auth_token", "X-API-KEY", "db.password", "CLIENT_SECRET"} {
		rs = append(rs, refusal{"credential --set " + k, targetClaude, "", setKV(k + "=v")})
	}
	for _, k := range []string{"a b", `a"b`, "a]b", "a\nb", "[table]", "", "é"} { // keys that break out of TOML/JSON
		for _, target := range []string{targetCodex, targetClaude} {
			rs = append(rs, refusal{target + " --set key " + strconv.Quote(k), target, "", setKV(k + "=v")})
		}
	}
	return rs
}

// TestRenderConfigRefusals pins every refused model, host, --set key and credential-shaped provider entry.
func TestRenderConfigRefusals(t *testing.T) {
	for _, c := range renderRefusals() {
		o := base(t, c.target)
		c.set(&o)
		if _, err := renderConfig(o); err == nil || !strings.Contains(err.Error(), c.errHas) {
			t.Errorf("%s: err = %v, want a refusal containing %q", c.name, err, c.errHas)
		}
	}
	for name, set := range map[string]func(*renderOptions){ // near misses that must render
		"opus alias":                  func(o *renderOptions) { o.Model = "opus" },
		"plain codex key":             func(o *renderOptions) { o.Target, o.Set = targetCodex, []string{"model_reasoning_effort=high"} },
		"MAX_TOKENS is no credential": func(o *renderOptions) { o.Set = []string{"MAX_TOKENS=5"} },
	} {
		o := base(t, targetClaude)
		set(&o)
		if _, err := renderConfig(o); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
	}
}

func TestClaudeSeedsEveryAliasFromRow(t *testing.T) {
	o := base(t, targetClaude)
	o.P.Models["sonnet"] = "databricks-claude-sonnet-5"
	r, err := renderConfig(o)
	if err != nil {
		t.Fatal(err)
	}
	var d struct{ Env map[string]string }
	if err := json.Unmarshal([]byte(r.Text), &d); err != nil {
		t.Fatal(err)
	}
	if d.Env["ANTHROPIC_DEFAULT_SONNET_MODEL"] != "databricks-claude-sonnet-5" || d.Env["ANTHROPIC_DEFAULT_FABLE_MODEL"] == "" {
		t.Errorf("alias env %d", len(d.Env))
	}
}

var hostLike = regexp.MustCompile(`https?://[A-Za-z0-9.-]+`)

func TestTemplatesOnlyPlaceholderHost(t *testing.T) {
	for _, n := range []string{"claude.json", "codex.toml"} {
		raw, err := tmpl(n)
		if err != nil {
			t.Fatal(err)
		}
		b := []byte(raw)
		for _, h := range hostLike.FindAllString(string(b), -1) {
			if h != placeholderHost {
				t.Errorf("%s: unexpected host %q", n, h)
			}
		}
	}
}

// TestMatrix renders every target x auth and checks the invariants each cell must hold.
func TestMatrix(t *testing.T) {
	for _, target := range []string{targetClaude, targetCodex} {
		for _, auth := range []string{authHarness, authCLI} {
			name := target + "/" + auth
			t.Run(name, func(t *testing.T) {
				o := base(t, target)
				o.Auth = auth
				r, err := renderConfig(o)
				if err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				checkMatrixCommon(t, name, r.Text)
				if target == targetClaude {
					checkMatrixClaude(t, name, r.Text, auth)
					return
				}
				checkMatrixCodex(t, name, r.Text, auth)
			})
		}
	}
}

const matrixHost = "https://x.example.com"

// checkMatrixCommon holds the invariants every cell shares: no token-like text and the serving route.
func checkMatrixCommon(t *testing.T, name, text string) {
	t.Helper()
	if strings.Contains(text, "ANTHROPIC_AUTH_TOKEN") ||
		strings.Contains(text, "your_token") || strings.Contains(text, "example.cloud") {
		t.Errorf("%s: forbidden string in\n%s", name, text)
	}
	wantURL := matrixHost + "/serving-endpoints"
	if !strings.Contains(text, wantURL) {
		t.Errorf("%s: missing %s", name, wantURL)
	}
}

func checkMatrixClaude(t *testing.T, name, text, auth string) {
	t.Helper()
	helper := "/bin/cc resolve --secret --profile databricks-dev"
	if auth == authCLI {
		helper = "databricks auth token --host " + matrixHost + " --output json | jq -r '.access_token'"
	}
	var d struct {
		K   string            `json:"apiKeyHelper"`
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal([]byte(text), &d); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	if d.K != helper || d.Env["CLAUDE_CODE_API_KEY_HELPER_TTL_MS"] != "300000" ||
		d.Env["CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"] != "1" {
		t.Errorf("%s: helper/env %q %d", name, d.K, len(d.Env))
	}
}

func checkMatrixCodex(t *testing.T, name, text, auth string) {
	t.Helper()
	for _, w := range []string{`wire_api = "responses"`, "[model_providers.databricks.auth]", "refresh_interval_ms = 1800000"} {
		if !strings.Contains(text, w) {
			t.Errorf("%s: missing %q", name, w)
		}
	}
	wantCmd := `command = "/bin/cc"`
	if auth == authCLI {
		wantCmd = `command = "sh"`
	}
	if !strings.Contains(text, wantCmd) {
		t.Errorf("%s: missing %q", name, wantCmd)
	}
	checkTOML(t, name, text)
}

// checkTOML is a dependency-free sanity pass: every non-comment line is blank, a [table], or key = value.
func checkTOML(t *testing.T, name, text string) {
	t.Helper()
	for l := range strings.SplitSeq(text, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if strings.HasPrefix(l, "[") {
			if !strings.HasSuffix(l, "]") {
				t.Errorf("%s: bad table %q", name, l)
			}
			continue
		}
		if k, v, ok := strings.Cut(l, "="); !ok || strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			t.Errorf("%s: bad line %q", name, l)
		}
	}
}

func TestClaudeSetOverrides(t *testing.T) {
	o := base(t, targetClaude)
	o.Set = []string{"ANTHROPIC_MODEL=databricks-claude-haiku-5-5", "CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=0"}
	r, err := renderConfig(o)
	if err != nil {
		t.Fatal(err)
	}
	var d struct{ Env map[string]string }
	_ = json.Unmarshal([]byte(r.Text), &d)
	if d.Env["ANTHROPIC_MODEL"] != "databricks-claude-haiku-5-5" || d.Env["CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS"] != "0" {
		t.Errorf("--set not applied: %d", len(d.Env))
	}
}
