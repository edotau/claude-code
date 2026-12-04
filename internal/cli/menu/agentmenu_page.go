package menu

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/cli/ui/tui"
	"github.com/edotau/claude-code/internal/dev/configure"
	"github.com/edotau/claude-code/internal/dev/github"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/driver/copilotauth"
	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
)

const (
	modeSubscription = "subscription"

	modeAPIKey = "API key"

	modeNone = "not set up"
)

// agentState is how an agent bills today and whether that credential checked out.
type agentState struct {
	// modeSubscription, modeAPIKey, modeNone, or a non-anthropic backend's label
	mode string
	// plan the sign-in reports (Name "Max 20x", "Plus", "Pro+"; Raw for agentPlans)
	tier     providers.Subscription
	verified bool
}

// label is the top menu's mode column: "subscription (Max 20x)", "API key" or "not set up".
func (s agentState) label() string {
	if s.mode == modeSubscription {
		return withTier(s.mode, s.tier.Name)
	}
	return s.mode
}

func (s agentState) check() string {
	if s.verified {
		return "verified"
	}
	return "not verified"
}

// billingRow is one submenu row: label, detail, the mode it stands for ("" for an action row), and its action.
type billingRow struct {
	label, desc, key string
	run              func() bool
}

type agentMenu struct {
	state agentState
	rows  []billingRow
}

// agentMenus builds each agent's submenu; the top menu reads only its state.
var agentMenus map[string]func(d *dialog) agentMenu

func init() {
	agentMenus = map[string]func(d *dialog) agentMenu{
		"claude": claudeMenu, "codex": codexMenu, "gemini": geminiMenu, "opencode": opencodeMenu, "copilot": copilotMenu,
	}
}

// pickAgent is the submenu picker seam; tests replace it.
var pickAgent = func(d *dialog, title string, rows [][2]string, start int) (int, error) {
	if !d.shell().TTY {
		return d.shell().Pick(title, rows, start)
	}
	secs, order := agentSections(rows)
	at := max(slices.Index(order, start), 0)
	idx, err := tui.PickSectionsBack(crumb(title), secs, at)
	if err != nil || idx < 0 {
		return -1, err
	}
	return order[idx], nil
}

// signInRows are the agent page rows that start or hold a credential.
var signInRows = map[string]bool{
	"Set up": true, "Subscription": true, "API key": true,
	"OAuth": true, "OAuth token": true, "Login": true, "GitHub user": true,
}

// profileRows are the rows that choose what the agent runs on; every other row is an action.
var profileRows = map[string]bool{"Pin / default": true, "Databricks": true, "Model": true, "Fallback": true}

// agentSections groups an agent page's rows under sign-in, profile and actions; order maps a shown index to rows'.
func agentSections(rows [][2]string) ([]tui.Section, []int) {
	secs := []tui.Section{{Title: heading("sign-in")}, {Title: heading("profile")}, {Title: heading("actions")}}
	idx := make([][]int, len(secs))
	for i, r := range rows {
		k := 2
		switch {
		case signInRows[r[0]]:
			k = 0
		case profileRows[r[0]]:
			k = 1
		}
		secs[k].Rows, idx[k] = append(secs[k].Rows, r), append(idx[k], i)
	}
	var out []tui.Section
	var order []int
	for k, sec := range secs {
		if len(sec.Rows) > 0 {
			out, order = append(out, sec), append(order, idx[k]...)
		}
	}
	return out, order
}

// displayLabel is the user-facing name for an agent row: its roster DisplayName, else its own name.
func displayLabel(name string) string {
	if s, ok := agent.LookupSchema(name); ok && s.CLI.DisplayName != "" {
		return s.CLI.DisplayName
	}
	return name
}

// runAgentMenu shows one agent's submenu with its current mode (and verified) in the title, cursor on that mode's row.
func runAgentMenu(d *dialog, name string, m agentMenu) bool {
	internal := internalAgentName(name)
	activateOnSignIn(d, internal, m.rows)
	m.rows = append(m.rows, agentPinRows(d, internal)...)
	if _, ok := setupLogins[internal]; ok {
		m.rows = append([]billingRow{setupRow(d, internal)}, m.rows...)
	}
	rows := make([][2]string, len(m.rows))
	start := 0
	for i, r := range m.rows {
		rows[i] = [2]string{r.label, r.desc}
		if r.key != "" && r.key == m.state.mode {
			start = i
		}
	}
	idx, err := pickAgent(d, agentMenuTitle(name, m.state), rows, start)
	if err != nil || idx < 0 {
		return false
	}
	return m.rows[idx].run()
}

