// Command .hookd runs the hook handlers for one event; it always exits 0 so a hook fault never stops the agent.
package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/engine"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// emptyReply is what the agent gets when the engine itself failed: a valid document with no effect.
const emptyReply = "{}\n"

func main() {
	run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
}

// run writes stdout exactly once, at the end, so the recover path can never follow a partial document.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) {
	defer func() {
		if p := recover(); p != nil {
			warn(stderr, "panic: %v", p)
			emit(stdout, stderr, []byte(emptyReply))
		}
	}()
	eventName := ""
	if len(args) > 0 {
		eventName = args[0]
	}
	if eventName == "--events" {
		printEvents(stdout, defaultHandlers(paths.StateDir()))
		return
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		warn(stderr, "read stdin: %v", err)
	}
	in, err := engine.ParseInput(eventName, raw)
	if err != nil {
		warn(stderr, "%v", err)
	}
	res := wireRunner(paths.StateDir()).Run(context.Background(), in)
	for _, warning := range res.Warnings {
		warn(stderr, "%s", warning)
	}
	for _, r := range res.Runs {
		if r.Error != "" {
			warn(stderr, "hook %s: %s", r.Module, r.Error)
		}
	}
	doc, err := engine.Render(res)
	if err != nil {
		warn(stderr, "%v", err)
		doc = []byte(emptyReply)
	}
	emit(stdout, stderr, doc)
}

func emit(stdout, stderr io.Writer, doc []byte) {
	if _, err := stdout.Write(doc); err != nil {
		warn(stderr, "write stdout: %v", err)
	}
}

// warn has nowhere left to report a failed stderr write, so that error is dropped.
func warn(stderr io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(stderr, ".hookd: "+format+"\n", args...)
}

// canonicalEvents mirrors the engine's known-event order, which the engine does not export.
var canonicalEvents = []event.HookEvent{
	event.SessionStart, event.UserPromptSubmit, event.PreToolUse, event.PostToolUse, event.SubagentStart,
	event.SubagentStop, event.PreCompact, event.Stop, event.Notification,
}

// printEvents lists, one per line, the events at least one handler declares; install seeds settings.json from it.
func printEvents(stdout io.Writer, handlers []event.HookHandler) {
	declared := map[event.HookEvent]bool{}
	for _, h := range handlers {
		for _, ev := range h.Events() {
			declared[ev] = true
		}
	}
	for _, ev := range canonicalEvents {
		if declared[ev] {
			_, _ = fmt.Fprintln(stdout, ev)
		}
	}
}
