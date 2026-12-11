// Package verb is the kit every verb is built from: streams, exit codes, the help and dispatch spec, flags, output.
package verb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/ansi"
)

// IO bundles standard streams for a CLI invocation so verbs avoid global stdio.
type IO struct {
	In  io.Reader
	Out io.Writer
	Err io.Writer
	// usageFix rewrites a subcommand's help text: under agents a tool's subcommand is spelled as a mode flag.
	usageFix func(string) string
}

func (s IO) Normalized() IO {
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
	Spec    func() Spec // set by FromSpec; agents lists such a verb one level down, as mode flags
}

// PaintUsage writes one usage page to w in w's theme; every verb's help and usage error goes through it.
func PaintUsage(w io.Writer, usage func(io.Writer)) {
	var page bytes.Buffer
	usage(&page)
	_, _ = io.WriteString(w, ansi.ThemeFor(w).Help(page.String())) // help output has no fallback channel
}

// Exit codes returned by CLI verbs.
const (
	ExitOK      = 0
	ExitRuntime = 1
	ExitUsage   = 2
)

func ParseFlags(fs *flag.FlagSet, args []string, streams IO, usage func(io.Writer)) ([]string, int) {
	reordered := reorderFlags(fs, args)
	if err := fs.Parse(reordered); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			PaintUsage(streams.Out, streams.fixUsage(flagPage(fs, usage)))
			return nil, ExitOK
		}
		fmt.Fprintf(streams.Err, "claude-code %s: %v\n\n", fs.Name(), err)
		PaintUsage(streams.Err, streams.fixUsage(usage))
		return nil, ExitUsage
	}
	return fs.Args(), -1
}

// ExtractSubcommand finds the first non-flag token while skipping values of known value flags.
func ExtractSubcommand(args []string, valueFlags []string) (sub string, rest []string, help bool) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if arg == "-h" || arg == "--help" {
			help = true
			continue
		}
		if arg != "-" && strings.HasPrefix(arg, "-") {
			if !strings.Contains(arg, "=") && slices.Contains(valueFlags, strings.TrimLeft(arg, "-")) {
				i++
			}
			continue
		}
		rest = make([]string, 0, len(args)-1)
		rest = append(rest, args[:i]...)
		rest = append(rest, args[i+1:]...)
		return arg, rest, help
	}
	return "", args, help
}

// reorderFlags moves flags ahead of positional arguments so flags work before or after targets.
func reorderFlags(fs *flag.FlagSet, args []string) []string {
	var flagArgs, posArgs []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			posArgs = append(posArgs, args[i+1:]...)
			break
		}
		if arg == "-" || !strings.HasPrefix(arg, "-") {
			posArgs = append(posArgs, arg)
			continue
		}
		flagArgs = append(flagArgs, arg)
		if strings.Contains(arg, "=") {
			continue
		}
		f := fs.Lookup(strings.TrimLeft(arg, "-"))
		if f == nil || IsBoolFlag(f) {
			continue
		}
		if i+1 < len(args) {
			i++
			flagArgs = append(flagArgs, args[i])
		}
	}
	if len(posArgs) == 0 {
		return flagArgs
	}
	out := make([]string, 0, len(flagArgs)+1+len(posArgs))
	out = append(out, flagArgs...)
	out = append(out, "--")
	out = append(out, posArgs...)
	return out
}

func IsBoolFlag(f *flag.Flag) bool {
	if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok {
		return bf.IsBoolFlag()
	}
	return false
}

type MultiStringFlag []string

func (m *MultiStringFlag) String() string { return strings.Join(*m, ",") }

func (m *MultiStringFlag) Set(val string) error {
	*m = append(*m, SplitCSV(val)...)
	return nil
}

func SplitCSV(raw string) []string {
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// CheckTextJSON rejects stray positionals (pos non-empty) and any --format other than text|json; -1 means ok.
func CheckTextJSON(streams IO, cmd string, pos []string, format string) int {
	if len(pos) > 0 {
		fmt.Fprintf(streams.Err, "claude-code %s: unexpected arguments %q\n", cmd, pos)
		return ExitUsage
	}
	if format != "text" && format != "json" {
		fmt.Fprintf(streams.Err, "claude-code %s: invalid --format %q (want text|json)\n", cmd, format)
		return ExitUsage
	}
	return -1
}

func WriteJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}

func WriteJSONExit(streams IO, v any) int {
	if err := WriteJSON(streams.Out, v); err != nil {
		fmt.Fprintf(streams.Err, "claude-code: encode json: %v\n", err)
		return ExitRuntime
	}
	return ExitOK
}

func WriteLine(w io.Writer, s string) {
	if s == "" {
		return
	}
	if strings.HasSuffix(s, "\n") {
		_, _ = io.WriteString(w, s)
		return
	}
	_, _ = io.WriteString(w, s+"\n")
}

func FailRuntime(streams IO, cmd string, err error) int {
	fmt.Fprintf(streams.Err, "claude-code %s: %v\n", cmd, err)
	return ExitRuntime
}

func NonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func OneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// StreamEnv opts long-running verbs into live human progress on stderr when set to 1, on or true.
const StreamEnv = "CLAUDE_CODE_STREAM"

// StreamEnabled reports whether --stream was passed or CLAUDE_CODE_STREAM enables live progress.
func StreamEnabled(flagOn bool) bool {
	if flagOn {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv(StreamEnv))) {
	case "1", "on", "true":
		return true
	}
	return false
}
