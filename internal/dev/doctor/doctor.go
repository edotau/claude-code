package doctor

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/cli/ui/table"
	"github.com/edotau/claude-code/internal/dev/preflight"
	"github.com/edotau/claude-code/internal/driver/claude"
	"github.com/edotau/claude-code/internal/platform/audit"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentconfig/project"
)

// doctorChecks is a test seam over the probing runChecks plus the soft, config-only MCP row.
var doctorChecks = func(ctx context.Context) ([]check, bool) {
	checks, ok := runChecks(ctx)
	mcpOK, detail := summary(mcpOptions(false))
	return append(checks, check{Name: "mcp", OK: mcpOK, Detail: detail}), ok
}

// proxyCheck is a test seam over proxyStatus for `doctor proxy`.
var proxyCheck = proxyStatus

// doctorOpts holds the flags of whichever verb ran; a verb registers only the ones it reads.
type doctorOpts struct {
	format             *string
	verb               string
	refresh, fix, list bool
	allBuilds          bool
	days, since        int
	rev, agent         string
}

// doctorVerb is one `doctor <name>` sub-verb: its help, its flag registration and its runner.
type doctorVerb struct {
	about, usage string
	maxArgs      int // positional arguments allowed; -1 = any
	flags        func(fs *flag.FlagSet, o *doctorOpts)
	run          func(ctx context.Context, o *doctorOpts, args []string) int
}

var daysFlag = func(usage string) func(fs *flag.FlagSet, o *doctorOpts) {
	return func(fs *flag.FlagSet, o *doctorOpts) { fs.IntVar(&o.days, "days", 7, usage) }
}

func allBuildsFlag(fs *flag.FlagSet, o *doctorOpts) {
	fs.BoolVar(&o.allBuilds, "all-builds", false, "hook rows from every build, not only the current one")
}

func formatOnly(fs *flag.FlagSet, o *doctorOpts) { o.format = helptext.FormatFlag(fs) }

func historyFlags(fs *flag.FlagSet, o *doctorOpts) {
	fs.IntVar(&o.since, "since", 0, "only the last N commits (0 = all)")
	fs.StringVar(&o.rev, "range", "", "only this revision range, e.g. @{u}..HEAD")
}

// doctorVerbs is the sub-verb table; the key "" is the bare health check.
var doctorVerbs = map[string]doctorVerb{
	"": {maxArgs: 0, flags: func(fs *flag.FlagSet, o *doctorOpts) {
		formatOnly(fs, o)
		fs.BoolVar(&o.refresh, "refresh", false, "re-list pinned Databricks models into the cache first")
		allBuildsFlag(fs, o)
	}, run: func(ctx context.Context, o *doctorOpts, _ []string) int {
		ctx = withAllBuilds(ctx, o.allBuilds)
		if o.refresh {
			refreshServed(ctx)
		}
		checks, ok := doctorChecks(ctx)
		return printChecks(o, checks, ok)
	}},
	"agent": {about: "one agent's binary, login, route and projection rows",
		usage: "<name>", maxArgs: 1, flags: formatOnly, run: runAgent},
	"probe": {about: "dispatch read-only review probes; --agent selects one or all", maxArgs: 0,
		flags: func(fs *flag.FlagSet, o *doctorOpts) {
			formatOnly(fs, o)
			fs.StringVar(&o.agent, "agent", "", "one agent, or all: "+strings.Join(agent.RosterNames(), "|"))
		}, run: func(ctx context.Context, o *doctorOpts, _ []string) int { return runProbe(ctx, o) }},
	"prompts": {about: "audit the CLAUDE.md, rules, skills and agents prompts", maxArgs: 0,
		flags: func(fs *flag.FlagSet, o *doctorOpts) {
			formatOnly(fs, o)
			fs.BoolVar(&o.list, "list", false, "list every embedded prompt text")
		}, run: func(_ context.Context, o *doctorOpts, _ []string) int { return runPrompts(o) }},
	"hooks": {about: "hook telemetry, context bytes and suggestions", maxArgs: 0,
		flags: func(fs *flag.FlagSet, o *doctorOpts) {
			formatOnly(fs, o)
			daysFlag("last N days")(fs, o)
			allBuildsFlag(fs, o)
		}, run: func(_ context.Context, o *doctorOpts, _ []string) int { return runHooks(o) }},
	"mcp": {about: "MCP server health, scope drift and inline secrets",
		maxArgs: 0, flags: formatOnly,
		run: func(_ context.Context, o *doctorOpts, _ []string) int {
			return doctorMCP(os.Stdout, mcpOptions(*o.format == helptext.JSON))
		}},
	"proxy": {about: "run only the proxy check; exit 1 when it fails", maxArgs: 0, flags: formatOnly, run: runProxy},
	"audit": {about: "the typed action log (switches, pins, keys, blocks)",
		maxArgs: 0, flags: func(fs *flag.FlagSet, o *doctorOpts) {
			formatOnly(fs, o)
			daysFlag("last N days (at least 1)")(fs, o)
		}, run: func(_ context.Context, o *doctorOpts, _ []string) int { return audit.Report(o.days, *o.format) }},
	"scan": {about: "inline secrets in paths, else configs and vault",
		usage: "[path...]", maxArgs: -1, run: runAuditVerb},
	"git": {about: "committed secrets in this repo's git history",
		maxArgs: 0, flags: historyFlags, run: runAuditVerb},
	"secrets": {about: "scan, git, vault and transcript checks; worst exit wins", usage: "[path...]", maxArgs: -1,
		flags: func(fs *flag.FlagSet, o *doctorOpts) {
			formatOnly(fs, o)
			historyFlags(fs, o)
			daysFlag("transcripts: last N days (0 = all)")(fs, o)
			fs.BoolVar(&o.fix, "fix", false, "mask idle transcript files in place")
		}, run: runAuditVerb},
}

