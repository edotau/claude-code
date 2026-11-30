package menu

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/cli/ui/ansi"
	"github.com/edotau/claude-code/internal/cli/ui/table"
	"github.com/edotau/claude-code/internal/cli/ui/tui"
	"github.com/edotau/claude-code/internal/dev/configure"
	"github.com/edotau/claude-code/internal/dev/vaultdoc"
	"github.com/edotau/claude-code/internal/driver/copilot"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/routing/agentconfig"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// SectionNames runs in this order when no section is named.
var SectionNames = []string{"provider", "models", "agents", "github", "remote", "codex", "routing", "databricks"}

// Options controls one configure pass; In/Out let tests fully control the dialogue.
type Options struct {
	// --profile: pick this one non-interactively (provider section)
	Provider string
	// --agent: scope keys/agents to one agent CLI
	Agent string
	// print what would change; write nothing
	DryRun bool
	// report only; never writes; Run exits 1 if anything is unset
	Check bool
	// --all (provider page): check every provider's sign-in and log in where needed
	All bool
	// --all [<profile>]: check only this registry row
	Profile string
	// --format json (provider --all): emit the row verdicts as JSON
	JSON bool
	// stdin+stderr are both a terminal; the caller decides this
	Interactive bool
	// agent-config home override (tests); "" -> os.UserHomeDir
	Home string
	// "" -> os.Stdin
	In io.Reader
	// "" -> os.Stdout
	Out io.Writer
}

func (o Options) reader() io.Reader {
	if o.In == nil {
		return os.Stdin
	}
	return o.In
}

func (o Options) writer() io.Writer {
	if o.Out == nil {
		return os.Stdout
	}
	return o.Out
}

// dialog carries one Run's shared state.
type dialog struct {
	o   Options
	reg *providers.Registry
	br  *bufio.Reader
	out io.Writer
	// out is a terminal and NO_COLOR is unset: headers and status tokens get painted
	color bool
	// pending holds keys entered in the menu until Submit; nil outside the menu (writes go straight through).
	pending map[string]stagedKey
	// pendingDeletes holds secret names staged for vault deletion.
	pendingDeletes map[string]bool
	// changed is set by any home-page action that wrote config; runMenu re-renders settings on exit.
	changed bool
	// copilotCatalog caches the copilot SDK model catalog for the life of this dialog (one dialog, one fetch).
	copilotCatalog       []copilot.SDKModel
	copilotCatalogErr    error
	copilotCatalogLoaded bool
}

// openDialog is a dialog over o's reader and writer (stdin/stdout when unset).
func openDialog(o Options, reg *providers.Registry) *dialog {
	o.In = o.reader()
	out := o.writer()
	return &dialog{o: o, reg: reg, br: bufio.NewReader(o.In), out: out, color: ansi.Enabled(out)}
}

// printf writes one status line with its verdict tokens painted (byte-identical text when color is off).
func (d *dialog) printf(format string, args ...any) {
	fmt.Fprint(d.out, ansi.Status(d.color, fmt.Sprintf(format, args...)))
}

// onTerminal reports whether the dialog reads the real terminal (a piped or injected stdin is not one).
func (d *dialog) onTerminal() bool { return isStdinTTY() && d.o.In == os.Stdin }

// interactive reports whether the dialog may open pickers: --interactive on a terminal, not --check/--dry-run.
func (d *dialog) interactive() bool {
	return d.o.Interactive && !d.o.Check && !d.o.DryRun && d.onTerminal()
}

// shell is the Shell on d's terminal or numbered prompt, painting status lines like printf.
func (d *dialog) shell() *shell {
	return &shell{Out: d.out, In: d.br, TTY: d.onTerminal(),
		Paint: func(s string) string { return ansi.Status(d.color, s) }}
}

func (d *dialog) println(args ...any) { d.printf("%s\n", fmt.Sprint(args...)) }

func (d *dialog) header(section string) {
	d.println(tui.Accent(d.color, heading(section)))
}

