package opencode

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// opencodeDatabricks splits the menu over chat, Responses (GPT-6 rejects chat tools) and Claude; def is the default.
func opencodeDatabricks(p *providers.Provider, id, dialect, base, model, cred string, routed bool, env []string) (out []string, def string, err error) {
	prov, defID, err := databricksProviders(p, id, dialect, base, model, cred, routed, nil)
	if err != nil {
		return nil, "", err
	}
	def = defID + "/" + model
	body, err := json.Marshal(map[string]any{"$schema": "https://opencode.ai/config.json", "model": def, "provider": prov,
		"permission": nativeWebOff()})
	if err != nil {
		return nil, "", err
	}
	return append(modelsDefined(env), opencodeConfigEnv+"="+string(body)), def, nil
}

// databricksProviders is p's provider blocks with model on them (defID serves it); extra models join when servable.
func databricksProviders(p *providers.Provider, id, dialect, base, model, cred string, routed bool, extra []string) (map[string]any, string, error) {
	chatBase, respBase, claudeBase, err := databricksRoutes(p, dialect, base, routed)
	if err != nil {
		return nil, "", err
	}
	chat, resp, claude, allowed, dropped := splitMenu(p, claudeBase != "")
	if len(dropped) > 0 {
		fmt.Fprintf(agentconfig.CatalogWarn, "opencode: %s has no openai route; left out of the menu: %s\n", p.Name, strings.Join(dropped, ", "))
	}
	for _, alias := range models.AliasNames {
		if s := models.Strip1M(p.Models[alias]); s != "" {
			allowed[s], allowed[p.WireModel(s)] = true, true
		}
	}
	defID, err := defaultProviderID(p, id, model, claudeBase != "", chat, resp, claude, allowed)
	if err != nil {
		return nil, "", err
	}
	for _, m := range extra { // an extra model no wire serves stays off the menu
		_, _ = defaultProviderID(p, id, m, claudeBase != "", chat, resp, claude, allowed)
	}
	prov := map[string]any{
		id + "-gpt": map[string]any{"npm": "@ai-sdk/openai", "name": "GPT (claude-code)", "options": providerOptions(p, cred, respBase, false), "models": resp},
	}
	if len(chat) > 0 {
		prov[id] = map[string]any{"npm": "@ai-sdk/openai-compatible", "name": "Databricks (claude-code)", "options": providerOptions(p, cred, chatBase, false), "models": chat}
	}
	if claudeBase != "" {
		prov[id+"-claude"] = map[string]any{"npm": "@ai-sdk/anthropic", "name": "Claude (claude-code)", "options": providerOptions(p, cred, claudeBase, true), "models": claude}
	}
	return prov, defID, nil
}

// databricksRoutes is p's chat, Responses and Claude base URLs (the last "" when p has no Anthropic route).
func databricksRoutes(p *providers.Provider, dialect, base string, routed bool) (chatBase, respBase, claudeBase string, err error) {
	// Route resolves relative routes and the preset's Protocol/BaseURL
	chatBase, _ = p.Route(providers.ProtocolOpenAI)
	respBase, _ = p.Route(providers.ProtocolResponses)
	if r, ok := p.Route(providers.ProtocolAnthropic); ok {
		claudeBase = r + "/v1"
	}
	if respBase == "" {
		return "", "", "", fmt.Errorf("opencode: provider %s lacks a responses route", p.Name)
	}
	// base is the session base plus the dialect suffix routerRoute added
	if routed {
		b := row.CLI.RouterBases(base, dialect)
		chatBase, respBase, claudeBase = b[providers.ProtocolOpenAI], b[providers.ProtocolResponses], b[providers.ProtocolAnthropic]+"/v1"
	}
	return chatBase, respBase, claudeBase, nil
}

// providerOptions is one provider's options block: base URL, key reference and the row's headers.
func providerOptions(p *providers.Provider, cred, b string, bearer bool) map[string]any {
	ref := "{env:" + openCodeKeyEnv + "}"
	o := map[string]any{"baseURL": b}
	headers := map[string]any{}
	for k, v := range p.Headers {
		headers[k] = v
	}
	if cred != "" {
		o["apiKey"] = ref
		if bearer && p.Auth.HeaderStyle() == providers.HeaderBearer {
			headers["Authorization"] = "Bearer " + ref
		}
	}
	if len(headers) > 0 {
		o["headers"] = headers
	}
	return o
}

