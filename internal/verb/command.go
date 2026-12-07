package verb

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb/menu"
)

// FlagsGroup always lists last on a page; every other group sorts by name.
const FlagsGroup = "FLAGS"

// helpWidth is the widest a help line gets before colour is added.
const helpWidth = 80

// HelpRow is one flag line of a help page.
type HelpRow struct{ Name, Summary string }

type Handler func(ctx context.Context, args []string, streams IO) int

// Command is one subcommand row of a verb: where it lists, what it says and what runs it.
type Command struct {
	Name    string
	Group   string // one-word heading the row lists under
	Args    string // positionals after the name, shown on the subcommand's own page
	Summary string
	Run     Handler
	Alias   string // second spelling for the same handler; never listed
	// Unlisted routes a spelling that programs already running still call, and keeps it off the help page.
	Unlisted bool
}

// Spec is one verb's page: its help, dispatch table and completion all come from this one value.
type Spec struct {
	Name       string      // the words after claude-code: "vault", "agents claims"
	Synopsis   []string    // usage lines after the name; empty means the generated one
	Commands   []Command   // one level only; below it a spec sets modes
	Rows       []menu.Item // listed rows that are arguments, not subcommands (doctor's areas)
	Flags      []HelpRow   // FLAGS rows no flag.FlagSet at this level declares
	Notes      []string
	ValueFlags []string
	Fallback   Handler // runs when no subcommand is named (nil = usage error)
	base       string  // the verb's own name when this spec was placed under another (see under)
	Bare       bool    // the fallback is the verb's own flag form: it takes every other word and prints -h
	Modes      bool    // commands are picked by --name: below a subcommand there are only flags
}

// FromSpec is the verb whose help, dispatch and completion all come from spec.
func FromSpec(summary string, spec func() Spec) Verb {
	return Verb{
		Name:    spec().Name,
		Summary: summary,
		Run: func(ctx context.Context, args []string, streams IO) int {
			return Dispatch(ctx, args, streams, spec())
		},
		Spec: spec,
	}
}

// Under is the spec one level below parent: its commands are picked by mode flags, as nothing nests deeper.
func (s Spec) Under(parent string) Spec {
	s.base, s.Name, s.Modes, s.Synopsis = s.Name, parent+" "+s.Name, true, nil
	return s
}

func (s Spec) Find(name string) (Handler, bool) {
	for _, c := range s.Commands {
		if name != "" && (c.Name == name || c.Alias == name) {
			return c.Run, true
		}
	}
	return nil, false
}

func Dispatch(ctx context.Context, args []string, streams IO, s Spec) int {
	if s.base != "" { // the handlers name themselves by the verb's own spelling; show this level's instead
		streams.usageFix = s.respell
	}
	if s.Modes {
		if run, rest, ok := s.takeMode(args); ok {
			return run(ctx, rest, streams)
		}
	}
	sub, rest, help := ExtractSubcommand(args, s.ValueFlags)
	run, known := s.Find(sub)
	switch {
	case known: // at a modes level this is the pre-flag spelling, run instead of refused
		return run(ctx, rest, streams)
	case help && s.Bare && sub == "":
		return s.Fallback(ctx, args, streams)
	case sub == "help" || help:
		PaintUsage(streams.Out, s.Help)
		return ExitOK
	case s.Fallback != nil && (sub == "" || s.Modes || s.Bare):
		return s.Fallback(ctx, args, streams)
	case sub != "":
		fmt.Fprintf(streams.Err, "claude-code %s: unknown subcommand %q\n\n", s.Name, sub)
	}
	PaintUsage(streams.Err, s.Help)
	return ExitUsage
}

