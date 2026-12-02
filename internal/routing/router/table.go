package router

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/routing/route"

	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// Aliases are the routed aliases, strongest first; fable stays Claude Code's own alias.
var Aliases = providers.RouteAliases

// ReviewFamily is the family reviewer picks compare: Claude for a Claude id or alias, else the model's, else agentName.
func ReviewFamily(agentName, model string) string {
	switch {
	case models.FamilyOf(model) != "" || slices.Contains(Aliases, model):
		return agentid.Claude
	case model != "":
		return models.FamilyName(model)
	}
	return agentName
}

// TableAgents are the table's columns in roster order; ties in a pick's cost score keep this order.
var TableAgents = providers.RouteAgents

// OpencodeTableModels reads the opencode sonnet/haiku cells for the opencode overlay; ok is false on a load error.
func OpencodeTableModels() (string, string, bool) {
	t, err := Load()
	if err != nil {
		return "", "", false
	}
	sonnet, ok := t.Cell("opencode", "sonnet")
	if !ok || sonnet.Model == "" {
		return "", "", false
	}
	haiku, ok := t.Cell("opencode", "haiku")
	if !ok || haiku.Model == "" {
		return "", "", false
	}
	return sonnet.Model, haiku.Model, true
}

// parsedTable is table.json decoded once per process; LoadFrom clones what it mutates.
var parsedTable = sync.OnceValues(func() (fileTable, error) {
	var f fileTable
	err := json.Unmarshal(assets.RouteTable(), &f)
	return f, err
})

// databricksTiers is table.json's "databricks" table: each alias's ordered bucket of canonical ids, shared by agents.
func databricksTiers() map[string][]string {
	// a malformed table.json fails LoadFrom, which every pick runs first
	f, _ := parsedTable()
	return f.Databricks
}

// DatabricksBucket returns alias's ordered canonical model bucket from table.json, minus ranks.json's rotate:false ids.
func DatabricksBucket(alias string) []string {
	return slices.DeleteFunc(slices.Clone(databricksTiers()[alias]), func(id string) bool {
		r := catalog.RankOf(id)
		return r.Rotate != nil && !*r.Rotate
	})
}

// DatabricksModel is the first member of alias's bucket agent runs and nothing marks unusable, for p; "" if none.
func DatabricksModel(agent, alias string, p *providers.Provider) string {
	return databricksModel(ProviderAccount, agent, alias, p)
}

func databricksModel(acct accountFn, agent, alias string, p *providers.Provider) string {
	if p == nil || p.Preset != providers.PresetDatabricks {
		return ""
	}
	now, st := time.Now(), sharedState()
	// dead[0] is p's own account, where MarkUnserved writes
	dead := deadAccounts(acct, acct(p.Name))
	for _, id := range databricksTiers()[alias] {
		var wire string
		if providers.IsFamily(id) {
			// a listed newest id may be too new for the catalog
			wire, id = providers.ConcreteModel(agent, p, id), ""
		} else {
			wire = SpellServed(p, id, now)
		}
		if _, _, known := models.Resolve(cmp.Or(id, wire)); id != "" && !known && wire == id {
			// an unlisted id with no READY endpoint to spell it by
			continue
		}
		if bucketRunnable(agent, p, wire) && !tierUnusable(st, dead, p, wire, now) {
			return wire
		}
	}
	return ""
}

// bucketRunnable reports whether agent can run wire: claude and gemini their own family, codex a Responses model.
func bucketRunnable(agent string, p *providers.Provider, wire string) bool {
	facts := agentid.Routing(agent)
	return (facts.ModelFamily == "" || string(models.FamilyKind(wire)) == facts.ModelFamily) &&
		(!facts.ResponsesRoute || providers.ServesResponses(p, wire))
}

// tierUnusable reports wire missing or not READY in p's fresh listing, marked unserved, or quota-dead on dead.
func tierUnusable(st State, dead []string, p *providers.Provider, wire string, now time.Time) bool {
	return ListedNotReady(p, wire, now) || unservedMarked(st[dead[0]], p, wire, now) || st.modelDeadOn(dead, wire, now)
}

