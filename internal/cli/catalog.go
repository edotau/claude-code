package cli

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/cli/ui/table"
	"github.com/edotau/claude-code/internal/dev/configure"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/providers"
	endpoints "github.com/edotau/claude-code/internal/routing/served"
)

// catalogVerbs run for every agent; menuVerbs edit opencode's model menu and exist only there.
var (
	catalogVerbs = []string{"list", "check", "sync"}
	menuVerbs    = []string{"add", "remove", "import", "reset"}
)

// catalogSpec is the completion node for `<agent> catalog`: each shared verb with the flags its real flag set defines.
func catalogSpec(name string) *helptext.Node {
	verbs := catalogVerbs
	if name == "opencode" {
		verbs = slices.Concat(catalogVerbs, menuVerbs)
	}
	sub := make(map[string]*helptext.Node, len(verbs))
	for _, v := range verbs {
		sub[v] = &helptext.Node{Flags: catalogFlags(name, v)}
	}
	return &helptext.Node{Sub: sub, Flags: catalogFlags(name, "")}
}

// catalogFlags lists the flags `<agent> catalog verb` parses (bare = ""); opencode's verbs bind their own set.
func catalogFlags(name, verb string) []helptext.Flag {
	values := map[string]func() []string{"profile": providers.ProfileNames}
	if name == "opencode" && verb != "" {
		return helptext.FlagsOf(newOpencodeOpts(verb).fs, values)
	}
	return helptext.FlagsOf((&catalogOpts{name: name, verb: verb}).bind(helptext.Page{}), values)
}

// catalogPage is `<agent> catalog -h`.
func catalogPage(name string) helptext.Page {
	s, _ := agent.LookupSchema(name)
	page := helptext.Page{Usage: "claude-code " + name + " catalog [list|check|sync] [flags]", Hint: s.CLI.CatalogHint,
		About: "On a Databricks profile (--profile, else " + name + "'s pin, else the session) bare catalog is list; " +
			"otherwise " + name + "'s own model catalog, or a note that it has none. TESTED is the last check on " +
			"that profile (ok, fail, transient), blank when never probed; every agent shares one check cache. " +
			"claude-code " + name + " catalog <command> -h lists each one's flags.",
		Commands: [][2]string{
			{"list", "READY chat endpoints " + name + " can use, with TESTED"},
			{"check", "probe them; --all: every chat endpoint; or name ids"},
			{"sync", "discover endpoints; --apply seals the snapshot"},
		}}
	switch {
	case name == "opencode":
		page.Usage = "claude-code opencode catalog [<command>] [flags]"
		page.About = "On a Databricks profile bare catalog is list. add, remove, import and reset edit the " +
			"menu; claude-code opencode catalog <command> -h lists each one's flags."
		page.Commands = [][2]string{{"list", "the model menu; --live adds served/missing and last check"},
			{"add", "add or update an entry: id[=Label]"},
			{"remove", "drop an entry from the menu"},
			{"import", "replace the menu from a file; --apply writes"},
			{"reset", "fall back to the built-in menu"},
			{"check", "probe the menu; --all: every chat endpoint; or name ids"},
			{"sync", "discover endpoints; --apply seals, adds to the menu"}}
	case name == agentid.Gemini:
		page.Usage = "claude-code gemini catalog|models [list] [--profile <name|all>] [flags]"
		page.About = "--profile <name|all> on Databricks lists one row per provider, profile and id agy can be asked " +
			"for: wire (genai|openai), the row's auth mode, ALSO_ON (other profiles serving it), refused ids last " +
			"with their reason. Without --profile, or off Databricks: agy's own `agy models` list."
		page.Commands = [][2]string{{"list", "same as bare"}, {"check", "print a note: agy reads the served listing"},
			{"sync", "print a note: agy reads the served listing"}}
	case len(s.CLI.Dialects) == 0 && name != agentid.Claude:
		page.About = name + " has no Databricks route: bare catalog is " + name + "'s own list; list, check and " +
			"sync only print a note."
		page.Commands = [][2]string{{"list", "print a note: no Databricks route"}, {"check", "print a note: no Databricks route"},
			{"sync", "print a note: no Databricks route"}}
	}
	return page
}

