package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"

	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/proxy"
)

// pairSpec is what a warm pair serves: the harness config of its first leaser and the env its serves start with.
type pairSpec struct {
	key     string
	bin     string
	harness map[string]any // the leaser's config minus providers, model, small_model and plugin proof options
	carried []string       // the leaser's OPENCODE_*, XDG_* and HARNESS_OPENCODE_* env, minus credential and config
}

// pairModel is one session's model as the leaser's config names it, and the registry profile it is served on.
type pairModel struct {
	provider, id, profile string
}

// pairTokenStub stands in for the serve token in the rendered key, so a re-minted token is the same config.
const pairTokenStub = "cct_-"

// specFor is in's pair spec and session model; the model's profile must be a Databricks row on the pair menu.
func specFor(bin string, env []string) (pairSpec, pairModel, error) {
	cfg, err := inlineConfig(env)
	if err != nil {
		return pairSpec{}, pairModel{}, err
	}
	def, _ := cfg["model"].(string)
	provider, id, ok := strings.Cut(def, "/")
	if !ok || provider == "" || id == "" {
		return pairSpec{}, pairModel{}, fmt.Errorf("opencode pair: config names no provider/model (%q)", def)
	}
	menu, profileOf, err := pairMenu(proxy.DispatchPrefix+"-", pairTokenStub)
	if err != nil {
		return pairSpec{}, pairModel{}, err
	}
	if !onMenu(menu, provider, id) {
		return pairSpec{}, pairModel{}, fmt.Errorf("opencode pair: %s is not on the pair menu", def)
	}
	if hasSystemAgent(cfg) { // a per-dispatch prompt in the shared config would respawn the pair every dispatch
		return pairSpec{}, pairModel{}, errors.New("opencode pair: a dispatch system prompt runs on its own server")
	}
	harness := maps.Clone(cfg)
	for _, k := range []string{"provider", "providers", "model", "small_model"} {
		delete(harness, k)
	}
	harness["plugins"] = withoutProof(harness["plugins"])
	spec := pairSpec{bin: bin, harness: harness, carried: carriedEnv(env)}
	body, err := json.Marshal(map[string]any{"harness": harness, "menu": menu, "env": spec.carried})
	if err != nil {
		return pairSpec{}, pairModel{}, err
	}
	spec.key = textutil.SHA256Hex([]byte(binStamp(bin) + "\x00" + string(body)))
	return spec, pairModel{provider: provider, id: id, profile: profileOf[provider]}, nil
}

// render is the serve env for one pair server: spec's harness config with the menu routed via base, asks for proof.
func (s pairSpec) render(base, token, asks string) ([]string, error) {
	major, err := opencodeVersionAt(s.bin)
	if err != nil {
		return nil, err
	}
	menu, _, err := pairMenu(base, token)
	if err != nil {
		return nil, err
	}
	cfg := maps.Clone(s.harness)
	cfg["provider"] = menu
	cfg["plugins"] = withAsks(cfg["plugins"], asks)
	if major >= 2 {
		v2Config(cfg)
	}
	body, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return append(slices.Clone(s.carried), opencodeConfigEnv+"="+string(body), openCodeKeyEnv+"="+token), nil
}

// diffSpec names the top-level config or env keys that differ between old and next when their pair key changes.
func diffSpec(old, next pairSpec) string {
	var diffs []string
	if binStamp(old.bin) != binStamp(next.bin) {
		diffs = append(diffs, "bin")
	}
	diffs = append(diffs, diffHarness(old.harness, next.harness)...)
	diffs = append(diffs, diffCarried(old.carried, next.carried)...)
	if len(diffs) == 0 {
		return "menu"
	}
	return strings.Join(diffs, ", ")
}

func diffHarness(old, next map[string]any) []string {
	keys := map[string]bool{}
	for k := range old {
		keys[k] = true
	}
	for k := range next {
		keys[k] = true
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		a, _ := json.Marshal(old[k])
		b, _ := json.Marshal(next[k])
		if string(a) != string(b) {
			out = append(out, "config."+k)
		}
	}
	return out
}

