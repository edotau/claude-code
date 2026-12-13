package agents

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/edotau/claude-code/internal/ops/migrate"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/verb"
)

func copyUsageLine(verbName string) string {
	return "claude-code " + verbName + " [<from>:<to> | --to-desktop | --discover | --from A[,B|all] --to C[,D|all]]" +
		" [--kind mcp,skills,commands,agents,rules,config] [--scope user|workspace|both]" +
		" [--conflict skip|prefix|replace] [--plugin-name N] [--link] [--flatten-rules] [--bridge-sse] [--apply]" +
		" | --rollback RUN  [--format text|json]"
}

// migrateReport is the verb's one JSON shape; exactly one of the four parts is set per mode.
type migrateReport struct {
	Schema     int                  `json:"schema"`
	Inventory  *migrate.Inventory   `json:"inventory,omitempty"`
	Plan       *migrate.PlanResult  `json:"plan,omitempty"`
	Applied    *migrate.ApplyResult `json:"applied,omitempty"`
	RolledBack string               `json:"rolled_back,omitempty"`
}

type migrateFlags struct {
	discover, apply, link, flatten, bridge, toDesktop *bool
	from, to, kind, scope, conflict, plugin, rollback *string
	format                                            *string
}

func bindMigrateFlags(fs *flag.FlagSet) migrateFlags {
	return migrateFlags{
		discover:  fs.Bool("discover", false, "list what each installed agent holds, change nothing"),
		apply:     fs.Bool("apply", false, "write the plan (default prints it and changes nothing)"),
		link:      fs.Bool("link", false, "symlink skills into ~/.agents/skills instead of copying"),
		flatten:   fs.Bool("flatten-rules", false, "inline always-on rules for targets without a rules directory"),
		bridge:    fs.Bool("bridge-sse", false, "wrap legacy SSE servers with mcp-remote for targets without SSE"),
		toDesktop: fs.Bool("to-desktop", false, "copy settings (MCP by default) from claude to Claude Desktop"),
		from:      fs.String("from", "", "source agents, comma separated, or all"),
		to:        fs.String("to", "", "target agents, comma separated, or all"),
		kind:      fs.String("kind", "", "setting kinds (default mcp,skills,commands,agents,rules; config is opt-in)"),
		scope:     fs.String("scope", "user", "setting locations (user|workspace|both)"),
		conflict:  fs.String("conflict", "skip", "an existing target entry (skip|prefix|replace)"),
		plugin:    fs.String("plugin-name", "", "Antigravity plugin folder (default migrated-settings)"),
		rollback:  fs.String("rollback", "", "undo an applied run by its id"),
		format:    fs.String("format", "text", "output format (text|json)"),
	}
}

// resolveCopyEndpoints turns positional <from>:<to> or --to-desktop into source/target vendor lists.
func resolveCopyEndpoints(f migrateFlags, pos []string) (string, string, error) {
	if len(pos) > 1 {
		return "", "", fmt.Errorf("unexpected positional arguments %q (want one <from>:<to> such as claude:desktop)", strings.Join(pos, " "))
	}
	if len(pos) == 1 {
		lhs, rhs, ok := strings.Cut(pos[0], ":")
		lhs, rhs = strings.TrimSpace(lhs), strings.TrimSpace(rhs)
		if !ok || lhs == "" || rhs == "" {
			return "", "", fmt.Errorf("invalid target %q (want <from>:<to> such as claude:desktop)", pos[0])
		}
		if *f.from != "" || *f.to != "" || *f.toDesktop {
			return "", "", fmt.Errorf("do not mix %q with --from, --to, or --to-desktop", pos[0])
		}
		return lhs, rhs, nil
	}
	if *f.toDesktop {
		if *f.to != "" {
			return "", "", fmt.Errorf("do not mix --to-desktop with --to")
		}
		src := strings.TrimSpace(*f.from)
		if src == "" {
			src = string(migrate.VendorClaude)
		}
		return src, "desktop", nil
	}
	return *f.from, *f.to, nil
}

