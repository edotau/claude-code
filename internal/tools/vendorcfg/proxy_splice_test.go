package vendorcfg

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSpliceCodexProxyProvider(t *testing.T) {
	have := []byte("# user comment\n[tui]\nanimations = false\n")
	got, err := SpliceCodexProxyProvider(have, CodexProxyConfig{
		Provider:    "claude-code",
		BaseURL:     "http://127.0.0.1:4319",
		Model:       "gpt-6-1-sol",
		CatalogPath: "/tmp/catalog.json",
	})
	if err != nil {
		t.Fatalf("SpliceCodexProxyProvider: %v", err)
	}
	text := string(got)
	for _, want := range []string{
		"# user comment",
		`model_provider = "claude-code"`,
		`model = "gpt-6-1-sol"`,
		`model_catalog_json = "/tmp/catalog.json"`,
		`base_url = "http://127.0.0.1:4319"`,
		`wire_api = "responses"`,
		`env_key = "OPENAI_API_KEY"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("codex splice missing %q:\n%s", want, text)
		}
	}
	if _, err := SpliceCodexProxyProvider(have, CodexProxyConfig{Provider: "claude-code"}); err == nil {
		t.Fatal("expected error for missing base_url")
	}
	if _, err := SpliceCodexProxyProvider(have, CodexProxyConfig{
		Provider: "claude-code", BaseURL: "http://127.0.0.1:4319", Auth: &CodexProxyAuth{},
	}); err == nil {
		t.Fatal("expected error for empty auth command")
	}
}

func TestSpliceCodexProxyProviderAuth(t *testing.T) {
	have := []byte("# user comment\n[tui]\nanimations = false\n")
	withEnv, err := SpliceCodexProxyProvider(have, CodexProxyConfig{
		Provider: "claude-code", BaseURL: "http://127.0.0.1:18765/p/dev/v1",
		Model: "gpt-6-1-sol", Effort: "high", CatalogPath: "/tmp/catalog.json", StreamIdleTimeoutMS: 240000,
	})
	if err != nil {
		t.Fatalf("env_key splice: %v", err)
	}
	withAuth, err := SpliceCodexProxyProvider(withEnv, CodexProxyConfig{
		Provider: "claude-code", BaseURL: "http://127.0.0.1:18765/v1",
		Model: "gpt-6-1-sol", Effort: "high", CatalogPath: "/tmp/catalog.json", StreamIdleTimeoutMS: 240000,
		Auth: &CodexProxyAuth{
			Command:   "/usr/local/bin/claude-code",
			Args:      []string{"gateway", "proxy", "--client-token", "codex", "--agent", "codex", "--secret"},
			TimeoutMS: 100000, RefreshIntervalMS: 300000,
		},
	})
	if err != nil || !strings.Contains(string(withAuth), "# user comment") {
		t.Fatalf("auth splice err=%v:\n%s", err, withAuth)
	}
	tree, err := ParseTree(FormatTOML, withAuth)
	if err != nil {
		t.Fatalf("ParseTree(withAuth): %v\n%s", err, withAuth)
	}
	prov := obj(obj(tree, "model_providers"), "claude-code")
	if _, hasEnv := prov["env_key"]; hasEnv {
		t.Fatalf("env_key was not pruned when switching to auth:\n%s", withAuth)
	}
	if str(obj(prov, "auth"), "command") != "/usr/local/bin/claude-code" || tree["model_reasoning_effort"] != "high" {
		t.Fatalf("unexpected auth/effort in parsed tree: %+v", tree)
	}
	backEnv, err := SpliceCodexProxyProvider(withAuth, CodexProxyConfig{
		Provider: "claude-code", BaseURL: "http://127.0.0.1:18765/p/dev/v1", Model: "gpt-6-1-sol",
	})
	if err != nil {
		t.Fatalf("switch back to env_key: %v", err)
	}
	backTree, err := ParseTree(FormatTOML, backEnv)
	if err != nil {
		t.Fatalf("ParseTree(backEnv): %v", err)
	}
	backProv := obj(obj(backTree, "model_providers"), "claude-code")
	if _, hasAuth := backProv["auth"]; hasAuth || str(backProv, "env_key") != "OPENAI_API_KEY" {
		t.Fatalf("auth not pruned when switching back to env_key:\n%s", backEnv)
	}
}

func TestRevertCodexProxyProviderWithAuthAndEffort(t *testing.T) {
	have := []byte("# user comment\n[tui]\nanimations = false\n")
	withAuth, err := SpliceCodexProxyProvider(have, CodexProxyConfig{
		Provider: "claude-code", BaseURL: "http://127.0.0.1:18765/v1",
		Model: "gpt-6-1-sol", Effort: "high", CatalogPath: "/tmp/catalog.json",
		Auth: &CodexProxyAuth{Command: "/usr/local/bin/claude-code", Args: []string{"gateway", "proxy"}},
	})
	if err != nil {
		t.Fatalf("auth splice: %v", err)
	}
	reverted, ok := RevertCodexProxyProvider(withAuth, have, "claude-code")
	if !ok {
		t.Fatalf("RevertCodexProxyProvider failed:\n%s", withAuth)
	}
	revTree, err := ParseTree(FormatTOML, reverted)
	if err != nil {
		t.Fatalf("ParseTree(reverted): %v\n%s", err, reverted)
	}
	for _, k := range []string{"model_provider", "model", "model_reasoning_effort", "model_catalog_json", "model_providers"} {
		if _, exists := revTree[k]; exists {
			t.Fatalf("reverted config still has %s:\n%s", k, reverted)
		}
	}
	if !strings.Contains(string(reverted), "# user comment") {
		t.Fatalf("revert lost comment:\n%s", reverted)
	}
}

func TestSpliceOpencodeProxyProvider(t *testing.T) {
	have := []byte("{\n  // keep comment\n  \"theme\": \"dark\"\n}\n")
	got, err := SpliceOpencodeProxyProvider(have, OpencodeRoute{
		Provider: "claude-code",
		Base:     "http://127.0.0.1:4319/v1",
		KeyEnv:   "CLAUDE_CODE_DISPATCH_TOKEN",
		Model:    "claude-sonnet-5-5",
		Models:   []string{"claude-haiku-5-5", "claude-sonnet-5-5"},
	})
	if err != nil {
		t.Fatalf("SpliceOpencodeProxyProvider: %v", err)
	}
	if !strings.Contains(string(got), "// keep comment") {
		t.Fatalf("opencode splice dropped comment:\n%s", got)
	}
	var doc map[string]any
	if err := json.Unmarshal(StripJSONC(got), &doc); err != nil {
		t.Fatalf("invalid JSONC output: %v\n%s", err, got)
	}
	if doc["model"] != "claude-code/claude-sonnet-5-5" || doc["theme"] != "dark" {
		t.Fatalf("unexpected doc fields: %+v", doc)
	}
	prov := obj(obj(doc, "providers"), "claude-code")
	if str(obj(prov, "settings"), "baseURL") != "http://127.0.0.1:4319/v1" {
		t.Fatalf("unexpected provider entry: %+v", prov)
	}
	if _, err := SpliceOpencodeProxyProvider(have, OpencodeRoute{Provider: "claude-code"}); err == nil {
		t.Fatal("expected error for missing base/key_env")
	}
}

func TestOpencodeMultiWireConfig(t *testing.T) {
	doc := OpencodeMultiWireConfig(
		"http://127.0.0.1:18765/p/qa/v1", "CLAUDE_CODE_DISPATCH_TOKEN",
		OpencodeProviderResponses, "gpt-6-1-sol", "high", []string{"claude-sonnet-5-5", "gemini-4-argon"},
	)
	if doc["model"] != "claude-code-responses/gpt-6-1-sol" {
		t.Fatalf("model = %v", doc["model"])
	}
	provs := obj(doc, "providers")
	want := map[string][2]string{
		OpencodeProviderAnthropic: {"@opencode/ai/providers/anthropic-compatible", "http://127.0.0.1:18765/p/qa/v1"},
		OpencodeProviderOpenAI:    {"@opencode/ai/providers/openai-compatible", "http://127.0.0.1:18765/p/qa/v1"},
		OpencodeProviderResponses: {"@opencode/ai/providers/openai-compatible-responses", "http://127.0.0.1:18765/p/qa/codex/v1"},
		OpencodeProviderGemini:    {"@opencode/ai/providers/google", "http://127.0.0.1:18765/p/qa/v1beta"},
	}
	for id, exp := range want {
		p := obj(provs, id)
		if str(p, "package") != exp[0] || str(obj(p, "settings"), "baseURL") != exp[1] {
			t.Fatalf("%s = (%q, %q), want %q", id, str(p, "package"), str(obj(p, "settings"), "baseURL"), exp)
		}
	}
}