// Run executes the named section (empty = every section in SectionNames order); returns the CLI exit code.
func Run(o Options, section string) int {
	out := o.writer()
	want, ok := wantSections(section)
	if !ok {
		fmt.Fprintf(out, "configure: unknown section %q (%s)\n", section, strings.Join(SectionNames, "|"))
		return 2
	}
	if _, known := agent.LookupSchema(o.Agent); o.Agent != "" && !known && slices.Contains(want, "agents") {
		fmt.Fprintf(out, "configure: unknown agent %q; use --agent one of %s\n", o.Agent, strings.Join(agent.RosterNames(), ", "))
		return 2
	}
	reg, err := providers.Load()
	if err != nil {
		fmt.Fprintf(out, "configure: %v\n", err)
		return 1
	}
	d := openDialog(o, reg)
	pins, err := agent.AgentPinsContext(context.Background())
	if err != nil {
		fmt.Fprintf(out, "configure: %v\n", err)
		return 1
	}
	defer configure.WarmServedOnChange(out, o.Check || o.DryRun, pins, providers.ServedRoutingOn())
	seedOnFirstRun(d, section)
	if section == "" && d.interactive() {
		return runMenu(d)
	}
	return runSections(d, want)
}

// wantSections resolves the sections to run; ok is false for an unknown name.
func wantSections(section string) (want []string, ok bool) {
	if section == "" {
		return SectionNames, true
	}
	if !slices.Contains(SectionNames, section) {
		return nil, false
	}
	return []string{section}, true
}

// runSections runs each section in order and returns the exit code (a failed codex section aborts with 1).
func runSections(d *dialog, want []string) int {
	allOK := true
	for _, s := range want {
		if !d.o.JSON {
			d.header(s)
		}
		ok := runSection(d, s)
		if s == "codex" && !ok {
			return 1
		}
		if !ok {
			allOK = false
		}
	}
	return finishSections(d, allOK)
}

// finishSections re-renders configs after a change and maps --check failures to exit 1.
func finishSections(d *dialog, allOK bool) int {
	if d.changed && !d.o.Check && !d.o.DryRun {
		if err := rerenderConfigs(d); err != nil {
			d.println(err)
			return 1
		}
	}
	if d.o.Check && !allOK {
		return 1
	}
	return 0
}

func runSection(d *dialog, s string) bool {
	switch s {
	case "provider":
		return runProvider(d)
	case "models":
		return runModels(d)
	case "agents":
		return runAgents(d)
	case "github":
		return runGithub(d)
	case "remote":
		runRemote(d)
		return true
	case "codex":
		return runCodexSettings(d)
	case "routing":
		return runRouting(d)
	case "databricks":
		return runDatabricks(d)
	}
	return false
}

// Agent runs the keys then agents sections scoped to name.
func Agent(name string, out io.Writer) (changed bool, err error) {
	reg, err := providers.Load()
	if err != nil {
		return false, err
	}
	d := openDialog(Options{Agent: name, Interactive: true, Out: out, In: os.Stdin}, reg)
	d.header("keys")
	_, changed = runKeysChanged(d)
	d.header("agents")
	runAgents(d)
	return changed, nil
}

func runProvider(d *dialog) bool {
	if d.o.All {
		return runProviderAll(d)
	}
	if d.o.Provider != "" {
		return applyNamedProvider(d, d.o.Provider)
	}
	// `configure provider` on a terminal opens the same claude sub-picker the top-level menu's claude row does.
	if d.interactive() {
		return runAgentMenu(d, "claude", claudeMenu(d))
	}
	cur := configure.CurrentProvider(d.reg)
	if !printProviderRows(d) {
		return false
	}
	rows := printProviderPicks(d, cur)
	if !d.o.Interactive || d.o.Check || d.o.DryRun {
		printProviderStatus(d, cur)
		return !d.o.Check || !slices.ContainsFunc(rows, func(e vaultdoc.ProviderEntry) bool { return !e.Credential })
	}
	return pickProvider(d, rows)
}

// printProviderPicks numbers the `vault ls providers --format json` rows: * marks cur, cred is present or missing only.
func printProviderPicks(d *dialog, cur string) []vaultdoc.ProviderEntry {
	rows, _ := vaultdoc.ProviderRows(d.reg, "") // errs only for a named provider
	for i, e := range rows.List {
		mark, cred := " ", "cred:missing"
		if e.Name == cur {
			mark = "*"
		}
		if e.Credential {
			cred = "cred:ok"
		}
		d.printf("%s %d) %-13s %s\n", mark, i+1, e.Name, cred)
	}
	return rows.List
}

func printProviderStatus(d *dialog, cur string) {
	d.printf("configured profile: %s; to change: claude-code configure agents claude profile=<profile>\n", cur)
	if sp := providers.SessionProfileContext(context.Background()); sp != "" {
		d.printf("this session: %s\n", sp)
	}
}

