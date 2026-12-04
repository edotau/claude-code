package vendorcfg

import (
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/loss"
	"github.com/edotau/claude-code/internal/core/route"
)

// NewPi maps settings.json/models.json defaultProvider, defaultModel, defaultThinkingLevel and providers.<p>.
func NewPi() Codec {
	return treeCodec{
		name:    "pi",
		format:  FormatJSON,
		managed: []string{"defaultProvider", "defaultModel", "defaultThinkingLevel", "providers"},
		decode:  piDecode,
		encode:  piEncode,
	}
}

func piDecode(tree map[string]any) (Config, []loss.Loss) {
	cfg := Config{
		Provider: route.ProviderID(str(tree, "defaultProvider")),
		Model:    route.ModelID(str(tree, "defaultModel")),
		Effort:   route.Effort(str(tree, "defaultThinkingLevel")),
	}
	var items []loss.Loss
	if p := lookupObject(tree, []string{"providers", string(cfg.Provider)}); cfg.Provider != "" && p != nil {
		cfg.BaseURL = str(p, "baseUrl")
		key := str(p, "apiKey")
		cfg.APIKeyEnv = piKeyEnv(key)
		if key != "" && cfg.APIKeyEnv == "" {
			items = append(items, loss.Loss{Path: "providers." + string(cfg.Provider) + ".apiKey", Kind: loss.Dropped,
				Detail: "a literal key is never carried; only an env-variable reference is"})
		}
	}
	return cfg, items
}

// piKeyEnv returns the variable named by "$VAR", "${VAR}" or a bare upper-case name, or "" for a literal key.
func piKeyEnv(s string) string {
	name := strings.TrimPrefix(s, "$")
	if strings.HasPrefix(name, "{") && strings.HasSuffix(name, "}") {
		name = name[1 : len(name)-1]
	}
	if name == "" {
		return ""
	}
	for _, r := range name {
		if r != '_' && (r < 'A' || r > 'Z') && (r < '0' || r > '9') {
			return ""
		}
	}
	return name
}

func piEncode(tree map[string]any, cur, next Config) []loss.Loss {
	if cur.Provider != next.Provider {
		putKey(tree, "defaultProvider", string(next.Provider))
	}
	if cur.Model != next.Model {
		putKey(tree, "defaultModel", string(next.Model))
	}
	if cur.Effort != next.Effort {
		putKey(tree, "defaultThinkingLevel", string(next.Effort))
	}
	items := piProvider(tree, cur, next)
	if len(next.MCPServers) > 0 {
		items = append(items, loss.Loss{Path: "mcp_servers", Kind: loss.Dropped, Detail: "pi runs with --no-mcp"})
	}
	items = append(items, dropHooks(next, "pi has no hooks")...)
	return append(items, dropUnsupported(next,
		note{"plans_directory", "pi has no plans directory setting"},
		note{"env", "pi files have no env block; the value belongs in the child environment"},
		note{"features", "pi files have no feature table"},
	)...)
}

// piProvider updates baseUrl and apiKey of the named provider and lists the default model under it.
func piProvider(tree map[string]any, cur, next Config) []loss.Loss {
	if sameEndpoint(cur, next) && cur.Model == next.Model {
		return nil
	}
	if next.Provider == "" {
		return dropUnsupported(next,
			note{"base_url", "pi keys the endpoint by provider, which is not set"},
			note{"api_key_env", "pi keys the token by provider, which is not set"},
		)
	}
	path := []string{"providers", string(next.Provider)}
	prev := lookupObject(tree, path)
	if prev == nil && next.BaseURL == "" && next.APIKeyEnv == "" {
		return nil
	}
	key := keyValue(prev, "apiKey", piKeyEnv, "$%s", next.APIKeyEnv)
	m := merged(prev, map[string]any{"baseUrl": orNil(next.BaseURL), "apiKey": key})
	piAddModel(m, string(next.Model))
	putPath(tree, path, m)
	return nil
}

// piAddModel appends {"id": model} to the provider's models list unless it is empty or already listed.
func piAddModel(provider map[string]any, model string) {
	if model == "" || piListsModel(provider["models"], model) {
		return
	}
	models, _ := provider["models"].([]any)
	provider["models"] = append(slices.Clone(models), map[string]any{"id": model})
}

// piListsModel reports whether the provider's models list has an entry with this id.
func piListsModel(v any, id string) bool {
	models, _ := v.([]any)
	for _, it := range models {
		if m, ok := it.(map[string]any); ok && str(m, "id") == id {
			return true
		}
	}
	return false
}
