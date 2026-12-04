package shellwrap

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/shell"
)

// segFacts is what the rules read about one command segment, past env assignments and wrappers.
type segFacts struct {
	tool         string
	args         []string
	sub          string
	unclassified bool // git's subcommand is hidden behind an option the parser does not know
	wrappers     []string
	progStart    int   // byte offset of the program word in the line, -1 when the segment has none
	argStarts    []int // byte offset of each word in args
}

// factsOf reads one segment; redirect targets are dropped so they never pose as arguments.
func factsOf(seg shell.Segment) segFacts {
	words, starts := cmdWords(seg)
	u := shell.Unwrap(words)
	f := segFacts{tool: u.Base, args: u.Args, wrappers: u.Wrappers, progStart: -1}
	if u.Base == "" {
		return f
	}
	prog := len(words) - len(u.Args) - 1
	f.progStart, f.argStarts = starts[prog], starts[prog+1:]
	if u.Base == "git" {
		inv, ok := shell.ParseGit(words)
		f.sub, f.unclassified = inv.Subcommand, !ok
		return f
	}
	for _, a := range u.Args {
		if !strings.HasPrefix(a, "-") {
			f.sub = a
			break
		}
	}
	return f
}

// cmdWords lists a segment's command words and their offsets; the lexer keeps redirect targets as words.
func cmdWords(seg shell.Segment) (words []string, starts []int) {
	skipNext := false
	for _, tok := range seg.Tokens {
		switch tok.Kind {
		case shell.TokenWord:
			if skipNext {
				skipNext = false
				continue
			}
			words = append(words, tok.Text)
			starts = append(starts, tok.Start)
		case shell.TokenRedirect, shell.TokenHeredoc:
			skipNext = strings.ContainsAny(tok.Raw[len(tok.Raw)-1:], "<>|")
		}
	}
	return words, starts
}

// lineReason is the reason the whole line runs as typed before any rule is read, else "".
func lineReason(segs []shell.Segment) ReasonCode {
	for _, seg := range segs {
		words, _ := cmdWords(seg)
		switch {
		case seg.HasSubshell:
			return ReasonSubstitution
		case envAltered(words):
			return ReasonEnvAltered
		case sources(words):
			return ReasonSourceInLine
		}
	}
	return ""
}

// sources reports source, "." or eval: they run commands the line does not show.
func sources(words []string) bool {
	u := shell.Unwrap(words)
	return u.Base == "source" || u.Base == "." || u.Base == "eval"
}

// envAltered reports a segment that assigns, exports, unsets or clears PATH or HOME; over-matching is safe.
func envAltered(words []string) bool {
	if len(words) == 0 {
		return false
	}
	verb := slices.Contains([]string{"export", "unset", "readonly", "declare", "typeset", "local"}, words[0])
	for i, w := range words {
		name, _, assign := strings.Cut(w, "=")
		if isPathOrHome(name) && (assign || i > 0 && verb) {
			return true
		}
	}
	return filepath.Base(words[0]) == "env" && envClears(words[1:])
}

// envClears reports env options that empty the environment or unset PATH or HOME.
func envClears(args []string) bool {
	for i, w := range args {
		if v, ok := strings.CutPrefix(w, "--unset="); ok {
			w = v
		} else if (w == "-u" || w == "--unset") && i+1 < len(args) {
			w = args[i+1]
		}
		if w == "-i" || w == "-" || w == "--ignore-environment" || isPathOrHome(w) {
			return true
		}
	}
	return false
}

func isPathOrHome(w string) bool { return w == "PATH" || w == "HOME" }

// stdoutRedirected reports a redirect of stdout (> f, >> f, >&2, &> f): rtk would drop or misplace the output.
func stdoutRedirected(seg shell.Segment) bool {
	for _, tok := range seg.Tokens {
		if tok.Kind != shell.TokenRedirect {
			continue
		}
		fd := strings.TrimLeft(tok.Raw, "0123456789")
		digits := tok.Raw[:len(tok.Raw)-len(fd)]
		if strings.HasPrefix(fd, "&>") || strings.HasPrefix(fd, ">") && (digits == "" || digits == "1") {
			return true
		}
	}
	return false
}

// pipeAllowed reports whether segment i may be wrapped at its pipeline position.
func pipeAllowed(p PipeSafety, segs []shell.Segment, i int) bool {
	producer := isPipeOp(segs[i].Op)
	consumer := i > 0 && isPipeOp(segs[i-1].Op)
	switch p {
	case PipeBoth:
		return true
	case PipeProducer:
		return !consumer
	default:
		return !producer && !consumer
	}
}

func isPipeOp(op string) bool { return op == "|" || op == "|&" }