var doctorPage = helptext.Page{
	Usage: "claude-code doctor [<verb>] [flags]",
	About: "Check binaries, providers, credentials and the proxy; exits 1 when a hard check fails " +
		"(claude binary, provider registry, session credential), soft rows only report. " +
		"Without a verb, writes only caches: the version cache, --refresh's model cache and the credential probe's " +
		"refreshed token slots. `doctor <verb> -h` lists that verb's flags.",
	Commands: doctorCommands(),
}

func doctorCommands() [][2]string {
	var rows [][2]string
	for name, v := range doctorVerbs {
		if name != "" {
			rows = append(rows, [2]string{name, v.about})
		}
	}
	slices.SortFunc(rows, func(a, b [2]string) int { return cmp.Compare(a[0], b[0]) })
	return rows
}

// doctorFlags builds verb's FlagSet and options; "" is the bare health check.
func doctorFlags(verb string) (*flag.FlagSet, *doctorOpts) {
	v := doctorVerbs[verb]
	page := doctorPage
	name := "doctor"
	if verb != "" {
		name = "doctor " + verb
		page = helptext.Page{Usage: strings.TrimSpace("claude-code doctor " + verb + " [flags] " + v.usage), About: v.about}
	}
	fs := helptext.NewFlagSet(name, page)
	o := &doctorOpts{format: new(string), verb: verb}
	if v.flags != nil {
		v.flags(fs, o)
	}
	return fs, o
}

// Run is the `doctor` verb: a leading verb word picks a sub-verb, else the bare health check runs.
func Run(args []string) int {
	verb := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		verb, args = args[0], args[1:]
		if _, ok := doctorVerbs[verb]; !ok || verb == "" {
			helptext.Fail("doctor: unknown subcommand %q", verb)
			doctorPage.Fprint(os.Stderr)
			return 2
		}
	}
	fs, o := doctorFlags(verb)
	rest, err := helptext.ParseArgs(fs, args)
	if err != nil {
		if name := retiredModeFlag(verb, args); name != "" {
			return helptext.FailUsage("doctor: --%s is now the verb `doctor %s`", name, name)
		}
		return helptext.ExitCode(err)
	}
	v := doctorVerbs[verb]
	if v.maxArgs >= 0 && len(rest) > v.maxArgs {
		return helptext.FailUsage("doctor %s: unexpected arguments %v", verb, rest[v.maxArgs:])
	}
	return v.run(context.Background(), o, rest)
}

// retiredModeFlag is the verb name when the bare check was given a retired mode flag such as --secrets, else "".
func retiredModeFlag(verb string, args []string) string {
	if verb != "" || len(args) == 0 || !strings.HasPrefix(args[0], "-") {
		return ""
	}
	name, _, _ := strings.Cut(strings.TrimLeft(args[0], "-"), "=")
	if _, ok := doctorVerbs[name]; !ok || name == "" {
		return ""
	}
	return name
}

func runProxy(ctx context.Context, o *doctorOpts, _ []string) int {
	detail, bad := proxyCheck(ctx)
	rows := append([]check{{Name: "proxy", OK: !bad, Detail: detail}}, proxyListenerChecks(ctx)...)
	return printChecks(o, rows, !bad)
}

// printChecks renders checks as JSON or text and returns the exit code: 1 when !ok.
func printChecks(o *doctorOpts, checks []check, ok bool) int {
	if *o.format == helptext.JSON {
		if code := helptext.WriteJSONOrFail("doctor", struct {
			OK     bool    `json:"ok"`
			Checks []check `json:"checks"`
		}{ok, checks}); code != 0 {
			return code
		}
	} else {
		printCheckLines(os.Stdout, clipAgentRows(o, checks))
	}
	if !ok {
		return 1
	}
	return 0
}

