package menu

import (
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/tui"
	"github.com/edotau/claude-code/internal/dev/configure"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// pickKey is the terminal picker seam; tests replace it.
var pickKey = tui.PickBack

// keysMenu lists every credential with its status.
func keysMenu(d *dialog) (allOK, changed bool) {
	if d.o.Agent == "codex" || d.o.Agent == "copilot" {
		return agentRoutesMenu(d)
	}
	start, stale := 0, true
	var targets []configure.KeyTarget
	var rows [][2]string
	var ok bool
	for {
		// re-probe only after a change: each probe can take seconds
		if stale {
			var err error
			if targets, err = configure.KeyTargets(d.reg, d.o.Agent); err != nil {
				d.println(err)
				return false, changed
			}
			rows, ok = keyRows(targets)
		}
		idx, err := pickKey("keys — pick a credential to change, or Back to leave", rows, start)
		if err != nil || idx < 0 {
			return ok, changed
		}
		start = idx
		stale = changeKey(d, targets[idx])
		changed = changed || stale
	}
}

// keyRows renders one picker row per credential.
func keyRows(targets []configure.KeyTarget) ([][2]string, bool) {
	names := make([]string, len(targets))
	cols := make([][2]string, len(targets))
	allOK := true
	for i, kt := range targets {
		names[i] = kt.Label
	}
	fanOut(len(targets), func(i int) { cols[i] = keyCols(targets[i]) },
		func(i int, err error) { cols[i] = [2]string{panicLine(err), "not verified"} })
	for _, c := range cols {
		allOK = allOK && c[1] == "verified"
	}
	return withChecks(names, cols), allOK
}

// keyCols is one credential's mode.
func keyCols(kt configure.KeyTarget) [2]string {
	if !kt.Present {
		return [2]string{"not set up", "not verified"}
	}
	if kt.Provider != nil && kt.EnvVar != "" {
		status, _ := configure.Probe(kt)
		if status == providers.ProbeVerified {
			return [2]string{modeAPIKey, "verified"}
		}
		if status == providers.ProbeLogin {
			return [2]string{loginLine(kt), "verified"}
		}
		return [2]string{modeAPIKey, "not verified"}
	}
	return [2]string{loginLine(kt), "verified"}
}

var tierRE = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`\((\w+)\)`) })

// loginLine is a login credential's mode.
func loginLine(kt configure.KeyTarget) string {
	if kt.Label == "claude" {
		if m := tierRE().FindStringSubmatch(kt.Source); m != nil {
			return "subscription (" + m[1] + ")"
		}
	}
	return "subscription"
}

// changeKey runs the picked credential's actions: rotate when present, set up when absent.
func changeKey(d *dialog, kt configure.KeyTarget) bool {
	if !kt.Present {
		if !confirmTerminal("Set up "+kt.Label, false) {
			return false
		}
		return resolveKey(d, kt)
	}
	if len(configure.RotateOptions(kt)) == 0 {
		d.printf("%-10s nothing to rotate here: %s\n", kt.Label, kt.Source)
		return false
	}
	return runRotate(d, kt)
}

// replaceKey pastes a new value for kt's keyed credential.
func replaceKey(d *dialog, kt configure.KeyTarget) bool {
	if kt.EnvVar == "" {
		return false
	}
	_, src, shadowed, _ := vault.Effective(kt.EnvVar)
	if src == "env" && shadowed == "" {
		d.printf("%s: env-only, not in the vault; edit where exported\n", kt.EnvVar)
		return false
	}
	if src == "env" {
		d.printf("%s: rotating the vault value; the exported %s still overrides it\n", kt.Label, kt.EnvVar)
	}
	if !confirmTerminal("Paste a new "+kt.EnvVar+" to rotate it", false) {
		return false
	}
	if u := configure.ConsoleURLs[kt.EnvVar]; u != "" && d.shell().Confirm("Open "+u+" in your browser to create the new key?") {
		openBrowser(u)
	}
	val, err := secretLine(d, "Paste the new value for "+kt.EnvVar+" (input hidden; empty cancels): ")
	if err != nil || strings.TrimSpace(val) == "" {
		d.printf("%s: no value entered\n", kt.EnvVar)
		return false
	}
	_, v := configure.ParseAssignment(val)
	if keepOldKey(d, kt, v) {
		return false
	}
	return storeValue(d, kt.EnvVar, v)
}