// options validates the flag values at the boundary; every refusal names the accepted words.
func (f migrateFlags) options(pos []string) (migrate.Options, error) {
	opts := migrate.Options{
		Scope: migrate.Scope(*f.scope), Conflict: migrate.ConflictPolicy(*f.conflict), PluginName: *f.plugin,
		LinkSkills: *f.link, FlattenRules: *f.flatten, BridgeSSE: *f.bridge,
	}
	if !slices.Contains([]migrate.Scope{migrate.ScopeUser, migrate.ScopeWorkspace, migrate.ScopeBoth}, opts.Scope) {
		return opts, fmt.Errorf("invalid --scope %q (want user|workspace|both)", *f.scope)
	}
	if !slices.Contains([]migrate.ConflictPolicy{migrate.ConflictSkip, migrate.ConflictPrefix, migrate.ConflictReplace}, opts.Conflict) {
		return opts, fmt.Errorf("invalid --conflict %q (want skip|prefix|replace)", *f.conflict)
	}
	if opts.PluginName != "" && opts.PluginName != filepath.Base(opts.PluginName) {
		return opts, fmt.Errorf("invalid --plugin-name %q (want one folder name)", opts.PluginName)
	}
	known := append(migrate.DefaultKinds(), migrate.KindConfig)
	for _, k := range verb.SplitCSV(*f.kind) {
		if !slices.Contains(known, migrate.Kind(k)) {
			return opts, fmt.Errorf("invalid --kind %q (want mcp|skills|commands|agents|rules|config)", k)
		}
		opts.Kinds = append(opts.Kinds, migrate.Kind(k))
	}
	fromRaw, toRaw, err := resolveCopyEndpoints(f, pos)
	if err != nil {
		return opts, err
	}
	if opts.From, err = migrateVendors("--from", fromRaw); err != nil {
		return opts, err
	}
	if opts.To, err = migrateVendors("--to", toRaw); err != nil {
		return opts, err
	}
	if len(opts.Kinds) == 0 && slices.Equal(opts.To, []migrate.Vendor{migrate.VendorClaudeDesktop}) {
		opts.Kinds = []migrate.Kind{migrate.KindMCP}
	}
	return opts, nil
}

func migrateVendors(flagName, raw string) ([]migrate.Vendor, error) {
	if strings.TrimSpace(raw) == "all" {
		return migrate.AllVendors(), nil
	}
	var out []migrate.Vendor
	for _, name := range verb.SplitCSV(raw) {
		v, ok := migrate.ParseVendor(name)
		if !ok {
			return nil, fmt.Errorf("invalid %s %q (want all, desktop, or one of %s)", flagName, name, vendorNames())
		}
		out = append(out, v)
	}
	return out, nil
}

func vendorNames() string {
	names := make([]string, 0, len(migrate.AllVendors()))
	for _, v := range migrate.AllVendors() {
		names = append(names, string(v))
	}
	return strings.Join(names, "|")
}

// RunCopy handles `claude-code agents copy` (and its quiet `migrate` alias).
func RunCopy(ctx context.Context, args []string, streams verb.IO) int {
	return RunCopyUnder("agents copy")(ctx, args, streams)
}

// RunCopyUnder returns a verb handler for copying portable agent settings under verbName.
func RunCopyUnder(verbName string) verb.Handler {
	return func(ctx context.Context, args []string, streams verb.IO) int {
		return runCopy(ctx, verbName, args, streams)
	}
}

// runCopy lists, plans, applies or rolls back a settings copy between agents; a plan writes nothing.
func runCopy(_ context.Context, verbName string, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet(verbName, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := bindMigrateFlags(fs)
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(copyUsageLine(verbName)))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, verbName, nil, *f.format); code != -1 {
		return code
	}
	backups := filepath.Join(paths.StateDir(), "backups", "migrate")
	if *f.rollback != "" {
		if len(pos) > 0 {
			fmt.Fprintf(streams.Err, "claude-code %s: unexpected arguments with --rollback\n", verbName)
			return verb.ExitUsage
		}
		return migrateRollback(streams, verbName, backups, *f.rollback, *f.format)
	}
	opts, err := f.options(pos)
	if err == nil && *f.discover && len(pos) > 0 {
		err = fmt.Errorf("do not pass positional target with --discover")
	}
	if err == nil && !*f.discover && (len(opts.From) == 0 || len(opts.To) == 0) {
		err = fmt.Errorf("give <from>:<to> (e.g. claude:desktop), --to-desktop, --discover, --rollback RUN, or both --from and --to")
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code %s: %v\n", verbName, err)
		return verb.ExitUsage
	}
	return execCopy(verbName, backups, f, opts, streams)
}

