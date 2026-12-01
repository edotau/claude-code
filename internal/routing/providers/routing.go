package providers

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
)

// firstOutputFloor is FirstOutput's last-resort value when FreeFirstOutput is empty or unparsable.
const firstOutputFloor = 90 * time.Second

// Routing is the one `routing` object in the providers overlay: weights, cells, switches, ladders, opencode knobs.
type Routing struct {
	// Weights replaces internal/router's composite-score weights whole.
	Weights map[string]float64 `json:"weights,omitempty"`
	// Cells overrides internal/router's table cells, keyed agent → alias.
	Cells map[string]map[string]RouteCell `json:"cells,omitempty"`
	// ServedAware lets the router pick Databricks models the workspace lists READY; nil = off (static menu).
	ServedAware *bool `json:"servedAware,omitempty"`
	// ClaudeAnywhere scores claude into the first ladder rung it beats instead of last; nil = off.
	ClaudeAnywhere *bool `json:"claudeAnywhere,omitempty"`
	// Ladders orders the fallback agents after want, keyed by ladder name; an overlay replaces a ladder by name.
	Ladders  map[string][]Rung `json:"ladders,omitempty"`
	Opencode OpencodeRouting   `json:"opencode,omitzero"`
	// SpendCap stops the proxy's metered calls at a USD spend; nil fields are off (the default).
	SpendCap SpendCap `json:"spendCap,omitzero"`
	// Classifier orders tier classifier backends (ClassifierBackends); nil = DefaultClassifierOrder, [] = keywords only.
	Classifier []string `json:"classifier,omitzero"`
	// Pool sets the default tier pool for untyped dispatches (PoolNames); empty defaults to DefaultPool.
	Pool string `json:"pool,omitempty"`
	// ModelRoutes orders each model's route rows as "provider:profile" ("auto" = any profile), keyed by alias or id.
	ModelRoutes map[string][]string `json:"modelRoutes,omitzero"`
}

// Tier pool names for Routing.Pool and --pool.
const (
	PoolClaude     = "claude"     // Claude models ({haiku, sonnet, opus, fable}) across Anthropic + Databricks
	PoolNative     = "native"     // first-party mix: Claude, OpenAI GPT (excluding gpt-oss), Gemini on non-hub rows
	PoolHybrid     = "hybrid"     // hub/aggregator agents: opencode and copilot
	PoolDatabricks = "databricks" // all ready slots on configured Databricks workspaces, across all model families
	PoolAuto       = "auto"       // every ready slot in the tier
)

// PoolNames lists the valid tier-pool selectors for --pool and routing.pool; DefaultPool applies when unset.
var (
	PoolNames   = []string{PoolClaude, PoolNative, PoolHybrid, PoolDatabricks, PoolAuto}
	DefaultPool = PoolClaude
)

// EffectivePool returns r.Pool when set, else DefaultPool.
func (r Routing) EffectivePool() string { return cmp.Or(r.Pool, DefaultPool) }

func validatePool(pool string) []string {
	if pool != "" && !slices.Contains(PoolNames, pool) {
		return []string{fmt.Sprintf("routing.pool %q unknown (%s)", pool, strings.Join(PoolNames, ", "))}
	}
	return nil
}

// RouteAuto is a ModelRoutes profile matching any profile of the provider; other profiles are not validated.
const RouteAuto = "auto"

// SplitModelRoute splits a ModelRoutes entry "provider:profile"; ok is false unless both parts are set.
func SplitModelRoute(entry string) (provider, profile string, ok bool) {
	provider, profile, ok = strings.Cut(entry, ":")
	return provider, profile, ok && provider != "" && profile != ""
}

// validateModelRoutes flags an unknown model key, a malformed or unknown-provider entry, or a repeated entry.
func validateModelRoutes(routes map[string][]string) []string {
	var errs []string
	for _, model := range slices.Sorted(maps.Keys(routes)) {
		if !validRouteRow(model) {
			errs = append(errs, fmt.Sprintf("routing.modelRoutes names unknown alias or Claude id %q", model))
		}
		if len(routes[model]) == 0 {
			errs = append(errs, fmt.Sprintf("routing.modelRoutes.%s lists no route", model))
		}
		for i, e := range routes[model] {
			prov, _, ok := SplitModelRoute(e)
			switch {
			case slices.Index(routes[model], e) != i:
				errs = append(errs, fmt.Sprintf("routing.modelRoutes.%s lists %q twice", model, e))
			case !ok || !slices.Contains(providerKeys, prov):
				errs = append(errs, fmt.Sprintf("routing.modelRoutes.%s entry %q must be provider:profile of a known provider", model, e))
			}
		}
	}
	return errs
}

