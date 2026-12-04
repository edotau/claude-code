// rotation.go: auto's rotation pool, served models on the agent's rows that meet the tier's ranks.json rule.
package agent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/retry"
	"github.com/edotau/claude-code/internal/driver/copilotauth"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/router"
	"github.com/edotau/claude-code/internal/routing/served"
)

var candidateMemo = paths.NewMemo[routingKey, []catalog.Candidate]("agent.rotation-candidates")
var acceptedMemo = paths.NewMemo[routingKey, acceptedList]("agent.accepted-ids")

type routingKey struct {
	registry *providers.Registry
	listing  *served.ServedModel
	inputs   [32]byte
}

type acceptedList struct {
	ids   []string
	fresh bool
}

// routingListKey binds reuse to the row, registry, menu, listing, probes and live endpoint marks.
func routingListKey(reg *providers.Registry, agentName string, p *providers.Provider, tools bool, now time.Time) (routingKey, error) {
	if reg == nil {
		var err error
		reg, err = providers.LoadShared()
		if err != nil {
			return routingKey{}, err
		}
	}
	listing, listed := served.Shared(p.Name)
	gh, ghFresh := githubSnapshot(p, now)
	var snapshot []string
	if p.Provider == "github" {
		snapshot = copilotauth.IDs(p)
	}
	state, err := router.RoutingStateKey(now)
	if err != nil {
		return routingKey{}, err
	}
	dropped, err := catalog.DroppedIDs(p)
	if err != nil {
		return routingKey{}, err
	}
	var probes any
	if tools {
		checks, _ := catalog.LoadCheckCache(p.Name)
		probes = checks
	}
	data, err := json.Marshal([]any{agentName, p.Name, p, providers.OpencodeMenu(), listed, listing.FetchedAt,
		len(listing.Models), listing.Fresh(now), gh, ghFresh, snapshot, state, dropped, tools, probes})
	if err != nil {
		return routingKey{}, err
	}
	key := routingKey{registry: reg, inputs: sha256.Sum256(data)}
	if len(listing.Models) > 0 {
		key.listing = &listing.Models[0]
	}
	return key, nil
}

func memoCandidates(reg *providers.Registry, agentName string, p *providers.Provider, tools bool, now time.Time) []catalog.Candidate {
	key, err := routingListKey(reg, agentName, p, tools, now)
	if err != nil {
		return rotationCandidates(reg, agentName, p, tools, now)
	}
	out, err := candidateMemo.Do(key, func([]catalog.Candidate, error) time.Duration { return 0 }, func() ([]catalog.Candidate, error) {
		return rotationCandidates(reg, agentName, p, tools, now), nil
	})
	if err != nil {
		return rotationCandidates(reg, agentName, p, tools, now)
	}
	return slices.Clone(out)
}

// poolOf is the lazy any-tier rotation pool of agentName on p, for router's pool checks.
func poolOf(agentName string, p *providers.Provider) func() []string {
	return func() []string { return rotationPool(agentName, "", p, false, time.Now()) }
}

type peekKey struct{}

// PeekContext marks ctx's route resolution as a label: a rotation pick is peeked, never recorded.
func PeekContext(ctx context.Context) context.Context { return context.WithValue(ctx, peekKey{}, true) }

type peekMemoKey struct{}

// withPeekMemo is ctx whose rotation peeks leave their pick in the returned string, for a compare-and-stamp.
func withPeekMemo(ctx context.Context) (context.Context, *string) {
	memo := new(string)
	return context.WithValue(ctx, peekMemoKey{}, memo), memo
}

func notePeek(ctx context.Context, m string) {
	if memo, ok := ctx.Value(peekMemoKey{}).(*string); ok {
		*memo = m
	}
}

// Peeking reports whether ctx carries PeekContext's mark.
func Peeking(ctx context.Context) bool { v, _ := ctx.Value(peekKey{}).(bool); return v }

// rotationTiers maps a route alias to the ranks.json rotation tier whose floor and cost cap it takes.
var rotationTiers = map[string]string{models.Haiku: "fast", models.Sonnet: "standard", models.Opus: "deep", models.Fable: "frontier"}