func runPrompts(o *doctorOpts) int {
	if o.list {
		return listPrompts(o)
	}
	checks := promptPath(paths.ConfigDir())
	ok := true
	for _, c := range checks {
		ok = ok && (c.OK || !c.Hard)
	}
	use := usageReport(filepath.Join(paths.ConfigDir(), "projects"), time.Now(), usageBudget)
	if *o.format == helptext.JSON {
		checks = append(checks, check{Name: "H8 utilization", OK: true, Detail: strings.Join(use, "\n")})
		return printChecks(o, checks, ok)
	}
	code := printChecks(o, checks, ok)
	fmt.Fprintln(os.Stdout, strings.Join(use, "\n"))
	return code
}

// listPrompts prints one row per embedded text: path, family, accessor, template fields, bytes.
func listPrompts(o *doctorOpts) int {
	rows := assets.Inventory()
	if *o.format == helptext.JSON {
		return helptext.WriteJSONOrFail("doctor", rows)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\n", r.Path, r.Family, strings.Join(r.Accessors, ","), cmp.Or(strings.Join(r.Fields, ","), "-"), r.Size)
	}
	if err := tw.Flush(); err != nil {
		return helptext.Fail("doctor: %v", err)
	}
	return 0
}

// mcpOptions points the MCP scan at the user, project and settings scopes; every path is read-only.
func mcpOptions(asJSON bool) options {
	home, _ := os.UserHomeDir()
	bin, _ := claude.ClaudeBinary() // "" on error: the scan fails OPEN on a missing claude binary
	cwd, _ := os.Getwd()
	return options{
		UserPath:     paths.ClaudeJSON(),
		ProjectFiles: []string{filepath.Join(cwd, ".mcp.json")},
		SettingsFiles: []string{
			filepath.Join(paths.ConfigDir(), "settings.json"),
			filepath.Join(paths.ConfigDir(), "settings.local.json"),
		},
		Claude: bin,
		Home:   home,
		JSON:   asJSON,
	}
}

// runAuditVerb is `doctor scan|git|secrets`; secrets runs all audits and alone takes --format json.
func runAuditVerb(_ context.Context, o *doctorOpts, targets []string) int {
	all := o.verb == "secrets"
	if all && o.days < 0 {
		return helptext.FailUsage("doctor secrets: --days must be nonnegative (0 = all)")
	}
	asJSON := all && *o.format == helptext.JSON
	out := io.Writer(os.Stdout)
	if asJSON {
		out = os.Stderr // stdout carries only the document
	}
	rc, doc := 0, secretsJSON{Audits: map[string]int{}}
	if !o.fix || len(targets) == 0 {
		rc = runAuditSet(out, auditOpts{Scan: o.verb == "scan" || all, Git: o.verb == "git" || all, Vault: all,
			Targets: targets, Rev: o.rev, Since: o.since}, asJSON, doc.Audits)
	}
	if !all {
		return rc
	}
	trc, tdoc := transcriptAudit(out, o.fix, targets, o.days)
	return secretsExit(max(rc, trc), asJSON, doc, tdoc)
}

// secretsExit writes the JSON document when asJSON and returns the worst of rc and the write's exit.
func secretsExit(rc int, asJSON bool, doc secretsJSON, t transcriptsJSON) int {
	if !asJSON {
		return rc
	}
	doc.Transcripts, doc.OK = t, rc == 0
	return max(rc, helptext.WriteJSONOrFail("doctor secrets", doc))
}

// runAuditSet runs a's audits as one text report; for JSON it runs each alone and records its exit in codes.
func runAuditSet(w io.Writer, a auditOpts, asJSON bool, codes map[string]int) int {
	if !asJSON {
		return runAudits(w, a)
	}
	rc := 0
	for _, one := range []struct {
		name string
		opts auditOpts
	}{{"scan", auditOpts{Scan: a.Scan, Targets: a.Targets}}, {"git", auditOpts{Git: a.Git, Rev: a.Rev, Since: a.Since}},
		{"vault", auditOpts{Vault: a.Vault}}} {
		if one.opts.Scan || one.opts.Git || one.opts.Vault {
			codes[one.name] = runAudits(w, one.opts)
			rc = max(rc, codes[one.name])
		}
	}
	return rc
}

// refreshServed re-lists every pinned Databricks profile's endpoints into the served-models cache.
func refreshServed(ctx context.Context) {
	for _, err := range preflight.RefreshPinned(ctx) {
		fmt.Fprintf(os.Stderr, "doctor --refresh: %v\n", err)
	}
}