// Tier classifier backend names for Routing.Classifier; the keyword rules are always the last resort and take no entry.
const (
	ClassifierJev   = "jev"
	ClassifierFast  = "fast"
	ClassifierLocal = "local"
)

// ClassifierBackends are the names Routing.Classifier accepts; DefaultClassifierOrder applies when unset (nil).
var (
	ClassifierBackends     = []string{ClassifierJev, ClassifierFast, ClassifierLocal}
	DefaultClassifierOrder = []string{ClassifierJev, ClassifierFast}
)

// validateClassifier flags an unknown or repeated backend; retired "haiku" is tolerated so older configs still load.
func validateClassifier(order []string) []string {
	var errs []string
	for i, n := range order {
		switch {
		case n == "haiku":
		case !slices.Contains(ClassifierBackends, n):
			errs = append(errs, fmt.Sprintf("routing.classifier names unknown backend %q (%s)", n, strings.Join(ClassifierBackends, ", ")))
		case slices.Index(order, n) != i:
			errs = append(errs, fmt.Sprintf("routing.classifier lists %q twice", n))
		}
	}
	return errs
}

// SpendCap is the proxy's metered-spend cap in USD per session and per local day; nil is off.
type SpendCap struct {
	SessionUSD *float64 `json:"sessionUSD,omitempty"`
	DayUSD     *float64 `json:"dayUSD,omitempty"`
}

// On reports whether either cap is set.
func (c SpendCap) On() bool { return c.SessionUSD != nil || c.DayUSD != nil }

// maxSpendCapUSD bounds a spend cap field.
const maxSpendCapUSD = 1000000

// validateSpendCap flags a set field that is not a finite USD amount in (0, maxSpendCapUSD].
func validateSpendCap(c SpendCap) []string {
	var errs []string
	for _, f := range []struct {
		name string
		v    *float64
	}{{"dayUSD", c.DayUSD}, {"sessionUSD", c.SessionUSD}} {
		if f.v != nil && !(*f.v > 0 && *f.v <= maxSpendCapUSD) {
			errs = append(errs, fmt.Sprintf("spendCap.%s: must be a finite USD amount in (0, %d]", f.name, maxSpendCapUSD))
		}
	}
	return errs
}

// Ladder names: default unless a databricks:<p> confinement asks (router.ladderName); a provider only filters default.
const (
	LadderDefault    = "default"
	LadderDatabricks = "databricks"
)

// ladderNames are the ladders routing.ladders may set.
var ladderNames = []string{LadderDefault, LadderDatabricks}

// Rung is one ladder step: an agent, a provider or both; Models orders its vendor models (opencode: sub ids).
type Rung struct {
	Agent    string   `json:"agent,omitempty"`
	Provider string   `json:"provider,omitempty"`
	Models   []string `json:"models,omitempty"`
}

// label names the rung in errors and skips: "agent/provider", "*" for an unset side.
func (g Rung) label() string { return cmp.Or(g.Agent, "*") + "/" + cmp.Or(g.Provider, "*") }

// OpencodeRouting is opencode's sub-pick knobs; Ladder, WorkRepoMarkers and FreeTiers are pointers: nil is unset.
type OpencodeRouting struct {
	// Ladder orders opencode's own paid backends (RouteOpencodeSubIDs); the free Zen catalog always runs first.
	Ladder *[]string `json:"ladder,omitempty"`
	// WorkRepoMarkers are remote-URL substrings marking a repo as work, which zen-free never serves; none by default.
	WorkRepoMarkers *[]string `json:"workRepoMarkers,omitempty"`
	// FreeTiers are the aliases zen-free may serve; defaults.json seeds sonnet+haiku. "opus" is rejected by Validate.
	FreeTiers *[]string `json:"freeTiers,omitempty"`
	// FreeFirstOutput is the free dispatch's stall deadline, a Go duration string; defaults.json seeds "90s".
	FreeFirstOutput string `json:"freeFirstOutput,omitempty"`
}