// printProviderRows prints the `vault ls providers` rows, so the page and the verb show one list.
func printProviderRows(d *dialog) bool {
	lines, err := vaultdoc.ProviderLines(d.reg, "")
	if err != nil {
		d.println(err)
		return false
	}
	for _, l := range lines {
		d.println(l)
	}
	return true
}

func applyNamedProvider(d *dialog, name string) bool {
	if _, err := d.reg.Get(name); err != nil {
		d.println(err)
		return false
	}
	return applyProvider(d, name)
}

func pickProvider(d *dialog, rows []vaultdoc.ProviderEntry) bool {
	fmt.Fprint(d.out, "pick a profile by number or name (blank = keep current): ")
	line := strings.TrimSpace(readLine(d.br))
	if line == "" {
		return true
	}
	if idx, err := strconv.Atoi(line); err == nil && idx >= 1 && idx <= len(rows) {
		line = rows[idx-1].Name
	}
	return applyNamedProvider(d, line)
}

func applyProvider(d *dialog, name string) bool {
	if d.o.Check || d.o.DryRun {
		d.printf("would pin profile: %s\n", name)
		return true
	}
	if _, err := writeAgentField(d, "claude", "PROFILE", name); err != nil {
		d.println(err)
		return false
	}
	d.printf("profile pinned: %s\n", name)
	if d.o.Interactive && isStdinTTY() {
		offerModels(d, name, false)
	}
	return true
}

func runKeysChanged(d *dialog) (allOK, changed bool) {
	if d.interactive() {
		return keysMenu(d)
	}
	targets, err := configure.KeyTargets(d.reg, d.o.Agent)
	if err != nil {
		d.println(err)
		return false, false
	}
	allOK = true
	for _, kt := range targets {
		var ok, targetChanged bool
		if kt.Present {
			ok, targetChanged = runPresentKey(d, kt)
		} else {
			ok, targetChanged = runAbsentKey(d, kt)
		}
		allOK = allOK && ok
		changed = changed || targetChanged
	}
	return allOK, changed
}

func runPresentKey(d *dialog, kt configure.KeyTarget) (ok, changed bool) {
	status, detail, age := configure.ProbeCached(kt)
	if status == providers.ProbeRejected {
		return runRejectedKey(d, kt, detail)
	}
	if status != "" && status != providers.ProbeLogin {
		d.printf("%-10s present (%s; %s%s)\n", kt.Label, kt.Source, status, ageSuffix(age))
	} else {
		d.printf("%-10s present (%s)\n", kt.Label, kt.Source)
	}
	if len(kt.MintArgv) > 0 && !kt.Headless && d.o.Interactive && !d.o.Check &&
		d.shell().Confirm("Mint a long-lived token so unattended runs (update, ask, cron) survive /login expiry?") {
		return true, runAuthOption(d, kt, configure.AuthOption{Mint: kt.MintArgv, Env: kt.EnvVar})
	}
	return true, false
}

func runRejectedKey(d *dialog, kt configure.KeyTarget, detail string) (ok, changed bool) {
	d.printf("%-10s present but REJECTED (%s): %s\n", kt.Label, kt.Source, detail)
	if !d.o.Interactive || d.o.Check {
		return false, false
	}
	if runRotate(d, kt) || (kt.EnvVar != "" && resolveKey(d, kt)) {
		return true, true
	}
	return false, false
}

func runAbsentKey(d *dialog, kt configure.KeyTarget) (ok, changed bool) {
	if d.o.Interactive && !d.o.Check && resolveKey(d, kt) {
		return true, true
	}
	d.printf("%-10s ABSENT: %s\n", kt.Label, kt.FixCmd)
	return false, false
}

// ageSuffix renders a cached result's age (" 2h ago"), or "" when age is zero (a live probe).
func ageSuffix(age time.Duration) string {
	switch {
	case age <= 0:
		return ""
	case age < time.Hour:
		return fmt.Sprintf(" %dm ago", int(age/time.Minute))
	default:
		return fmt.Sprintf(" %dh ago", int(age/time.Hour))
	}
}