// internalAgentName undoes displayLabel: the page title carries the display label, the roster the internal name.
func internalAgentName(name string) string {
	internal := name
	for _, s := range agent.Roster() {
		if s.CLI.DisplayName == name {
			internal = s.Name
		}
	}
	return internal
}

// activateOnSignIn pins an own login after sign-in; API keys retain their existing activation behavior.
func activateOnSignIn(d *dialog, internal string, rows []billingRow) {
	for i, r := range rows {
		if run := r.run; r.key != "" || r.label == "Login" || r.label == "OAuth" {
			rows[i].run = func() bool {
				if !run() {
					return false
				}
				if r.key == modeAPIKey {
					agentActiveOn(d, internal)
					return true
				}
				return pinOwnLogin(d, internal)
			}
		}
	}
}

// pinOwnLogin pins internal's own-login profile after a sign-in; copilot keeps a GitHub account pin, never clears one.
func pinOwnLogin(d *dialog, internal string) bool {
	profile := signInProfile(d, internal)
	if internal == "copilot" {
		if pinned, _ := providers.CopilotLogin(d.reg); pinned != "" {
			d.printf("copilot: pin kept on GitHub user %s\n", pinned)
			return true
		}
		if profile == "" {
			d.printf("copilot: no GitHub profile matches copilot's login; pin unchanged (pick one under GitHub user)\n")
			return true
		}
	}
	if _, err := writeAgentField(d, internal, "PROFILE", profile); err != nil {
		d.printf("%s: %v\n", internal, err)
		return false
	}
	return true
}

// agentMenuTitle is "<name> (current: <mode>[ · verified])".
func agentMenuTitle(name string, st agentState) string {
	title := name + " (current: " + st.mode
	if st.verified {
		title += " · verified"
	}
	return title + ")"
}

// signIn runs an agent's own sign-in CLI (picking its row was the confirmation) and reports the login it then finds.
func signIn(d *dialog, label string, argv []string) bool {
	return runLoginChecked(d, argv, label, func() (bool, string) { return signedIn(label) })
}

// signedIn reads label's login fresh: gh through gh itself, copilot through its own stored login, else agent status.
func signedIn(label string) (bool, string) {
	switch label {
	case "gh":
		st := configure.GHAuthCheck()
		return st.LoggedIn, "account " + st.Account
	case "copilot":
		login := copilotauth.StoredLogin()
		return login != "", "account " + login
	}
	st := agent.AuthStatus(label)
	return st.Present, st.Label()
}

// runLoginChecked execs argv attached to the real terminal, then reports what check finds, not the exit code.
func runLoginChecked(d *dialog, argv []string, label string, check func() (bool, string)) bool {
	if err := configure.RunLogin(argv); err != nil {
		d.printf("%s: %v\n", label, err)
		return false
	}
	ok, detail := check()
	if !ok {
		d.printf("%s: %s exited without a usable login; run it again\n", label, strings.Join(argv, " "))
		return false
	}
	d.printf("%s: signed in (%s)\n", label, detail)
	return true
}

// ownLoginState is the home-row state of an agent whose own sign-in is its subscription; plan only when present.
func ownLoginState(name string) (agentState, providers.AuthState) {
	st := agent.AuthStatus(name)
	if !st.Present {
		return agentState{mode: modeNone}, st
	}
	return agentState{modeSubscription, agent.AuthPlan(context.Background(), name, st), true}, st
}

// loginOrKey is the state of an agent that bills its own login, never the Anthropic key.
func loginOrKey(d *dialog, loggedIn bool, tier providers.Subscription) agentState {
	if loggedIn {
		return agentState{modeSubscription, tier, true}
	}
	return agentState{mode: modeNone}
}

func codexMenu(d *dialog) agentMenu {
	st, auth := ownLoginState("codex")
	loggedIn := auth.Present
	if !loggedIn {
		if kt := configure.AgentKeyTarget(d.reg, "codex"); kt.Present {
			st = agentState{mode: modeAPIKey, verified: kt.Provider == nil || configure.KeyVerified(kt.Provider)}
		}
	}
	key, ensure := codexKeyRow(d, loggedIn)
	pinned := configure.AgentField(vault.GetAgentRecord("codex"), "PROFILE")
	return agentMenu{st, []billingRow{
		{"Subscription", "ChatGPT plan login (profile chatgpt) " + bracket(loggedIn, withTier("logged in", st.tier.Name), "not logged in"), modeSubscription, func() bool {
			if loggedIn {
				d.printf("%-10s on its ChatGPT login (kept)\n", "codex")
				return true
			}
			return signIn(d, "codex", []string{"codex", "login"})
		}},
		key,
		{"OAuth", "ChatGPT OAuth · browser or device code " + bracket(loggedIn, "logged in", "not logged in"), "", func() bool { return codexOAuth(d) }},
		{"Login", "browser, headless or API key sign-in", "", func() bool { return codexLogin(d, ensure) }},
		{"Settings", "reasoning effort, verbosity", "", func() bool { return runCodexSettings(d) }},
		{"Discover models", "discover what " + cmp.Or(pinned, "the pinned profile") + " serves", "", func() bool { return codexModels(d, pinned) }},
	}}
}