// LadderOrder returns the configured paid-backend ladder order; nil (unset) reads as no paid backends.
func (o OpencodeRouting) LadderOrder() []string {
	if o.Ladder == nil {
		return nil
	}
	return *o.Ladder
}

// Markers returns the work-repo markers to check (merged registry field; defaults.json seeds it).
func (o OpencodeRouting) Markers() []string {
	if o.WorkRepoMarkers == nil {
		return nil
	}
	return *o.WorkRepoMarkers
}

// FreeTierOK reports whether zen-free may serve alias (merged registry field; defaults.json seeds it).
func (o OpencodeRouting) FreeTierOK(alias string) bool {
	if o.FreeTiers == nil {
		return false
	}
	return slices.Contains(*o.FreeTiers, alias)
}

// FirstOutput is the free dispatch's stall deadline: the merged field when it parses positive, else firstOutputFloor.
func (o OpencodeRouting) FirstOutput() time.Duration {
	if d, err := time.ParseDuration(o.FreeFirstOutput); err == nil && d > 0 {
		return d
	}
	return firstOutputFloor
}

// ClaudeAnywhereOn reports whether claude scores into the ladder: nil (unset) defaults to off.
func (r Routing) ClaudeAnywhereOn() bool {
	return r.ClaudeAnywhere != nil && *r.ClaudeAnywhere
}

// ServedAwareOn reports whether served-model-aware routing is on: nil (unset) defaults to off.
func (r Routing) ServedAwareOn() bool {
	return r.ServedAware != nil && *r.ServedAware
}

// ServedRoutingOn reads the merged servedAware switch (defaults.json never sets it); a load failure reads as off.
func ServedRoutingOn() bool {
	reg, err := LoadShared()
	return err == nil && reg.Routing.ServedAwareOn()
}

// DefaultRouting is defaults.json's own routing object with no overlay, so lane B can label a value default or vault.
func DefaultRouting() Routing {
	var base Registry
	if err := json.Unmarshal(providerDefaults(), &base); err != nil {
		return Routing{}
	}
	return base.Routing
}

// validateRouting checks a routing object's shape: weight names/sum, cell names and opencode's own fields.
func validateRouting(r Routing) []string {
	errs := validateRouteCells(r.Cells)
	if err := ValidateRouteWeights(r.Weights); err != nil {
		errs = append(errs, err.Error())
	}
	errs = append(errs, validateSpendCap(r.SpendCap)...)
	errs = append(errs, validateClassifier(r.Classifier)...)
	errs = append(errs, validatePool(r.Pool)...)
	errs = append(errs, validateModelRoutes(r.ModelRoutes)...)
	return append(errs, validateOpencodeRouting(r.Opencode)...)
}

// validateRouteCells checks each cell's agent, alias and account names.
func validateRouteCells(cells map[string]map[string]RouteCell) []string {
	var errs []string
	for _, agent := range slices.Sorted(maps.Keys(cells)) {
		aliases := cells[agent]
		if !slices.Contains(RouteAgents, agent) {
			errs = append(errs, fmt.Sprintf("routing.cells names unknown agent %q", agent))
			continue
		}
		for _, alias := range slices.Sorted(maps.Keys(aliases)) {
			cell := aliases[alias]
			if !validRouteRow(alias) {
				errs = append(errs, fmt.Sprintf("routing.cells %s/%s names unknown alias or Claude id", agent, alias))
			}
			errs = append(errs, validateCellAccount(agent, alias, cell)...)
		}
	}
	return errs
}

// validateCellAccount checks one cell's account_key, or the billing account its opencode model prefix implies.
func validateCellAccount(agent, alias string, cell RouteCell) []string {
	switch {
	case cell.Account != "" && !validRouteAccountKey(cell.Account):
		return []string{fmt.Sprintf("routing.cells %s/%s names account_key %q with no known billing entry", agent, alias, cell.Account)}
	case cell.Account == "" && agentid.Routing(agent).SubLadder && cell.Model != "" &&
		!slices.Contains(routeOpencodeModelPrefixes, routeModelPrefix(cell.Model)):
		return []string{fmt.Sprintf("routing.cells opencode/%s model %q prefix has no known billing account; set account_key explicitly", alias, cell.Model)}
	}
	return nil
}