// resolveKey presents every way to satisfy kt.
func resolveKey(d *dialog, kt configure.KeyTarget) bool {
	opts := configure.AuthOptions(kt)
	if len(opts) == 0 {
		return false
	}
	chosen, skipped := -1, false
	if d.onTerminal() {
		chosen, skipped = pickAuthOption(d, kt, opts)
	}
	if skipped {
		return false
	}
	if chosen < 0 {
		for i, o := range opts {
			if d.shell().Confirm(o.Label() + "?") {
				chosen = i
				break
			}
		}
		if chosen < 0 {
			return false
		}
	}
	return runAuthOption(d, kt, opts[chosen])
}

// pickAuthOption shows the picker: the chosen option's index, or skipped when Skip/Esc was picked.
func pickAuthOption(d *dialog, kt configure.KeyTarget, opts []configure.AuthOption) (chosen int, skipped bool) {
	rows := make([][2]string, 0, len(opts)+1)
	for _, o := range opts {
		rows = append(rows, [2]string{o.Action, o.Desc})
	}
	rows = append(rows, [2]string{"Skip", kt.FixCmd})
	title := kt.Label + " — no credential found; how do you want to authenticate?"
	if kt.EnvVar != "" {
		title = kt.Label + " — no " + kt.EnvVar + "; how do you want to set it?"
	}
	idx, err := d.shell().Pick(title, rows)
	if err != nil {
		return -1, false
	}
	if idx < 0 || idx >= len(opts) {
		return -1, true
	}
	return idx, false
}

// runAuthOption performs one option: the login CLI on the real terminal, or console page + hidden paste + the store.
func runAuthOption(d *dialog, kt configure.KeyTarget, o configure.AuthOption) bool {
	if len(o.Argv) > 0 {
		if len(o.Argv) == 1 && o.Argv[0] == "agy" {
			return runAgy(d)
		}
		if err := configure.RunLogin(o.Argv); err != nil {
			d.printf("%s: %v\n", kt.Label, err)
			return false
		}
		d.printf("%-10s logged in\n", kt.Label)
		return true
	}
	if len(o.Mint) > 0 {
		if done, ok := mintAuthValue(d, kt, o); done {
			return ok
		}
	}
	return pasteAuthValue(d, o)
}

// mintAuthValue runs o's mint command and stores its token; done is false when none was found (paste next).
func mintAuthValue(d *dialog, kt configure.KeyTarget, o configure.AuthOption) (done, ok bool) {
	tok, err := runMint(o.Mint)
	if errors.Is(err, errMintDeclined) {
		return false, false
	}
	if err != nil {
		d.printf("%s: %v\n", kt.Label, err)
		return true, false
	}
	if tok != "" {
		return true, storeValue(d, o.Env, tok)
	}
	d.printf("%s: no token found in the output; paste it instead\n", o.Env)
	return false, false
}

// pasteAuthValue opens the env's console page when known, then stores a hidden paste.
func pasteAuthValue(d *dialog, o configure.AuthOption) bool {
	if u := configure.ConsoleURLs[o.Env]; u != "" && d.shell().Confirm("Open "+u+" in your browser to create the key?") {
		openBrowser(u)
	}
	val, err := secretLine(d, "Paste a value for "+o.Env+" (input hidden; empty cancels): ")
	if err != nil {
		d.printf("%s: could not read the value: %v\n", o.Env, err)
		return false
	}
	if strings.TrimSpace(val) == "" {
		d.printf("%s: no value entered\n", o.Env)
		return false
	}
	_, v := configure.ParseAssignment(val)
	return storeValue(d, o.Env, v)
}

// openBrowser hands url to the desktop opener; best-effort, the paste prompt follows either way.
func openBrowser(url string) {
	if err := proc.OpenURL(url, proc.OpenSignIn); err != nil {
		fmt.Fprintf(os.Stderr, "configure: warning: browser opener failed: %v\n", err)
	}
}

// saveConfirmed is the one save prompt every configure page ends with: [Y/n], Enter or blank = yes, Esc = no.
var saveConfirmed = func(question string) bool { return confirmTerminal(question, true) }

// confirmLeave asks to save n staged change(s) of what; false (nothing to save, or n/Esc) means discard them.
func confirmLeave(n int, what string) bool {
	return n > 0 && saveConfirmed(fmt.Sprintf("Save %d %s", n, what))
}

func isStdinTTY() bool { return tui.Interactive() }

// runModels is the `configure models` / "Models" row entry.
func runModels(d *dialog) bool {
	if d.interactive() {
		return offerModels(d, "", true)
	}
	return modelsReport(d)
}