// respell turns "claude-code graph check" into "claude-code agents graph --check" for every command of the spec.
func (s Spec) respell(text string) string {
	pairs := make([]string, 0, 2*len(s.Commands))
	for _, c := range s.Commands {
		pairs = append(pairs, "claude-code "+s.base+" "+c.Name, "claude-code "+s.Name+" --"+c.Name)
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

// Usage is one subcommand's usage line, built from its row; an unknown name gets the verb page.
func (s Spec) Usage(name string) func(io.Writer) {
	for _, c := range s.Commands {
		if c.Name != name {
			continue
		}
		if s.Modes {
			name = "--" + name
		}
		return UsageLine(strings.TrimSpace("claude-code " + s.Name + " " + name + " " + c.Args))
	}
	return s.Help
}

// takeMode finds the first --name that picks a command and returns its handler with that flag removed.
func (s Spec) takeMode(args []string) (Handler, []string, bool) {
	for i, arg := range args {
		if arg == "--" {
			break
		}
		name, isFlag := strings.CutPrefix(arg, "--")
		run, ok := s.Find(name)
		if !ok || !isFlag {
			continue
		}
		// `graph --sync skip` is the value flag, `graph --sync` the subcommand: a value follows only the flag.
		if slices.Contains(s.ValueFlags, name) && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			continue
		}
		return run, slices.Concat(args[:i], args[i+1:]), true
	}
	return nil, nil, false
}

// Help writes the page in the main menu's layout: usage lines, grouped rows A to Z, then notes.
func (s Spec) Help(w io.Writer) {
	synopsis := s.Synopsis
	if len(synopsis) == 0 {
		synopsis = []string{"<subcommand> [flags]", "<subcommand> -h"}
		if s.Modes {
			synopsis = []string{"[<mode flag>] [flags] [args]"}
		}
	}
	WriteHelpPage(w, s.Name, synopsis, s.Items(), s.Notes)
}

func (s Spec) Items() []menu.Item {
	items := slices.Clone(s.Rows)
	for _, c := range s.Commands {
		if c.Unlisted {
			continue
		}
		name := c.Name
		if s.Modes {
			name = "--" + name
		}
		items = append(items, menu.Item{Group: c.Group, Command: name, Summary: c.Summary})
	}
	return append(items, FlagItems(s.Flags)...)
}

func FlagItems(rows []HelpRow) []menu.Item { return GroupItems(FlagsGroup, rows) }

// GroupItems lists rows under one heading.
func GroupItems(group string, rows []HelpRow) []menu.Item {
	items := make([]menu.Item, 0, len(rows))
	for _, r := range rows {
		items = append(items, menu.Item{Group: group, Command: r.Name, Summary: r.Summary})
	}
	return items
}

// WriteHelpPage is the one layout of every help page below the main menu; plain text, painted by PaintUsage.
func WriteHelpPage(w io.Writer, name string, synopsis []string, items []menu.Item, notes []string) {
	for i, line := range synopsis {
		label := "usage:"
		if i > 0 {
			label = "      "
		}
		fmt.Fprintln(w, strings.TrimRight(fmt.Sprintf("%s claude-code %s %s", label, name, line), " "))
	}
	if len(items) > 0 {
		fmt.Fprintln(w)
		_, _ = io.WriteString(w, menu.Render(SortItems(items), helpWidth, false)) // help output has no fallback channel
	}
	if len(notes) > 0 {
		fmt.Fprintln(w)
	}
	for _, n := range notes {
		fmt.Fprintln(w, n)
	}
}

// SortItems orders groups A to Z with FLAGS last, and the rows of each group A to Z; headings go upper case.
func SortItems(items []menu.Item) []menu.Item {
	out := slices.Clone(items)
	for i := range out {
		out[i].Group = strings.ToUpper(cmp.Or(out[i].Group, menu.DefaultGroup))
	}
	group := func(it menu.Item) string {
		if it.Group == FlagsGroup {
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

// WithFlags is the page with fs's flags as its FLAGS group: the bare form of a verb lists what it really parses.
func (s Spec) WithFlags(fs *flag.FlagSet) Spec {
	s.Flags = FlagRows(fs)
	return s
}

// flagPage adds the FLAGS group read from fs to a usage line, so no subcommand page lists its flags by hand.
func flagPage(fs *flag.FlagSet, usage func(io.Writer)) func(io.Writer) {
	return func(w io.Writer) {
		var page strings.Builder
		usage(&page)
		items := FlagItems(FlagRows(fs))
		if len(items) == 0 || strings.Contains(page.String(), "\n"+FlagsGroup+"\n") {
			_, _ = io.WriteString(w, page.String()) // the page has no flags, or already lists them
			return
		}
		_, _ = io.WriteString(w, usageWithoutFlags(page.String())) // help output has no fallback channel
		fmt.Fprintln(w)
		_, _ = io.WriteString(w, menu.Render(SortItems(items), helpWidth, false))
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

// FlagRows lists a FlagSet's flags as FLAGS rows, for a page whose subcommands all share them.
func FlagRows(fs *flag.FlagSet) []HelpRow {
	var rows []HelpRow
	fs.VisitAll(func(f *flag.Flag) { rows = append(rows, HelpRow{"--" + f.Name, flagSummary(f)}) })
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

// SubUsage is a subcommand's usage line: the FlagSet's name is its path and args are its positionals.
func SubUsage(fs *flag.FlagSet, args string) func(io.Writer) {
	return UsageLine(strings.TrimSpace("claude-code " + fs.Name() + " " + args))
}

func UsageLine(line string) func(io.Writer) {
	return func(w io.Writer) { fmt.Fprintln(w, "usage: "+line) }
}