// keepOldKey probes the pasted value v live; true when it is rejected or unreachable and the user keeps the old key.
func keepOldKey(d *dialog, kt configure.KeyTarget, v string) bool {
	if kt.Provider == nil {
		return false
	}
	status, detail := configure.ProbeValue(kt.Provider, kt.EnvVar, v)
	if status != providers.ProbeRejected && status != providers.ProbeUnreachable {
		return false
	}
	d.printf("%s: new value %s (%s)\n", kt.EnvVar, status, detail)
	return confirmKeep(d, "Keep the old key and discard this paste?")
}

// confirmKeep asks question [Y/n]; a blank or y answer keeps the old key (true), and ended input keeps it too.
func confirmKeep(d *dialog, question string) bool {
	ans, ok := readAnswer(d, question+" [Y/n] ")
	if !ok {
		d.println("input ended: kept the old key")
		return true
	}
	return tui.ParseYesNo(ans, true)
}

// readAnswer reads one line after prompt from the same reader the menu's prompts use.
func readAnswer(d *dialog, prompt string) (string, bool) {
	fmt.Fprint(d.out, prompt)
	br := d.br
	if d.shell().TTY {
		br = tui.Stdin()
	}
	line, err := br.ReadString('\n')
	if err != nil && line == "" {
		fmt.Fprintln(d.out)
		return "", false
	}
	return strings.TrimRight(line, "\r\n"), true
}

// errMintDeclined is runMint declining at the confirm, distinct from a mint that printed no token.
var errMintDeclined = errors.New("mint declined")

// runMint asks first (a stray Enter must never start a mint), then runs the token-minting CLI.
func runMint(argv []string) (string, error) {
	if !confirmTerminal("Run `"+strings.Join(argv, " ")+"` to mint a new token", false) {
		return "", errMintDeclined
	}
	return configure.RunMint(argv)
}

// regenerate re-runs an agent's own login or mint CLI to rotate a credential that is already present.
func regenerate(d *dialog, kt configure.KeyTarget, argv []string, mint bool) bool {
	if !mint {
		if err := configure.RunLogin(argv); err != nil {
			d.printf("%s: %v\n", kt.Label, err)
			return false
		}
		d.printf("%-10s logged in again\n", kt.Label)
		return true
	}
	tok, err := runMint(argv)
	if errors.Is(err, errMintDeclined) {
		d.printf("%s: mint cancelled\n", kt.Label)
		return false
	}
	if err != nil {
		d.printf("%s: %v\n", kt.Label, err)
		return false
	}
	if tok == "" {
		d.printf("%s: no token found in the output; try again or paste one\n", kt.EnvVar)
		return false
	}
	if _, src, _, _ := vault.Effective(kt.EnvVar); src == "env" {
		d.printf("%s: minted a new token, saving it to the vault; the exported %s still overrides it\n", kt.Label, kt.EnvVar)
	}
	return storeValue(d, kt.EnvVar, tok)
}

// runRotate offers kt's rotate options.
func runRotate(d *dialog, kt configure.KeyTarget) bool {
	opts := configure.RotateOptions(kt)
	if len(opts) == 0 {
		return false
	}
	chosen := 0
	if len(opts) > 1 {
		var ok bool
		if chosen, ok = chooseRotateOption(d, kt, opts); !ok {
			return false
		}
	}
	o := opts[chosen]
	switch {
	case len(o.Argv) > 0:
		return regenerate(d, kt, o.Argv, false)
	case len(o.Mint) > 0:
		return regenerate(d, kt, o.Mint, true)
	default:
		return replaceKey(d, kt)
	}
}