// catalogOpts are the flag values of one `<agent> catalog [verb]` run.
type catalogOpts struct {
	name, verb, profile, format string
	all, apply, dryRun, refresh bool
	timeout                     time.Duration
}

// bind registers the flags verb ("" = bare) takes on a new FlagSet whose -h renders page.
func (o *catalogOpts) bind(page helptext.Page) *flag.FlagSet {
	fs := helptext.NewFlagSet(strings.TrimSpace(o.name+" catalog "+o.verb), page)
	fs.StringVar(&o.profile, "profile", "", "Databricks profile (default: "+o.name+"'s pin, else the session)")
	switch o.verb {
	case "check":
		fs.BoolVar(&o.all, "all", false, "probe every chat endpoint, not just the ones "+o.name+" can use")
		fs.DurationVar(&o.timeout, "timeout", 30*time.Second, "per-request timeout")
	case "sync":
		fs.BoolVar(&o.apply, "apply", false, "seal the discovery snapshot in the vault")
		fs.BoolVar(&o.dryRun, "dry-run", false, "preview without writing (default)")
		fs.BoolVar(&o.refresh, "refresh", false, "rediscover instead of using the sealed snapshot")
		return fs
	}
	o.format = helptext.Text
	fs.Var(helptext.NewFormatValue(&o.format), "format", `output format: text or json (default "text")`)
	return fs
}

// agentCatalog is `<agent> catalog [list|check|sync] [flags]`; opencode also takes add|remove|import|reset.
func agentCatalog(name string, args []string) int {
	verb, args := leadingID(args)
	if code, done := catalogVerbGate(name, verb, args); done {
		return code
	}
	o := &catalogOpts{name: name, verb: verb, format: helptext.Text}
	pos, err := helptext.ParseArgs(o.bind(catalogPage(name)), args)
	if err != nil {
		return helptext.ExitCode(err)
	}
	if len(pos) > 0 && verb != "check" {
		return helptext.FailUsage("%s catalog: unexpected argument %q", name, pos[0])
	}
	if name == agentid.Gemini {
		return o.agyCatalog(context.Background())
	}
	return o.run(context.Background(), pos, args)
}

// catalogVerbGate hands opencode's verbs to its menu and refuses a verb name does not take; done ends the run.
func catalogVerbGate(name, verb string, args []string) (code int, done bool) {
	menu := slices.Contains(menuVerbs, verb)
	switch {
	case name == "opencode" && (menu || slices.Contains(catalogVerbs, verb)):
		return runOpencodeMenu(append([]string{verb}, args...)), true
	case menu:
		return helptext.FailUsage("%s catalog: %s edits opencode's model menu; only opencode has it", name, verb), true
	case verb != "" && !slices.Contains(catalogVerbs, verb):
		return helptext.FailUsage("%s catalog: unexpected argument %q", name, verb), true
	}
	return 0, false
}

// run resolves the profile and runs the verb on Databricks, else bare catalog's own listing.
func (o *catalogOpts) run(ctx context.Context, ids, args []string) int {
	s, _ := agent.LookupSchema(o.name)
	dialects := catalogDialects(s)
	if len(dialects) == 0 {
		return o.runOwnLogin()
	}
	p, err := catalog.Profile(ctx, o.name, o.profile)
	if err != nil {
		return helptext.Fail("%s catalog: %v", o.name, err)
	}
	dbx := p != nil && p.Preset == providers.PresetDatabricks
	switch {
	case !dbx && o.verb == "":
		return o.ownCatalog()
	case !dbx:
		return helptext.Fail("%s catalog %s: needs a Databricks profile; pass --profile", o.name, o.verb)
	case o.verb == "check":
		return o.check(p, dialects, ids)
	case o.verb == "sync":
		return o.done(o.sync(p))
	case o.name == "opencode":
		return runOpencodeMenu(append([]string{"list"}, args...))
	}
	return o.done(listCatalog(o.name, p, o.format))
}

// runOwnLogin is the catalog of an agent with no Databricks route: its own listing, or a no-op verb.
func (o *catalogOpts) runOwnLogin() int {
	if o.verb == "" {
		return o.ownCatalog()
	}
	fmt.Printf("%s catalog %s: %s has no Databricks route (it runs on its own login); nothing to %s\n",
		o.name, o.verb, o.name, o.verb)
	return 0
}