func modelsReport(d *dialog) bool {
	sel, err := providers.Select(d.reg, "")
	if err != nil {
		d.println(err)
		return false
	}
	for _, s := range models.AliasNames {
		if t, ok := sel.Aliases[s]; ok {
			d.printf("  %-7s %-40s -> %s\n", s, sel.ClientModel(s), t.Spec())
		}
	}
	d.println("live catalog: claude-code models --live")
	return true
}

func runAgents(d *dialog) bool {
	agentList := agent.DefaultAgents
	if d.o.Agent != "" {
		agentList = []string{d.o.Agent}
	}
	_, err := agent.RenderConfigs(agentconfig.RenderOptions{
		Agents: agentList, DryRun: d.o.DryRun || d.o.Check, Check: d.o.Check, Home: d.o.Home, Out: d.out,
	})
	if err != nil {
		d.println(err)
		return false
	}
	sel, err := providers.Select(d.reg, "")
	if err != nil {
		d.println(err)
		return false
	}
	ok := true
	reported := agentList
	if d.o.Agent == "" {
		reported = append([]string{"claude"}, agentList...)
	}
	for _, name := range reported {
		if !reportAgentRoute(d, name, sel) {
			ok = false
		}
	}
	return reportAgentLaunchEnv(d, reported) && ok
}

type launchDoc struct {
	Launch *vault.AgentLaunch `json:"launch"`
}

// reportAgentLaunchEnv prints each launch.env name an overlay or record sets, and whether it holds a value.
func reportAgentLaunchEnv(d *dialog, agents []string) bool {
	raw, err := vaultdoc.Export()
	if err != nil {
		d.println(err)
		return false
	}
	var doc vaultdoc.Doc
	if err := json.Unmarshal(raw, &doc); err != nil {
		d.println(err)
		return false
	}
	var top struct{ Agents, Records map[string]launchDoc }
	if len(doc.Agents) > 0 {
		if err := json.Unmarshal(doc.Agents, &top); err != nil {
			d.println(err)
			return false
		}
	}
	rows := map[string]string{}
	for _, name := range agents {
		launch := top.Records[name].Launch
		if o := top.Agents[name].Launch; o != nil { // the overlay is the later layer and replaces launch whole
			launch = o
		}
		if launch == nil {
			continue
		}
		for _, e := range launch.Env {
			k, v, _ := strings.Cut(e, "=")
			rows[name+".launch.env."+k] = map[bool]string{true: "set", false: "empty"}[v != ""]
		}
	}
	for _, k := range slices.Sorted(maps.Keys(rows)) {
		d.println(table.TruncateMiddle(k, rowMax-2-len(rows[k])) + "  " + rows[k])
	}
	return true
}

// rowMax is the widest a page row may be, label column included.
const rowMax = 80

// reportAgentRoute prints where name routes (configuring it unless read-only); false when it needs a fix.
func reportAgentRoute(d *dialog, name string, sel providers.Selection) bool {
	s, _ := agent.LookupSchema(name)
	target, note, err := s.ResolveTarget(context.Background(), agent.RunOptions{}, d.reg, sel, false)
	if errors.Is(err, agent.ErrOwnLogin) {
		d.println(table.TruncateMiddle(fmt.Sprintf("%-10s runs on %s", name, configure.AfterUsing(note)), rowMax))
		return true
	}
	if err != nil {
		d.printf("%-10s FIX: %v; %s\n", name, err, s.CLI.ConfigureHint)
		return false
	}
	// read-only: Configure would start the router and store its secret
	if !d.o.DryRun && !d.o.Check {
		_, _, err = s.Configure(context.Background(), target)
	}
	if errors.Is(err, agent.ErrOwnLogin) {
		d.println(table.TruncateMiddle(fmt.Sprintf("%-10s runs on its own %s login (%s)", name, target.Provider.Name, target.Model), rowMax))
		return true
	}
	if err != nil {
		d.printf("%-10s FIX: %v; %s\n", name, err, s.CLI.ConfigureHint)
		return false
	}
	d.println(table.TruncateMiddle(fmt.Sprintf("%-10s routes to %s (%s)", name, target.Provider.Name, target.Model), rowMax))
	return true
}

// secretLine reads a hidden value: tui.Secret (echo off) on the terminal, the dialogue reader otherwise.
func secretLine(d *dialog, prompt string) (string, error) {
	if d.onTerminal() {
		return tui.Secret(prompt, pastePreview)
	}
	fmt.Fprint(d.out, prompt)
	val := readLine(d.br)
	fmt.Fprintln(d.out)
	if _, v := configure.ParseAssignment(val); v != "" {
		d.printf("  pasted  %s\n", pastePreview(val))
	}
	return val, nil
}