// codexOAuth picks codex's OAuth sign-in flow: browser or headless device code.
func codexOAuth(d *dialog) bool {
	idx, err := d.shell().Pick("codex — OAuth sign-in", [][2]string{
		{"Browser login", "codex login"},
		{"Device code (headless)", "codex login --device-auth"},
	})
	switch {
	case err != nil || idx < 0:
		return false
	case idx == 0:
		return signIn(d, "codex", []string{"codex", "login"})
	default:
		return signIn(d, "codex", []string{"codex", "login", "--device-auth"})
	}
}

// codexKeyRow offers browser login or OPENAI_API_KEY paste/rotate; ensure is the bare key setup used by codexLogin.
func codexKeyRow(d *dialog, loggedIn bool) (key billingRow, ensure func() bool) {
	p, ok := d.reg.KeyPresent("openai")
	env := "OPENAI_API_KEY"
	if p != nil && p.Auth.Env != "" {
		env = p.Auth.Env
	} else if !ok {
		_, _, ok = vault.Get(env)
	}
	kt := configure.KeyTarget{Label: "codex", EnvVar: env, FixCmd: "claude-code vault set secrets " + env, Provider: p}
	ensure = func() bool { return ensureKey(d, kt, ok) }
	key = billingRow{modeAPIKey, "OpenAI key, pay per token (profile openai) " + bracket(ok, "key set", "no key"), modeAPIKey, func() bool {
		switch pickKeyOrLogin(d, kt, ok, "codex login", func() bool { return signIn(d, "codex", []string{"codex", "login"}) }) {
		case keyLoggedIn:
			return pinOwnLogin(d, "codex")
		case keyStored:
			if loggedIn && confirmTerminal("Switch codex from its ChatGPT login to OPENAI_API_KEY (`codex login --with-api-key`)", false) {
				return codexUseKey(d)
			}
			return true
		default:
			return false
		}
	}}
	return key, ensure
}

// codexModels previews the shared menu merged with what profile serves, writes it after a confirm, lists Responses ids.
func codexModels(d *dialog, profile string) bool {
	if profile == "" {
		d.printf("codex: no profile pinned; set one on the Pin / default row\n")
		return false
	}
	pl, err := codexMenuPlan(profile)
	if err != nil {
		d.printf("codex: %v\n", err)
		return false
	}
	d.printf("codex: %s serves %d chat models, %d not in the shared menu\n", profile, len(pl.IDs), len(pl.Changes))
	for _, c := range pl.Changes {
		d.printf("+ %s  responses=%v\n", c.Model.ID, c.Model.Responses)
	}
	menuNow, applied := pl.Menu, false
	if len(pl.Changes) > 0 && confirmTerminal(fmt.Sprintf("Add %d model(s) to the menu shared with opencode and copilot", len(pl.Changes)), false) {
		if !sealCodexMenu(d, pl) {
			return false
		}
		menuNow, applied = pl.Next, true
		d.printf("codex: menu updated; relaunch codex to pick it up\n")
	}
	d.printf("codex: usable over Responses on %s: %s\n", profile, cmp.Or(strings.Join(codexUsable(menuNow, pl.IDs), ", "), "none"))
	return applied
}

// codexMenuPlan is the shared menu merged with what profile serves.
func codexMenuPlan(profile string) (catalog.SyncPlan, error) {
	res, err := configure.DiscoverModels(context.Background(),
		configure.ModelQuery{Agent: agentid.OpenCode, Profile: profile, Mode: configure.VerifiedModels})
	if err != nil {
		return catalog.SyncPlan{}, err
	}
	return catalog.MenuSync(res.Provider, *res.Snapshot, catalog.SyncOptions{})
}

// codexUsable is the ids in menu that speak Responses and are served (ids).
func codexUsable(menu []providers.OpencodeModel, ids []string) []string {
	var usable []string
	for _, m := range menu {
		if m.Responses && slices.Contains(ids, m.ID) {
			usable = append(usable, m.ID)
		}
	}
	return usable
}