// chooseRotateOption picks among several rotate options.
func chooseRotateOption(d *dialog, kt configure.KeyTarget, opts []configure.AuthOption) (chosen int, ok bool) {
	if !d.onTerminal() {
		if d.shell().Confirm(opts[0].Label() + "?") {
			return 0, true
		}
		return 1, true
	}
	rows := make([]shellRow, len(opts))
	for i, o := range opts {
		rows[i] = shellRow{Name: o.Action, Detail: o.Desc}
	}
	idx, err := d.shell().Pick(kt.Label+" — rotate which credential?", pairs(rows))
	if err != nil || idx < 0 {
		return 0, false
	}
	return idx, true
}

// keyOutcome reports how pickKeyOrLogin resolved: cancelled, key stored/kept, or browser login completed.
type keyOutcome int

const (
	keyCancelled keyOutcome = iota
	keyStored
	keyLoggedIn
)

// pickKeyOrLogin lets a key row run browser login or paste (or keep/rotate) kt's secret in the vault.
func pickKeyOrLogin(d *dialog, kt configure.KeyTarget, present bool, loginDesc string, login func() bool) keyOutcome {
	pasteDesc := "paste " + kt.EnvVar + " into vault"
	if present {
		pasteDesc = kt.EnvVar + " · keep or paste new value"
	}
	idx, err := d.shell().Pick(kt.Label+" — API key or browser login", [][2]string{
		{"Browser login", loginDesc},
		{"Paste key", pasteDesc},
	})
	if err != nil || idx < 0 {
		return keyCancelled
	}
	if idx == 0 {
		if login() {
			return keyLoggedIn
		}
		return keyCancelled
	}
	if present {
		if ensureKey(d, kt, true) {
			return keyStored
		}
		return keyCancelled
	}
	if pasteAuthValue(d, configure.AuthOption{Action: "Paste API key", Env: kt.EnvVar}) {
		return keyStored
	}
	return keyCancelled
}

// ensureKey makes sure kt's keyed credential is usable before a sub-picker pins it.
func ensureKey(d *dialog, kt configure.KeyTarget, present bool) bool {
	if !present {
		return resolveKey(d, kt)
	}
	if d.shell().Confirm(kt.Label + " key present — keep it?") {
		return true
	}
	return replaceKey(d, kt)
}

// sourceLabel names the effective source and flags an env override of a vault value.
func sourceLabel(src, shadowed string) string {
	switch {
	case src == "":
		return "missing"
	case src == "unreadable":
		return "vault unreadable"
	case src == "env" && shadowed == "vault":
		return "env over vault"
	}
	return src
}

// Secrets is the guided `vault set`.
func Secrets(o Options) int {
	reg, err := providers.Load()
	if err != nil {
		fmt.Fprintf(o.writer(), "secrets: %v\n", err)
		return 1
	}
	return secretsLoop(openDialog(o, reg))
}

// secretsLoop is the secrets page on d.
func secretsLoop(d *dialog) int {
	if d.pending != nil {
		before := maps.Clone(d.pending)
		defer confirmPageKeys(d, before)
	}
	reg := d.reg
	for {
		list := configure.TrackedSecrets(reg)
		rows := make([][2]string, 0, len(list)+2)
		for _, s := range list {
			rows = append(rows, [2]string{s.Name, fmt.Sprintf("%-16s %s", sourceLabel(s.Source, s.Shadowed), s.Users)})
		}
		rows = append(rows, [2]string{"+ New", "custom NAME, then paste"}, enterRow("save and go back"))
		title := "secrets — pick one to set (stores in the vault)"
		if d.pending != nil {
			title = "secrets — pick one to set (Submit saves to the vault)"
		}
		idx, err := d.shell().pickPlain(title, rows)
		if err != nil {
			fmt.Fprintf(d.out, "secrets: %v\n", err)
			return 1
		}
		if idx < 0 || idx == len(rows)-1 {
			return 0
		}
		if idx == len(list) {
			addCustom(d)
			continue
		}
		editSecret(d, list[idx])
	}
}

