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