func execCopy(verbName, backups string, f migrateFlags, opts migrate.Options, streams verb.IO) int {
	cwd, err := os.Getwd()
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	env := migrate.DefaultEnv(paths.RepoRootOrDir(cwd))
	if *f.discover {
		inv, err := migrate.Discover(env, opts)
		if err != nil {
			return verb.FailRuntime(streams, verbName, err)
		}
		return migrateEmit(streams, verbName, *f.format, migrateReport{Inventory: &inv})
	}
	plan, err := migrate.Plan(env, opts)
	if err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	report := migrateReport{Plan: &plan}
	if *f.apply {
		applied, err := migrate.Apply(plan, backups)
		if err != nil {
			return verb.FailRuntime(streams, verbName, err)
		}
		report.Applied = &applied
	}
	return migrateEmit(streams, verbName, *f.format, report)
}

func migrateRollback(streams verb.IO, verbName, backups, run, format string) int {
	if run != filepath.Base(run) {
		fmt.Fprintf(streams.Err, "claude-code %s: invalid --rollback %q (want a run id)\n", verbName, run)
		return verb.ExitUsage
	}
	if err := migrate.Rollback(filepath.Join(backups, run)); err != nil {
		return verb.FailRuntime(streams, verbName, err)
	}
	return migrateEmit(streams, verbName, format, migrateReport{RolledBack: run})
}

func migrateEmit(streams verb.IO, verbName, format string, report migrateReport) int {
	report.Schema = 1
	if format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	switch {
	case report.RolledBack != "":
		fmt.Fprintf(streams.Out, "rolled back run %s\n", report.RolledBack)
	case report.Inventory != nil:
		formatMigrateInventory(streams.Out, *report.Inventory)
	default:
		formatMigratePlan(streams.Out, verbName, *report.Plan, report.Applied)
	}
	return verb.ExitOK
}

func formatMigrateInventory(w io.Writer, inv migrate.Inventory) {
	if len(inv.Vendors) == 0 {
		fmt.Fprintln(w, "no agent settings found")
		return
	}
	for _, v := range inv.Vendors {
		fmt.Fprintf(w, "%s  %s\n", v.Vendor, v.Root)
		rows := []struct {
			kind  string
			names []string
		}{{"mcp", v.MCPServers}, {"skills", v.Skills}, {"commands", v.Commands}, {"agents", v.Subagents}, {"rules", v.Rules}}
		for _, r := range rows {
			if len(r.names) > 0 {
				fmt.Fprintf(w, "  %-8s %3d  %s\n", r.kind, len(r.names), strings.Join(r.names, ", "))
			}
		}
	}
}

// formatMigratePlan prints paths, names and counts only; file content never reaches the output.
func formatMigratePlan(w io.Writer, verbName string, plan migrate.PlanResult, applied *migrate.ApplyResult) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ACTION\tAGENT\tKIND\tBYTES\tPATH\tNOTE")
	for _, op := range plan.Ops {
		note := op.Summary
		if op.Existed {
			note += " (replaces existing)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%s\n", op.Action, op.Vendor, op.Kind, op.Bytes, op.Path, note)
	}
	_ = tw.Flush()
	for _, warning := range plan.Warnings {
		fmt.Fprintf(w, "warning: %s\n", warning)
	}
	for _, it := range plan.Loss.Items {
		fmt.Fprintf(w, "loss: %s  %s  %s  %s\n", it.Kind, it.Vendor, it.Path, it.Detail)
	}
	if applied == nil {
		fmt.Fprintf(w, "%d planned, %d losses; nothing written (pass --apply)\n", len(plan.Ops), len(plan.Loss.Items))
		return
	}
	fmt.Fprintf(w, "%d applied, %d losses; undo: claude-code %s --rollback %s\n",
		applied.Applied, len(plan.Loss.Items), verbName, applied.RunID)
}