// editSecret offers mint, login, paste, and vault deletion actions for one tracked secret.
func editSecret(d *dialog, s configure.TrackedSecret) {
	var acts []shellRow
	kt := configure.KeyTarget{Label: s.Name, EnvVar: s.Name, FixCmd: "claude-code vault set secrets " + s.Name}
	if s.Name == providers.OAuthTokenEnv {
		kt.MintArgv = []string{"claude", "setup-token"}
	} else if argv := configure.SecretLoginArgv(s.Name); len(argv) > 0 {
		kt.LoginArgv = argv
	}
	for _, o := range configure.AuthOptions(kt) {
		acts = append(acts, shellRow{Name: o.Action, Detail: o.Desc, Run: func() bool { return runAuthOption(d, kt, o) }})
	}
	if s.Source == "vault" {
		acts = append(acts, shellRow{Name: "Delete", Detail: "remove from the vault", Run: func() bool { return deleteSecret(d, s.Name) }})
	}
	idx, err := d.shell().Pick(s.Name+" ("+sourceLabel(s.Source, s.Shadowed)+")", pairs(acts))
	if err != nil || idx < 0 || idx >= len(acts) {
		return
	}
	acts[idx].Run()
}

// deleteSecret confirms, then deletes name from the vault, or stages the delete inside the configure menu.
func deleteSecret(d *dialog, name string) bool {
	if !d.shell().Confirm("Delete " + name + "?") {
		return false
	}
	if d.pending != nil {
		d.stageDelete(name)
		d.printf("staged delete of %s · Submit removes it from the vault\n", name)
		return true
	}
	if err := vault.Delete(name); err != nil {
		d.printf("%s: %v\n", name, err)
		return false
	}
	d.printf("deleted %s\n", name)
	return true
}

// addCustom reads a NAME (visible) and its value.
func addCustom(d *dialog) {
	name := strings.TrimSpace(d.shell().Line("Secret name (e.g. NEW_SECRET; blank to take it from the pasted line): "))
	raw, err := secretLine(d, "Paste the value or a NAME=value line (input hidden; empty cancels): ")
	if err != nil {
		d.printf("secrets: %v\n", err)
		return
	}
	pn, val := configure.ParseAssignment(raw)
	if name == "" {
		name = pn
	}
	switch {
	case !vault.EnvName().MatchString(name):
		d.printf("secrets: %q is not a valid name (letters, digits, underscore; not starting with a digit)\n", name)
	case val == "":
		d.printf("%s: no value entered\n", name)
	default:
		storeValue(d, name, val)
	}
}

// storeValue writes one secret to the vault and reports it redacted; inside the menu it stages.
func storeValue(d *dialog, name, val string) bool {
	if err := agent.ValidateVaultSecret(name, val); err != nil {
		d.printf("%v\n", err)
		return false
	}
	if d.pending != nil {
		if !d.stage(name, val) {
			return false
		}
		// re-picking a staged delete to paste a new value must cancel the delete
		delete(d.pendingDeletes, name)
		d.printf("staged %s (%s) · Submit saves it to the secrets manager\n", name, vault.Redact(val))
		return true
	}
	if err := configure.StoreSecret(name, val); err != nil {
		d.printf("%s: %v\n", name, err)
		return false
	}
	d.printf("wrote %s to the vault (%s)\n", name, vault.Redact(val))
	return true
}

// confirmPageKeys asks, on leaving the secrets page inside configure.
func confirmPageKeys(d *dialog, before map[string]stagedKey) {
	page := changedPageKeys(d, before)
	deletes := slices.Sorted(maps.Keys(d.pendingDeletes))
	if len(page) == 0 && len(deletes) == 0 {
		return
	}
	n := len(page) + len(deletes)
	for _, name := range deletes {
		if slices.Contains(page, name) {
			n--
		}
	}
	if !confirmLeave(n, "change(s) to the secrets manager") {
		for _, name := range page {
			restoreStaged(d, name, before)
		}
		d.pendingDeletes = nil
		d.printf("secrets: %d change(s) discarded\n", n)
		return
	}
	dropStagedForDelete(d, deletes)
	storePageKeys(d, page)
	d.pendingDeletes = nil
	deletePageKeys(d, deletes)
	d.changed = true
}

// dropStagedForDelete unstages any Store of a name queued for deletion: the delete wins.
func dropStagedForDelete(d *dialog, deletes []string) {
	for _, name := range deletes {
		if _, staged := d.pending[name]; staged {
			restoreStaged(d, name, map[string]stagedKey{})
		}
	}
}