func diffCarried(old, next []string) []string {
	envMap := func(list []string) map[string]string {
		m := make(map[string]string, len(list))
		for _, kv := range list {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		return m
	}
	a, b := envMap(old), envMap(next)
	keys := map[string]bool{}
	for k := range a {
		keys[k] = true
	}
	for k := range b {
		keys[k] = true
	}
	var out []string
	for _, k := range slices.Sorted(maps.Keys(keys)) {
		if a[k] != b[k] {
			out = append(out, "env."+k)
		}
	}
	return out
}

// pairMenu is one provider block set per Databricks registry row, routed via router base; profileOf maps ids back.
func pairMenu(base, token string) (menu map[string]any, profileOf map[string]string, err error) {
	reg, err := providers.Load()
	if err != nil {
		return nil, nil, fmt.Errorf("opencode pair: %w", err)
	}
	menu, profileOf = map[string]any{}, map[string]string{}
	for _, name := range reg.Names() {
		p := reg.Row(name)
		if p == nil || p.Preset != providers.PresetDatabricks {
			continue
		}
		prov, err := pairProviders(p, base, token)
		if err != nil {
			fmt.Fprintf(agentconfig.CatalogWarn, "opencode pair: %s left off the menu: %v\n", name, err)
			continue
		}
		for id, block := range prov {
			menu[id], profileOf[id] = block, name
		}
	}
	if len(menu) == 0 {
		return nil, nil, errors.New("opencode pair: no Databricks row in the registry")
	}
	return menu, profileOf, nil
}

// pairProviders is p's blocks on the router (one row's alias models on them), as a routed dispatch renders them.
func pairProviders(p *providers.Provider, base, token string) (map[string]any, error) {
	id, err := agentconfig.OwnedID(p)
	if err != nil {
		return nil, err
	}
	dialect := ""
	for _, d := range row.CLI.Dialects {
		if _, ok := p.Route(d); ok {
			dialect = d
			break
		}
	}
	var aliases []string
	for _, alias := range models.AliasNames {
		if s := models.Strip1M(p.Models[alias]); s != "" {
			aliases = append(aliases, p.WireModel(s))
		}
	}
	if dialect == "" || len(aliases) == 0 {
		return nil, errors.New("no opencode route or alias model")
	}
	rp := *p
	rp.Headers = map[string]string{proxy.AgentHeader: row.Name} // the router adds the row's own headers upstream
	routed := proxy.SessionBase(base, p.Name) + row.CLI.RouterSuffix[dialect]
	prov, _, err := databricksProviders(&rp, id, dialect, routed, aliases[0], token, true, aliases[1:])
	return prov, err
}

// hasSystemAgent reports cfg's V1 or V2 agents carrying the dispatch system-prompt agent.
func hasSystemAgent(cfg map[string]any) bool {
	v1, _ := cfg["agent"].(map[string]any)
	v2, _ := cfg["agents"].(map[string]any)
	return v1[opencodeSystemAgent] != nil || v2[opencodeSystemAgent] != nil
}

// onMenu reports whether menu's provider block lists model id.
func onMenu(menu map[string]any, provider, id string) bool {
	block, _ := menu[provider].(map[string]any)
	list, _ := block["models"].(map[string]any)
	_, ok := list[id]
	return ok
}

// inlineConfig is env's OPENCODE_CONFIG_CONTENT object.
func inlineConfig(env []string) (map[string]any, error) {
	for _, kv := range env {
		if body, ok := strings.CutPrefix(kv, opencodeConfigEnv+"="); ok {
			var cfg map[string]any
			if err := json.Unmarshal([]byte(body), &cfg); err != nil || cfg == nil {
				return nil, fmt.Errorf("opencode pair: unreadable inline config: %v", err)
			}
			return cfg, nil
		}
	}
	return nil, errors.New("opencode pair: no inline config")
}

// carriedEnv is env's opencode and XDG settings a pair serve keeps, sorted; credential, password and config left out.
func carriedEnv(env []string) []string {
	var out []string
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch {
		case name == opencodeConfigEnv || name == openCodeKeyEnv || name == opencodeServerPasswordEnv:
		case strings.HasPrefix(name, "OPENCODE_") || strings.HasPrefix(name, "XDG_") || strings.HasPrefix(name, "HARNESS_OPENCODE_"):
			out = append(out, kv)
		}
	}
	slices.Sort(out)
	return out
}

// withoutProof is a plugins list whose proof entries ask at "" (the key stays the same; render fills each server's).
func withoutProof(v any) []any { return withAsks(v, "") }

// withAsks is a copy of a plugins list whose proof entries point at asks, the dir the plugin answers proof asks in.
func withAsks(v any, asks string) []any {
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, it := range list {
		entry, _ := it.(map[string]any)
		if opts, _ := entry["options"].(map[string]any); opts != nil && opts["proof"] != nil {
			entry, opts = maps.Clone(entry), maps.Clone(opts) // entries are shared by both servers' renders
			opts["proof"] = map[string]any{"asks": asks}
			entry["options"] = opts
		}
		out = append(out, entry)
	}
	return out
}

// binStamp is bin's path, size and mtime: a reinstalled binary is a new pair.
func binStamp(bin string) string {
	if fi, err := os.Stat(bin); err == nil {
		return bin + "@" + strconv.FormatInt(fi.Size(), 10) + "@" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
	}
	return bin
}