// sealCodexMenu seals pl and stores its merged menu, printing the failure and returning false when either step errs.
func sealCodexMenu(d *dialog, pl catalog.SyncPlan) bool {
	_, err := pl.Seal()
	if err == nil {
		err = providers.SetOpencodeMenu(pl.Next)
	}
	if err != nil {
		d.printf("codex: %v\n", err)
		return false
	}
	return true
}

// codexKeyLogin feeds key to `codex login --with-api-key` on stdin.
var codexKeyLogin = func(key string) error {
	bin, err := paths.AgentBin("codex")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "login", "--with-api-key")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(key), os.Stdout, os.Stderr
	return cmd.Run()
}

// codexLogin picks codex's sign-in method: ChatGPT in a browser, ChatGPT by device code, or a pasted API key.
func codexLogin(d *dialog, ensureKey func() bool) bool {
	idx, err := d.shell().Pick("codex — sign in", [][2]string{
		{"ChatGPT (browser)", "codex login"},
		{"ChatGPT (headless)", "codex login --device-auth"},
		{"API key", "paste OPENAI_API_KEY, then codex login --with-api-key"},
	})
	switch {
	case err != nil || idx < 0:
		return false
	case idx == 0:
		return signIn(d, "codex", []string{"codex", "login"})
	case idx == 1:
		return signIn(d, "codex", []string{"codex", "login", "--device-auth"})
	}
	return ensureKey() && codexUseKey(d)
}

// codexUseKey points codex's own auth at the stored OPENAI_API_KEY.
func codexUseKey(d *dialog) bool {
	staged, ok := d.pending["OPENAI_API_KEY"]
	key := staged.val
	if !ok {
		key, _, ok = vault.Get("OPENAI_API_KEY")
	}
	if !ok || key == "" {
		d.printf("codex: OPENAI_API_KEY not found in the vault\n")
		return false
	}
	if err := codexKeyLogin(key); err != nil {
		d.printf("codex: %v\n", err)
		return false
	}
	d.printf("%-10s now bills OPENAI_API_KEY per token\n", "codex")
	return true
}

func copilotMenu(d *dialog) agentMenu {
	auth := agent.AuthStatus("copilot")
	// the subscription is copilot's own login; gh's active account never counts as it
	own := copilotauth.StoredLogin()
	loggedIn := own != ""
	ctx := context.Background()
	plan := agent.AuthPlan(ctx, "copilot", auth)
	auth.Account = cmp.Or(auth.Account, plan.Account)
	tier := plan
	// the plan was looked up for the dispatch account; another account's plan is never shown as copilot's own
	if !strings.EqualFold(plan.Account, own) {
		tier = providers.Subscription{}
	}
	st := loginOrKey(d, loggedIn, tier)
	if auth.Source == copilotauth.SrcStoredToken {
		st = agentState{mode: modeAPIKey, verified: auth.Account != ""}
	}
	chain := copilot.RouteChain(ctx, d.reg)
	if len(chain) > 0 && chain[0].When == "pinned" && chain[0].OK {
		st = agentState{mode: backendLabel(d.reg, configure.AgentField(vault.GetAgentRecord("copilot"), "PROFILE")), verified: true}
	}
	who := "gh active"
	if auth.Account != "" {
		who = auth.Account + " · " + copilotauth.ShortSource(auth.Source)
	}
	rows := []billingRow{
		{"Subscription", strings.TrimSpace("GitHub Copilot "+tier.Name) + " " + bracket(loggedIn, own+" · "+copilotauth.ShortSource(copilotauth.SrcCopilot), "not logged in"), modeSubscription, func() bool {
			if loggedIn {
				d.printf("%-10s logged in as %s, runs as %s (kept)\n", "copilot", own, auth.Label())
				return true
			}
			return signIn(d, "copilot", []string{"copilot", "login"})
		}},
		copilotKeyRow(d),
		{"OAuth", "GitHub OAuth (copilot / gh) " + bracket(loggedIn, "logged in", "not logged in"), "", func() bool {
			return copilotOAuth(d)
		}},
		{"Login", "browser sign-in (copilot login)", "", func() bool {
			return signIn(d, "copilot", []string{"copilot", "login"})
		}},
		{"GitHub user", "account the GitHub route uses " + bracket(true, who, ""), "", func() bool {
			return pickGitHubUser(d, auth)
		}},
	}
	return agentMenu{st, rows}
}

