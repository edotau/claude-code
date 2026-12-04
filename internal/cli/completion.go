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
	"sort"
	"strings"
)

const bashCompletionScript = `# claude-code bash completion; candidates come from the binary itself
_claude_code() {
  local IFS=$'\n'
  COMPREPLY=( $("${COMP_WORDS[0]}" __complete "${COMP_WORDS[@]:1:COMP_CWORD}" 2>/dev/null) )
}
complete -o default -F _claude_code claude-code
`

const zshCompletionScript = `# claude-code zsh completion through bashcompinit
autoload -U +X bashcompinit && bashcompinit
` + bashCompletionScript

var (
	subcommandLine = regexp.MustCompile(`^  ([a-z][a-z0-9-]*)(?: |$)`)
	flagToken      = regexp.MustCompile(`--[a-z][a-z-]*`)
)

// withCompletion registers the visible completion verb and the hidden __complete verb (byName only, so menus skip it).
func (a *App) withCompletion() *App {
	vis := Verb{Name: "completion", Summary: "print or install shell completion (bash|zsh)", Run: runCompletion}
	hidden := Verb{Name: "__complete", Summary: "print completion candidates", Run: a.runComplete}
	a.verbs = append(a.verbs, vis)
	a.byName[vis.Name] = vis
	a.byName[hidden.Name] = hidden
	return a
}

func runCompletion(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("completion", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	install := fs.Bool("install", false, "write the bash script under XDG_DATA_HOME")
	pos, code := parseFlags(fs, args, streams, usageLine("claude-code completion [bash|zsh] [--install]"))
	if code != -1 {
		return code
	}
	shell := "bash"
	if len(pos) > 1 || (len(pos) == 1 && pos[0] != "bash" && pos[0] != "zsh") {
		fmt.Fprintf(streams.Err, "claude-code completion: want bash or zsh, got %q\n", pos)
		return ExitUsage
	}
	if len(pos) == 1 {
		shell = pos[0]
	}
	if *install {
		return installCompletion(streams)
	}
	if shell == "zsh" {
		fmt.Fprint(streams.Out, zshCompletionScript)
		return ExitOK
	}
	fmt.Fprint(streams.Out, bashCompletionScript)
	return ExitOK
}

// installCompletion writes the bash script where bash-completion loads it; it never touches an rc file.
func installCompletion(streams IO) int {
	base := os.Getenv("XDG_DATA_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return failRuntime(streams, "completion", err)
		}
		base = filepath.Join(home, ".local", "share")
	}
	path := filepath.Join(base, "bash-completion", "completions", "claude-code")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return failRuntime(streams, "completion", err)
	}
	if err := os.WriteFile(path, []byte(bashCompletionScript), 0o644); err != nil {
		return failRuntime(streams, "completion", err)
	}
	fmt.Fprintf(streams.Out, "wrote %s\n", path)
	fmt.Fprintln(streams.Out, "zsh: add this line to ~/.zshrc yourself: source <(claude-code completion zsh)")
	return ExitOK
}

// runComplete always exits 0: a completion must never print an error into the prompt.
func (a *App) runComplete(ctx context.Context, args []string, streams IO) int {
	if len(args) == 0 {
		args = []string{""}
	}
	for _, c := range a.candidates(ctx, args[:len(args)-1], args[len(args)-1]) {
		fmt.Fprintln(streams.Out, c)
	}
	return ExitOK
}

// candidates lists names or flags for cur given the words typed before it.
func (a *App) candidates(ctx context.Context, prev []string, cur string) []string {
	var pool []string
	switch {
	case len(prev) == 0:
		pool = a.topLevelNames()
	case !a.completable(prev):
		return nil
	case prev[0] == "completion":
		pool = []string{"bash", "zsh", "--install"}
	default:
		pool = helpCandidates(ctx, a, prev, strings.HasPrefix(cur, "-"))
	}
	var out []string
	for _, p := range pool {
		if strings.HasPrefix(p, cur) {
			out = append(out, p)
		}
	}
	return out
}

// completable keeps routing flags and built-in words from running anything in-process.
func (a *App) completable(prev []string) bool {
	if _, ok := a.byName[prev[0]]; !ok || prev[0] == "__complete" {
		return false
	}
	for _, w := range prev {
		if w == "--host" || w == "--remote" || w == "-h" || w == "--help" {
			return false
		}
	}
	return true
}

func (a *App) topLevelNames() []string {
	names := []string{"help", "menu", "version"}
	for _, v := range a.verbs {
		names = append(names, v.Name)
	}
	sort.Strings(names)
	return names
}

// helpCandidates runs the verb with -h in-process (empty stdin, stderr dropped) and parses what it printed.
func helpCandidates(ctx context.Context, a *App, prev []string, flags bool) []string {
	var buf bytes.Buffer
	words := append(append([]string{}, prev...), "-h")
	a.Run(ctx, words, IO{In: strings.NewReader(""), Out: &buf, Err: io.Discard})
	if flags {
		return uniqueMatches(flagToken.FindAllString(buf.String(), -1))
	}
	var names []string
	in := false
	for _, line := range strings.Split(buf.String(), "\n") {
		switch {
		case strings.HasPrefix(line, "Subcommands:"):
			in = true
		case strings.TrimSpace(line) == "":
			in = false
		case in:
			if m := subcommandLine.FindStringSubmatch(line); m != nil {
				names = append(names, m[1])
			}
		}
	}
	return uniqueMatches(names)
}

func uniqueMatches(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
