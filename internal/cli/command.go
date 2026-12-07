package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/cli/menu"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// flagsGroup always lists last on a page; every other group sorts by name.
const flagsGroup = "FLAGS"

// helpWidth is the widest a help line gets before colour is added.
const helpWidth = 80

// helpRow is one flag line of a help page.
type helpRow struct{ name, summary string }

type subVerbHandler func(ctx context.Context, args []string, streams IO) int

// command is one subcommand row of a verb: where it lists, what it says and what runs it.
type command struct {
	name    string
	group   string // one-word heading the row lists under
	args    string // positionals after the name, shown on the subcommand's own page
	summary string
	run     subVerbHandler
	alias   string // second spelling for the same handler; never listed
	// unlisted routes a spelling that programs already running still call, and keeps it off the help page.
	unlisted bool
}

// subVerbSpec is one verb's page: its help, dispatch table and completion all come from this one value.
type subVerbSpec struct {
	name       string      // the words after claude-code: "vault", "agents claims"
	synopsis   []string    // usage lines after the name; empty means the generated one
	commands   []command   // one level only; below it a spec sets modes
	rows       []menu.Item // listed rows that are arguments, not subcommands (doctor's areas)
	flags      []helpRow   // FLAGS rows no flag.FlagSet at this level declares
	notes      []string
	valueFlags []string
	fallback   subVerbHandler // runs when no subcommand is named (nil = usage error)
	base       string         // the verb's own name when this spec was placed under another (see under)
	bare       bool           // the fallback is the verb's own flag form: it takes every other word and prints -h
	modes      bool           // commands are picked by --name: below a subcommand there are only flags
}

// specVerb is the verb whose help, dispatch and completion all come from spec.
func specVerb(summary string, spec func() subVerbSpec) Verb {
	return Verb{
		Name:    spec().name,
		Summary: summary,
		Run: func(ctx context.Context, args []string, streams IO) int {
			return dispatchSubVerb(ctx, args, streams, spec())
		},
		spec: spec,
	}
}

// under is the spec one level below parent: its commands are picked by mode flags, as nothing nests deeper.
func (s subVerbSpec) under(parent string) subVerbSpec {
	s.base, s.name, s.modes, s.synopsis = s.name, parent+" "+s.name, true, nil
	return s
}

func (s subVerbSpec) find(name string) (subVerbHandler, bool) {
	for _, c := range s.commands {
		if name != "" && (c.name == name || c.alias == name) {
			return c.run, true
		}
	}
	return nil, false
}

func dispatchSubVerb(ctx context.Context, args []string, streams IO, s subVerbSpec) int {
	if s.base != "" { // the handlers name themselves by the verb's own spelling; show this level's instead
		streams.usageFix = s.respell
	}
	if s.modes {
		if run, rest, ok := s.takeMode(args); ok {
			return run(ctx, rest, streams)
		}
	}
	sub, rest, help := extractSubcommand(args, s.valueFlags)
	run, known := s.find(sub)
	switch {
	case known: // at a modes level this is the pre-flag spelling, run instead of refused
		return run(ctx, rest, streams)
	case help && s.bare && sub == "":
		return s.fallback(ctx, args, streams)
	case sub == "help" || help:
		paintUsage(streams.Out, s.help)
		return ExitOK
	case s.fallback != nil && (sub == "" || s.modes || s.bare):
		return s.fallback(ctx, args, streams)
	case sub != "":
		fmt.Fprintf(streams.Err, "claude-code %s: unknown subcommand %q\n\n", s.name, sub)
	}
	paintUsage(streams.Err, s.help)
	return ExitUsage
}