// pastePreview masks a value for display; a NAME=value paste previews only its value.
func pastePreview(raw string) string {
	_, v := configure.ParseAssignment(raw)
	return vault.Preview(v)
}

// routingRow is the main-menu "routing" row: N overrides from default, or "vault error" on a load failure.
func routingRow() homeRow {
	overlay, err := providers.RoutingOverlay()
	detail := "vault error"
	if err == nil {
		detail = fmt.Sprintf("%d overrides", countRoutingOverrides(overlay))
	}
	return homeRow{Name: "routing", State: detail, Check: "price weight, served-aware, opencode sub-pick", Run: func(d *dialog) { runRouting(d) }}
}

// countRoutingOverrides is how many fields the vault overlay itself sets, across every module.
func countRoutingOverrides(overlay providers.Routing) int {
	n := 0
	for _, m := range configure.Modules() {
		for _, f := range m.Fields() {
			if f.IsSet(overlay) {
				n++
			}
		}
	}
	return n
}

// routingSource reports "vault" when the overlay itself sets f.
func routingSource(f configure.RoutingField, overlay providers.Routing) string {
	if f.IsSet(overlay) {
		return "vault"
	}
	return "default"
}

// runRouting is the "routing" page.
func runRouting(d *dialog) bool {
	reg, err := providers.Load()
	if err != nil {
		d.printf("routing: %v\n", err)
		return false
	}
	overlay, err := providers.RoutingOverlay()
	if err != nil {
		d.printf("routing: %v\n", err)
		return false
	}
	if d.interactive() {
		return runRoutingMenu(d, reg.Routing, overlay)
	}
	return reportRouting(d, reg.Routing, overlay)
}

// reportRouting prints one line per field under its module's header: key, effective value, source.
func reportRouting(d *dialog, r, overlay providers.Routing) bool {
	for _, m := range configure.Modules() {
		fields := m.Fields()
		if len(fields) == 0 {
			continue
		}
		if m.Name() != "routing" {
			d.println(heading(m.Name()))
		}
		for _, f := range fields {
			d.println(f.Key + "  " + f.Get(r) + "  " + routingSource(f, overlay))
		}
		if m.Name() == "routing" {
			d.println("fallback  " + fallbackValue())
		}
	}
	return true
}

// runRoutingMenu is the interactive page.
func runRoutingMenu(d *dialog, r, overlay providers.Routing) bool {
	staged := map[string]string{}
	resetKeys := map[string]bool{}
	defer saveRouting(d, staged, resetKeys)
	start := 0
	for {
		sections, fields := routingSections(r, overlay, staged, resetKeys)
		idx, err := pickMenu("routing", sections, enterRow("save and go back"), start)
		if err != nil || idx < 0 || idx >= len(fields) {
			return true
		}
		start = idx
		f := fields[idx]
		if f.Key == fallbackRowKey {
			editFallbackMode(d, staged)
			continue
		}
		cur := r
		_ = configure.ApplyStagedRouting(&cur, staged, resetKeys) // a staged value already passed validation
		input, ok := editRoutingField(d, f, cur)
		if !ok {
			continue
		}
		stageRoutingField(staged, resetKeys, f, input)
	}
}

// routingSections groups the routing fields by module.
func routingSections(r, overlay providers.Routing, staged map[string]string, resetKeys map[string]bool) ([]tui.Section, []configure.RoutingField) {
	var sections []tui.Section
	var fields []configure.RoutingField
	for _, m := range configure.Modules() {
		var rows [][2]string
		for _, f := range m.Fields() {
			val, source := f.Get(r), routingSource(f, overlay)
			switch {
			case resetKeys[f.Key]:
				val, source = f.Get(providers.DefaultRouting()), "default"
			case staged[f.Key] != "":
				val, source = staged[f.Key], "vault"
			}
			rows = append(rows, [2]string{f.Key, val + "  " + source})
			fields = append(fields, f)
		}
		if m.Name() == "routing" {
			fb := fallbackValue()
			if v := staged[fallbackRowKey]; v != "" {
				fb = v + " (staged)"
			}
			rows = append(rows, [2]string{fallbackRowKey, fb})
			fields = append(fields, configure.RoutingField{Key: fallbackRowKey})
		}
		if len(rows) > 0 {
			sections = append(sections, tui.Section{Title: heading(m.Name()), Rows: rows})
		}
	}
	return sections, fields
}