// validateOpencodeRouting checks opencode's ladder, freeTiers and freeFirstOutput.
func validateOpencodeRouting(o OpencodeRouting) []string {
	var errs []string
	for _, n := range o.LadderOrder() {
		if !slices.Contains(RouteOpencodeSubIDs, n) {
			errs = append(errs, fmt.Sprintf("routing.opencode.ladder names unknown opencode sub id %q (%s)", n, strings.Join(RouteOpencodeSubIDs, ", ")))
		}
	}
	if o.FreeTierOK("opus") {
		errs = append(errs, "routing.opencode.freeTiers cannot include \"opus\"")
	}
	if o.FreeFirstOutput != "" {
		if d, err := time.ParseDuration(o.FreeFirstOutput); err != nil || d <= 0 {
			errs = append(errs, fmt.Sprintf("routing.opencode.freeFirstOutput %q must be a positive Go duration", o.FreeFirstOutput))
		}
	}
	return errs
}

// validateLadders checks each ladder's name and rungs; an error names the ladder, the rung index and its label.
func validateLadders(r *Registry) []string {
	var errs []string
	for _, name := range slices.Sorted(maps.Keys(r.Routing.Ladders)) {
		if !slices.Contains(ladderNames, name) {
			errs = append(errs, fmt.Sprintf("routing.ladders names unknown ladder %q (%s)", name, strings.Join(ladderNames, ", ")))
			continue
		}
		seen := map[string]bool{}
		for i, g := range r.Routing.Ladders[name] {
			label := fmt.Sprintf("routing.ladders.%s[%d] %s", name, i, g.label())
			if seen[g.label()] {
				errs = append(errs, label+" duplicates an earlier rung")
				continue
			}
			seen[g.label()] = true
			errs = append(errs, validateRung(r, label, g)...)
		}
	}
	return errs
}

// validateRung checks one rung's agent, provider and models.
func validateRung(r *Registry, label string, g Rung) []string {
	if g.Agent == "" && g.Provider == "" {
		return []string{label + " names neither an agent nor a provider"}
	}
	errs := rungNameErrors(label, g)
	if len(g.Models) > 0 && g.Agent == "" {
		return append(errs, label+" lists models without an agent")
	}
	for _, m := range g.Models {
		if !rungModelOK(r, g.Agent, m) {
			errs = append(errs, fmt.Sprintf("%s model %q is no alias or model a row serves", label, m))
		}
	}
	return errs
}

// rungNameErrors checks that a rung's agent and provider, when set, are known.
func rungNameErrors(label string, g Rung) []string {
	var errs []string
	if g.Agent != "" && !slices.Contains(RouteAgents, g.Agent) {
		errs = append(errs, fmt.Sprintf("%s names unknown agent %q (%s)", label, g.Agent, strings.Join(RouteAgents, ", ")))
	}
	if g.Provider != "" && !slices.Contains(providerKeys, g.Provider) {
		errs = append(errs, fmt.Sprintf("%s names unknown provider %q (%s)", label, g.Provider, strings.Join(providerKeys, ", ")))
	}
	return errs
}

// FamilyDefaults maps each GPT family alias to the concrete id it falls back to when a row lists no member.
var FamilyDefaults = map[string]string{"sol": "gpt-6.1-sol", "astra": "gpt-6-astra", "terra": "gpt-6.1-terra", "luna": "gpt-6-luna"}

