// Package cli is the verb table: it wires every verb into one App and holds the verbs with no package of their own.
package cli

import (
	"context"
	"flag"
	"fmt"
	"io"

	"github.com/edotau/claude-code/internal/agents"
	"github.com/edotau/claude-code/internal/dbx"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/tui"
	"github.com/edotau/claude-code/internal/verb"
)

// App holds the explicit top-level verb table.
type App struct {
	verbs  []verb.Verb
	byName map[string]verb.Verb
}

// NewApp constructs an App with an explicit list of verbs.
func NewApp(verbs ...verb.Verb) *App {
	byName := make(map[string]verb.Verb, len(verbs))
	list := make([]verb.Verb, 0, len(verbs))
	for _, v := range verbs {
		if _, exists := byName[v.Name]; !exists {
			list = append(list, v)
		}
		byName[v.Name] = v
	}
	return &App{verbs: list, byName: byName}
}

// DefaultApp wires the default CLI verbs against the provided GraphBackend.
func DefaultApp(gb GraphBackend) *App {
	if gb == nil {
		gb = defaultGraphBackend()
	}
	// tools are the verbs agents, dispatch and hooks call: `agents <verb>` runs them and the owner's menu leaves them out.
	cleanVerb := NewCleanVerbWithGraph(gb)
	tools := []verb.Verb{
		NewCtxVerb(),
		NewDocSweepVerb(gb),
		NewGraphVerb(gb),
		NewIndexVerb(),
		NewMemoryVerb(),
		NewPathsVerb(),
		NewPlanVerb(),
		NewReviewVerb(),
		NewWorkflowVerb(gb),
		NewWorktreeVerb(),
	}
	agentTools := append(append([]verb.Verb(nil), tools...), cleanVerb)
	hidden := append(tools, agents.NewVerb(runAgentsSync, agentTools...), NewStatuslineVerb())
	hidden = append(hidden, agents.NewDispatchVerbs()...)
	return NewApp(append(gateway.NewLaunchVerbs(),
		gateway.NewDesktopVerb(),
		gateway.NewVaultVerb(),
		gateway.NewGatewayVerb(gateway.NewProxyController()),
		dbx.NewVerb(),
		NewUsageVerb(),
		agents.NewChatroomVerb(),
		NewDoctorVerb(),
		NewInstallVerb(),
		NewConfigureVerb(),
		NewStorageVerb(),
		NewRemoteVerb(),
		NewNetworkVerb(),
		cleanVerb,
		NewTailscaleVerb(),
	)...).withHidden(hidden...).withCompletion()
}

// withHidden registers verbs that run by name but stay off -h, the menu and top-level completion.
func (a *App) withHidden(verbs ...verb.Verb) *App {
	for _, v := range verbs {
		a.byName[v.Name] = v
	}
	return a
}

// Main runs the default CLI application with the given streams.
func Main(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	app := DefaultApp(defaultGraphBackend())
	return app.Run(ctx, args, verb.IO{In: in, Out: out, Err: errOut})
}

// Run dispatches args to the matching verb or handles top-level help and version.
func (a *App) Run(ctx context.Context, args []string, streams verb.IO) int {
	streams = streams.Normalized()
	if len(args) == 0 {
		a.printUsage(streams.Out)
		return verb.ExitOK
	}
	if route, host, rest, ok := remote.PeelRoute(args); ok {
		return a.runRouted(ctx, route, host, rest, streams)
	}
	first := args[0]
	switch first {
	case "-h", "--help", "help":
		if first == "help" && len(args) > 1 {
			if v, ok := a.byName[args[1]]; ok {
				return v.Run(ctx, []string{"-h"}, streams)
			}
		}
		a.printUsage(streams.Out)
		return verb.ExitOK
	case "menu", "--menu":
		return a.runMenu(ctx, first == "--menu", args[1:], streams)
	case "theme":
		if len(args) > 1 && args[1] == "statusline" {
			if v, ok := a.byName["statusline"]; ok {
				return v.Run(ctx, args[2:], streams)
			}
		}
	case "version", "--version", "-v":
		stamp := paths.BuildStamp
		if stamp == "" {
			stamp = "dev"
		}
		fmt.Fprintf(streams.Out, "claude-code %s\n", stamp)
		return verb.ExitOK
	}
	v, ok := a.byName[first]
	if !ok {
		fmt.Fprintf(streams.Err, "claude-code: unknown command %q\n\n", first)
		a.printUsage(streams.Err)
		return verb.ExitUsage
	}
	return v.Run(ctx, args[1:], streams)
}