// Price is USD per 1M tokens.
type Price struct {
	In       float64 `json:"in"`
	CachedIn float64 `json:"cached_in"`
	Out      float64 `json:"out"`
}

type Cell struct {
	Model   string `json:"model"`
	Effort  string `json:"effort,omitempty"`
	Account string `json:"account_key"`
	Price   Price  `json:"price"`
}

type RouteTable struct {
	Billing map[string]string  `json:"billing"`
	Weights map[string]float64 `json:"weights"`
	// Rows is the alias view (opus/sonnet/haiku) of the rows the aliases currently point at.
	Rows map[string]map[string]Cell `json:"-"`
	// ByModel holds every row, keyed by canonical Claude id, then agent.
	ByModel map[string]map[string]Cell `json:"-"`
	// OpencodeSub maps sub id then alias; a missing alias (e.g. zen-free opus) is never served.
	OpencodeSub map[string]map[string]Cell `json:"-"`
	// OpencodeLadder is paid order from LoadFrom; zen-free runs first; empty keeps registry defaults/overlay.
	OpencodeLadder []string `json:"-"`
	// OpencodeRouting holds registry work markers, free aliases and stall deadlines, populated by LoadFrom.
	OpencodeRouting providers.OpencodeRouting `json:"-"`
	// OpencodeRowOverridden marks explicit overlay cells that override the sub-pick, populated by LoadFrom.
	OpencodeRowOverridden map[string]bool `json:"-"`
	// Ladders are the registry's routing.ladders (set in LoadFrom): the fallback order after want, by ladder name.
	Ladders map[string][]providers.Rung `json:"-"`
	// ClaudeAnywhere is routing.claudeAnywhere: claude scores into the ladder instead of going last.
	ClaudeAnywhere bool `json:"-"`

	// the registry LoadFrom applied; AliasOf reads its provider aliases
	reg *providers.Registry
}

// fileTable is table.json's shape: rows keyed by canonical Claude id, then agent.
type fileTable struct {
	Billing     map[string]string          `json:"billing"`
	Weights     map[string]float64         `json:"weights"`
	Rows        map[string]map[string]Cell `json:"rows"`
	OpencodeSub map[string]map[string]Cell `json:"opencode_sub"`
	Databricks  map[string][]string        `json:"databricks"`
}

// cloneRows copies rows two levels deep, so a table's overlay never writes the shared parse.
func cloneRows(rows map[string]map[string]Cell) map[string]map[string]Cell {
	out := make(map[string]map[string]Cell, len(rows))
	for id, byAgent := range rows {
		out[id] = maps.Clone(byAgent)
	}
	return out
}

// rowAlias is the alias name of a Claude row id when an alias currently points at it, else "".
func rowAlias(claudeID string) string {
	if a := models.AliasOf(claudeID); slices.Contains(Aliases, a) {
		return a
	}
	return ""
}

func rowKey(key string) string {
	id, _, ok := models.Resolve(key)
	if !ok {
		return ""
	}
	return id
}

// copilotUnpinned is the copilot account key when no gh user is pinned; route's account gate drops it.
const copilotUnpinned = "github·unpinned"

// Load parses the embedded table, applies the registry's route overlay cell by cell and resolves account keys.
func Load() (*RouteTable, error) {
	// a broken registry still routes on the embedded table
	reg, _ := providers.LoadShared()
	return LoadFrom(reg, copilotUserFrom(reg))
}