// IsFamily reports whether name is a GPT family alias (sol, astra, terra, luna).
func IsFamily(name string) bool {
	_, ok := FamilyDefaults[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// FamilyName is the family a typed model names ("sol"); "" for any other model.
func FamilyName(model string) string {
	if !IsFamily(model) {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(model))
}

// FamilyPick resolves a family on a row for an agent; the router sets it, as providers cannot import the router.
var FamilyPick func(agent, family string, p *Provider) string

// ConcreteModel is the one pairing rule: a family name on row p becomes the id p runs; any other model is unchanged.
func ConcreteModel(agent string, p *Provider, model string) string {
	if !IsFamily(model) {
		return model
	}
	family := strings.ToLower(strings.TrimSpace(model))
	if FamilyPick != nil {
		return FamilyPick(agent, family, p)
	}
	if p == nil {
		return FamilyDefaults[family]
	}
	return p.WireModel(FamilyDefaults[family])
}

var familyIDRE = sync.OnceValue(func() *regexp.Regexp {
	return regexp.MustCompile(`^(?:.*/)?(?:databricks-)?gpt-(\d+(?:[.-]\d+)*)-([a-z]+)$`)
})

// FamilyVersion is id's family and numeric version ("databricks-gpt-6-1-sol" → sol, [6 1]); ok false for other ids.
func FamilyVersion(id string) (family string, version []int, ok bool) {
	m := familyIDRE().FindStringSubmatch(strings.ToLower(strings.TrimSpace(id)))
	if m == nil || !IsFamily(m[2]) {
		return "", nil, false
	}
	for part := range strings.FieldsFuncSeq(m[1], func(r rune) bool { return r == '.' || r == '-' }) {
		n, err := strconv.Atoi(part)
		if err != nil {
			return "", nil, false
		}
		version = append(version, n)
	}
	return m[2], version, true
}

// familySibling is the known id of an uncatalogued family member's family ("gpt-7-sol" → gpt-6.1-sol); ok false else.
func familySibling(id string) (string, bool) {
	if _, _, known := models.Resolve(id); known {
		return "", false
	}
	f, _, ok := FamilyVersion(id)
	return FamilyDefaults[f], ok && !models.SameModel(FamilyDefaults[f], id)
}

// rungModelOK: opencode takes sub ids; others an alias, a family or a model a row, the seed or saved menu serves.
func rungModelOK(r *Registry, agent, m string) bool {
	if agentid.Routing(agent).SubLadder {
		return slices.Contains(RouteOpencodeSubIDs, m)
	}
	if slices.Contains(RouteAliases, m) || IsFamily(m) {
		return true
	}
	id, _, ok := models.Resolve(m)
	if !ok {
		return false
	}
	if slices.ContainsFunc(DatabricksOpencodeMenu, func(e OpencodeModel) bool { return e.ID == id }) {
		return true
	}
	for _, n := range r.Names() {
		for _, v := range r.Providers[n].Models {
			if c, _, ok := models.Resolve(v); ok && c == id {
				return true
			}
		}
	}
	// The saved menu is read last, so a rung the seed or a row already accepts never opens the vault.
	return slices.ContainsFunc(OpencodeMenu(), func(e OpencodeModel) bool { return e.ID == id })
}

// validRouteRow reports whether key names a routed row: an alias, or a canonical Claude id of a routed alias.
func validRouteRow(key string) bool {
	if slices.Contains(RouteAliases, key) {
		return true
	}
	canonical, _, ok := models.Resolve(key)
	return ok && slices.Contains(RouteAliases, models.FamilyOf(canonical))
}

// UpdateRouting applies fn to the overlay's routing object, validates the merge and writes it, keeping providers.prev.
func UpdateRouting(fn func(*Routing) error) error {
	return vault.Update(func(tx *vault.Tx) error {
		old, _ := tx.Get(vault.Overlay, "providers")
		newDoc, err := routingDoc(old, fn)
		if err != nil {
			return err
		}
		if err := tx.Put(vault.Overlay, "providers.prev", old); err != nil {
			return err
		}
		return tx.Put(vault.Overlay, "providers", string(newDoc))
	})
}

// routingDoc applies fn to the routing object in the stored overlay doc old and returns the validated new doc.
func routingDoc(old string, fn func(*Routing) error) ([]byte, error) {
	doc, err := decodeOverlayTop(old)
	if err != nil {
		return nil, err
	}
	var r Routing
	if b, ok := doc["routing"]; ok {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&r); err != nil {
			return nil, fmt.Errorf("vault overlay/providers: routing: %w", err)
		}
	}
	if err := fn(&r); err != nil {
		return nil, err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	doc["routing"] = b
	newDoc, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	newDoc = append(newDoc, '\n')
	if err := Validate(newDoc); err != nil {
		return nil, err
	}
	return newDoc, nil
}

// RouteWeightsSource reports "vault" when the vault overlay's own routing object sets weights, else "default".
func RouteWeightsSource() string {
	overlay, err := RoutingOverlay()
	if err != nil || overlay.Weights == nil {
		return "default"
	}
	return "vault"
}

// FormatUSD prints dollars with two decimals, or four for a sub-cent value so a tiny cap is not shown as $0.00.
func FormatUSD(v float64) string {
	if v > 0 && v < 0.01 {
		return fmt.Sprintf("$%.4f", v)
	}
	return fmt.Sprintf("$%.2f", v)
}