// menuItems lists the visible verbs in catalog order, the owner's by-importance order; hidden verbs are left out.
func (a *App) menuItems() []tui.Item {
	seen := make(map[string]bool, len(a.verbs))
	items := make([]tui.Item, 0, len(a.verbs))
	for _, cat := range tui.DefaultItems() {
		if v, ok := a.byName[cat.Command]; ok {
			items = append(items, tui.Item{Group: cat.Group, Command: v.Name, Summary: v.Summary})
			seen[v.Name] = true
		}
	}
	// A visible verb missing from the catalog still lists, under the default group, so none drops out by accident.
	for _, v := range a.verbs {
		if !seen[v.Name] {
			items = append(items, tui.Item{Command: v.Name, Summary: v.Summary})
		}
	}
	return items
}

// runMenu prints the grouped command menu; `--menu` (prompt true) or --pick prompts for one and runs it.
func (a *App) runMenu(ctx context.Context, prompt bool, args []string, streams verb.IO) int {
	if prompt {
		return a.pickFromMenu(ctx, args, streams)
	}
	fs := flag.NewFlagSet("menu", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pick := fs.Bool("pick", false, "prompt for a command and run it")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code menu [--pick] [--format text|json]"))
	if code != -1 {
		return code
	}
	if *pick {
		return a.pickFromMenu(ctx, pos, streams)
	}
	if code := verb.CheckTextJSON(streams, "menu", pos, *format); code != -1 {
		return code
	}
	items := a.menuItems()
	if *format == "json" {
		return verb.WriteJSONExit(streams, tui.ByGroup(items))
	}
	screen := tui.NewScreen(streams.Out)
	verb.WriteLine(streams.Out, tui.RenderMenuWithTheme(items, screen.Width, screen.Theme()))
	return verb.ExitOK
}

// pickFromMenu is the --menu fallback: a numbered prompt, then the chosen verb runs with the remaining args.
func (a *App) pickFromMenu(ctx context.Context, rest []string, streams verb.IO) int {
	chosen, err := tui.Choose(streams.In, streams.Out, "Command", a.menuItems())
	if err != nil {
		return verb.FailRuntime(streams, "menu", err)
	}
	if len(rest) == 0 {
		rest = []string{"-h"}
	}
	return a.byName[chosen.Command].Run(ctx, rest, streams)
}

func (a *App) printUsage(w io.Writer) {
	screen := tui.NewScreen(w)
	theme := screen.Theme()
	fmt.Fprintf(w, "%s %s %s\n", theme.Bold("usage:"), theme.Cyan("claude-code"), "[<command>] [subcommand] [flags]")
	for _, row := range [][2]string{
		{"<command> -h", "per-command help"},
		{"--menu", "interactive command picker"},
		{"agents -h", "commands for agent sessions"},
		{"--host <h> <command>", "run on tailnet host <h>"},
		{"--remote <h> <command>", "run here, egress through <h>"},
	} {
		fmt.Fprintf(w, "       %s %-22s  %s\n", theme.Cyan("claude-code"), row[0], theme.Dim(row[1]))
	}
	fmt.Fprintln(w)
	verb.WriteLine(w, tui.RenderMenuWithTheme(a.menuItems(), screen.Width, theme))
}

// hasVerbPath reports whether words ("claude-code worktree land") name a registered verb and subcommand.
func (a *App) hasVerbPath(words []string) bool {
	if len(words) < 2 || words[0] != "claude-code" || len(words) > 3 {
		return false
	}
	v, ok := a.byName[words[1]]
	if !ok {
		return false
	}
	if len(words) == 2 {
		return true
	}
	if v.Spec == nil {
		return false
	}
	_, ok = v.Spec().Find(words[2])
	return ok
}