func LoadFrom(reg *providers.Registry, ghUser string) (*RouteTable, error) {
	f, err := parsedTable()
	if err != nil {
		return nil, fmt.Errorf("router: table.json: %w", err)
	}
	t := RouteTable{Billing: maps.Clone(f.Billing), Weights: maps.Clone(f.Weights), ByModel: cloneRows(f.Rows),
		OpencodeRowOverridden: map[string]bool{}}
	copilotKey := copilotUnpinned
	if ghUser != "" {
		copilotKey = "github·" + ghUser
	}
	t.Billing[copilotKey] = t.Billing["github·copilot"]
	t.reg = reg
	if err := t.applyRegistry(reg); err != nil {
		return nil, err
	}
	if err := providers.ValidateRouteWeights(t.Weights); err != nil {
		return nil, fmt.Errorf("router: %w", err)
	}
	t.indexRows(copilotKey)
	t.OpencodeSub = opencodeSubAliases(f.OpencodeSub)
	return &t, nil
}

// applyRegistry applies the registry's route overlay, weights and opencode ladder; a nil registry changes nothing.
func (t *RouteTable) applyRegistry(reg *providers.Registry) error {
	if reg == nil {
		return nil
	}
	// sorted: warnings, the first error and two keys naming one row resolve the same way every run
	for _, agent := range slices.Sorted(maps.Keys(reg.Routing.Cells)) {
		rows := reg.Routing.Cells[agent]
		for _, key := range slices.Sorted(maps.Keys(rows)) {
			id, err := t.applyRouteOverlayCell(agent, key, rows[key])
			if errors.Is(err, errStaleCell) {
				warnStaleCell(err)
				continue
			}
			if err != nil {
				return err
			}
			if alias := rowAlias(id); agentid.Routing(agent).SubLadder && alias != "" {
				t.OpencodeRowOverridden[alias] = true
			}
		}
	}
	if len(reg.Routing.Weights) > 0 {
		// an overlay replaces the weights whole, so they still sum to 1
		t.Weights = reg.Routing.Weights
	}
	// already normalized to sub ids by providers.Parse
	t.OpencodeLadder = reg.Routing.Opencode.LadderOrder()
	t.OpencodeRouting = reg.Routing.Opencode
	t.Ladders, t.ClaudeAnywhere = reg.Routing.Ladders, reg.Routing.ClaudeAnywhereOn()
	return nil
}

// indexRows stamps copilot's account key on every row and builds the per-alias Rows view.
func (t *RouteTable) indexRows(copilotKey string) {
	t.Rows = map[string]map[string]Cell{}
	for id, byAgent := range t.ByModel {
		c := byAgent["copilot"]
		c.Account = copilotKey
		byAgent["copilot"] = c
		alias := rowAlias(id)
		if alias == "" {
			continue
		}
		for agent, cell := range byAgent {
			if t.Rows[agent] == nil {
				t.Rows[agent] = map[string]Cell{}
			}
			t.Rows[agent][alias] = cell
		}
	}
}

func opencodeSubAliases(subs map[string]map[string]Cell) map[string]map[string]Cell {
	out := map[string]map[string]Cell{}
	for sub, rows := range subs {
		out[sub] = map[string]Cell{}
		for id, cell := range rows {
			if alias := rowAlias(id); alias != "" {
				out[sub][alias] = cell
			}
		}
	}
	return out
}

// errStaleCell marks an overlay cell the embedded table no longer has; LoadFrom skips it instead of failing.
var errStaleCell = errors.New("skipped: the route table no longer has it")

// warnedCells holds the stale-cell warnings already printed, so each prints once per process.
var warnedCells sync.Map