// rotationPool is the served models agent runs on p that meet alias's rotation rule; "" alias is every tier's union.
func rotationPool(agentName, alias string, p *providers.Provider, tools bool, now time.Time) []string {
	reg, err := providers.LoadShared()
	if err != nil || !router.RotationRow(p) {
		return nil
	}
	cands := withoutDeprecated(p, memoCandidates(reg, agentName, p, tools, now))
	tiers := []string{"fast", "standard", "deep", "frontier"}
	if t := rotationTiers[alias]; t != "" {
		tiers = []string{t}
	}
	var out []string
	for _, t := range tiers {
		for _, m := range catalog.RotationPool(cands, t, tools) {
			if !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	if allow, ok := router.PoolOverlay(); ok {
		out = slices.DeleteFunc(out, func(m string) bool {
			return !slices.ContainsFunc(allow, func(a string) bool { return providers.SpellPin(p, a) == m })
		})
	}
	return out
}

// withoutDeprecated drops candidates on p's dropped list (discovery's, or the proxy's deprecated-400 record).
func withoutDeprecated(p *providers.Provider, cands []catalog.Candidate) []catalog.Candidate {
	dropped, _ := catalog.DroppedIDs(p)
	if len(dropped) == 0 {
		return cands
	}
	return slices.DeleteFunc(cands, func(c catalog.Candidate) bool { return dropped[catalog.ID(c.Model)] })
}

// rotationCandidates is p's served chat models: last-resort aliases (pi only), a Databricks listing, else Copilot's.
func rotationCandidates(reg *providers.Registry, agentName string, p *providers.Provider, tools bool, now time.Time) []catalog.Candidate {
	if p.Options.LastResort {
		if agentName != agentid.Pi { // only pi runs on the last-resort local row
			return nil
		}
		var out []catalog.Candidate
		for _, id := range slices.Compact(slices.Sorted(maps.Values(p.Models))) {
			out = append(out, catalog.Candidate{Model: id})
		}
		return out
	}
	if p.Preset == providers.PresetDatabricks {
		menu := providers.OpencodeMenu()
		cands, _ := autoCandidates(reg, ModelQuery{Agent: agentName, Tools: tools, menu: &menu}, p, now)
		if agentName == agentid.OpenCode {
			return opencodeRunnable(p, cands)
		}
		return driverRunnable(agentName, p, cands)
	}
	var out []catalog.Candidate
	var probes map[string]serving.CheckResult
	if tools {
		probes, _ = catalog.LoadCheckCache(p.Name)
	}
	for _, id := range copilotauth.IDs(p) {
		if catalog.ID(id) != AutoModel { // Copilot's own auto router is no model to rotate onto
			out = append(out, catalog.Candidate{Model: id, Tools: probes[catalog.ID(id)].Tools})
		}
	}
	return out
}

// opencodeRunnable keeps candidates opencode lists on p (base menu or a family id) with a route for the wire.
func opencodeRunnable(p *providers.Provider, cands []catalog.Candidate) []catalog.Candidate {
	listed := map[string]bool{}
	for _, m := range providers.OpencodeMenu() {
		listed[agentconfig.MenuWire(p, m.ID)] = true
	}
	return slices.DeleteFunc(cands, func(c catalog.Candidate) bool {
		_, _, member := providers.FamilyVersion(c.Model)
		_, routed, _ := providers.WireFor(p, c.Model)
		return !listed[c.Model] && !member || !routed
	})
}

// PoolRunnable is an optional Driver method: whether the agent can run model on p, so auto's pool admits only those.
type PoolRunnable interface {
	Runnable(p *providers.Provider, model string) bool
}

func driverRunnable(agentName string, p *providers.Provider, cands []catalog.Candidate) []catalog.Candidate {
	d, ok := driverFor(agentName)
	pr, can := d.(PoolRunnable)
	if !ok || !can {
		return cands
	}
	return slices.DeleteFunc(cands, func(c catalog.Candidate) bool { return !pr.Runnable(p, c.Model) })
}

// rotatesUnderAuto is false for claude: an asked auto keeps the brief's tier model on the one profile it runs on.
func rotatesUnderAuto(agentName string) bool { return !VaultAgentIsClaude(agentName) }

// untieredAuto is an asked auto's alias for a brief with no tier: opus for a rotating agent, else sonnet.
func untieredAuto(agentName string) string {
	if rotatesUnderAuto(agentName) {
		return models.Opus
	}
	return models.Sonnet
}

// roleNote is a role rotation's preflight note and the account its pick should lead on; zero when it did not rotate.
type roleNote struct{ text, account string }

// onto is c with the note as a preflight line; a route whose first hop left the picked account says so.
func (n roleNote) onto(c Chain) Chain {
	if n.text == "" {
		return c
	}
	text := n.text // kept on an empty chain too: it says why routing found nothing
	if n.account != "" && len(c.Dispatches) > 0 && c.Dispatches[0].Account != n.account {
		text += "; the picked row did not lead, the route runs " + hopTarget(c.Dispatches[0])
	}
	return c.noted(text)
}

// rotateRole runs an untyped Claude dispatch on its role's least-recently-picked ready cell; the note says so.
func rotateRole(ctx context.Context, o RunOptions) (context.Context, RunOptions, roleNote, error) {
	untyped, err := untypedClaude(ctx, o)
	if err != nil {
		return ctx, o, roleNote{}, err
	}
	if !untyped {
		ctx, o = replayRotation(ctx, o)
		return ctx, o, roleNote{}, nil
	}
	reg, err := providers.LoadShared()
	if err != nil {
		return ctx, o, roleNote{}, nil
	}
	ov, err := agentconfig.LoadOverlayContext(ctx, "", nil)
	if err != nil || overlayRoutes(ov) {
		return ctx, o, roleNote{}, nil
	}
	now := time.Now()
	alias := roleAlias(ctx, o)
	role := roleForAlias(alias)
	// where today's untyped route starts (session, record profile, default): no ready cell keeps it, never an excluded one
	session := cmp.Or(providers.SessionLeadContext(ctx, reg, true), reg.Default)
	cells, scope := dispatchCellsForAlias(reg, ov.ProviderMode, role, alias, session)
	eng, _ := Lookup(o.Agent) // a missing engine fails at Plan's own Lookup right after
	scan := cellScan{ctx: ctx, reg: reg, agent: o.Agent, engine: eng, session: session, now: now, st: router.LoadState(), preflt: map[string]string{}}
	ready, rows, skipped := scan.ready(cells)
	head := "rotation: role " + string(role)
	if s := scope.String(); s != "" {
		head += ", " + s
	}
	if len(ready) == 0 {
		o, err := noReadyCell(reg, o, session, scope)
		return ctx, o, roleNote{text: joinNotes(head+": no ready cell, the session route runs", skippedNote(skipped))}, err
	}
	cell, ready, skipped, err := scan.pick(role, ready, rows, skipped)
	switch {
	case cell.Provider == "":
		o, err := noReadyCell(reg, o, session, scope)
		return ctx, o, roleNote{text: joinNotes(head+": no cell passed preflight, the session route runs", skippedNote(skipped))}, err
	case err != nil:
		head += " (pick unstamped: " + err.Error() + ")"
	}
	row := rows[cell.Key()]
	o.Model = cell.Model
	ctx, o = placeRotation(ctx, reg, o, row, scope)
	pick := fmt.Sprintf("%s -> %s %s on %s (%d of %d cells ready)", head, cell.Provider, cell.Model, row, len(ready), len(cells))
	return ctx, o, roleNote{text: joinNotes(pick, skippedNote(skipped)), account: router.AccountOf(reg.Row(row))}, nil
}

// pick stamps the LRU ready cell, then preflights only its row (never in a dry run); a refusal skips it and re-picks.
func (s cellScan) pick(role router.Role, ready []router.RoleCell, rows map[string]string, skipped []string) (
	router.RoleCell, []router.RoleCell, []string, error) {
	for len(ready) > 0 {
		cell, err := router.PickRoleCell(role, ready, !Peeking(s.ctx), s.now)
		why := ""
		if !Peeking(s.ctx) {
			why = s.workspaceWhy(rows[cell.Key()])
		}
		if why == "" {
			return cell, ready, skipped, err
		}
		skipped = append(skipped, cell.Key()+": "+rows[cell.Key()]+" "+why)
		ready = slices.DeleteFunc(slices.Clone(ready), func(c router.RoleCell) bool { return c == cell })
	}
	return router.RoleCell{}, nil, skipped, nil
}

// noReadyCell keeps today's route, except under an exclusive mode: the start row alone, or a refusal with none.
func noReadyCell(reg *providers.Registry, o RunOptions, session string, scope modeScope) (RunOptions, error) {
	switch {
	case len(scope.off) == 0:
		return o, nil
	case reg.Row(session) == nil:
		return o, fmt.Errorf("rotation: exclusive %s in force, no cell is ready and no start row to stay on",
			strings.Join(scope.off, ", "))
	}
	o.Provider = session // the start is never an excluded provider, so no ladder hop crosses the boundary
	return o, nil
}

// roleAlias is o.Model when it is a bare tier alias, else the prompt-classified tier alias.
func roleAlias(ctx context.Context, o RunOptions) string {
	if a := strings.ToLower(strings.TrimSpace(o.Model)); slices.Contains(models.AliasNames, a) {
		return a
	}
	return tierAlias(ctx, o.Prompt)
}

// untypedClaude reports a Claude dispatch with no explicit route (empty or bare tier-alias model only).
func untypedClaude(ctx context.Context, o RunOptions) (bool, error) {
	if !VaultAgentIsClaude(o.Agent) || hasTypedRouteTarget(o) {
		return false, nil
	}
	if f, err := fenced(ctx, o); f || err != nil {
		return false, err
	}
	return agentModelPinContext(ctx, o.Agent) == "", nil // claude's record profile is its default lead, not a typed route
}

// hasTypedRouteTarget reports a typed route or concrete (non-alias) model on o.
func hasTypedRouteTarget(o RunOptions) bool {
	if o.Model != "" && !slices.Contains(models.AliasNames, strings.ToLower(strings.TrimSpace(o.Model))) {
		return true
	}
	named := []string{o.Provider, o.Lead, o.Account, o.Host, o.SessionID}
	return slices.ContainsFunc(named, func(s string) bool { return s != "" }) || o.AutoModel || o.Direct || !o.Route.IsZero()
}

// fenced reports a run held to one route: an inherited arm or provider fence, a typed --fallback none or --user.
func fenced(ctx context.Context, o RunOptions) (bool, error) {
	plan, err := decidedFence(ctx, o)
	if err != nil {
		return false, err
	}
	identity := o.Identity == providers.IdentityUser
	none := plan.Fallback.Kind == router.PolicyNone && plan.Fallback.Typed() // an env-default none is no request
	return confinedRoute(ctx) || !plan.Fence.Open || none || identity, nil
}

// confinedRoute reports an inherited databricks:<p> arm or provider fence on ctx.
func confinedRoute(ctx context.Context) bool {
	confined, _ := router.ConfinedContext(ctx)
	return router.ArmProfileContext(ctx) != "" || confined != ""
}

// overlayRoutes reports an overlay naming where the dispatch runs; providerMode, effort, runner and tier alias do not.
func overlayRoutes(ov agentconfig.Overlay) bool {
	identity := ov.Identity == providers.IdentityUser
	concreteModel := ov.Model != "" && !slices.Contains(models.AliasNames, strings.ToLower(strings.TrimSpace(ov.Model)))
	return ov.Provider != "" || ov.Profile != "" || concreteModel || ov.Account != "" || ov.Host != "" ||
		ov.Remote != "" || identity || ov.Fallback == route.FallbackNone
}

func roleForAlias(alias string) router.Role {
	if alias == models.Opus {
		return router.RoleOwner
	}
	return router.RoleFleet
}

// dispatchRole uses the brief's tier: deep is an owner, fast and standard are fleet.
func dispatchRole(ctx context.Context, prompt string) router.Role {
	return roleForAlias(tierAlias(ctx, prompt))
}

func dispatchCellsForAlias(reg *providers.Registry, modes map[string]string, role router.Role, alias, session string) ([]router.RoleCell, modeScope) {
	cells, scope := modeCells(reg, modes, role, session)
	target := cmp.Or(alias, models.Sonnet)
	return slices.DeleteFunc(cells, func(c router.RoleCell) bool { return c.Model != target }), scope
}

// modeScope is how providerMode bounded a rotation: staying on an exclusive start, or exclusive providers kept out.
type modeScope struct {
	stay bool
	off  []string // exclusive provider names the dispatch did not start on
}

func (s modeScope) String() string {
	switch {
	case s.stay:
		return "stays on exclusive " + s.off[0]
	case len(s.off) > 0:
		return "exclusive " + strings.Join(s.off, ", ") + " kept out"
	}
	return ""
}

// providerScope bounds rotation under providerMode: stay on an exclusive start, else keep exclusive providers out.
func providerScope(reg *providers.Registry, modes map[string]string, session string) modeScope {
	if len(modes) == 0 {
		return modeScope{}
	}
	exclusive := func(name string) bool {
		m, _ := router.ParseProviderMode(modes[name]) // validated when the overlay loaded
		return m == router.ModeExclusive
	}
	if start := router.RoleProviderOf(reg, session); start != "" && exclusive(start) {
		return modeScope{stay: true, off: []string{start}}
	}
	var scope modeScope
	for _, prov := range slices.Sorted(maps.Keys(modes)) {
		if exclusive(prov) && len(router.RoleRows(reg, prov)) > 0 {
			scope.off = append(scope.off, prov)
		}
	}
	return scope
}

// modeCells is role's cells under providerMode: a start on an exclusive provider stays there, others never get it.
func modeCells(reg *providers.Registry, modes map[string]string, role router.Role, session string) ([]router.RoleCell, modeScope) {
	cells := router.RoleCells(role, router.ClaudeProviders(reg))
	scope := providerScope(reg, modes, session)
	if scope.stay {
		return slices.DeleteFunc(cells, func(c router.RoleCell) bool { return c.Provider != scope.off[0] }), scope
	}
	if len(scope.off) > 0 {
		return slices.DeleteFunc(cells, func(c router.RoleCell) bool { return slices.Contains(scope.off, c.Provider) }), scope
	}
	return cells, scope
}

// placeRotation leads o with row as a rotated lead minus kept-out rows, which the pi runner's sibling hops skip too.
func placeRotation(ctx context.Context, reg *providers.Registry, o RunOptions, row string, scope modeScope) (context.Context, RunOptions) {
	drop := scope.rows(reg)
	if scope.stay {
		o.Provider, o.Lead, o.Rotated = row, "", true // Lead outranks Provider, so the pin needs it empty
		return ctx, o
	}
	o.Lead, o.Rotated = row, true // a rotated lead may still overflow to agy on quota, even with Databricks rows kept out
	return router.WithRotatedLead(ctx, router.RotatedLead{Row: row, Drop: drop}), o
}

// rows is the registry rows of the kept-out exclusive providers.
func (s modeScope) rows(reg *providers.Registry) []string {
	var out []string
	for _, name := range s.off {
		out = append(out, router.RoleRows(reg, name)...)
	}
	return out
}

// dropRotation clears a recorded rotation this run does not re-lead, so its record never claims the old cell.
func dropRotation(o RunOptions) RunOptions {
	if o.Rotated {
		if !o.ModelTyped { // a typed --model keeps its recorded lead, so it stays off the session's provider
			o.Lead = ""
		}
		o.Rotated = false
	}
	return o
}

// replayRotation re-leads a replayed rotation (--job, --retry, background) whose record marks it Rotated.
func replayRotation(ctx context.Context, o RunOptions) (context.Context, RunOptions) {
	// a recorded one-hop mode or identity replays on the recorded lead itself; only a confinement stops the re-lead
	replay := o.Rotated && o.Lead != "" && o.Provider == "" && !o.ModelTyped
	if !replay || confinedRoute(ctx) {
		return ctx, dropRotation(o)
	}
	reg, err := providers.LoadShared()
	ov, oerr := agentconfig.LoadOverlayContext(ctx, "", nil) // today's providerMode bounds the replay, as at the pick
	if err != nil || oerr != nil || overlayRoutes(ov) {
		return ctx, dropRotation(o)
	}
	return placeRotation(ctx, reg, o, o.Lead, providerScope(reg, ov.ProviderMode, o.Lead))
}

// cellScan judges role cells for one dispatch: each cell's serving row (the session's first) or why none serves.
type cellScan struct {
	ctx     context.Context
	reg     *providers.Registry
	agent   string
	engine  Engine // the account gate's dispatch agent; nil skips that gate
	session string
	now     time.Time
	st      router.State
	preflt  map[string]string // a Databricks row's launch preflight refusal, checked once per row
}

// ready keeps the cells with a ready serving row, mapping each to it; the rest say why.
func (s cellScan) ready(cells []router.RoleCell) (ready []router.RoleCell, rows map[string]string, skipped []string) {
	rows = map[string]string{}
	for _, c := range cells {
		names := router.RoleRows(s.reg, c.Provider)
		if i := slices.Index(names, s.session); i > 0 {
			names = append([]string{s.session}, slices.Delete(slices.Clone(names), i, i+1)...)
		}
		var why []string
		for _, name := range names {
			reason := rowNotReady(s.reg.Row(name), s.st, s.agent, c.Model, s.now)
			if reason == "" { // read-only here: the probing preflight runs only on the picked row (pick)
				reason = s.accountWhy(name, c.Model)
			}
			if reason != "" {
				why = append(why, name+" "+reason)
				continue
			}
			rows[c.Key()] = name
			break
		}
		if rows[c.Key()] == "" {
			skipped = append(skipped, c.Key()+": "+strings.Join(why, ", "))
			continue
		}
		ready = append(ready, c)
	}
	return ready, rows, skipped
}

// workspaceWhy is row's launch preflight refusal when it is a Databricks workspace: the explicit route's own check.
func (s cellScan) workspaceWhy(row string) string {
	p := s.reg.Row(row)
	if p == nil || p.Preset != providers.PresetDatabricks {
		return ""
	}
	if why, ok := s.preflt[row]; ok {
		return why
	}
	why := ""
	if resolved, err := agentconfig.CommandProvider(s.ctx, p); err != nil {
		why = "has an invalid tokenCommand overlay"
	} else if fs := launchWorkspaceFindings(s.ctx, s.agent, resolved, s.st, s.now, nil); len(fs) > 0 {
		why = "fails preflight: " + fs[0].Detail
	}
	s.preflt[row] = why
	return why
}

// rowNotReady is why p cannot run alias's Claude model for agent now: account readiness, tier, then rowHeld.
func rowNotReady(p *providers.Provider, st router.State, agentName, alias string, now time.Time) string {
	if why := router.RowNotReady(p); why != "" {
		return why
	}
	if models.FamilyKind(p.Models[alias]) != models.FamilyClaude {
		return "maps no Claude " + alias
	}
	if ok, why := rowServes(agentName, p); !ok {
		return why
	}
	wire, err := spellModel(&ModelRoute{}, p, agentName, alias, now)
	if err != nil {
		return "cannot spell " + alias
	}
	if err := providers.ClaudeCodeError(p, wire); err != nil { // the route's own check: e.g. a Responses-only id
		return "cannot run " + wire + " in Claude Code"
	}
	return rowHeld(p, st, wire, now)
}

// rowHeld is why p's account or its wire model is out now: account or model cooling, a dead model, a listing not READY.
func rowHeld(p *providers.Provider, st router.State, wire string, now time.Time) string {
	acct := router.AccountOf(p)
	switch {
	case st.CoolingUntil(acct).After(now):
		return "is cooling"
	case st.ModelCoolingUntil(acct, wire).After(now) || st.ModelDead(acct, wire, now):
		return "holds " + wire + " cooling or dead"
	case p.Preset == providers.PresetDatabricks && router.ListedNotReady(p, wire, now):
		return "lists " + wire + " not READY"
	}
	return ""
}

// accountWhy is the launch's own account gate on row (exhausted, auth-marked, stalled), after the preflight renewed it.
func (s cellScan) accountWhy(row, alias string) string {
	p, eng := s.reg.Row(row), s.engine
	if p == nil || eng == nil {
		return ""
	}
	wire, err := spellModel(&ModelRoute{}, p, s.agent, alias, s.now)
	if err != nil {
		return ""
	}
	if e := accountRefused(Dispatch{Agent: eng, Account: p.Account()}, wire); e != nil {
		return "is refused: " + e.Err.Error()
	}
	return ""
}

func skippedNote(skipped []string) string {
	if len(skipped) == 0 {
		return ""
	}
	return "skipped " + strings.Join(skipped, "; ")
}

// rotationRows are the rows agent rotates on: every serving workspace under the pool pin, else its pinned row.
func rotationRows(reg *providers.Registry, agentName string) []*providers.Provider {
	if !rotatesUnderAuto(agentName) {
		return nil
	}
	profile := strings.TrimSpace(pinProfile(vault.GetAgentRecord(agentName)))
	if profile != PoolPin {
		if p := reg.Row(profile); router.RotationRow(p) {
			return []*providers.Provider{p}
		}
		return nil
	}
	var rows []*providers.Provider
	for _, n := range reg.ProfilesOf(providers.GroupDatabricks) {
		if p := reg.Providers[n]; CanServe(agentName, p) {
			rows = append(rows, p)
		}
	}
	return rows
}

// rotationModelOn is agent's next rotation model at alias on p; stamp records the pick, else it only peeks.
func rotationModelOn(ctx context.Context, p *providers.Provider, agentName, alias string, stamp, tools bool, tried []string, now time.Time) (string, string, error) {
	st := router.LoadState()
	pool := withoutTried(rotationPool(agentName, alias, p, tools, now), tried, p)
	account := router.AccountOf(p)
	hist := account
	if p.Preset == providers.PresetDatabricks {
		hist = router.ProviderAccount(PoolPin)
	}
	n := takeable(st[account], agentName, p, pool, now)
	dear := catalog.DeferTurns(pool, rotationTiers[alias])
	if !stamp {
		m := router.PeekRotation(agentName, account, hist, p, pool, dear, now)
		notePeek(ctx, m)
		return m, rotationNote(m, alias, n, "next"), nil
	}
	m, err := router.PickRotation(ctx, agentName, account, hist, p, pool, dear, now)
	return m, rotationNote(m, alias, n, "picked"), err
}

func withoutTried(pool, tried []string, p *providers.Provider) []string {
	return slices.DeleteFunc(slices.Clone(pool), func(m string) bool {
		return slices.ContainsFunc(tried, func(t string) bool { return strings.TrimPrefix(t, p.Name+":") == strings.TrimPrefix(m, p.Name+":") })
	})
}

// takeable counts pool entries a pick could take: served and not on a capability skip.
func takeable(e router.Entry, agentName string, p *providers.Provider, pool []string, now time.Time) int {
	if p != nil {
		pool = router.ServedPool(p, pool, now)
	}
	return len(pool) - len(slices.DeleteFunc(slices.Clone(pool), func(m string) bool {
		return router.HeldUntil(e, agentName, m, now) == nil
	}))
}

// PoolMember is one rotation-pool model: the next pick, a live hold, and when it was last picked.
type PoolMember struct {
	Model      string     `json:"model"`
	Next       bool       `json:"next"`
	Held       bool       `json:"held"`
	HeldUntil  *time.Time `json:"held_until,omitempty"`
	LastPicked *time.Time `json:"last_picked,omitempty"`
}

// RotationMembers is the tier's pool on profile's row in pick order (least recent first, held last); read-only.
func RotationMembers(agentName, profile, tier string, now time.Time) []PoolMember {
	reg, err := providers.LoadShared()
	if err != nil {
		return nil
	}
	p := reg.Row(profile)
	if !router.RotationRow(p) {
		return nil
	}
	// the untooled pool: a tools run can narrow it, and RotationMembers has no tools input
	alias, _ := frontierAlias(agentName, cmp.Or(models.TierAliases[tier], models.Sonnet), p, false, now)
	entries := router.ServedPool(p, rotationPool(agentName, alias, p, false, now), now)
	st := router.LoadState()
	account, hist := router.AccountOf(p), router.AccountOf(p)
	if p.Preset == providers.PresetDatabricks {
		hist = router.ProviderAccount(PoolPin)
	}
	e, history := st[account], st[hist]
	var live []string
	var out []PoolMember
	for _, entry := range router.RotationOrder(e, history, agentName, entries, now) {
		m := PoolMember{Model: providers.SpellPin(p, entry)}
		if at := history.Discovery[router.DiscoverySkipKey(agentName, entry)]; !at.IsZero() {
			m.LastPicked = &at
		}
		m.HeldUntil = router.HeldUntil(e, agentName, entry, now)
		m.Held = m.HeldUntil != nil
		if !m.Held {
			live = append(live, entry)
		}
		out = append(out, m)
	}
	next := router.PeekRotation(agentName, account, hist, p, live, catalog.DeferTurns(live, tier), now)
	for i := range out {
		out[i].Next = out[i].Model == next && next != ""
	}
	return out
}

// ErrPoolExhausted marks a fresh rotation pool with no eligible model.
var ErrPoolExhausted = fmt.Errorf("%w: auto pool exhausted", ErrModelRoute)

type autoStopError struct{ error }

func (e autoStopError) Unwrap() error { return e.error }

func freshRotation(p *providers.Provider, now time.Time) bool {
	if !router.RotationRow(p) {
		return false
	}
	if p.Preset == providers.PresetDatabricks {
		_, _, fresh := router.ServedListed(p, "", now)
		return fresh
	}
	return now.Sub(copilotauth.Time(p)) < serving.CacheTTL()
}

// rotationPick keeps a cold listing on the tier fallback and refuses an exhausted fresh pool.
func rotationPick(reg *providers.Registry, q ModelQuery, base ModelRoute, need autoNeed, c *AutoChoice, now time.Time) (ModelRoute, bool, error) {
	p := reg.Row(base.Profile)
	if !freshRotation(p, now) {
		return base, false, nil
	}
	if !rotatesUnderAuto(q.Agent) {
		return autoFallback(reg, q, base, need, c, q.Agent+" keeps its tier model under auto", now), true, nil
	}
	r, note, alias, asked, refused, err := servedRotation(reg, q, cmp.Or(models.TierAliases[need.tier], models.Sonnet), p, now)
	if err != nil {
		return base, true, err
	}
	r.Source, c.Model, c.Criterion = base.Source, r.Model, "rotation"
	want := asked // the tier alias after the fable swaps, which are no step
	if planned, ok := plannedStepUp(q.ctx, q.Task); ok {
		want = planned.Asked      // the plan already stepped: the pick is measured against the asked tier
		if want == models.Fable { // only fable swaps; other aliases need no pool scan
			want, _ = frontierAlias(q.Agent, want, p, q.Tools, now)
		}
	}
	if alias != want { // stepped: the tier alias note would mislead
		step := poolEmptyNote(want, q.Agent, p, alias, r.Model)
		r.Note = joinNotes(routeNote(stripAliasNote(base.Note, q.Agent)), step, note, refused)
		return r, true, nil
	}
	r.Note = joinNotes(routeNote(base.Note), r.Note, note, refused)
	r.Effort = autoEffort(r.Effort, q.Agent, need)
	return r, true, nil
}

// maxServedRepicks bounds the re-picks after the served check refuses a rotation pick.
const maxServedRepicks = 8

// servedRotation is tierRotation's pick judged by servedVerdict; a refused pick is re-picked and named in refused (R8).
func servedRotation(reg *providers.Registry, q ModelQuery, alias string, p *providers.Provider,
	now time.Time) (r ModelRoute, note, ranAlias, asked, refused string, err error) {
	var skips []string
	for range maxServedRepicks {
		m, note, ranAlias, asked, err := tierRotationAsked(q, alias, p, now)
		if err != nil {
			return r, "", "", "", "", autoStopError{fmt.Errorf("auto pick state: %w", err)}
		}
		if m == "" {
			return r, "", "", "", "", exhaustedPool(q.Agent, ranAlias, p, q.Tools, now)
		}
		pq := q
		pq.Profile, pq.Default = "", ""
		r, err := ResolveModel(reg, rowRoute(reg, p.Name), m, pq, now)
		if err != nil {
			return r, "", "", "", "", err
		}
		_, failed, _ := servedVerdict(q.Agent, p, r.Model, now)
		if failed == nil {
			return r, note, ranAlias, asked, joinNotes(skips...), nil
		}
		skips = append(skips, "rotation skipped "+m+": "+failed.Detail)
		q.ctx = withTriedPicks(cmp.Or(q.ctx, context.Background()), append(askTriedPicks(q.ctx), m, r.Model))
	}
	return r, "", "", "", "", fmt.Errorf("%w: %s", ErrPoolExhausted, joinNotes(skips...))
}

// servedVerdict is the served check a rotation pick must pass; a var so a test can refuse a pick the listing allows.
var servedVerdict = checkServed

// stripAliasNote drops aliasNote's "<alias> is <agent>'s alias for <model> here" part from note.
func stripAliasNote(note, agentName string) string {
	return joinNotes(slices.DeleteFunc(strings.Split(note, "; "), func(s string) bool {
		return strings.Contains(s, " is "+agentName+"'s alias for ")
	})...)
}

// frontierAlias is alias with the fable swaps applied: opus replaces an unserved fable or one with an empty pool.
func frontierAlias(agentName, alias string, p *providers.Provider, tools bool, now time.Time) (string, string) {
	if alias != models.Fable {
		return alias, ""
	}
	if len(rotationPool(agentName, alias, p, tools, now)) > 0 {
		return alias, ""
	}
	alias, note := fableFallback(agentName, alias, p)
	if alias == models.Fable && (aliasServed(agentName, models.Opus, p) || len(rotationPool(agentName, models.Opus, p, tools, now)) > 0) {
		return models.Opus, joinNotes(note, fmt.Sprintf("profile %s has no fable model in its rotation pool, so the tier steps down", p.Name))
	}
	return alias, note
}

// tierRotation is the pick at alias on p, stepping to standard when the row serves nothing in alias's tier.
func tierRotation(q ModelQuery, alias string, p *providers.Provider, now time.Time) (string, string, string, error) {
	m, note, ran, _, err := tierRotationAsked(q, alias, p, now)
	return m, note, ran, err
}

// tierFallbacks lists the fallback tiers tried when a row serves no models in the asked tier.
var tierFallbacks = map[string][]string{
	models.Haiku:  {models.Sonnet, models.Opus},
	models.Sonnet: {models.Opus},
	models.Opus:   {models.Sonnet},
	models.Fable:  {models.Opus, models.Sonnet},
}

// tierRotationAsked is tierRotation that also returns the asked alias after the fable swaps.
func tierRotationAsked(q ModelQuery, alias string, p *providers.Provider, now time.Time) (string, string, string, string, error) {
	ctx := cmp.Or(q.ctx, context.Background())
	stamp := !Peeking(ctx)
	alias, fableNote := frontierAlias(q.Agent, alias, p, q.Tools, now)
	asked := alias
	tried := askTriedPicks(q.ctx)
	m, note, err := rotationModelOn(ctx, p, q.Agent, alias, stamp, q.Tools, tried, now)
	if err == nil && m == "" && len(heldIn(q.Agent, alias, p, q.Tools, now)) == 0 {
		for _, fb := range tierFallbacks[asked] {
			m, note, err = rotationModelOn(ctx, p, q.Agent, fb, stamp, q.Tools, tried, now)
			if err != nil || m != "" || len(heldIn(q.Agent, fb, p, q.Tools, now)) > 0 {
				alias = fb
				break
			}
		}
	}
	return m, joinNotes(fableNote, note), alias, asked, err
}

func exhaustedPool(agentName, alias string, p *providers.Provider, tools bool, now time.Time) error {
	held := heldIn(agentName, alias, p, tools, now)
	return fmt.Errorf("%w on %s; held ids: %s", ErrPoolExhausted, p.Name, cmp.Or(strings.Join(held, ", "), "none"))
}

// heldIn is the pool ids of alias's tier on p that a skip or hold keeps out of the pick.
func heldIn(agentName, alias string, p *providers.Provider, tools bool, now time.Time) []string {
	e := router.LoadState()[router.AccountOf(p)]
	var held []string
	for _, id := range rotationPool(agentName, alias, p, tools, now) {
		if router.HeldUntil(e, agentName, id, now) != nil {
			held = append(held, id)
		}
	}
	return held
}

// rotationNote names the pick, its tier and pool size, plus R5's review rule for a cheap or new-family author.
func rotationNote(m, alias string, n int, verb string) string {
	if m == "" {
		return ""
	}
	note := fmt.Sprintf("rotation %s %s (%s tier, %d in pool)", verb, m, rotationTiers[alias], n)
	rk, fam := catalog.RankOf(m), models.FamilyKind(m)
	if !rk.Known || rk.Capability < 5 || fam != models.FamilyClaude && fam != models.FamilyGPT {
		note += "; R5: full read and a capability-5 other-family review"
	}
	return note
}

// RotationSummary is a rotation pin's doctor detail: the pool size per tier, then the last 7 days' runs by model.
func RotationSummary(agentName string, now time.Time) string {
	reg, err := providers.LoadShared()
	if err != nil {
		return "rotating; registry unreadable"
	}
	rows := rotationRows(reg, agentName)
	var sizes []string
	for _, alias := range []string{models.Haiku, models.Sonnet, models.Opus} {
		n := 0
		for _, p := range rows {
			n = max(n, len(rotationPool(agentName, alias, p, false, now)))
		}
		sizes = append(sizes, fmt.Sprintf("%s %d", rotationTiers[alias], n))
	}
	return "rotating " + strings.Join(sizes, ", ") + "; 7d " + recentPicks(agentName, now)
}

// recentPicks is agent's last 7 days of runs counted by model, top four: "kimi-k3 3, gpt-6-2-sol 2".
func recentPicks(agentName string, now time.Time) string {
	counts := map[string]int{}
	routes := map[string]int{}
	_ = eachRecent(paths.DispatchDir(), jsonToken(agentName), func(r Record) bool { // an unreadable dir lists none
		m := cmp.Or(r.Model, r.Invoked)
		if r.Agent != agentName || now.Sub(r.Time) >= 7*24*time.Hour {
			return true
		}
		if !r.RanRoute.IsZero() {
			routes[strings.TrimPrefix(route.Join(r.RanRoute.Provider, r.RanRoute.Profile), "databricks:")]++
		}
		if m == "" {
			return true
		}
		if _, after, ok := strings.Cut(m, ":"); ok {
			m = after
		}
		if m == AutoModel { // a run that never named its model is no pick
			return true
		}
		counts[catalog.ID(m)]++
		return true
	})
	keys := slices.SortedFunc(maps.Keys(counts), func(a, b string) int { return cmp.Or(counts[b]-counts[a], strings.Compare(a, b)) })
	var out []string
	for _, k := range keys[:min(len(keys), 4)] {
		out = append(out, fmt.Sprintf("%s %d", k, counts[k]))
	}
	summary := cmp.Or(strings.Join(out, ", "), "no runs")
	var routeCounts []string
	for _, route := range slices.Sorted(maps.Keys(routes)) {
		routeCounts = append(routeCounts, fmt.Sprintf("%s %d", route, routes[route]))
	}
	if len(routeCounts) > 0 {
		summary += "; routes " + strings.Join(routeCounts, ", ")
	}
	return summary
}

// slowHold is how long a pool model that hit the deadline or went silent mid-task stays out of auto picks.
const slowHold = 15 * time.Minute

func progressed(err error) bool {
	e, ok := errors.AsType[*retry.Error](err)
	return ok && e.Progressed
}

// slowCutoff is true for a deadline or idle cutoff that is not a client cancel.
func slowCutoff(k string, err error) bool {
	return (k == CutoffDeadline || k == CutoffIdle) && !retry.IsCancelled(err) // a budget end still holds the model out
}

// noteSlowModel holds a pool model out of auto picks after a deadline or idle cutoff; the account stays usable.
func noteSlowModel(disp Dispatch, req RunOptions, model string, err error) {
	k := CutoffOf(err)
	if !slowCutoff(k, err) || model == "" || disp.Account == "" {
		return
	}
	if k == CutoffDeadline && (req.ModelTyped || req.TimeoutTyped || progressed(err)) {
		return // a typed model or deadline, or a run that streamed, says nothing about the model's health
	}
	_, row, _ := strings.Cut(disp.Account, "·")
	p := loadRegistryWarn().Row(row)
	if !router.IsPoolModel(poolOf(engineName(disp), p), p, model) {
		return
	}
	now := time.Now()
	warnHold(disp.Account, markModelDead(disp.Account, model, now.Add(slowHold), now))
}
