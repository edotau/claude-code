package cli

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/verb"
)

// The binary is ${COMP_WORDS[@]:0:1}, not [0]: zsh arrays start at 1 and only the slice form is 0-based in both.
const bashCompletionScript = `# claude-code bash completion; candidates come from the binary itself
_claude_code() {
  local IFS=$'\n'
  COMPREPLY=( $("${COMP_WORDS[@]:0:1}" __complete "${COMP_WORDS[@]:1:COMP_CWORD}" 2>/dev/null) )
}
complete -o default -F _claude_code claude-code
`

const zshCompletionScript = `# claude-code zsh completion through bashcompinit
autoload -U +X bashcompinit && bashcompinit
` + bashCompletionScript

// Under "Subcommands:" a name may be followed by one space (arguments); elsewhere only an aligned table row counts.
var (
	subcommandLine = regexp.MustCompile(`^  ([a-z][a-z0-9-]*)(?: |$)`)
	tableRow       = regexp.MustCompile(`^  ([a-z][a-z0-9-]*) {2,}\S`)
	usageChoice    = regexp.MustCompile(`^[Uu]sage: claude-code [a-z -]*[\[<]([a-z]+(?:\|[a-z]+)+)[\]>]`)
	flagToken      = regexp.MustCompile(`--[a-z][a-z0-9-]*`)
)

// withCompletion registers the completion and __complete verbs in byName only, so menus skip both.
func (a *App) withCompletion() *App {
	return a.withHidden(
		verb.Verb{Name: "completion", Summary: "print or install shell completion (bash|zsh)", Run: runCompletion},
		verb.Verb{Name: "__complete", Summary: "print completion candidates", Run: a.runComplete},
	)
}

func runCompletion(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("completion", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	install := fs.Bool("install", false, "write the bash script under XDG_DATA_HOME")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code completion [bash|zsh] [--install]"))
	if code != -1 {
		return code
	}
	shell := "bash"
	if len(pos) > 1 || (len(pos) == 1 && pos[0] != "bash" && pos[0] != "zsh") {
		fmt.Fprintf(streams.Err, "claude-code completion: want bash or zsh, got %q\n", pos)
		return verb.ExitUsage
	}
	if len(pos) == 1 {
		shell = pos[0]
	}
	if *install {
		return installCompletion(streams)
	}
	if shell == "zsh" {
		fmt.Fprint(streams.Out, zshCompletionScript)
		return verb.ExitOK
	}
	fmt.Fprint(streams.Out, bashCompletionScript)
	return verb.ExitOK
}

// installCompletion writes the bash script where bash-completion loads it; it never touches an rc file.
func installCompletion(streams verb.IO) int {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return verb.FailRuntime(streams, "completion", err)
		}
		base = filepath.Join(home, ".local", "share")
	}
	path := filepath.Join(base, "bash-completion", "completions", "claude-code")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return verb.FailRuntime(streams, "completion", err)
	}
	if err := os.WriteFile(path, []byte(bashCompletionScript), 0o644); err != nil {
		return verb.FailRuntime(streams, "completion", err)
	}
	fmt.Fprintf(streams.Out, "wrote %s\n", path)
	fmt.Fprintln(streams.Out, "zsh: add this line to ~/.zshrc yourself: source <(claude-code completion zsh)")
	return verb.ExitOK
}

// runComplete always exits 0: a completion must never print an error into the prompt.
func (a *App) runComplete(ctx context.Context, args []string, streams verb.IO) int {
	if len(args) == 0 {
		args = []string{""}
	}
	for _, c := range a.candidates(ctx, args[:len(args)-1], args[len(args)-1]) {
		fmt.Fprintln(streams.Out, c)
	}
	return verb.ExitOK
}

// candidates lists names or flags for cur given the words typed before it.
func (a *App) candidates(ctx context.Context, prev []string, cur string) []string {
	var pool []string
	switch {
	case len(prev) == 0:
		pool = append(a.verbPool(cur), "help", "menu", "version")
	case prev[0] == "help" && len(prev) == 1:
		pool = a.verbPool(cur)
	default:
		pool = a.helpCandidates(ctx, prev, strings.HasPrefix(cur, "-"))
	}
	out := make([]string, 0, len(pool))
	for _, p := range pool {
		if strings.HasPrefix(p, cur) {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// verbPool is the menu verbs, plus the hidden ones once a prefix is typed, so `ag<TAB>` finds agents, not files.
func (a *App) verbPool(cur string) []string {
	names := make([]string, 0, len(a.byName)+3)
	for _, v := range a.verbs {
		names = append(names, v.Name)
	}
	if cur == "" {
		return names
	}
	for name := range a.byName {
		if !strings.HasPrefix(name, "__") {
			names = append(names, name)
		}
	}
	return names
}

// helpCandidates descends only through words a help listed as subcommands, so a typed argument is never executed.
func (a *App) helpCandidates(ctx context.Context, prev []string, flags bool) []string {
	if _, ok := a.byName[prev[0]]; (!ok && prev[0] != "menu") || prev[0] == "__complete" {
		return nil
	}
	path := []string{prev[0]}
	text := a.helpText(ctx, path)
	names := subcommandNames(text, "")
	for _, w := range prev[1:] {
		if w == "--" {
			return nil
		}
		if !slices.Contains(names, w) {
			continue
		}
		path = append(path, w)
		next := a.helpText(ctx, path)
		// A subcommand that prints its parent's usage owns only the two-word rows that start with its name.
		under := w
		if next != text {
			under = ""
		}
		names, text = subcommandNames(next, under), next
	}
	if flags {
		return flagToken.FindAllString(text, -1)
	}
	return names
}

// helpText runs path with -h in-process (empty stdin, stderr dropped) and strips colour a forced theme may add.
func (a *App) helpText(ctx context.Context, path []string) string {
	var buf bytes.Buffer
	a.Run(ctx, append(slices.Clone(path), "-h"), verb.IO{In: strings.NewReader(""), Out: &buf, Err: io.Discard})
	return ansi.Strip(buf.String())
}

// subcommandNames reads table rows and a leading <a|b> usage choice; under limits it to rows "  under name ...".
func subcommandNames(help, under string) []string {
	var names []string
	if m := usageChoice.FindStringSubmatch(help); m != nil && under == "" {
		names = strings.Split(m[1], "|")
	}
	row := tableRow
	for line := range strings.SplitSeq(help, "\n") {
		switch {
		case strings.HasPrefix(line, "Subcommands:"):
			row = subcommandLine
			continue
		case strings.TrimSpace(line) == "":
			row = tableRow
			continue
		}
		if under != "" {
			rest, ok := strings.CutPrefix(line, "  "+under+" ")
			if !ok {
				continue
			}
			line = "  " + rest
		}
		if m := row.FindStringSubmatch(line); m != nil {
			names = append(names, m[1])
		}
	}
	return names
}
