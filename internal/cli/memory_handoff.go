package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/memory"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// handoffFormats are the renderings `memory handoff` prints.
var handoffFormats = []string{"json", "md", "brief"}

// handoffFlags are the completion flags of `memory handoff`; write and show share one flag set.
func handoffFlags() []helptext.Flag {
	return []helptext.Flag{helptext.Plain("session"), helptext.ValuedFlag("format", func() []string { return handoffFormats }),
		helptext.Plain("file"), helptext.Plain("commit")}
}

// cmdMemoryHandoff is `memory handoff write|show|resume`: the typed session handoff, merged and rendered by Go.
func cmdMemoryHandoff(args []string) int {
	if len(args) == 0 || isHelpVerb(args[0]) {
		memorySubPage("handoff").Fprint(os.Stderr)
		return 0
	}
	sub := args[0]
	if sub != "write" && sub != "show" && sub != "resume" {
		return helptext.FailUsage("memory handoff: unknown subcommand %q (write|show|resume)", sub)
	}
	fs := memoryFlagSet("handoff")
	session := fs.String("session", os.Getenv(paths.SessionIDEnv), "session id (default: this session)")
	format := fs.String("format", "md", "output: json, md or brief (newest work rows only)")
	file := fs.String("file", "", "write: JSON to merge, a Handoff or with --commit a leaf's Handback (default: stdin)")
	commit := fs.String("commit", "", "write: the input is a leaf's typed hand-back made at this commit")
	if code, done := memoryParseNoArgs(fs, "handoff "+sub, args[1:]); done {
		return code
	}
	if !slices.Contains(handoffFormats, *format) { // checked before write stores anything
		return helptext.FailUsage("memory handoff: --format %q: want json, md or brief", *format)
	}
	if *session == "" {
		return helptext.FailUsage("memory handoff: give --session (no session id in the environment)")
	}
	h, _, err := memory.LoadHandoff(*session)
	if sub == "write" {
		h, err = handoffWrite(*session, *file, *commit)
	}
	if err != nil {
		return helptext.Fail("memory handoff %s: %v", sub, err)
	}
	if h.Session == "" {
		return helptext.Fail("memory handoff %s: no typed handoff stored for session %s", sub, *session)
	}
	if sub == "resume" { // drift goes to stderr under json so stdout stays one document
		cwd, _ := os.Getwd()
		out := io.Writer(os.Stdout)
		if *format == "json" {
			out = os.Stderr
		}
		for _, line := range memory.Drift(h, cwd) {
			_, _ = fmt.Fprintln(out, line)
		}
	}
	return printHandoff(h, *format)
}

// handoffWrite merges the JSON input into the session's stored handoff and returns the result.
func handoffWrite(session, file, commit string) (memory.Handoff, error) {
	in := io.Reader(os.Stdin)
	if file != "" {
		f, err := os.Open(file)
		if err != nil {
			return memory.Handoff{}, err
		}
		defer func() { _ = f.Close() }()
		in = f
	}
	var next memory.Handoff
	dec := json.NewDecoder(in)
	if commit != "" {
		var hb wire.Handback
		if err := dec.Decode(&hb); err != nil {
			return memory.Handoff{}, fmt.Errorf("hand-back input: %w", err)
		}
		next = memory.HandbackDelta(hb, commit, time.Now())
	} else if err := dec.Decode(&next); err != nil {
		return memory.Handoff{}, fmt.Errorf("handoff input: %w", err)
	}
	// A second value or stray text after the first: storing half the input would report success.
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return memory.Handoff{}, errors.New("input holds more than one JSON value")
	}
	merged, _, err := memory.WriteSessionHandoff(session, next, time.Now())
	return merged, err
}

func printHandoff(h memory.Handoff, format string) int {
	switch format {
	case "json":
		return helptext.WriteJSONOrFail("memory handoff", h)
	}
	text := h.Brief(memory.HandoffBriefRows) // brief: the caller has already checked format against handoffFormats
	if format == "md" {
		text = h.Markdown()
	}
	if _, err := fmt.Print(text); err != nil { // a failed write must not exit 0 with half a handoff
		return helptext.Fail("memory handoff: %v", err)
	}
	return 0
}