// defaultProviderID is the provider id serving model, adding an off-menu model to its menu (chat or claude).
func defaultProviderID(p *providers.Provider, id, model string, claudeRoute bool, chat, resp, claude map[string]any, allowed map[string]bool) (string, error) {
	switch {
	case resp[model] != nil:
		return id + "-gpt", nil
	case claude[model] != nil:
		return id + "-claude", nil
	case chat[model] != nil:
		return id, nil
	}
	_, _, member := providers.FamilyVersion(model) // a family's newest id, judged by its family, not a menu row
	if !allowed[model] && !member {
		return "", fmt.Errorf("opencode: model %q is not on the %s menu; see `claude-code opencode catalog list --live` or `claude-code opencode catalog add`", model, p.Name)
	}
	// an alias off the curated menu
	if claudeRoute && models.FamilyKind(model) == models.FamilyClaude {
		claude[model] = claudeEntry(withLimit(map[string]any{"name": model}, p, model))
		return id + "-claude", nil
	}
	w, ok, why := providers.WireFor(p, model)
	switch {
	case !ok:
		return "", fmt.Errorf("opencode: model %q: %s", model, why)
	case w == providers.ProtocolResponses:
		resp[model] = withLimit(map[string]any{"name": model}, p, model)
		return id + "-gpt", nil
	}
	chat[model] = withLimit(map[string]any{"name": model}, p, model)
	return id, nil
}

// splitMenu sorts the menu over the chat, Responses and Claude providers by wire via catalog.View.
func splitMenu(p *providers.Provider, claudeRoute bool) (chat, resp, claude map[string]any, allowed map[string]bool, dropped []string) {
	chat, resp, claude, allowed = map[string]any{}, map[string]any{}, map[string]any{}, map[string]bool{}
	menu, err := catalog.OpencodeMenuFor(p)
	if err != nil {
		fmt.Fprintln(agentconfig.CatalogWarn, "opencode:", err)
	}
	raw := make([]catalog.ModelEntry, 0, len(menu))
	for _, m := range menu {
		wire := agentconfig.MenuWire(p, m.ID)
		allowed[wire] = true
		raw = append(raw, catalog.ModelEntry{
			Provider: p.Provider, Profile: p.Name, Host: p.EndpointHost(), ModelID: wire,
			Name: m.Label, State: catalog.StateUnknown, Source: catalog.SourceStatic,
		})
	}
	view := catalog.View(raw, agentid.OpenCode, func(e catalog.ModelEntry) (string, string) {
		w, ok, why := providers.WireForIn(menu, p, e.ModelID)
		if !ok {
			return "", why
		}
		return w, ""
	})
	for _, e := range view {
		entry := withLimit(map[string]any{"name": e.Name + " · " + p.Name}, p, e.ModelID)
		switch {
		case e.Wire == "":
			dropped = append(dropped, e.Name)
		case e.Wire == providers.ProtocolResponses:
			resp[e.ModelID] = entry
		case claudeRoute && e.Wire == providers.ProtocolAnthropic:
			claude[e.ModelID] = claudeEntry(entry)
		default:
			chat[e.ModelID] = entry
		}
	}
	return chat, resp, claude, allowed, dropped
}

// claudeEntry marks a Claude menu entry: no tool streaming (the router cannot relay it).
func claudeEntry(entry map[string]any) map[string]any {
	entry["options"] = map[string]any{"toolStreaming": false}
	return entry
}

// withLimit adds OpenCode's limit block when the output cap is known (the schema needs both numbers).
func withLimit(entry map[string]any, p *providers.Provider, id string) map[string]any {
	if l, ok := providers.LimitsFor(p, id); ok && l.Output > 0 {
		entry["limit"] = map[string]any{"context": providers.ContextTokens(p, id, false), "output": l.Output}
	}
	return entry
}