func warnStaleCell(err error) {
	if _, seen := warnedCells.LoadOrStore(err.Error(), true); !seen {
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
}

// applyRouteOverlayCell merges one overlay cell (o) into ByModel[row][agent] and returns the row id.
func (t *RouteTable) applyRouteOverlayCell(agent, key string, o providers.RouteCell) (string, error) {
	id := rowKey(key)
	c, ok := t.ByModel[id][agent]
	if !ok {
		return "", fmt.Errorf("router: overlay names unknown cell %s/%s: %w", agent, key, errStaleCell)
	}
	if o.Account == "" && o.Model != "" && agentid.Routing(agent).SubLadder && prefixOf(o.Model) != prefixOf(c.Model) {
		acct, err := opencodeOverrideAccount(prefixOf(o.Model))
		if err != nil {
			return "", fmt.Errorf("router: overlay %s/%s: %w", agent, key, err)
		}
		c.Account = acct
	}
	c.Model = cmp.Or(o.Model, c.Model)
	c.Effort = cmp.Or(o.Effort, c.Effort)
	if o.Account != "" {
		if _, ok := t.Billing[o.Account]; !ok {
			return "", fmt.Errorf("router: overlay %s/%s: account_key %q names no known billing entry", agent, key, o.Account)
		}
		c.Account = o.Account
	}
	t.ByModel[id][agent] = c
	return id, nil
}

// CopilotUser is the pinned github profile billed as github·<name>; the router never picks another account.
func CopilotUser() string {
	reg, _ := providers.LoadShared()
	return copilotUserFrom(reg)
}

func copilotUserFrom(reg *providers.Registry) string {
	_, profile := providers.CopilotLogin(reg)
	return profile
}

// prefixOf returns the provider prefix of a "prefix/model" id ("" when model carries no prefix).
func prefixOf(model string) string {
	prefix, _, ok := strings.Cut(model, "/")
	if !ok {
		return ""
	}
	return prefix
}

// opencodeOverrideAccount is the billing account for an opencode cell whose model prefix leaves opencode-go.
func opencodeOverrideAccount(prefix string) (string, error) {
	switch prefix {
	case "opencode-go", "opencode":
		return "opencode·go", nil
	case "github-copilot":
		return "opencode·github-copilot", nil
	case "openai":
		return "opencode·openai", nil
	case "nvidia":
		return "opencode·nvidia", nil
	default:
		return "", fmt.Errorf("model prefix %q has no known billing account; set account_key explicitly", prefix)
	}
}

// Cell returns the agent's row at alias; ok is false for an unknown agent or alias.
func (t *RouteTable) Cell(agent, alias string) (Cell, bool) {
	c, ok := t.Rows[agent][alias]
	return c, ok
}

// cellForPick returns agent's cell at alias, falling back to opus when alias is fable (table.json has no fable row).
func (t *RouteTable) cellForPick(agent, alias string) (Cell, bool) {
	if c, ok := t.Cell(agent, alias); ok {
		return c, true
	}
	if alias == models.Fable {
		return t.Cell(agent, models.Opus)
	}
	return Cell{}, false
}

// AliasOf maps aliases, table models, Claude families or registry alias ids; unmatched returns "" for classification.
func (t *RouteTable) AliasOf(model string) string {
	model = models.Strip1M(strings.TrimSpace(model))
	if model == "" {
		return ""
	}
	if slices.Contains(Aliases, model) {
		return model
	}
	if alias := t.aliasOfCell(model); alias != "" {
		return alias
	}
	if f := models.FamilyOf(model); slices.Contains(Aliases, f) {
		return f
	}
	return t.registryAliasOf(model)
}

// aliasOfCell is the alias whose table cell (any agent) runs the same model as bare in any spelling; "" if none.
func (t *RouteTable) aliasOfCell(bare string) string {
	key := models.ModelKey(bare)
	for _, alias := range Aliases {
		for _, agent := range TableAgents {
			if models.ModelKey(t.Rows[agent][alias].Model) == key {
				return alias
			}
		}
	}
	return ""
}

// registryAliasOf is the alias some provider of the loaded registry maps bare to; "" if none or no registry.
func (t *RouteTable) registryAliasOf(bare string) string {
	if t.reg == nil {
		return ""
	}
	for _, name := range t.reg.Names() {
		if s := t.reg.Providers[name].AliasOf(bare); slices.Contains(Aliases, s) {
			return s
		}
	}
	return ""
}

// ModelRow is a --model's row alias and canonical Claude id; exact a non-Claude id as asked, never a family name.
func ModelRow(model string) (alias, row, exact string) {
	if model == route.AutoArm || providers.FamilyName(model) != "" {
		return "", "", ""
	}
	canonical, _, ok := models.Resolve(model)
	switch {
	// not in the catalog: still an exact request, never a silent default
	case !ok && strings.TrimSpace(model) != "":
		return "", "", strings.TrimSpace(model)
	case !ok:
		return "", "", ""
	case models.FamilyKind(canonical) != models.FamilyClaude:
		return "", "", canonical
	}
	alias = cmp.Or(models.AliasOf(canonical), models.FamilyOf(canonical))
	if !slices.Contains(Aliases, alias) {
		alias = ""
	}
	return alias, canonical, ""
}

// ClaudeCellModel is the alias a canonical claude cell id backs, so session pins resolve it; else the id itself.
func ClaudeCellModel(cell string) string {
	canonical, _, ok := models.Resolve(cell)
	if !ok {
		return cell
	}
	return cmp.Or(models.AliasOf(canonical), canonical)
}

// LowestAliasServing is the lowest alias (haiku up) whose cell for agent resolves to id, else "".
func (t *RouteTable) LowestAliasServing(agent, id string) string {
	for _, alias := range slices.Backward(Aliases) {
		if c, ok := t.Rows[agent][alias]; ok {
			if models.SameModel(effortFree(c.Model), id) {
				return alias
			}
		}
	}
	return ""
}

// effortFree is a gemini cell id without its effort suffix ("gemini-3.8-flash-low" → "gemini-3.8-flash"), else id.
func effortFree(id string) string {
	if models.FamilyKind(id) != models.FamilyGemini {
		return id
	}
	for _, sfx := range []string{"-minimal", "-low", "-medium", "-high"} {
		if base, ok := strings.CutSuffix(id, sfx); ok {
			return base
		}
	}
	return id
}

// ClaudeTierCell points cell at claude's lowest alias serving the non-Claude dispatch model.
func (t *RouteTable) ClaudeTierCell(want, dispatchID string, cell *Cell) {
	tier := t.LowestAliasServing(want, dispatchID)
	if tier == "" {
		return
	}
	if tc, ok := t.Rows["claude"][tier]; ok {
		cell.Model, cell.Effort = tc.Model, tc.Effort
	}
}

// NonClaudeDispatchID is the non-Claude model the dispatch runs: the exact --model, else the wanted agent's model pin.
func NonClaudeDispatchID(exact string, explicitModel bool, pinModel string) string {
	if exact != "" || explicitModel || pinModel == "" {
		return exact
	}
	if id, _, ok := models.Resolve(pinModel); ok && models.FamilyKind(id) != models.FamilyClaude {
		return id
	}
	return ""
}

// AsksModel reports the caller's --model naming the model a pin cell already runs: the pin is the requested target.
func AsksModel(callerModel, cell string) bool {
	return models.SameModel(callerModel, cell)
}

// CellServing is agent's cell (any row, then the opencode sub-candidates when hub) whose model is exact.
func (t *RouteTable) CellServing(agent, exact string, hub bool) (Cell, bool) {
	serves := func(c Cell) bool { id, _, ok := models.Resolve(c.Model); return ok && id == exact }
	for _, row := range slices.Sorted(maps.Keys(t.ByModel)) {
		if c, ok := t.ByModel[row][agent]; ok && serves(c) {
			return c, true
		}
	}
	if !hub {
		return Cell{}, false
	}
	for _, sub := range slices.Sorted(maps.Keys(t.OpencodeSub)) {
		for _, alias := range slices.Sorted(maps.Keys(t.OpencodeSub[sub])) {
			if c := t.OpencodeSub[sub][alias]; serves(c) {
				return c, true
			}
		}
	}
	return Cell{}, false
}

// PreviewAlias is the alias a preview routes model at: its own, else the task's classified one, else sonnet.
func (t *RouteTable) PreviewAlias(model, task string) string {
	hint := t.AliasOf(model)
	if hint == "" && task != "" {
		hint = RuleClassifier{}.Alias(task)
	}
	return cmp.Or(hint, Aliases[1])
}
