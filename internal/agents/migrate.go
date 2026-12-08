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

const agentsMigrateLine = "claude-code agents migrate --discover | --from A[,B|all] --to C[,D|all]" +
	" [--kind mcp,skills,commands,agents,rules,config] [--scope user|workspace|both]" +
	" [--conflict skip|prefix|replace] [--plugin-name N] [--link] [--flatten-rules] [--bridge-sse] [--apply]" +
	" | --rollback RUN  [--format text|json]"

// migrateReport is the verb's one JSON shape; exactly one of the four parts is set per mode.
type migrateReport struct {
	Schema     int                  `json:"schema"`
	Inventory  *migrate.Inventory   `json:"inventory,omitempty"`
	Plan       *migrate.PlanResult  `json:"plan,omitempty"`
	Applied    *migrate.ApplyResult `json:"applied,omitempty"`
	RolledBack string               `json:"rolled_back,omitempty"`
}

type migrateFlags struct {
	discover, apply, link, flatten, bridge            *bool
	from, to, kind, scope, conflict, plugin, rollback *string
	format                                            *string
}

func bindMigrateFlags(fs *flag.FlagSet) migrateFlags {
	return migrateFlags{
		discover: fs.Bool("discover", false, "list what each installed agent holds, change nothing"),
		apply:    fs.Bool("apply", false, "write the plan (default prints it and changes nothing)"),
		link:     fs.Bool("link", false, "symlink skills into ~/.agents/skills instead of copying"),
		flatten:  fs.Bool("flatten-rules", false, "inline always-on rules for targets without a rules directory"),
		bridge:   fs.Bool("bridge-sse", false, "wrap legacy SSE servers with mcp-remote for targets without SSE"),
		from:     fs.String("from", "", "source agents, comma separated, or all"),
		to:       fs.String("to", "", "target agents, comma separated, or all"),
		kind:     fs.String("kind", "", "setting kinds (default mcp,skills,commands,agents,rules; config is opt-in)"),
		scope:    fs.String("scope", "user", "setting locations (user|workspace|both)"),
		conflict: fs.String("conflict", "skip", "an existing target entry (skip|prefix|replace)"),
		plugin:   fs.String("plugin-name", "", "Antigravity plugin folder (default migrated-settings)"),
		rollback: fs.String("rollback", "", "undo an applied run by its id"),
		format:   fs.String("format", "text", "output format (text|json)"),
	}
}

// options validates the flag values at the boundary; every refusal names the accepted words.
func (f migrateFlags) options() (migrate.Options, error) {
	opts := migrate.Options{
		Scope: migrate.Scope(*f.scope), Conflict: migrate.ConflictPolicy(*f.conflict), PluginName: *f.plugin,
		LinkSkills: *f.link, FlattenRules: *f.flatten, BridgeSSE: *f.bridge,
	}
	scopes := []migrate.Scope{migrate.ScopeUser, migrate.ScopeWorkspace, migrate.ScopeBoth}
	if !slices.Contains(scopes, opts.Scope) {
		return opts, fmt.Errorf("invalid --scope %q (want user|workspace|both)", *f.scope)
	}
	policies := []migrate.ConflictPolicy{migrate.ConflictSkip, migrate.ConflictPrefix, migrate.ConflictReplace}
	if !slices.Contains(policies, opts.Conflict) {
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
	var err error
	if opts.From, err = migrateVendors("--from", *f.from); err != nil {
		return opts, err
	}
	opts.To, err = migrateVendors("--to", *f.to)
	return opts, err
}

func migrateVendors(flagName, raw string) ([]migrate.Vendor, error) {
	if strings.TrimSpace(raw) == "all" {
		return migrate.AllVendors(), nil
	}
	var out []migrate.Vendor
	for _, name := range verb.SplitCSV(raw) {
		v := migrate.Vendor(name)
		if !migrate.ValidVendor(v) {
			return nil, fmt.Errorf("invalid %s %q (want all or one of %s)", flagName, name, vendorNames())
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

// runAgentsMigrate lists, plans, applies or rolls back a settings migration between agents; a plan writes nothing.
func runAgentsMigrate(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents migrate", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	f := bindMigrateFlags(fs)
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsMigrateLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents migrate", pos, *f.format); code != -1 {
		return code
	}
	backups := filepath.Join(paths.StateDir(), "backups", "migrate")
	if *f.rollback != "" {
		return migrateRollback(streams, backups, *f.rollback, *f.format)
	}
	opts, err := f.options()
	if err == nil && !*f.discover && (len(opts.From) == 0 || len(opts.To) == 0) {
		err = fmt.Errorf("give --discover, --rollback RUN, or both --from and --to")
	}
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents migrate: %v\n", err)
		return verb.ExitUsage
	}
	cwd, err := os.Getwd()
	if err != nil {
		return verb.FailRuntime(streams, "agents migrate", err)
	}
	env := migrate.DefaultEnv(paths.RepoRootOrDir(cwd))
	if *f.discover {
		inv, err := migrate.Discover(env, opts)
		if err != nil {
			return verb.FailRuntime(streams, "agents migrate", err)
		}
		return migrateEmit(streams, *f.format, migrateReport{Inventory: &inv})
	}
	plan, err := migrate.Plan(env, opts)
	if err != nil {
		return verb.FailRuntime(streams, "agents migrate", err)
	}
	report := migrateReport{Plan: &plan}
	if *f.apply {
		applied, err := migrate.Apply(plan, backups)
		if err != nil {
			return verb.FailRuntime(streams, "agents migrate", err)
		}
		report.Applied = &applied
	}
	return migrateEmit(streams, *f.format, report)
}

func migrateRollback(streams verb.IO, backups, run, format string) int {
	if run != filepath.Base(run) {
		fmt.Fprintf(streams.Err, "claude-code agents migrate: invalid --rollback %q (want a run id)\n", run)
		return verb.ExitUsage
	}
	if err := migrate.Rollback(filepath.Join(backups, run)); err != nil {
		return verb.FailRuntime(streams, "agents migrate", err)
	}
	return migrateEmit(streams, format, migrateReport{RolledBack: run})
}

func migrateEmit(streams verb.IO, format string, report migrateReport) int {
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
		formatMigratePlan(streams.Out, *report.Plan, report.Applied)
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
func formatMigratePlan(w io.Writer, plan migrate.PlanResult, applied *migrate.ApplyResult) {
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
	fmt.Fprintf(w, "%d applied, %d losses; undo: claude-code agents migrate --rollback %s\n",
		applied.Applied, len(plan.Loss.Items), applied.RunID)
}