// copilotOAuth picks between Copilot's browser OAuth flow and GitHub CLI OAuth.
func copilotOAuth(d *dialog) bool {
	idx, err := d.shell().Pick("copilot — OAuth sign-in", [][2]string{
		{"Copilot OAuth (browser)", "copilot login"},
		{"GitHub CLI OAuth (browser)", "gh auth login"},
	})
	switch {
	case err != nil || idx < 0:
		return false
	case idx == 0:
		return signIn(d, "copilot", []string{"copilot", "login"})
	default:
		return signIn(d, "gh", []string{"gh", "auth", "login"})
	}
}

// copilotFallback names the first usable fallback and its condition after the intended pin or GitHub login.
func copilotFallback(chain []copilot.RouteStep) string {
	for _, s := range chain[min(1, len(chain)):] {
		if !s.OK {
			continue
		}
		when := s.When
		if when == "fallback" {
			when = "route fails / no credits"
		}
		return s.Label + " (" + when + ")"
	}
	return ""
}

// copilotEffortChoices: menu label → --reasoning-effort value; the fallback when the SDK catalog is unavailable.
var copilotEffortChoices = [][2]string{
	{"Low", string(agentid.EffortLow)}, {"Medium", string(agentid.EffortMedium)}, {"High", string(agentid.EffortHigh)},
	{"Extra High", string(agentid.EffortXHigh)}, {"Max", string(agentid.EffortMax)},
}

// copilotContextChoices: menu label → the --context tier value.
var copilotContextChoices = [][2]string{{"200K", "default"}, {"1M", "long_context"}}

// copilotEffortRow pins COPILOT_REASONING_EFFORT: modelID's own efforts from the SDK catalog, else the fixed list.
func copilotEffortRow(d *dialog, modelID string) *billingRow {
	cur := vault.GetAgentRecord("copilot").Effort
	choices, unset := copilotEffortChoices, "unset"
	if m, ok := copilotCatalogModel(d, modelID); ok {
		if !m.ReasoningEffort || len(m.Efforts) == 0 {
			return nil
		}
		unset = "default"
		if m.DefaultEffort != "" {
			unset += " (" + m.DefaultEffort + ")"
		}
		choices = make([][2]string, len(m.Efforts))
		for i, e := range m.Efforts {
			label := choiceLabel(copilotEffortChoices, e)
			if e != "" && e == m.DefaultEffort {
				label += " (default)"
			}
			choices[i] = [2]string{label, e}
		}
	}
	desc := "reasoning effort on every launch " + bracket(cur != "", cur, unset)
	r := billingRow{"Effort", desc, "", func() bool {
		return pickCopilotPin(d, "effort", "EFFORT", choices, cur)
	}}
	return &r
}

// copilotContextEligible: catalog context above 200K; the claude-* prefix only when the catalog cannot be read.
func copilotContextEligible(d *dialog, modelID string) bool {
	if _, err := copilotCatalog(d); err != nil {
		return models.FamilyKind(modelID) == models.FamilyClaude
	}
	m, ok := copilotCatalogModel(d, modelID)
	return ok && m.ContextTokens > models.ContextWindowStd
}

// copilotContextRow pins COPILOT_CONTEXT_TIER; nil when modelID has no long-context tier.
func copilotContextRow(d *dialog, modelID string) *billingRow {
	if !copilotContextEligible(d, modelID) {
		return nil
	}
	cur := vault.GetAgentRecord("copilot").Context
	desc := "context window on every launch " + bracket(cur != "", choiceLabel(copilotContextChoices, cur), "auto")
	r := billingRow{"Context", desc, "", func() bool {
		return pickCopilotPin(d, "context", "CONTEXT", copilotContextChoices, cur)
	}}
	return &r
}

// choiceLabel is val's menu label from choices (label, value pairs); val itself if unknown.
func choiceLabel(choices [][2]string, val string) string {
	for _, c := range choices {
		if c[1] == val {
			return c[0]
		}
	}
	return val
}

// clearIneligibleCopilotPins drops the effort/context pins a newly chosen model can't honor.
func clearIneligibleCopilotPins(d *dialog, modelID string) {
	rec := vault.GetAgentRecord("copilot")
	if cur := rec.Effort; cur != "" {
		if m, ok := copilotCatalogModel(d, modelID); ok && !slices.Contains(m.Efforts, cur) {
			clearCopilotPin(d, "EFFORT", cur, modelID, "doesn't support that effort")
		}
	}
	if cur := rec.Context; cur != "" && !copilotContextEligible(d, modelID) {
		clearCopilotPin(d, "CONTEXT", cur, modelID, "has no long-context tier")
	}
}

// clearCopilotPin unsets the record field key and reports why.
func clearCopilotPin(d *dialog, key, cur, modelID, why string) {
	if _, err := writeAgentField(d, "copilot", key, ""); err != nil {
		d.printf("copilot: %v\n", err)
		return
	}
	d.printf("copilot: cleared %s pin (%s) — %s %s\n", strings.ToLower(key), cur, modelID, why)
}

