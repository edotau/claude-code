package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/openitems"
	"github.com/edotau/claude-code/internal/hooks/hold"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/statefile"
	"github.com/edotau/claude-code/internal/verb"
)

// NewItemsVerb is `claude-code items`: the session's open items, which hold its Stop until each is done or waiting.
func NewItemsVerb() verb.Verb {
	return verb.FromSpec("list, add and close this session's open items (Stop holds while one is open)", itemsSpec)
}

func itemsSpec() verb.Spec {
	run := func(s openitems.State) verb.Handler {
		return func(_ context.Context, args []string, streams verb.IO) int { return runItemsSet(s, args, streams) }
	}
	return verb.Spec{
		Name:       "items",
		ValueFlags: []string{"session", "reason", "format"},
		Commands: []verb.Command{
			{Name: "list", Group: "ITEMS", Summary: "list the session's items", Run: runItemsList},
			{Name: "add", Group: "ITEMS", Args: "<text>", Summary: "add an open item", Run: runItemsAdd},
			{Name: "done", Group: "ITEMS", Args: "<id>...", Summary: "mark items done", Run: run(openitems.StateDone)},
			{Name: "wait", Group: "ITEMS", Args: "<id>... --reason <why>", Summary: "mark items waiting on the owner",
				Run: run(openitems.StateWaiting)},
			{Name: "block", Group: "ITEMS", Args: "<id>... --reason <why>", Summary: "mark items blocked",
				Run: run(openitems.StateBlocked)},
		},
	}
}

// itemsFlags parses the shared flags; the session defaults to the calling agent's session id.
func itemsFlags(name string, args []string, streams verb.IO) (pos []string, session, reason, format string, code int) {
	fs := flag.NewFlagSet("items "+name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&session, "session", hostSessionID(), "session id")
	fs.StringVar(&reason, "reason", "", "why the item waits or is blocked")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code = verb.ParseFlags(fs, args, streams, verb.SubUsage(fs, ""))
	if code == -1 && session == "" {
		fmt.Fprintln(streams.Err, "claude-code items: no single session id in the environment; set --session")
		code = verb.ExitUsage
	}
	return pos, session, reason, format, code
}

// sessionEnvs are the variables each agent gives its shell commands with the session's id.
var sessionEnvs = []string{"CLAUDE_CODE_SESSION_ID", "CODEX_SESSION_ID", "OPENCODE_SESSION_ID", "ANTIGRAVITY_CONVERSATION_ID"}

// hostSessionID is the one session id the environment names; "" when agents are nested and several are set.
func hostSessionID() string {
	found := ""
	for _, name := range sessionEnvs {
		if id := os.Getenv(name); id != "" {
			if found != "" {
				return ""
			}
			found = id
		}
	}
	return found
}

func runItemsList(_ context.Context, args []string, streams verb.IO) int {
	pos, session, _, format, code := itemsFlags("list", args, streams)
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "items list", pos, format); code != -1 {
		return code
	}
	l, err := statefile.ReadOpenItems(hold.Dir(paths.StateDir()), session)
	if err != nil {
		return verb.FailRuntime(streams, "items list", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, l)
	}
	for _, it := range l.Items {
		line := fmt.Sprintf("%-4s %-8s %s", it.ID, it.State, it.Text)
		if it.Reason != "" {
			line += "  (" + it.Reason + ")"
		}
		fmt.Fprintln(streams.Out, line)
	}
	return 0
}

func runItemsAdd(_ context.Context, args []string, streams verb.IO) int {
	pos, session, _, _, code := itemsFlags("add", args, streams)
	if code != -1 {
		return code
	}
	dir := hold.Dir(paths.StateDir())
	l, err := statefile.ReadOpenItems(dir, session)
	if err != nil {
		return verb.FailRuntime(streams, "items add", err)
	}
	l, it, added := l.Add(strings.Join(pos, " "), "agent", time.Now())
	if it.ID == "" {
		return verb.FailRuntime(streams, "items add", errors.New("empty item text"))
	}
	if added {
		if err := statefile.WriteOpenItems(dir, l); err != nil {
			return verb.FailRuntime(streams, "items add", err)
		}
	}
	fmt.Fprintf(streams.Out, "%s open %s\n", it.ID, it.Text)
	return 0
}

func runItemsSet(s openitems.State, args []string, streams verb.IO) int {
	pos, session, reason, _, code := itemsFlags(string(s), args, streams)
	if code != -1 {
		return code
	}
	if len(pos) == 0 || (s != openitems.StateDone && strings.TrimSpace(reason) == "") {
		need := "item ids"
		if s != openitems.StateDone {
			need += " and --reason"
		}
		fmt.Fprintf(streams.Err, "claude-code items %s: need %s\n", s, need)
		return verb.ExitUsage
	}
	dir := hold.Dir(paths.StateDir())
	l, err := statefile.ReadOpenItems(dir, session)
	if err != nil {
		return verb.FailRuntime(streams, "items "+string(s), err)
	}
	for _, id := range pos {
		var ok bool
		if l, ok = l.Set(id, s, reason); !ok {
			return verb.FailRuntime(streams, "items "+string(s), fmt.Errorf("no item %q", id))
		}
	}
	if err := statefile.WriteOpenItems(dir, l); err != nil {
		return verb.FailRuntime(streams, "items "+string(s), err)
	}
	fmt.Fprintf(streams.Out, "%s %s\n", strings.Join(pos, " "), s)
	return 0
}
