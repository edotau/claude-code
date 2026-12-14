//go:build regression

package pi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func regressionDoc(t *testing.T, specs ...PoolProviderSpec) map[string]any {
	t.Helper()
	raw, err := BuildPoolModelsJSON("PI_POOL_TOKEN", specs)
	if err != nil {
		t.Fatalf("BuildPoolModelsJSON: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return doc
}

func regressionModel(t *testing.T, doc map[string]any, provider string) map[string]any {
	t.Helper()
	prov, _ := doc["providers"].(map[string]any)[provider].(map[string]any)
	models, _ := prov["models"].([]any)
	if len(models) != 1 {
		t.Fatalf("provider %q models = %v, want 1 (providers: %v)", provider, models, doc["providers"])
	}
	return models[0].(map[string]any)
}

func regressionCompat(t *testing.T, model map[string]any) map[string]any {
	t.Helper()
	compat, ok := model["compat"].(map[string]any)
	if !ok {
		t.Fatalf("model %v has no compat", model)
	}
	return compat
}

func TestPoolModelsStrictFieldsRegression(t *testing.T) {
	off := false
	doc := regressionDoc(t, PoolProviderSpec{
		Wire: route.WireGemini, Profile: "prod", Surface: route.SurfaceGateway, BaseURL: "http://127.0.0.1:18765/p/prod",
		Models: []string{"fixture-gem", "fixture-plain"},
		Facts: map[string]PoolModelFacts{
			"fixture-gem": {
				Name: "Fixture Gem", Reasoning: &off, Input: []string{"text", "image"},
				Cost: PoolModelCost{Input: 1.5, Output: 6, CacheRead: 0.15, CacheWrite: 1.875}, ContextWindow: 1000000, MaxTokens: 65536,
			},
		},
	})
	if doc["$schema"] != "https://pi.dev/schemas/models.schema.json" {
		t.Fatalf("$schema = %v", doc["$schema"])
	}
	prov := doc["providers"].(map[string]any)[PoolProviderNameForSurface(route.WireGemini, "prod", route.SurfaceGateway)].(map[string]any)
	models := prov["models"].([]any)
	set, plain := models[0].(map[string]any), models[1].(map[string]any)
	if set["type"] != "chat" || set["name"] != "Fixture Gem" || set["reasoning"] != false {
		t.Fatalf("set model = %v, want type=chat name=Fixture Gem reasoning=false", set)
	}
	if in := set["input"].([]any); len(in) != 2 || in[1] != "image" {
		t.Fatalf("input = %v", in)
	}
	cost := set["cost"].(map[string]any)
	if cost["input"] != 1.5 || cost["output"] != 6.0 || cost["cacheRead"] != 0.15 || cost["cacheWrite"] != 1.875 {
		t.Fatalf("cost = %v", cost)
	}
	if set["contextWindow"] != 1000000.0 || set["maxTokens"] != 65536.0 {
		t.Fatalf("limits = %v/%v", set["contextWindow"], set["maxTokens"])
	}
	if plain["type"] != "chat" || plain["name"] != "fixture-plain" || plain["reasoning"] != true {
		t.Fatalf("plain model = %v, want name=id reasoning=true", plain)
	}
	if in := plain["input"].([]any); len(in) != 1 || in[0] != "text" {
		t.Fatalf("plain input = %v, want [text]", in)
	}
	if plain["contextWindow"] != 128000.0 || plain["maxTokens"] != 16384.0 {
		t.Fatalf("plain defaults = %v/%v", plain["contextWindow"], plain["maxTokens"])
	}
	zero, ok := plain["cost"].(map[string]any)
	if !ok || len(zero) != 4 || zero["input"] != 0.0 || zero["cacheWrite"] != 0.0 {
		t.Fatalf("plain cost = %v, want explicit zero four-field cost", plain["cost"])
	}
}

func TestPoolModelsWireCompatRegression(t *testing.T) {
	adaptive := PoolModelFacts{Thinking: route.ThinkingAdaptive}
	doc := regressionDoc(t,
		PoolProviderSpec{Wire: route.WireAnthropic, Profile: "a", BaseURL: "http://127.0.0.1:1", Models: []string{"m"}, Facts: map[string]PoolModelFacts{"m": adaptive}},
		PoolProviderSpec{Wire: route.WireOpenAI, Profile: "o", BaseURL: "http://127.0.0.1:2", Models: []string{"m"}, Facts: map[string]PoolModelFacts{"m": {NoStore: true}}},
		PoolProviderSpec{Wire: route.WireResponses, Profile: "r", BaseURL: "http://127.0.0.1:3", Models: []string{"m"}},
	)
	ant := regressionCompat(t, regressionModel(t, doc, PoolProviderName(route.WireAnthropic, "a")))
	if ant["supportsTemperature"] != false || ant["forceAdaptiveThinking"] != true || ant["supportsEagerToolInputStreaming"] != false {
		t.Fatalf("adaptive anthropic compat = %v", ant)
	}
	fixed := regressionDoc(t, PoolProviderSpec{Wire: route.WireAnthropic, Profile: "a", BaseURL: "http://127.0.0.1:1", Models: []string{"m"}})
	got := regressionCompat(t, regressionModel(t, fixed, PoolProviderName(route.WireAnthropic, "a")))
	if got["supportsTemperature"] != true || got["forceAdaptiveThinking"] != false {
		t.Fatalf("non-adaptive anthropic compat = %v", got)
	}
	oai := regressionCompat(t, regressionModel(t, doc, PoolProviderName(route.WireOpenAI, "o")))
	if oai["supportsStore"] != false || oai["supportsStrictMode"] != false {
		t.Fatalf("no-store openai compat = %v", oai)
	}
	resp := regressionCompat(t, regressionModel(t, doc, PoolProviderName(route.WireResponses, "r")))
	if resp["supportsMidConvoEffort"] != true {
		t.Fatalf("responses compat = %v", resp)
	}
}

func TestPoolUpdateModelsAtomicRegression(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "models.json")
	if err := os.WriteFile(path, []byte(`{"providers":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := NewPool("/bin/pi", dir, "", nil, 1, PoolOptions{})
	next := []byte(`{"providers":{"anthropic-a":{}}}`)
	if err := p.UpdateModels(next); err != nil {
		t.Fatalf("UpdateModels: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != string(next) {
		t.Fatalf("models.json = (%q, %v), want %q", got, err, next)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("agent dir entries = %v, want only models.json", entries)
	}
	if err := p.UpdateModels([]byte("{broken")); err == nil {
		t.Fatal("UpdateModels with invalid JSON succeeded, want error")
	}
	if got, _ := os.ReadFile(path); string(got) != string(next) {
		t.Fatalf("invalid update changed models.json to %q", got)
	}
	if err := NewPool("/bin/pi", "", "", nil, 1, PoolOptions{}).UpdateModels(next); err == nil {
		t.Fatal("UpdateModels without agent dir succeeded, want error")
	}
}