// respell turns "claude-code graph check" into "claude-code agents graph --check" for every command of the spec.
func (s subVerbSpec) respell(text string) string {
	pairs := make([]string, 0, 2*len(s.commands))
	for _, c := range s.commands {
		pairs = append(pairs, "claude-code "+s.base+" "+c.name, "claude-code "+s.name+" --"+c.name)
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// fixUsage applies the stream's usage rewrite, if any, to a help page before it is painted.
func (s IO) fixUsage(usage func(io.Writer)) func(io.Writer) {
	if s.usageFix == nil {
		return usage
	}
	return func(w io.Writer) {
		var page strings.Builder
		usage(&page)
		_, _ = io.WriteString(w, s.usageFix(page.String())) // help output has no fallback channel
	}
}

// usage is one subcommand's usage line, built from its row; an unknown name gets the verb page.
func (s subVerbSpec) usage(name string) func(io.Writer) {
	for _, c := range s.commands {
		if c.name != name {
			continue
		}
		if s.modes {
			name = "--" + name
		}
		return usageLine(strings.TrimSpace("claude-code " + s.name + " " + name + " " + c.args))
	}
	return s.help
}

// takeMode finds the first --name that picks a command and returns its handler with that flag removed.
func (s subVerbSpec) takeMode(args []string) (subVerbHandler, []string, bool) {
	for i, arg := range args {
		if arg == "--" {
			break
		}
		name, isFlag := strings.CutPrefix(arg, "--")
		run, ok := s.find(name)
		if !ok || !isFlag {
			continue
		}
		// `graph --sync skip` is the value flag, `graph --sync` the subcommand: a value follows only the flag.
		if slices.Contains(s.valueFlags, name) && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			continue
		}
		return run, slices.Concat(args[:i], args[i+1:]), true
	}
	return nil, nil, false
}

// help writes the page in the main menu's layout: usage lines, grouped rows A to Z, then notes.
func (s subVerbSpec) help(w io.Writer) {
	synopsis := s.synopsis
	if len(synopsis) == 0 {
		synopsis = []string{"<subcommand> [flags]", "<subcommand> -h"}
		if s.modes {
			synopsis = []string{"[<mode flag>] [flags] [args]"}
		}
	}
	writeHelpPage(w, s.name, synopsis, s.items(), s.notes)
}

func (s subVerbSpec) items() []menu.Item {
	items := slices.Clone(s.rows)
	for _, c := range s.commands {
		if c.unlisted {
			continue
		}
		name := c.name
		if s.modes {
			name = "--" + name
		}
		items = append(items, menu.Item{Group: c.group, Command: name, Summary: c.summary})
	}
	return append(items, flagItems(s.flags)...)
}

func flagItems(rows []helpRow) []menu.Item { return groupItems(flagsGroup, rows) }

// groupItems lists rows under one heading.
func groupItems(group string, rows []helpRow) []menu.Item {
	items := make([]menu.Item, 0, len(rows))
	for _, r := range rows {
		items = append(items, menu.Item{Group: group, Command: r.name, Summary: r.summary})
	}
	return items
}

// writeHelpPage is the one layout of every help page below the main menu; plain text, painted by paintUsage.
func writeHelpPage(w io.Writer, name string, synopsis []string, items []menu.Item, notes []string) {
	for i, line := range synopsis {
		label := "usage:"
		if i > 0 {
			label = "      "
		}
		fmt.Fprintln(w, strings.TrimRight(fmt.Sprintf("%s claude-code %s %s", label, name, line), " "))
	}
	if len(items) > 0 {
		fmt.Fprintln(w)
		_, _ = io.WriteString(w, menu.Render(sortItems(items), helpWidth, false)) // help output has no fallback channel
	}
	if len(notes) > 0 {
		fmt.Fprintln(w)
	}
	for _, n := range notes {
		fmt.Fprintln(w, n)
	}
}

// sortItems orders groups A to Z with FLAGS last, and the rows of each group A to Z; headings go upper case.
func sortItems(items []menu.Item) []menu.Item {
	out := slices.Clone(items)
	for i := range out {
		out[i].Group = strings.ToUpper(cmp.Or(out[i].Group, menu.DefaultGroup))
	}
	group := func(it menu.Item) string {
		if it.Group == flagsGroup {
			return "\xff" // after every heading
		}
		return it.Group
	}
	name := func(it menu.Item) string { return strings.TrimLeft(it.Command, "-") }
	slices.SortStableFunc(out, func(a, b menu.Item) int {
		return cmp.Or(cmp.Compare(group(a), group(b)), cmp.Compare(name(a), name(b)))
	})
	return out
}

// withFlags is the page with fs's flags as its FLAGS group: the bare form of a verb lists what it really parses.
func (s subVerbSpec) withFlags(fs *flag.FlagSet) subVerbSpec {
	s.flags = flagRows(fs)
	return s
}

// flagPage adds the FLAGS group read from fs to a usage line, so no subcommand page lists its flags by hand.
func flagPage(fs *flag.FlagSet, usage func(io.Writer)) func(io.Writer) {
	return func(w io.Writer) {
		var page strings.Builder
		usage(&page)
		items := flagItems(flagRows(fs))
		if len(items) == 0 || strings.Contains(page.String(), "\n"+flagsGroup+"\n") {
			_, _ = io.WriteString(w, page.String()) // the page has no flags, or already lists them
			return
		}
		_, _ = io.WriteString(w, usageWithoutFlags(page.String())) // help output has no fallback channel
		fmt.Fprintln(w)
		_, _ = io.WriteString(w, menu.Render(sortItems(items), helpWidth, false))
	}
}

// usageWithoutFlags rewrites a usage block for a page that lists FLAGS: inline optional flags become "[flags]".
func usageWithoutFlags(block string) string {
	var forms []string // one entry per command form; a continuation line joins the form above it
	for line := range strings.SplitSeq(strings.TrimRight(block, "\n"), "\n") {
		text := strings.TrimSpace(strings.TrimPrefix(line, "usage:"))
		if strings.HasPrefix(text, "claude-code") || len(forms) == 0 {
			forms = append(forms, text)
			continue
		}
		forms[len(forms)-1] += " " + text
	}
	var out strings.Builder
	for i, form := range forms {
		label := "usage: "
		if i > 0 {
			label = "       "
		}
		words := slices.DeleteFunc(strings.Fields(dropOptionalFlags(form)), func(w string) bool {
			return w == "..." || w == "[flags]" // "..." is what a removed repeatable flag leaves behind
		})
		at := len(words)
		if i := slices.Index(words, "--"); i >= 0 {
			at = i // flags come before the "--" that starts a passthrough
		}
		form = strings.Join(slices.Insert(words, at, "[flags]"), " ")
		lines := strings.Split(textx.Wrap(form, helpWidth-len(label)), "\n")
		out.WriteString(label)
		out.WriteString(strings.Join(lines, "\n       "))
		out.WriteString("\n")
	}
	return out.String()
}

// dropOptionalFlags removes each top-level [...] group that starts with a flag; required flags and words stay.
func dropOptionalFlags(s string) string {
	var out strings.Builder
	depth, dropping := 0, false
	for i, r := range s {
		switch {
		case r == '[':
			if depth == 0 && strings.HasPrefix(s[i+1:], "-") {
				dropping = true
			}
			depth++
		case r == ']' && depth > 0:
			depth--
			if depth == 0 && dropping {
				dropping = false
				continue
			}
		}
		if !dropping {
			out.WriteRune(r)
		}
	}
	return out.String()
}

// flagRows lists a FlagSet's flags as FLAGS rows, for a page whose subcommands all share them.
func flagRows(fs *flag.FlagSet) []helpRow {
	var rows []helpRow
	fs.VisitAll(func(f *flag.Flag) { rows = append(rows, helpRow{"--" + f.Name, flagSummary(f)}) })
	return rows
}

// flagSummary is the flag's usage text plus its default when that default says something.
func flagSummary(f *flag.Flag) string {
	switch f.DefValue {
	case "", "0", "false", "0s", "[]":
		return f.Usage
	}
	return fmt.Sprintf("%s (default %s)", f.Usage, f.DefValue)
}

// subUsage is a subcommand's usage line: the FlagSet's name is its path and args are its positionals.
func subUsage(fs *flag.FlagSet, args string) func(io.Writer) {
	return usageLine(strings.TrimSpace("claude-code " + fs.Name() + " " + args))
}

func usageLine(line string) func(io.Writer) {
	return func(w io.Writer) { fmt.Fprintln(w, "usage: "+line) }
}