// fallbackRowKey is the routing page's row for the dispatch fallback mode, which lives in the vault env.
const fallbackRowKey = "fallback"

// fallbackValue is the effective fallback mode with the layer it came from, as `vault ls routing` prints it.
func fallbackValue() string {
	mode, origin := router.EffectiveFallback(context.Background(), "", providers.CustomEnv())
	return mode + " (" + origin + ")"
}

// editFallbackMode stages a picked mode under fallbackRowKey; saveRouting writes it to the vault env.
func editFallbackMode(d *dialog, staged map[string]string) {
	env := providers.CustomEnv()
	if v := staged[fallbackRowKey]; v != "" {
		env[fallbackEnv] = v
	}
	e, ok := pickFallbackMode(d, env)
	switch {
	case !ok:
	case e.raw == router.ParseFallback(providers.CustomEnv()[fallbackEnv]):
		delete(staged, fallbackRowKey) // back to the saved mode: nothing to save
	default:
		staged[fallbackRowKey] = e.raw
	}
}

// stageRoutingField records one edit.
func stageRoutingField(staged map[string]string, resetKeys map[string]bool, f configure.RoutingField, input string) {
	delete(staged, f.Key)
	delete(resetKeys, f.Key)
	if input == "" {
		resetKeys[f.Key] = true
		return
	}
	staged[f.Key] = input
}

// editRoutingField prompts for a new value: a picker for Bool/Enum, a text line otherwise.
func editRoutingField(d *dialog, f configure.RoutingField, cur providers.Routing) (string, bool) {
	switch f.Kind {
	case configure.RoutingBool:
		return editRoutingChoice(d, f, []string{"true", "false"}, cur)
	case configure.RoutingEnum:
		return editRoutingChoice(d, f, f.Values, cur)
	default:
		return editRoutingText(d, f, cur)
	}
}

// editRoutingChoice is the on/off or enum picker, with a trailing "reset to default" row.
func editRoutingChoice(d *dialog, f configure.RoutingField, values []string, cur providers.Routing) (string, bool) {
	rows := make([][2]string, 0, len(values)+1)
	for _, v := range values {
		rows = append(rows, [2]string{v, ""})
	}
	resetIdx := len(rows)
	rows = append(rows, [2]string{"reset to default (" + f.Get(providers.DefaultRouting()) + ")", ""})
	idx, err := d.shell().Pick(f.Key, rows)
	if err != nil || idx < 0 {
		return "", false
	}
	if idx == resetIdx {
		return "", true
	}
	if err := configure.ValidateRoutingInputOn(f, values[idx], cur); err != nil {
		d.printf("%s: %v\n", f.Key, err)
		return "", false
	}
	return values[idx], true
}

// editRoutingText is the number/text/list prompt; an empty line resets to the default.
func editRoutingText(d *dialog, f configure.RoutingField, cur providers.Routing) (string, bool) {
	for {
		raw, ok := readAnswer(d, f.Key+" (empty resets to default): ")
		if !ok {
			// input ended: a cancel, never an accidental reset
			return "", false
		}
		input := strings.TrimSpace(raw)
		if input == "" {
			return "", true
		}
		if err := configure.ValidateRoutingInputOn(f, input, cur); err != nil {
			d.printf("%s: %v\n", f.Key, err)
			continue
		}
		return input, true
	}
}

// saveRouting asks to save n staged change(s) on leaving the page; n/Esc discards them.
func saveRouting(d *dialog, staged map[string]string, resetKeys map[string]bool) {
	n := len(staged) + len(resetKeys)
	if n == 0 {
		return
	}
	if !confirmLeave(n, "routing setting(s)") {
		d.printf("routing: %d change(s) discarded\n", n)
		return
	}
	fields := maps.Clone(staged)
	mode := fields[fallbackRowKey]
	delete(fields, fallbackRowKey)
	err := configure.SaveRouting(fields, resetKeys)
	if err == nil && mode != "" {
		err = configure.SaveEnvEdit(fallbackEnv, mode, "")
	}
	if err != nil {
		d.printf("routing: %v\n", err)
		return
	}
	d.changed = true
	d.printf("routing: %d setting(s) saved\n", n)
}