// storePageKeys seals each still-staged page key into the vault.
func storePageKeys(d *dialog, page []string) {
	for _, name := range page {
		k, ok := d.pending[name]
		if !ok {
			continue
		}
		if err := configure.StoreSecret(name, k.val); err != nil {
			d.printf("%s: not saved: %v\n", name, err)
			continue
		}
		d.printf("saved %s to the vault (%s)\n", name, vault.Redact(k.val))
		delete(d.pending, name)
	}
}

// deletePageKeys deletes each name from the vault; a failed delete is restaged.
func deletePageKeys(d *dialog, deletes []string) {
	for _, name := range deletes {
		if err := vault.Delete(name); err != nil {
			d.printf("%s: not deleted: %v\n", name, err)
			d.stageDelete(name)
			continue
		}
		d.printf("deleted %s\n", name)
	}
}

// stageDelete queues name for vault deletion on Submit (or the page's exit).
func (d *dialog) stageDelete(name string) {
	if d.pendingDeletes == nil {
		d.pendingDeletes = map[string]bool{}
	}
	d.pendingDeletes[name] = true
}

// changedPageKeys lists, sorted, the keys staged during this page: not as before it, and not the value already stored.
func changedPageKeys(d *dialog, before map[string]stagedKey) []string {
	var page []string
	for name, k := range d.pending {
		if prev, ok := before[name]; ok && prev.val == k.val {
			continue
		}
		if v, _, ok := vault.Get(name); ok && v == k.val && k.had && k.prev == v {
			continue
		}
		page = append(page, name)
	}
	slices.Sort(page)
	return page
}

// restoreStaged undoes one page-staged key: back to its pre-page staging, or out of pending with its env restored.
func restoreStaged(d *dialog, name string, before map[string]stagedKey) {
	if prev, ok := before[name]; ok {
		d.pending[name] = prev
		if err := proc.Setenv(name, prev.val); err != nil {
			d.printf("%s: env not restored: %v\n", name, err)
		}
		return
	}
	d.pending[name].restore(d, name)
	delete(d.pending, name)
}

// agentRoutesMenu keeps profile selection and the vendor sign-in on the existing scoped keys page.
func agentRoutesMenu(d *dialog) (allOK, changed bool) {
	for {
		names, rows := agentRouteRows(d)
		idx, err := pickKey(d.o.Agent+" — profile or own login", rows, 0)
		if err != nil || idx < 0 {
			return true, changed
		}
		if idx == len(names) {
			targets, err := configure.KeyTargets(d.reg, d.o.Agent)
			if err != nil {
				d.println(err)
				return false, changed
			}
			for _, kt := range targets {
				changed = changeKey(d, kt) || changed
			}
			continue
		}
		wrote, err := writeAgentField(d, d.o.Agent, "PROFILE", names[idx])
		if err != nil {
			d.println(err)
			return false, changed
		}
		changed = changed || wrote
	}
}

// agentRouteRows lists own logins, signed-in Databricks profiles and the session profile once each.
func agentRouteRows(d *dialog) ([]string, [][2]string) {
	var names []string
	var rows [][2]string
	cur := configure.AgentField(vault.GetAgentRecord(d.o.Agent), "PROFILE")
	session := configure.CurrentProvider(d.reg)
	for _, n := range configure.SeedProfiles(d.reg, d.o.Agent) {
		p := d.reg.Providers[n]
		own := p.Auth.Login == d.o.Agent
		if !own && n != session && (p.Preset != providers.PresetDatabricks || !providers.CredentialPresent(p)) {
			continue
		}
		detail := p.Provider
		if own && d.o.Agent == "codex" {
			detail = "ChatGPT login"
		} else if own {
			detail = "GitHub login"
		}
		if n == session {
			detail += " (session)"
		}
		names = append(names, n)
		rows = append(rows, [2]string{n, detail + " " + mark(n == cur)})
	}
	return names, append(rows, [2]string{"Sign in", "refresh own login"})
}
