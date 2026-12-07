// Package cli implements verb dispatch, flag parsing, and text/JSON formatting.
package cli

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/edotau/claude-code/internal/cli/menu"
	"github.com/edotau/claude-code/internal/cli/tui"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// Exit codes returned by CLI verbs.
const (
	ExitOK      = 0
	ExitRuntime = 1
	ExitUsage   = 2
)

// IO bundles standard streams for a CLI invocation so verbs avoid global stdio.
type IO struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer
	// usageFix rewrites a subcommand's help text: under agents a tool's subcommand is spelled as a mode flag.
	usageFix func(string) string
}

func (s IO) normalized() IO {
	if s.In == nil {
		s.In = strings.NewReader("")
	}
	if s.Out == nil {
		s.Out = io.Discard
	}
	if s.Err == nil {
		s.Err = io.Discard
	}
	return s
}

// Verb is one top-level CLI command registered explicitly on App.
type Verb struct {
	Name    string
	Summary string
	Run     func(ctx context.Context, args []string, io IO) int
	spec    func() subVerbSpec // set by specVerb; agents lists such a verb one level down, as mode flags
}

// App holds the explicit top-level verb table.
type App struct {
	verbs  []Verb
	byName map[string]Verb
}

// NewApp constructs an App with an explicit list of verbs.
func NewApp(verbs ...Verb) *App {
	byName := make(map[string]Verb, len(verbs))
	list := make([]Verb, 0, len(verbs))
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
	tools := []Verb{
		NewGraphVerb(gb),
		NewIndexVerb(),
		NewMemoryVerb(),
		NewPathsVerb(),
		NewPlanVerb(),
		NewReviewVerb(),
		NewWorkflowVerb(gb),
		NewWorktreeVerb(),
	}
	return NewApp(append(NewLaunchVerbs(),
		NewVaultVerb(),
		NewGatewayVerb(newProxyController()),
		NewDatabricksVerb(),
		NewUsageVerb(),
		NewDoctorVerb(),
		NewInstallVerb(),
		NewConfigureVerb(),
		NewRemoteVerb(),
		NewNetworkVerb(),
		NewCleanVerb(),
		NewTailscaleVerb(),
	)...).withHidden(append(tools, NewAgentsVerb(tools...), NewStatuslineVerb())...).withCompletion()
}

// withHidden registers verbs that run by name but stay off -h, the menu and top-level completion.
func (a *App) withHidden(verbs ...Verb) *App {
	for _, v := range verbs {
		a.byName[v.Name] = v
	}
	return a
}

// Main runs the default CLI application with the given streams.
func Main(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer) int {
	app := DefaultApp(defaultGraphBackend())
	return app.Run(ctx, args, IO{In: in, Out: out, Err: errOut})
}

// Run dispatches args to the matching verb or handles top-level help and version.
func (a *App) Run(ctx context.Context, args []string, streams IO) int {
	streams = streams.normalized()
	if len(args) == 0 {
		a.printUsage(streams.Out)
		return ExitOK
	}
	if route, host, rest, ok := peelRoute(args); ok {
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
		return ExitOK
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
		return ExitOK
	}
	verb, ok := a.byName[first]
	if !ok {
		fmt.Fprintf(streams.Err, "claude-code: unknown command %q\n\n", first)
		a.printUsage(streams.Err)
		return ExitUsage
	}
	return verb.Run(ctx, args[1:], streams)
}

// paintUsage writes one usage page to w in w's theme; every verb's help and usage error goes through it.
func paintUsage(w io.Writer, usage func(io.Writer)) {
	var page bytes.Buffer
	usage(&page)
	_, _ = io.WriteString(w, ansi.ThemeFor(w).Help(page.String())) // help output has no fallback channel
}

// menuItems lists the visible verbs in catalog order, the owner's by-importance order; hidden verbs are left out.
func (a *App) menuItems() []menu.Item {
	seen := make(map[string]bool, len(a.verbs))
	items := make([]menu.Item, 0, len(a.verbs))
	for _, cat := range menu.DefaultItems() {
		if v, ok := a.byName[cat.Command]; ok {
			items = append(items, menu.Item{Group: cat.Group, Command: v.Name, Summary: v.Summary})
			seen[v.Name] = true
		}
	}
	// A visible verb missing from the catalog still lists, under the default group, so none drops out by accident.
	for _, v := range a.verbs {
		if !seen[v.Name] {
			items = append(items, menu.Item{Command: v.Name, Summary: v.Summary})
		}
	}
	return items
}

// runMenu prints the grouped command menu; `--menu` (prompt true) or --pick prompts for one and runs it.
func (a *App) runMenu(ctx context.Context, prompt bool, args []string, streams IO) int {
	if prompt {
		return a.pickFromMenu(ctx, args, streams)
	}
	fs := flag.NewFlagSet("menu", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pick := fs.Bool("pick", false, "prompt for a command and run it")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine("claude-code menu [--pick] [--format text|json]"))
	if code != -1 {
		return code
	}
	if *pick {
		return a.pickFromMenu(ctx, pos, streams)
	}
	if code := checkTextJSON(streams, "menu", pos, *format); code != -1 {
		return code
	}
	items := a.menuItems()
	if *format == "json" {
		return writeJSONExit(streams, menu.ByGroup(items))
	}
	screen := tui.NewScreen(streams.Out)
	writeLine(streams.Out, menu.RenderWithTheme(items, screen.Width, screen.Theme()))
	return ExitOK
}

// pickFromMenu is the --menu fallback: a numbered prompt, then the chosen verb runs with the remaining args.
func (a *App) pickFromMenu(ctx context.Context, rest []string, streams IO) int {
	chosen, err := menu.Choose(streams.In, streams.Out, "Command", a.menuItems())
	if err != nil {
		return failRuntime(streams, "menu", err)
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
	writeLine(w, menu.RenderWithTheme(a.menuItems(), screen.Width, theme))
}