// pickCopilotPin lists "unset" plus choices (label, value); a pick pins key to that value (or clears it).
func pickCopilotPin(d *dialog, title, key string, choices [][2]string, cur string) bool {
	rows := make([][2]string, 0, len(choices)+1)
	rows = append(rows, [2]string{"unset", "copilot's own default" + mark(cur == "")})
	for _, c := range choices {
		rows = append(rows, [2]string{c[0], c[1] + mark(c[1] == cur)})
	}
	idx, err := d.shell().Pick("copilot — "+title, rows)
	if err != nil || idx < 0 {
		return false
	}
	val := ""
	if idx > 0 {
		val = choices[idx-1][1]
	}
	if _, err := writeAgentField(d, "copilot", key, val); err != nil {
		d.printf("copilot: %v\n", err)
		return false
	}
	return true
}

// copilotKeyRow offers browser login or pasting/rotating a GitHub token into COPILOT_GITHUB_TOKEN.
func copilotKeyRow(d *dialog) billingRow {
	env := providers.CopilotTokenEnv
	_, src, ok := vault.Get(env)
	stored := ok && src != "env"
	return billingRow{modeAPIKey, "GitHub token (" + env + ") " + bracket(stored, "token set", "no token"), modeAPIKey, func() bool {
		kt := configure.KeyTarget{Label: "copilot", EnvVar: env, FixCmd: "claude-code vault set secrets " + env}
		switch pickKeyOrLogin(d, kt, stored, "copilot login", func() bool { return signIn(d, "copilot", []string{"copilot", "login"}) }) {
		case keyLoggedIn:
			return pinOwnLogin(d, "copilot")
		case keyStored:
			return true
		default:
			return false
		}
	}}
}

// pickGitHubUser lists gh's accounts.
func pickGitHubUser(d *dialog, cur providers.AuthState) bool {
	gh := github.GHAccounts()
	if !d.onTerminal() {
		d.printf("copilot: runs as %s; gh accounts: %s\n", cur.Label(), strings.Join(gh, ", "))
		return false
	}
	active := github.GHActiveAccount()
	rows := ghUserRows(gh, active, cur.Account)
	rows = append(rows, [2]string{"New sign-in", "gh auth login · adds another account to this list"})
	idx, err := d.shell().Pick("copilot — which GitHub user? (now: "+cur.Label()+")", rows, 0)
	if err != nil || idx < 0 {
		return false
	}
	if idx >= len(gh) {
		return signIn(d, "gh", []string{"gh", "auth", "login"})
	}
	u := gh[idx]
	if tok := github.GHToken(u); tok == "" || github.GitHubLogin(tok) != u {
		d.printf("copilot: gh has no working token for %s; run gh auth login\n", u)
		return false
	}
	return pinCopilotProfile(d, u)
}

// ghUserRows is one picker row per GitHub account, marked when it is gh's active account or the one in use.
func ghUserRows(gh []string, active, inUse string) [][2]string {
	var rows [][2]string
	for _, u := range gh {
		var marks []string
		if u == active {
			marks = append(marks, ansi.SpanOK+"gh active"+ansi.SpanEnd)
		}
		if u == inUse {
			marks = append(marks, "in use")
		}
		rows = append(rows, [2]string{u, strings.Join(marks, " · ")})
	}
	return rows
}

// pinCopilotProfile pins the profile behind GitHub account user, creating it on first use; "" is refused.
func pinCopilotProfile(d *dialog, user string) bool {
	if user == "" {
		d.printf("copilot: pick an account\n")
		return false
	}
	reg, err := providers.Load()
	if err != nil {
		d.printf("copilot: %v\n", err)
		return false
	}
	profile, err := githubProfile(reg, user)
	if err != nil {
		d.printf("copilot: %v\n", err)
		return false
	}
	if _, err := writeAgentField(d, "copilot", "PROFILE", profile); err != nil {
		d.printf("copilot: %v\n", err)
		return false
	}
	d.reload()
	d.printf("%-10s runs as %s\n", "copilot", user)
	return true
}

// runOpencodeSignIn runs `opencode auth login`, reports failures on d, and refreshes discovery on success.
func runOpencodeSignIn(d *dialog) bool {
	if err := opencodeSignIn(); err != nil {
		d.printf("opencode: %v\n", err)
		return false
	}
	configure.DiscoverAfterSignin()
	return true
}

