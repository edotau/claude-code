package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"slices"

	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/platform/shell"
	"github.com/edotau/claude-code/internal/verb"
)

// NewBootstrapVerb returns a read-only local setup plan and external host registration handoff.
func NewBootstrapVerb() verb.Verb {
	return verb.Verb{Name: "bootstrap", Summary: "plan local setup and external host registration", Run: runBootstrap}
}

const bootstrapLine = "claude-code bootstrap [--host HOST] [--root PATH] [--config-dir PATH] [--bin-dir PATH]" +
	" [--dry-run] [--format text|json]"

func runBootstrap(_ context.Context, args []string, streams verb.IO) int {
	var options install.BootstrapOptions
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&options.Host, "host", "t3", "registered host adapter (t3 or generic mcp)")
	fs.StringVar(&options.Root, "root", "", "absolute source checkout (default: config directory)")
	fs.StringVar(&options.ConfigDir, "config-dir", "", "absolute harness config directory (default: CLAUDE_CONFIG_DIR)")
	fs.StringVar(&options.BinDir, "bin-dir", "", "absolute installed binary directory (default: discovered locally)")
	fs.Bool("dry-run", true, "explicit plan mode; this command never applies changes")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(bootstrapLine))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "bootstrap", pos, *format); code != -1 {
		return code
	}
	plan, err := install.PlanBootstrap(options)
	if err != nil {
		return verb.FailRuntime(streams, "bootstrap", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, plan)
	}
	return printBootstrap(streams, plan)
}

func printBootstrap(streams verb.IO, plan install.BootstrapPlan) int {
	m := plan.Machine
	fmt.Fprintf(streams.Out, "bootstrap %s: read-only plan on %s/%s\nhome: %s\nsource: %s\nconfig: %s\nbin: %s\n",
		plan.Host.Name, m.OS, m.Arch, m.Home, m.Root, m.ConfigDir, m.BinDir)
	fmt.Fprintln(streams.Out, "\nPrerequisites:")
	printBootstrapSteps(streams.Out, plan.Prereqs)
	fmt.Fprintf(streams.Out, "\nLocal projection plan: %s\n", install.SummarizeSteps(plan.Projections))
	printBootstrapSteps(streams.Out, plan.Projections)
	fmt.Fprintln(streams.Out, "\nCanonical MCP spec (registration still required):")
	if err := verb.WriteJSON(streams.Out, plan.MCP); err != nil {
		return verb.FailRuntime(streams, "bootstrap", err)
	}
	for _, entry := range plan.Entrypoints {
		fmt.Fprintf(streams.Out, "provider %s [%s]: %s\n  %s %s\n", entry.Name, entry.Status, entry.Path, entry.Use, entry.Detail)
	}
	for _, command := range plan.Commands {
		fmt.Fprintf(streams.Out, "\n%s: %s\n%s\n", command.Phase, command.Summary, bootstrapCommandLine(command))
	}
	for _, action := range plan.Actions {
		fmt.Fprintf(streams.Out, "\n%s (%s): %s\n", action.Phase, action.Method, action.Detail)
	}
	return verb.ExitOK
}

func printBootstrapSteps(w io.Writer, steps []install.Step) {
	for _, step := range steps {
		if step.Status == install.Unchanged {
			continue
		}
		fmt.Fprintf(w, "  %s [%s]: %s %s\n", step.Name, step.Status, step.Path, step.Reason)
	}
}

func bootstrapCommandLine(command install.BootstrapCommand) string {
	keys := make([]string, 0, len(command.Env))
	for key := range command.Env {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	argv := []string{"env"}
	for _, key := range keys {
		argv = append(argv, key+"="+command.Env[key])
	}
	return shell.Join(append(append(argv, command.Command), command.Args...))
}