// ownCatalog is bare catalog off Databricks: claude's alias rows, else the agent's own listing.
func (o *catalogOpts) ownCatalog() int {
	if o.name != agentid.Claude {
		return ask.Catalog(o.name, o.format, o.profile, cmdModels)
	}
	args := []string{"--format", o.format}
	if o.profile != "" {
		args = append(args, "--profile", o.profile)
	}
	return cmdModels(args)
}

// agyCatalog is gemini's catalog: --profile <name|all> on Databricks lists agy's rows, else agy's own list.
func (o *catalogOpts) agyCatalog(ctx context.Context) int {
	if o.verb == "check" || o.verb == "sync" {
		fmt.Printf("%s catalog %s: agy reads the shared served listing; nothing to %s (list: --profile <name|all>)\n",
			o.name, o.verb, o.verb)
		return 0
	}
	if o.profile == "" {
		return o.ownCatalog()
	}
	reg, err := providers.Load()
	if err != nil {
		return helptext.Fail("%s catalog: %v", o.name, err)
	}
	ps, err := agyProfiles(reg, o.profile)
	if err != nil {
		return helptext.Fail("%s catalog: %v", o.name, err)
	}
	if len(ps) == 0 {
		return o.ownCatalog()
	}
	rows, err := agyCatalogRows(ctx, reg, ps)
	return o.done(errors.Join(writeAgyRows(os.Stdout, rows, o.format), err))
}

