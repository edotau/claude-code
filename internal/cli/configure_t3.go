package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path/filepath"

	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/tools/vendorcfg/t3"
	"github.com/edotau/claude-code/internal/verb"
)

// t3Report is `configure t3`: the plan and, with --apply, the items written.
type t3Report struct {
	t3.Plan
	Applied []t3.Item `json:"applied,omitempty"`
}

// runConfigureT3 lists or applies T3 Code's providers, harness tools, theme, fonts and layout.
func runConfigureT3(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("configure t3", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	apply := fs.Bool("apply", false, "write the planned changes through T3's server")
	dir := fs.String("dir", "", "T3 data folder (default: T3CODE_HOME, then ~/.t3)")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code configure t3 [--apply] [--dir DIR] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "configure t3", pos, *format); code != -1 {
		return code
	}
	boot, err := install.PlanBootstrap(install.BootstrapOptions{Host: "t3"})
	if err != nil {
		return verb.FailRuntime(streams, "configure t3", err)
	}
	plan, err := t3.NewPlan(t3.Options{Dir: *dir, HostDir: filepath.Join(boot.Machine.BinDir, "host"), MCP: boot.MCP})
	if err != nil {
		return verb.FailRuntime(streams, "configure t3", err)
	}
	report := t3Report{Plan: plan}
	if *apply {
		if report.Applied, err = plan.Apply(ctx); err != nil {
			printT3(streams.Out, report)
			return verb.FailRuntime(streams, "configure t3", err)
		}
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, report)
	}
	printT3(streams.Out, report)
	return verb.ExitOK
}

func printT3(w io.Writer, r t3Report) {
	fmt.Fprintf(w, "T3 data: %s  running: %t\n", r.Dir, r.Running)
	applied := map[string]bool{}
	for _, it := range r.Applied {
		applied[string(it.Kind)+it.ID] = true
	}
	for _, it := range r.Items {
		action := string(it.Action)
		if applied[string(it.Kind)+it.ID] {
			action = "done"
		}
		fmt.Fprintf(w, "  %-7s %-11s %s  %s\n", action, it.Kind, it.ID, it.Detail)
	}
	_, waiting := r.Pending()
	switch {
	case len(waiting) == 0:
	case r.Running:
		fmt.Fprintln(w, "fonts and layout wait: quit T3 Code, then run claude-code configure t3 --apply")
	default:
		fmt.Fprintln(w, "providers, tools and theme wait: open T3 Code, then run claude-code configure t3 --apply")
	}
}
