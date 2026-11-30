// home_menu.go — the top-level interactive `configure` picker: one row per agent CLI (mode · check), then Submit.
package menu

import (
	"cmp"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/tui"
	"github.com/edotau/claude-code/internal/dev/configure"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// pickMenu is the home page's sectioned picker seam; tests replace it.
var pickMenu = tui.PickSections

// submitRow ends the menu: y saves the keys entered in it to the secrets manager, n discards them like Esc.
var submitRow = enterRow("save keys to the secrets manager and exit")

// runMenu is `configure`'s interactive entry with no section named.
func runMenu(d *dialog) (code int) {
	d.pending = map[string]stagedKey{}
	defer func() {
		if d.changed {
			if err := rerenderConfigs(d); err != nil {
				d.println(err)
				code = 1
			}
		}
	}()
	start := 0
	for {
		sections, actions := homeSections(d)
		idx, err := pickMenu(heading("agents"), sections, submitRow, start)
		if err != nil {
			discardKeys(d)
			d.printf("configure: %v\n", err)
			return 1
		}
		if idx < 0 || idx == len(actions) {
			return leaveMenu(d)
		}
		start = idx
		actions[idx](d)
	}
}

// leaveMenu saves or discards the staged keys on leaving; 1 when a key save or a secret deletion failed.
func leaveMenu(d *dialog) int {
	if !confirmLeave(len(d.pending), "key(s) to the secrets manager") {
		// saveKeys never ran: nothing was drained, so discard every staged key
		discardKeys(d)
		return failedDeletes(d)
	}
	ok := saveKeys(d)
	d.changed = true
	if !ok {
		return 1
	}
	return failedDeletes(d)
}

// failedDeletes is 1 when staged secret deletions are still pending (their vault delete failed on the page).
func failedDeletes(d *dialog) int {
	if n := len(d.pendingDeletes); n > 0 {
		d.printf("secrets: %d deletion(s) not removed from the vault; retry from the secrets page\n", n)
		return 1
	}
	return 0
}

// homeSections is the agents block, then tools and settings (both hidden under --agent); the two build concurrently.
func homeSections(d *dialog) ([]tui.Section, []func(*dialog)) {
	var extra []tui.Section
	var acts []func(*dialog)
	var wg sync.WaitGroup
	if d.o.Agent == "" {
		wg.Add(1)
		parallel.Go(func() { extra, acts = extraSections(d); wg.Done() }, func(err error) {
			extra, acts = sections([]block{{Title: "tools", Rows: []row{{Name: "error", State: panicLine(err), Run: func(*dialog) {}}}}})
			wg.Done()
		})
	}
	rows, actions := menuRows(d)
	wg.Wait()
	sections := []tui.Section{{Title: heading("agents"), Rows: rows}}
	return append(sections, extra...), append(actions, acts...)
}

// extraSections is the tools and settings blocks; a seam so menu tests stay free of live probes.
var extraSections = func(d *dialog) ([]tui.Section, []func(*dialog)) {
	return sections([]block{{Title: "tools", Rows: toolsRows(d)}, {Title: "settings", Rows: settingsRows(d)}})
}

// menuRows builds one row per agent (name · mode · check) and the submenu each opens, scoped to d.o.Agent when set.
func menuRows(d *dialog) ([][2]string, []func(*dialog)) {
	var names []string
	for _, name := range append([]string{"claude"}, agent.Names()...) {
		if _, ok := agentMenus[name]; ok && (d.o.Agent == "" || d.o.Agent == name) {
			names = append(names, name)
		}
	}
	menus := make([]agentMenu, len(names))
	fanOut(len(names), func(i int) { menus[i] = agentMenus[names[i]](d) },
		func(i int, err error) { menus[i] = agentMenu{state: agentState{mode: panicLine(err)}} })
	rows := make([]homeRow, len(names))
	for i, n := range names {
		m := menus[i]
		rows[i] = homeRow{Name: displayLabel(n), State: modeLabel(d, n, m.state), Check: m.state.check(), Run: func(d *dialog) {
			runAgentMenu(d, displayLabel(n), m)
		}}
	}
	return rowsOf(rows)
}

// stagedKey is one menu-entered key: the value Submit will store and the env it shadows until then.
type stagedKey struct {
	val, prev string
	had       bool
}

// restore puts back the env value k shadowed, reporting a failure to d.
func (k stagedKey) restore(d *dialog, name string) {
	var err error
	if k.had {
		err = proc.Setenv(name, k.prev)
	} else {
		err = proc.Unsetenv(name)
	}
	if err != nil {
		d.printf("%s: env not restored: %v\n", name, err)
	}
}

// stage records name for Submit and exports it so status rows and probes in this run already see it.
func (d *dialog) stage(name, val string) bool {
	k, seen := d.pending[name]
	if !seen {
		k.prev, k.had = os.LookupEnv(name)
	}
	if err := proc.Setenv(name, val); err != nil {
		d.printf("%s: not staged: %v\n", name, err)
		return false
	}
	k.val = val
	d.pending[name] = k
	return true
}

// saveKeys stores every staged key in the vault and reports each redacted.
func saveKeys(d *dialog) bool {
	if len(d.pending) == 0 {
		d.println("keys: nothing to save; no key was entered in this session")
		return true
	}
	ok := true
	stored := make([]string, 0, len(d.pending))
	for _, name := range slices.Sorted(maps.Keys(d.pending)) {
		k := d.pending[name]
		if err := configure.StoreSecret(name, k.val); err != nil {
			d.printf("%s: not saved: %v\n", name, err)
			ok = false
			continue
		}
		d.printf("saved %s to the vault (%s)\n", name, vault.Redact(k.val))
		stored = append(stored, name)
	}
	for _, name := range stored {
		d.pending[name].restore(d, name)
		delete(d.pending, name)
	}
	return ok
}

// discardKeys drops staged keys and restores the env each one shadowed (n / Esc leave nothing behind).
func discardKeys(d *dialog) {
	for name, k := range d.pending {
		k.restore(d, name)
	}
	d.pending = nil
}

// Labels section — an agent's mode column from agentPlans + agentPlanFormat.

// labelMax is the mode column's room in an 80-column row (name 11 · label · check 12, plus gaps).
const labelMax = 48

// agentMaker is the provider a plan names when its entry gives none.
var agentMaker = map[string]string{
	agentid.Claude: "Anthropic", agentid.Codex: "OpenAI", agentid.Gemini: "Google", agentid.Copilot: "GitHub", agentid.OpenCode: "opencode",
}

// modeLabel renders the mode column from agentPlanFormat with the matching agentPlans entry.
func modeLabel(d *dialog, name string, st agentState) string {
	if account := agentAccount(d, name, st); account != "" {
		return textutil.TruncateCells(account, labelMax, "…")
	}
	if d.reg == nil || (len(d.reg.AgentPlans) == 0 && d.reg.AgentPlanFormat == "") {
		return st.label()
	}
	id, plan, matched := planFor(d, name, st)
	if !matched && d.reg.AgentPlanFormat == "" {
		return st.label()
	}
	format := d.reg.AgentPlanFormat
	if format == "" {
		return textutil.TruncateCells(withTier(st.mode, cmp.Or(plan.Tier, st.tier.Name)), labelMax, "…")
	}
	out := strings.NewReplacer("{provider}", cmp.Or(plan.Provider, agentMaker[name]), "{mode}", st.mode,
		"{tier}", cmp.Or(plan.Tier, st.tier.Name), "{id}", id).Replace(format)
	out = strings.Join(strings.Fields(out), " ")
	return textutil.TruncateCells(out, labelMax, "…")
}

// planFor is the raw plan id behind a row and the agentPlans entry matching it (none for a signed-out row).
func planFor(d *dialog, name string, st agentState) (id string, plan providers.Plan, matched bool) {
	plans, ok := d.reg.AgentPlans[name]
	if !ok {
		plans = d.reg.AgentPlans[displayLabel(name)]
	}
	// a signed-out row holds no plan, whatever a "*" entry says, and needs its id only for the {id} placeholder
	if st.mode != modeNone || strings.Contains(d.reg.AgentPlanFormat, "{id}") {
		id = rawPlanID(d, name, st)
	}
	if st.mode != modeNone {
		plan, matched = matchPlan(plans, id)
	}
	return id, plan, matched
}

// matchPlan picks the plan whose id equals the raw id, else the longest matching * glob.
func matchPlan(plans []providers.Plan, id string) (providers.Plan, bool) {
	best, found := providers.Plan{}, false
	for _, p := range plans {
		switch {
		case p.ID == id:
			return p, true
		case strings.Contains(p.ID, "*") && glob(p.ID, id) && (!found || len(p.ID) > len(best.ID)):
			best, found = p, true
		}
	}
	return best, found
}

// glob matches s against a pattern whose only wildcard is * (any run, / included).
func glob(pattern, s string) bool {
	parts := strings.Split(pattern, "*")
	last := len(parts) - 1
	rest, ok := strings.CutPrefix(s, parts[0])
	if !ok || last == 0 {
		return ok && rest == ""
	}
	for _, mid := range parts[1:last] {
		i := strings.Index(rest, mid)
		if i < 0 {
			return false
		}
		rest = rest[i+len(mid):]
	}
	return strings.HasSuffix(rest, parts[last])
}

// withTier renders a mode with its tier when one is known: "subscription (Max 20x)".
func withTier(mode, tier string) string {
	if tier == "" {
		return mode
	}
	return mode + " (" + tier + ")"
}

// rawPlanID is what the agent's sign-in reports.
func rawPlanID(d *dialog, name string, st agentState) string {
	if st.mode != modeSubscription {
		if name == "copilot" && d.reg != nil {
			model, _ := providers.CopilotModel(d.reg)
			return model
		}
		if p, claude := modelTarget(d, name); p != nil {
			return currentModel(d, p, claude, models.Opus)
		}
		return ""
	}
	return st.tier.Raw
}

// agentAccount prefers the pinned workspace or login, then the agent's known account.
func agentAccount(d *dialog, name string, st agentState) string {
	rec := vault.GetAgentRecord(name)
	pin := configure.AgentField(rec, "PROFILE")
	if d.reg != nil {
		if p := d.reg.Providers[pin]; p != nil {
			if p.Preset == providers.PresetDatabricks {
				return "databricks · " + pin
			}
			if p.Login != "" {
				return p.Login
			}
		}
	}
	if name == "copilot" && rec.Route.Account != "" {
		return rec.Route.Account
	}
	if st.tier.Account != "" {
		return st.tier.Account
	}
	return agent.AuthStatus(name).Account
}