// agyRow is one (provider, profile, id) agy can be asked for; Reason set means refused and Wire is empty.
type agyRow struct {
	Provider string   `json:"provider"`
	Profile  string   `json:"profile"`
	ID       string   `json:"id"`
	Wire     string   `json:"wire,omitempty"`
	Auth     string   `json:"auth"`
	AlsoOn   []string `json:"also_on,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

// agyProfiles is the Databricks rows profile names: every one for "all", else that one; none = not Databricks.
func agyProfiles(reg *providers.Registry, profile string) ([]*providers.Provider, error) {
	if profile != "all" {
		p, err := reg.Get(profile)
		if err != nil || p.Preset != providers.PresetDatabricks {
			return nil, err
		}
		return []*providers.Provider{p}, nil
	}
	var out []*providers.Provider
	for _, n := range reg.ProfilesOf(providers.GroupDatabricks) {
		if p := reg.Row(n); p != nil && p.Preset == providers.PresetDatabricks {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("no Databricks profiles in the registry")
	}
	return out, nil
}

// agyCatalogRows lists ps' agy rows, refused last; ALSO_ON reads every Databricks profile's served cache.
// The error names each selected profile that could not be listed; rows still hold the others.
func agyCatalogRows(ctx context.Context, reg *providers.Registry, ps []*providers.Provider) ([]agyRow, error) {
	all, _ := agyProfiles(reg, "all")
	for _, p := range ps {
		if !slices.Contains(all, p) {
			all = append(all, p)
		}
	}
	listed := map[string][]string{} // id -> profiles listing it READY
	lists := map[string][]gemini.AgyModel{}
	var errs []error
	for _, p := range all {
		list, err := agyListing(ctx, p, slices.Contains(ps, p))
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", p.Name, err))
		}
		lists[p.Name] = list
		for _, m := range lists[p.Name] {
			listed[m.ID] = append(listed[m.ID], p.Name)
		}
	}
	var rows []agyRow
	for _, p := range ps {
		for _, m := range lists[p.Name] {
			others := slices.DeleteFunc(slices.Clone(listed[m.ID]), func(n string) bool { return n == p.Name })
			rows = append(rows, agyRow{Provider: p.Provider, Profile: p.Name, ID: m.ID, Wire: m.Wire,
				Auth: p.Auth.Type, AlsoOn: others, Reason: m.Reason})
		}
	}
	slices.SortStableFunc(rows, func(a, b agyRow) int { return cmp.Compare(min(len(a.Reason), 1), min(len(b.Reason), 1)) })
	return rows, errors.Join(errs...)
}

// agyListing is p's agy models from the served cache; a selected profile with a cold cache is listed live first.
// Only a selected (warm) profile reports errors; others feed ALSO_ON best-effort.
func agyListing(ctx context.Context, p *providers.Provider, warm bool) ([]gemini.AgyModel, error) {
	list, _ := gemini.AgyModels(ctx, p, false)
	if len(list) > 0 || !warm {
		return list, nil
	}
	lctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	infos, err := providers.ListModels(lctx, p)
	if err == nil {
		err = serving.WarmServed(p.Name, infos, time.Now())
	}
	if err != nil {
		return nil, err
	}
	return gemini.AgyModels(ctx, p, false)
}

// writeAgyRows prints rows as JSON, else a table (refused rows marked in WIRE) and a per-profile count.
func writeAgyRows(w io.Writer, rows []agyRow, format string) error {
	if format == helptext.JSON {
		return helptext.WriteJSON(w, rows)
	}
	cells := [][]string{{"PROVIDER", "PROFILE", "ID", "WIRE", "AUTH", "ALSO_ON", "REASON"}}
	var order []string
	valid, refused := map[string]int{}, map[string]int{}
	for _, r := range rows {
		if !slices.Contains(order, r.Profile) {
			order = append(order, r.Profile)
		}
		wire := r.Wire
		if r.Reason != "" {
			wire, refused[r.Profile] = "refused", refused[r.Profile]+1
		} else {
			valid[r.Profile]++
		}
		cells = append(cells, []string{r.Provider, r.Profile, r.ID, wire, r.Auth, strings.Join(r.AlsoOn, ","), r.Reason})
	}
	var b strings.Builder
	for _, line := range table.Justify(cells, helptext.TermWidth(w), nil) {
		b.WriteString(line + "\n")
	}
	for _, n := range order {
		fmt.Fprintf(&b, "%s: %d valid, %d refused\n", n, valid[n], refused[n])
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// catalogDialects is the row's wires; claude's row leaves them empty but it speaks the Anthropic wire.
func catalogDialects(s agent.Schema) []string {
	if s.Name == agentid.Claude {
		return []string{providers.ProtocolAnthropic}
	}
	return s.CLI.Dialects
}

func (o *catalogOpts) done(err error) int {
	if err != nil {
		return helptext.Fail("%s catalog %s: %v", o.name, cmp.Or(o.verb, "list"), err)
	}
	return 0
}

// syncMode is the discovery mode for a sync: --refresh always lists live.
func syncMode(refresh bool) configure.ModelMode {
	if refresh {
		return configure.RefreshModels
	}
	return configure.VerifiedModels
}

// discover runs the unified model discovery for name on profile.
func discover(name, profile string, mode configure.ModelMode) (configure.ModelResult, error) {
	if name == agentid.Claude {
		return discoverClaude(profile, mode)
	}
	return configure.DiscoverModels(context.Background(), configure.ModelQuery{Agent: name, Profile: profile, Mode: mode})
}

// discoverClaude is configure.DiscoverModels for claude, which that roster-keyed entry does not know.
func discoverClaude(profile string, mode configure.ModelMode) (configure.ModelResult, error) {
	ctx := context.Background()
	p, err := catalog.Profile(ctx, agentid.Claude, profile)
	if err != nil || p == nil {
		return configure.ModelResult{}, cmp.Or(err, errors.New("no profile pinned for claude; pass --profile"))
	}
	res := configure.ModelResult{Agent: agentid.Claude, Profile: p.Name, Provider: p}
	infos := []providers.ModelInfo(nil)
	if mode == configure.RecallModels {
		infos, _, _, err = catalog.Served(ctx, p)
		res.Raw = infos
	} else {
		var snap serving.Snapshot
		if snap, err = serving.Discover(ctx, p, mode == configure.RefreshModels); err == nil {
			res.Snapshot, res.Raw = &snap, snap.Models
		}
	}
	for _, m := range catalog.UsableIn(p, res.Raw, []string{providers.ProtocolAnthropic}) {
		res.Models = append(res.Models, configure.DiscoveredModel{ID: m.ID})
	}
	return res, err
}

func listCatalog(name string, p *providers.Provider, format string) error {
	res, err := discover(name, p.Name, configure.RecallModels)
	if err != nil {
		return err
	}
	var names []string
	for _, m := range res.Models {
		names = append(names, m.ID)
	}
	return catalog.WriteList(os.Stdout, p.Name, catalog.Rows(p.Name, names), format)
}

func (o *catalogOpts) check(p *providers.Provider, dialects, ids []string) int {
	if o.all && len(ids) > 0 {
		return helptext.FailUsage("%s catalog check: --all and explicit ids are exclusive", o.name)
	}
	return o.done(runCheck(o.name, p.Name, o.format,
		func(res configure.ModelResult) ([]serving.CheckResult, error, error) {
			return catalog.CheckUsable(p, res.Raw, dialects, ids, o.all, o.timeout)
		}))
}

// runCheck discovers name's endpoints on profile, probes them, warns when the cache was not written, writes results.
func runCheck(name, profile, format string, probe func(configure.ModelResult) ([]serving.CheckResult, error, error)) error {
	res, err := discover(name, profile, configure.RecallModels)
	if err != nil {
		return err
	}
	results, cacheErr, err := probe(res)
	if err != nil {
		return err
	}
	if cacheErr != nil {
		fmt.Fprintf(os.Stderr, "%s catalog check: cache not written: %v\n", name, cacheErr)
	}
	return catalog.WriteCheck(os.Stdout, results, format)
}

// sync discovers p's endpoints and, with --apply, seals the snapshot; no menu or other state is written.
func (o *catalogOpts) sync(p *providers.Provider) error {
	if o.apply && o.dryRun {
		return errors.New("--apply and --dry-run are mutually exclusive")
	}
	res, err := discover(o.name, p.Name, syncMode(o.refresh))
	if err != nil {
		return err
	}
	snapshot := *res.Snapshot
	for _, line := range catalog.SyncSummaryLines(snapshot, false) {
		fmt.Println(line)
	}
	fmt.Printf("%s catalog sync: %d listed, %d usable by %s\n", o.name, len(snapshot.Models), len(res.Models), o.name)
	_, err = sealSync(os.Stdout, o.name, "no discovery writes; pass --apply to seal", o.apply,
		func() (bool, error) { return catalog.Seal(p, snapshot, false) })
	return err
}

// sealSync prints the dry-run note, or seals the snapshot and says so when it was new; ok means the seal ran clean.
func sealSync(w io.Writer, name, dryRun string, apply bool, seal func() (bool, error)) (ok bool, err error) {
	if !apply {
		fmt.Fprintf(w, "%s catalog: dry run; %s\n", name, dryRun)
		return false, nil
	}
	sealed, err := seal()
	if err == nil && sealed {
		fmt.Fprintf(w, "%s catalog: discovery snapshot sealed in vault\n", name)
	}
	return err == nil, err
}

// writeOpencodeMenu stores next; launches rebuild their config from the menu, so nothing else is refreshed.
func writeOpencodeMenu(w io.Writer, next []providers.OpencodeModel, msg string) error {
	if err := providers.SetOpencodeMenu(next); err != nil {
		return err
	}
	fmt.Fprintf(w, "opencode catalog: %s; relaunch `claude-code opencode` to apply\n", msg)
	return nil
}

func listOpencodeMenu(w io.Writer, live bool, provider, format string) error {
	var res configure.ModelResult
	if live {
		var err error
		if res, err = discover("opencode", provider, configure.RecallModels); err != nil {
			return err
		}
	}
	rows := catalog.MenuRows(res.Provider, res.Raw)
	if format == helptext.JSON {
		return helptext.WriteJSON(w, rows)
	}
	reg, err := providers.Load()
	if err != nil {
		return err
	}
	profiles := reg.ProfilesOf(providers.GroupDatabricks)
	listings := servedListings(profiles)
	now := time.Now()
	cells := [][]string{{"ID", "LABEL", "RESPONSES", "SOURCE", "SERVED"}}
	if live {
		cells[0] = append(cells[0], "LIVE", "CHECK")
	}
	for _, r := range rows {
		row := []string{r.ID, r.Label, strconv.FormatBool(r.Responses), r.Source, servedMark(r.ID, listings, now)}
		if live {
			row = append(row, strings.TrimSpace(r.Live+" "+r.Ready), r.Check)
		}
		cells = append(cells, row)
	}
	if len(profiles) > 0 {
		fmt.Fprintf(w, "SERVED: %s; y=yes, n=no, ?=unknown (missing/stale cache)\n", strings.Join(profiles, "/"))
	} else {
		fmt.Fprintln(w, "SERVED: (no Databricks profiles configured)")
	}
	for _, line := range table.Justify(cells, 80, nil) {
		fmt.Fprintln(w, line)
	}
	return nil
}

func servedListings(profiles []string) []endpoints.Served {
	listings := make([]endpoints.Served, len(profiles))
	for i, profile := range profiles {
		listings[i], _ = endpoints.Load(profile)
	}
	return listings
}

func servedMark(id string, listings []endpoints.Served, now time.Time) string {
	if strings.ContainsAny(id, "/:") || len(listings) == 0 {
		return ""
	}
	mark := []byte(strings.Repeat("?", len(listings)))
	for i, listing := range listings {
		if !listing.Fresh(now) {
			continue
		}
		mark[i] = 'n'
		for _, m := range listing.Models {
			if catalog.ID(m.ID) == catalog.ID(id) && m.IsReady() {
				mark[i] = 'y'
				break
			}
		}
	}
	return string(mark)
}

func addOpencodeMenu(w io.Writer, arg string, responses, responsesSet, force bool, provider string) error {
	if err := refuseDropped(arg, provider); err != nil {
		return err
	}
	id, next, err := catalog.MenuAddServed(arg, responses, responsesSet, force,
		func() (*providers.Provider, []providers.ModelInfo, error) {
			res, err := discover("opencode", provider, configure.RecallModels)
			return res.Provider, res.Raw, err
		})
	if err != nil {
		return err
	}
	return writeOpencodeMenu(w, next, "added "+id)
}

// refuseDropped is a usage error when the named profile's discovery dropped arg's id; no profile means no drops.
func refuseDropped(arg, provider string) error {
	p, err := catalog.Profile(context.Background(), "opencode", provider)
	if err != nil || p == nil {
		return nil // an unresolvable profile is MenuAddServed's to report, and --force needs none
	}
	dropped, err := catalog.DroppedIDs(p)
	id, _, _ := strings.Cut(arg, "=")
	if err == nil && dropped[catalog.ID(id)] {
		return fmt.Errorf("%s is dropped on %s; run `claude-code models discover --profile %s --undrop %s` first", id, p.Name, p.Name, id)
	}
	return err
}

func importOpencodeMenu(w io.Writer, file string, apply bool) error {
	next, changes, err := catalog.MenuImportDiff(file)
	if err != nil {
		return err
	}
	for _, c := range changes {
		line := fmt.Sprintf("%s %s  %s", c.Op, c.Model.ID, c.Model.Label)
		if c.Op == "~" {
			line += fmt.Sprintf("  (was %q responses=%v; now responses=%v)", c.Was.Label, c.Was.Responses, c.Model.Responses)
		}
		fmt.Fprintln(w, line)
	}
	if len(changes) == 0 {
		fmt.Fprintln(w, "opencode catalog: no change")
		return nil
	}
	if !apply {
		fmt.Fprintf(w, "opencode catalog: dry run, %d change(s); pass --apply to write\n", len(changes))
		return nil
	}
	return writeOpencodeMenu(w, next, fmt.Sprintf("imported %d model(s)", len(next)))
}

// printSyncPlan writes the sync summary, the planned changes and the verify hint.
func printSyncPlan(w io.Writer, pl catalog.SyncPlan, profile string, verify bool) {
	for _, line := range catalog.SyncSummaryLines(pl.Snapshot, verify) {
		fmt.Fprintln(w, line)
	}
	fmt.Fprintf(w, "opencode catalog sync: %d listed, %d eligible, %d additions, %d failed additions skipped, %d retained, %d total\n",
		len(pl.Snapshot.Models), len(pl.IDs), len(pl.Changes), pl.Skipped, len(pl.Menu), len(pl.Next))
	for _, c := range pl.Changes {
		fmt.Fprintf(w, "%s %s  %s  responses=%v\n", c.Op, c.Model.ID, c.Model.Label, c.Model.Responses)
	}
	if len(pl.Dropped) > 0 {
		fmt.Fprintf(w, "skipped as dropped: %s\n", strings.Join(pl.Dropped, ", "))
	}
	fmt.Fprintln(w, "Shared menu: OpenCode uses all entries; Codex needs Responses + bundled metadata.")
	fmt.Fprintln(w, "Discovery is not inference proof; use --verify or the existing check command:")
	fmt.Fprintf(w, "  claude-code opencode catalog check --all --profile %s\n", profile)
}

func syncOpencodeMenu(w io.Writer, profile string, refresh bool, opts catalog.SyncOptions) error {
	res, err := discover("opencode", profile, syncMode(refresh))
	if err != nil {
		return err
	}
	pl, err := catalog.MenuSync(res.Provider, *res.Snapshot, opts)
	if err != nil {
		return err
	}
	printSyncPlan(w, pl, profile, opts.Verify)
	if ok, err := sealSync(w, "opencode", "no discovery/menu writes; pass --apply to write", opts.Apply, pl.Seal); !ok {
		return err
	}
	if len(pl.Changes) == 0 {
		fmt.Fprintln(w, "opencode catalog: no menu change")
		return nil
	}
	if err := writeOpencodeMenu(w, pl.Next, fmt.Sprintf("synced %d addition(s); relaunch Codex too if used", len(pl.Changes))); err != nil {
		return fmt.Errorf("cannot persist the shared model menu (check vault access): %w", err)
	}
	return nil
}

func opencodeMenuPage(verb string) helptext.Page {
	usage := map[string][2]string{
		"list": {"list [--live] [--profile P] [--format F]",
			"Show the menu opencode offers: id, label, Responses, source."},
		"add": {"add <id>[=Label] [flags]",
			"Add or update an entry; refuses ids the workspace does not serve."},
		"remove": {"remove <id>", "Drop an entry from the menu."},
		"import": {"import <file> [--apply]",
			"Replace the menu from an opencode.json or `id[,Label][,responses]` lines; dry run unless --apply."},
		"reset": {"reset", "Delete the vault menu and fall back to the built-in one."},
		"check": {"check [--all | <id>...] [flags]",
			"Probe endpoints with one tiny request: status, latency, tool calls."},
		"sync": {"sync --profile P [flags]",
			"Preview serving models from authenticated cache or discovery; --apply writes."},
	}[verb]
	return helptext.Page{Usage: "claude-code opencode catalog " + usage[0], About: usage[1]}
}

// opencodeSyncArgs validates `opencode catalog sync`'s arguments.
func opencodeSyncArgs(pos []string, apply, dryRun bool, provider string) error {
	if len(pos) != 0 {
		return errors.New("takes no positional arguments")
	}
	if apply && dryRun {
		return errors.New("--apply and --dry-run are mutually exclusive")
	}
	if strings.TrimSpace(provider) == "" {
		return errors.New("--profile is required")
	}
	return nil
}

// opencodeOpts are the flag values of one `opencode catalog` verb.
type opencodeOpts struct {
	verb                                                   string
	live, force, apply, responses, dryRun, refresh, verify bool
	all                                                    bool
	provider                                               string
	timeout                                                time.Duration
	format                                                 *string
	fs                                                     *flag.FlagSet
}

func (m *opencodeOpts) fail(f string, a ...any) int {
	return helptext.Fail("opencode catalog "+m.verb+": "+f, a...)
}

func (m *opencodeOpts) done(err error) int {
	if err != nil {
		return m.fail("%v", err)
	}
	return 0
}

// newOpencodeOpts binds the flags verb takes on a new FlagSet: the shared ones first, then its own.
func newOpencodeOpts(verb string) *opencodeOpts {
	fs := helptext.NewFlagSet("opencode catalog "+verb, opencodeMenuPage(verb))
	m := &opencodeOpts{verb: verb, timeout: 30 * time.Second, format: new(string), fs: fs}
	if verb == "list" || verb == "check" {
		m.format = helptext.FormatFlag(fs)
	}
	if verb == "list" || verb == "check" || verb == "add" {
		fs.StringVar(&m.provider, "profile", "", "workspace profile (default: opencode's record profile)")
	}
	m.bindVerb()
	return m
}

func (m *opencodeOpts) bindVerb() {
	fs := m.fs
	switch m.verb {
	case "list":
		fs.BoolVar(&m.live, "live", false, "mark each entry served or missing on the workspace")
	case "check":
		fs.BoolVar(&m.all, "all", false, "probe every chat endpoint, not just the menu")
		fs.DurationVar(&m.timeout, "timeout", m.timeout, "per-request timeout")
	case "add":
		fs.BoolVar(&m.responses, "responses", false, "serve through the Responses API")
		fs.BoolVar(&m.force, "force", false, "skip the workspace check")
	case "import":
		fs.BoolVar(&m.apply, "apply", false, "write the change (default: print the diff)")
	case "sync":
		fs.StringVar(&m.provider, "profile", "", "Databricks serving profile (required)")
		fs.BoolVar(&m.apply, "apply", false, "seal discovery and persist menu additions")
		fs.BoolVar(&m.dryRun, "dry-run", false, "preview additions without writing (default)")
		fs.BoolVar(&m.refresh, "refresh", false, "rediscover instead of using cached models")
		fs.BoolVar(&m.verify, "verify", false, "probe eligible models; exclude failed additions")
	}
}

// runOpencodeMenu is `claude-code opencode catalog list|add|remove|import|reset|check|sync`.
func runOpencodeMenu(args []string) int {
	verb, rest := args[0], args[1:]
	m := newOpencodeOpts(verb)
	pos, err := helptext.ParseArgs(m.fs, rest)
	if err != nil {
		return helptext.ExitCode(err)
	}
	return m.run(pos)
}

func (m *opencodeOpts) run(pos []string) int {
	switch m.verb {
	case "sync":
		return m.sync(pos)
	case "list":
		if len(pos) > 0 {
			return helptext.FailUsage("opencode catalog list: unexpected argument %q", pos[0])
		}
		return m.done(listOpencodeMenu(os.Stdout, m.live, m.provider, *m.format))
	case "check":
		return m.check(pos)
	case "add":
		return m.add(pos)
	case "remove":
		return m.remove(pos)
	case "import":
		if len(pos) != 1 {
			return m.fail("usage: claude-code opencode catalog import <file> [--apply]")
		}
		return m.done(importOpencodeMenu(os.Stdout, pos[0], m.apply))
	}
	if len(pos) != 0 {
		return m.fail("takes no arguments")
	}
	return m.done(writeOpencodeMenu(os.Stdout, nil, "reset to the built-in menu"))
}

func (m *opencodeOpts) sync(pos []string) int {
	if err := opencodeSyncArgs(pos, m.apply, m.dryRun, m.provider); err != nil {
		return m.done(err)
	}
	return m.done(syncOpencodeMenu(os.Stdout, m.provider, m.refresh, catalog.SyncOptions{Apply: m.apply, Verify: m.verify}))
}

func (m *opencodeOpts) check(pos []string) int {
	if m.all && len(pos) > 0 {
		return m.fail("--all and explicit ids are exclusive")
	}
	return m.done(runCheck("opencode", m.provider, *m.format,
		func(res configure.ModelResult) ([]serving.CheckResult, error, error) {
			return catalog.MenuCheck(res.Provider, res.Raw, pos, m.all, m.timeout)
		}))
}

func (m *opencodeOpts) add(pos []string) int {
	if len(pos) != 1 {
		return m.fail("usage: claude-code opencode catalog add <id>[=Label]")
	}
	set := false
	m.fs.Visit(func(f *flag.Flag) { set = set || f.Name == "responses" })
	return m.done(addOpencodeMenu(os.Stdout, pos[0], m.responses, set, m.force, m.provider))
}

func (m *opencodeOpts) remove(pos []string) int {
	if len(pos) != 1 {
		return m.fail("usage: claude-code opencode catalog remove <id>")
	}
	next, ok := catalog.MenuRemove(providers.OpencodeMenu(), pos[0])
	if !ok {
		return m.fail("%s is not in the menu", catalog.ID(pos[0]))
	}
	return m.done(writeOpencodeMenu(os.Stdout, next, "removed "+catalog.ID(pos[0])))
}
