package vendorcfg

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/loss"
)

// checkAntigravityServers asserts codex headers became placeholders with declared variables, and env was normalized.
func checkAntigravityServers(t *testing.T, out []byte) {
	t.Helper()
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("antigravity output invalid JSON: %v\n%s", err, out)
	}
	servers := obj(parsed, "mcpServers")
	gh := obj(servers, "github")
	if got := str(obj(gh, "headers"), "Authorization"); got != "Bearer ${GITHUB_TOKEN}" {
		t.Fatalf("expected Bearer ${GITHUB_TOKEN}, got %q", got)
	}
	if got := str(obj(gh, "headers"), "X-Tenant"); got != "${TENANT_ID}" {
		t.Fatalf("expected ${TENANT_ID}, got %q", got)
	}
	if vars, ok := gh["variables"].([]any); !ok || len(vars) != 2 {
		t.Fatalf("expected 2 declared variables on github, got %#v", gh["variables"])
	}

	local := obj(servers, "local")
	if _, hasPass := obj(local, "env")["KEEP_PASS"]; hasPass {
		t.Fatalf("expected passthrough KEEP_PASS to be dropped, got %#v", local["env"])
	}
	if got := str(obj(local, "env"), "API_KEY"); got != "${MY_API_KEY}" {
		t.Fatalf("expected normalized ${MY_API_KEY}, got %q", got)
	}
}

func TestCodexHeadersAndAntigravityVariablesRoundTrip(t *testing.T) {
	codexTOML := []byte(`
[mcp_servers.github]
url = "https://api.githubcopilot.com/mcp/"
bearer_token_env_var = "GITHUB_TOKEN"

[mcp_servers.github.env_http_headers]
X-Tenant = "TENANT_ID"

[mcp_servers.local]
command = "npx"
args = ["-y", "server"]
cwd = "/tmp/work"

[mcp_servers.local.env]
KEEP_PASS = "${KEEP_PASS}"
API_KEY = "${MY_API_KEY:-fallback}"
`)
	reg := DefaultRegistry()
	out, rep, err := reg.Convert("codex", "antigravity", codexTOML, nil)
	if err != nil {
		t.Fatalf("Convert codex->antigravity failed: %v", err)
	}
	if rep.Count(loss.Unsupported) > 0 {
		t.Fatalf("unexpected unsupported loss: %+v", rep)
	}

	checkAntigravityServers(t, out)

	// Reverse direction: antigravity -> codex should recover bearer_token_env_var and env_http_headers.
	backTOML, _, err := reg.Convert("antigravity", "codex", out, nil)
	if err != nil {
		t.Fatalf("Convert antigravity->codex failed: %v", err)
	}
	text := string(backTOML)
	if !strings.Contains(text, `bearer_token_env_var = "GITHUB_TOKEN"`) {
		t.Fatalf("expected bearer_token_env_var in codex TOML, got:\n%s", text)
	}
	if !strings.Contains(text, `X-Tenant = "TENANT_ID"`) {
		t.Fatalf("expected env_http_headers X-Tenant in codex TOML, got:\n%s", text)
	}
}

func TestCursorVSCodeOpencodePlaceholderConversion(t *testing.T) {
	cursorJSON := []byte(`{
  "mcpServers": {
    "linear": {
      "url": "https://mcp.linear.app/mcp",
      "headers": {
        "Authorization": "Bearer ${env:LINEAR_TOKEN}"
      }
    }
  }
}`)
	reg := DefaultRegistry()
	ocOut, _, err := reg.Convert("cursor", "opencode", cursorJSON, nil)
	if err != nil {
		t.Fatalf("cursor->opencode failed: %v", err)
	}
	if !strings.Contains(string(ocOut), "{env:LINEAR_TOKEN}") {
		t.Fatalf("expected opencode {env:LINEAR_TOKEN}, got:\n%s", ocOut)
	}

	vsOut, _, err := reg.Convert("opencode", "vscode", ocOut, nil)
	if err != nil {
		t.Fatalf("opencode->vscode failed: %v", err)
	}
	if !strings.Contains(string(vsOut), `"servers"`) || !strings.Contains(string(vsOut), "${env:LINEAR_TOKEN}") {
		t.Fatalf("expected vscode servers with ${env:LINEAR_TOKEN}, got:\n%s", vsOut)
	}
}

func TestCopilotCodecEffortAndEnvRoundTrip(t *testing.T) {
	in := []byte(`{"model":"gpt-5.4","effortLevel":"high","env":{"FOO":"bar"},"customKey":true}`)
	c := NewCopilot()
	cfg, rep, err := c.Decode(in)
	if err != nil || rep.Count(loss.Unsupported) > 0 {
		t.Fatalf("Decode failed: err=%v rep=%+v", err, rep)
	}
	if cfg.Model != "gpt-5.4" || cfg.Effort != "high" || cfg.Env["FOO"] != "bar" {
		t.Fatalf("decoded = %+v", cfg)
	}
	cfg.Effort = "medium"
	cfg.Env["BAZ"] = "qux"
	out, rep, err := c.Encode(cfg, in)
	if err != nil || rep.Count(loss.Unsupported) > 0 {
		t.Fatalf("Encode failed: err=%v rep=%+v", err, rep)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out, &parsed); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if parsed["effortLevel"] != "medium" || obj(parsed, "env")["BAZ"] != "qux" || parsed["customKey"] != true {
		t.Fatalf("round-trip lost fields: %s", out)
	}
}