// opencodeKeyRow offers browser login (`opencode auth login`) or pasting/rotating OPENCODE_API_KEY in the vault.
func opencodeKeyRow(d *dialog) billingRow {
	const env = "OPENCODE_API_KEY"
	_, _, hasKey := vault.Get(env)
	return billingRow{modeAPIKey, "OpenCode key (" + env + ") " + bracket(hasKey, "key set", "no key"), modeAPIKey, func() bool {
		kt := configure.KeyTarget{Label: "opencode", EnvVar: env, FixCmd: "claude-code vault set secrets " + env}
		switch pickKeyOrLogin(d, kt, hasKey, "opencode auth login", func() bool { return runOpencodeSignIn(d) }) {
		case keyLoggedIn:
			return pinOwnLogin(d, "opencode")
		case keyStored:
			return true
		default:
			return false
		}
	}}
}

// opencodeMenu keeps account management behind the shared agent layout.
func opencodeMenu(d *dialog) agentMenu {
	st := agentState{mode: modeNone}
	if opencode.OpencodeOwnLoginPresent() {
		st = agentState{modeSubscription, providers.Subscription{Raw: "opencode-go"}, true}
	} else if opencode.OpencodeCopilotLoginPresent() {
		st = agentState{modeSubscription, providers.Subscription{}, true}
	}
	return agentMenu{st, []billingRow{
		opencodeKeyRow(d),
		{"OAuth", "browser OAuth (opencode auth login)", "", func() bool { return runOpencodeSignIn(d) }},
		{"Login", "opencode auth login", "", func() bool { return runOpencodeSignIn(d) }},
		{"Accounts", "manage connected accounts", "", func() bool { runOpencodePage(d); return d.changed }},
	}}
}

// runAgy is AgySignIn with its message printed on d.
func runAgy(d *dialog) bool {
	ok, msg := configure.AgySignIn()
	d.printf("%s\n", msg)
	return ok
}

// geminiKeyRow offers browser login (`agy`) or GEMINI_API_KEY paste, pinning the google key profile when present.
func geminiKeyRow(d *dialog, pinned string) billingRow {
	p, hasKey := d.reg.KeyPresent("google")
	env := "GEMINI_API_KEY"
	if p != nil && p.Auth.Env != "" {
		env = p.Auth.Env
	} else if !hasKey {
		_, _, hasKey = vault.Get(env)
	}
	return billingRow{modeAPIKey, "Gemini key (" + env + ") " + bracket(hasKey, "key set", "no key"), modeAPIKey, func() bool {
		kt := configure.KeyTarget{Label: "antigravity", EnvVar: env, FixCmd: "claude-code vault set secrets " + env, Provider: p}
		switch pickKeyOrLogin(d, kt, hasKey, "agy acp --login", func() bool { return geminiKeyUnpin(d, pinned) && runAgy(d) }) {
		case keyLoggedIn:
			return pinOwnLogin(d, "gemini")
		case keyStored:
			if kp := d.reg.ProfileBy("google", providers.AuthKey); kp != nil {
				if _, err := writeAgentField(d, "gemini", "PROFILE", kp.Name); err != nil {
					d.printf("gemini: %v\n", err)
					return false
				}
			}
			return true
		default:
			return false
		}
	}}
}

func geminiMenu(d *dialog) agentMenu {
	st, auth := ownLoginState("gemini")
	loginSel := auth.Present
	pinned := configure.AgentField(vault.GetAgentRecord("gemini"), "PROFILE")
	if p, ok := d.reg.KeyPresent("google"); ok && (!loginSel || (p != nil && pinned == p.Name)) {
		st = agentState{mode: modeAPIKey, verified: p == nil || configure.KeyVerified(p)}
	}
	return agentMenu{st, []billingRow{
		{"Subscription", "Google login via agy · plan limits " + bracket(loginSel, "logged in", "not logged in"), modeSubscription, func() bool {
			if !geminiKeyUnpin(d, pinned) {
				return false
			}
			if loginSel {
				d.printf("%-10s on its Google login (kept)\n", "agy")
				return true
			}
			return runAgy(d)
		}},
		geminiKeyRow(d, pinned),
		{"OAuth", "Google OAuth via agy " + bracket(loginSel, "logged in", "not logged in"), "", func() bool {
			return geminiKeyUnpin(d, pinned) && runAgy(d)
		}},
		{"Login", "sign-in link, paste the code (agy acp --login)", "", func() bool {
			return geminiKeyUnpin(d, pinned) && runAgy(d)
		}},
		{"VS Code profile", "open VS Code with Antigravity on a profile", "", func() bool {
			return geminiVSCodeWindow(d)
		}},
	}}
}

