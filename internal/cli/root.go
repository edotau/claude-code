// Package cli implements verb dispatch, flag parsing, and text/JSON formatting.
package cli

import (
	"context"
	"fmt"
	"io"
	"strings"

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
	return NewApp(
		NewPathsVerb(),
		NewGraphVerb(gb),
		NewVaultVerb(),
		NewGatewayVerb(nil),
		NewMemoryVerb(),
		NewIndexVerb(),
	)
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
		a.printUsage(streams.Err)
		return ExitUsage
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

func (a *App) printUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code <command> [flags] [args]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Commands:")
	for _, v := range a.verbs {
		fmt.Fprintf(w, "  %-12s %s\n", v.Name, v.Summary)
	}
	fmt.Fprintf(w, "  %-12s %s\n", "version", "print build version")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Run 'claude-code <command> -h' for command help.")
}