// SpecNode is the `doctor` completion spec: the bare check's flags plus one node per sub-verb.
func SpecNode() *helptext.Node {
	values := map[string]func() []string{"agent": agent.RosterNames}
	node := &helptext.Node{Sub: map[string]*helptext.Node{}}
	for name := range doctorVerbs {
		fs, _ := doctorFlags(name)
		n := &helptext.Node{Flags: helptext.FlagsOf(fs, values)}
		if name == "agent" {
			n.Args = []func() []string{agent.RosterNames}
		}
		if name == "" {
			node.Flags = n.Flags
			continue
		}
		node.Sub[name] = n
	}
	return node
}

// runAgent is `doctor agent <name>`: that agent's rows; exit 1 when a hard row (binary, login) fails.
func runAgent(ctx context.Context, o *doctorOpts, args []string) int {
	if len(args) == 0 {
		return helptext.FailUsage("doctor agent: name required (%s)", strings.Join(agent.RosterNames(), "|"))
	}
	o.agent = args[0]
	s, ok := agent.LookupSchema(o.agent)
	if !ok {
		return helptext.FailUsage("doctor: unknown agent %q (%s)", o.agent, strings.Join(agent.RosterNames(), "|"))
	}
	rows := agentRows(ctx, s)
	pass := true
	for _, r := range rows {
		pass = pass && (r.OK || !r.Hard)
	}
	return printChecks(o, rows, pass)
}

// agentRows are s's binary, login, route and projection rows; claude's are the same four names.
func agentRows(ctx context.Context, s agent.Schema) []check {
	if !s.External() {
		return claudeRows(ctx, s)
	}
	rows := []check{{Name: s.Name + " binary", Hard: true}, {Name: s.Name + " login", Hard: true}}
	p, err := paths.AgentBin(s.Name)
	rows[0].OK, rows[0].Detail = err == nil, orErr(p, err)
	rows[1].OK, rows[1].Detail = s.LoginPresent(), s.Name+" login present"
	if !rows[1].OK {
		rows[1].Detail = "no " + s.Name + " login found (claude-code vault set / agent's own login)"
	}
	return append(rows, routeRow(ctx, s), projectionRow(s))
}

func claudeRows(ctx context.Context, s agent.Schema) []check {
	bin, err := claude.ClaudeBinary()
	rows := []check{{Name: "claude binary", OK: err == nil, Hard: true, Detail: orErr(bin, err)}}
	login := check{Name: "claude login", OK: true, Detail: "not used by claude"}
	if reg, sel, serr, ok := agent.LoadSelection(); ok && serr == nil {
		if cr := providerCredentialChecks(ctx, reg, sel, serr, []string{sel.Provider.Name}); len(cr) == 1 {
			login = check{Name: "claude login", OK: cr[0].OK, Hard: cr[0].Hard, Detail: cr[0].Detail}
		}
	}
	route := check{Name: "claude route", OK: true, Detail: "not used by claude"}
	if _, ok := s.Eng().RouteDetail(ctx); ok {
		route = routeRow(ctx, s)
	}
	return append(rows, login, route, check{Name: "claude projection", OK: true, Detail: "not used by claude"})
}

// routeRow is s's route detail; soft, and "warn" when copilot is off its pinned route.
func routeRow(ctx context.Context, s agent.Schema) check {
	detail, ok := s.Eng().RouteDetail(ctx)
	switch {
	case !ok:
		return check{Name: s.Name + " route", Detail: "warn no route check for " + s.Name}
	case s.RouteWarn(ctx):
		return check{Name: s.Name + " route", Detail: "warn " + detail}
	}
	return check{Name: s.Name + " route", OK: true, Detail: detail}
}

// projectionRow says whether state/projections/<agent>/agents has any rendered agents; soft.
func projectionRow(s agent.Schema) check {
	dir := project.Dir(paths.ConfigDir(), s.Name)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return check{Name: s.Name + " projection", Detail: "warn no rendered agents at " + dir + " (claude-code agents sync)"}
	}
	return check{Name: s.Name + " projection", OK: true, Detail: fmt.Sprintf("%d agent(s) at %s", len(entries), dir)}
}

// clipAgentRows cuts each --agent row's middle to 80 cells, keeping its trailing (claude-code …) repair.
func clipAgentRows(o *doctorOpts, checks []check) []check {
	if o.agent == "" {
		return checks
	}
	out := slices.Clone(checks)
	for i, c := range out {
		budget := 80 - textutil.DisplayWidth("✗ "+c.Name+": ")
		head, tail := c.Detail, ""
		if j := strings.LastIndex(c.Detail, " (claude-code "); j > 0 && strings.HasSuffix(c.Detail, ")") {
			head, tail = c.Detail[:j], c.Detail[j:]
		}
		out[i].Detail = table.TruncateMiddle(head, max(budget-textutil.DisplayWidth(tail), 12)) + tail
	}
	return out
}