// geminiKeyUnpin clears gemini's pin when it names the key profile, so the Google login routes again.
func geminiKeyUnpin(d *dialog, pinned string) bool {
	if !agent.GeminiKeyRow(d.reg.Providers[pinned]) {
		return true
	}
	if _, err := writeAgentField(d, "gemini", "PROFILE", ""); err != nil {
		d.printf("gemini: %v\n", err)
		return false
	}
	return true
}

// geminiVSCodeWindow picks a profile (blank is the Google login), wire, and IDE app, then opens `gemini vscode`.
func geminiVSCodeWindow(d *dialog) bool {
	name, ok := pickProfileName(d, "gemini", agentProfileChoices(d, "gemini"), "")
	if !ok {
		return false
	}
	args := []string{"gemini", "vscode"}
	app, ok := pickIDEAppName(d)
	if !ok {
		return false
	}
	if app != "" {
		args = append(args, "--app", app)
	}
	if name != "" {
		args = append(args, "--profile", name)
		if p := d.reg.Row(name); p != nil && p.Preset == providers.PresetDatabricks {
			wire, ok := pickGeminiWire(d)
			if !ok {
				return false
			}
			args = append(args, "--wire", wire)
		}
	}
	if exe, err := os.Executable(); err != nil || !proc.SpawnDetached(exe, args, "", nil) {
		d.printf("gemini: could not open VS Code (run: claude-code %s)\n", strings.Join(args, " "))
	}
	return false
}

func pickGeminiWire(d *dialog) (string, bool) {
	rows := [][2]string{
		{"openai", "All chat models (Gemini, Claude, GPT, Llama)"},
		{"gemini", "Gemini models only (native genai wire)"},
	}
	i, err := d.shell().Pick("Databricks gateway wire", rows)
	if err != nil || i < 0 {
		return "", false
	}
	return rows[i][0], true
}

func pickIDEAppName(d *dialog) (string, bool) {
	if _, err := os.Stat("/Applications/Antigravity IDE.app"); err != nil {
		return "", true
	}
	rows := [][2]string{
		{"vscode", "Visual Studio Code"},
		{"antigravity", "Antigravity IDE"},
	}
	i, err := d.shell().Pick("IDE window", rows)
	if err != nil || i < 0 {
		return "", false
	}
	return rows[i][0], true
}

// setupLogins is each agent's existing sign-in path; an agent absent here has no Set up row.
var setupLogins = map[string]func(d *dialog) error{
	"claude": func(*dialog) error { return configure.RunLogin([]string{"claude", "auth", "login"}) },
	"codex":  func(*dialog) error { return configure.RunLogin([]string{"codex", "login"}) },
	"gemini": func(d *dialog) error {
		if !runAgy(d) {
			return errors.New("agy sign-in did not complete")
		}
		return nil
	},
	"opencode": ocSignInPin,
	"copilot":  func(*dialog) error { return configure.RunLogin([]string{"copilot", "login"}) },
}

var (
	setupState = func(d *dialog, agent string) agentState { return agentMenus[agent](d).state }

	setupVerify = configure.VerifyAgent

	setupRoute = func(d *dialog, agent string) (bool, error) {
		return pickAgentProfile(d, agent, configure.AgentField(vault.GetAgentRecord(agent), "PROFILE"))
	}
)

// setupRow is the page's first row.
func setupRow(d *dialog, agent string) billingRow {
	return billingRow{label: "Set up", desc: "sign in, verify, pin the route", run: func() bool {
		agentSetUp(d, agent)
		return true
	}}
}

// agentSetUp signs in (skipped when already verified), sends one small real request and offers the route pin.
func agentSetUp(d *dialog, agent string) {
	name := displayLabel(agent)
	stop := func(step string, err error) {
		d.printf("%s: set up stopped at %s: %s\n", name, step, textutil.RedactSecrets(err.Error()))
	}
	if setupState(d, agent).verified {
		d.printf("%s: already signed in\n", name)
	} else {
		if err := setupLogins[agent](d); err != nil {
			stop("sign-in", err)
			return
		}
		d.changed = true
		if agent != "opencode" { // its login already verified and pinned (ocSignInPin)
			agentActiveOn(d, agent)
		}
	}
	if err := setupVerify(context.Background(), agent); err == nil {
		d.printf("%s: verified with one live request\n", name)
	} else if agent == "copilot" && configure.QuotaFailure(err) {
		d.printf("%s: signed in, but copilot has no credits left\n", name)
	} else {
		stop("verify", err)
		return
	}
	changed, err := setupRoute(d, agent)
	switch {
	case err != nil:
		stop("route", err)
	case !changed:
		d.printf("%s: signed in; the route was not changed\n", name)
	}
}
