// Command .hookd runs the hook handlers for one event; it always exits 0 so a hook fault never stops the agent.
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/hooks/claims"
	"github.com/edotau/claude-code/internal/hooks/engine"
	"github.com/edotau/claude-code/internal/hooks/rewrite"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// emptyReply is what the agent gets when the engine itself failed: a valid document with no effect.
const emptyReply = "{}\n"

// startNoticeAgents are the dialects whose SessionStart reply can carry the health notice ("" is Claude).
var startNoticeAgents = []string{"", "gemini", "codex", "opencode"}

func main() {
	run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
}

// run writes stdout exactly once, at the end, so the recover path can never follow a partial document.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) {
	agent, eventName, args := parseRunArgs(args)
	defer func() {
		if p := recover(); p != nil {
			warn(stderr, "panic: %v", p)
			emit(stdout, stderr, emptyFor(agent, eventName))
		}
	}()
	if listed(eventName, agent, stdout, stderr) || ranAside(args, stdin, stdout, stderr) {
		return
	}
	if len(args) > 1 && slices.Contains(args[1:], "--async") {
		emit(stdout, stderr, emptyFor(agent, eventName))
		return
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		warn(stderr, "read stdin: %v", err)
	}
	if tryDaemonIPC(paths.StateDir(), agent, eventName, raw, stdout, stderr) {
		return
	}
	in, err := engine.ParseInput(eventName, raw)
	if err != nil {
		warn(stderr, "%v", err)
	}
	if isFollowupPreInvocation(eventName, in) {
		emitFollowupInbox(agent, eventName, in, stdout, stderr)
		return
	}
	res := wireRunnerForEvent(paths.StateDir(), paths.ConfigDir(), agent, in.Event).Run(context.Background(), in)
	reportHookWarnings(stderr, res)
	if in.Event == event.SessionStart && slices.Contains(startNoticeAgents, agent) {
		note := startNotice(paths.StateDir(), paths.ConfigDir(), time.Now())
		res.SystemMessage = strings.TrimSpace(res.SystemMessage + "\n" + note)
	}
	doc, err := engine.RenderFor(agent, res)
	if err != nil {
		warn(stderr, "%v", err)
		doc = emptyFor(agent, eventName)
	}
	emit(stdout, stderr, doc)
}

func parseRunArgs(args []string) (agent, eventName string, rest []string) {
	agent = os.Getenv("CLAUDE_CODE_HOOK_AGENT")
	if len(args) > 0 && strings.HasPrefix(args[0], "--agent=") {
		agent = strings.TrimPrefix(args[0], "--agent=")
		args = args[1:]
	}
	if len(args) > 0 {
		eventName = args[0]
	}
	return agent, eventName, args
}

func reportHookWarnings(stderr io.Writer, res engine.Result) {
	for _, warning := range res.Warnings {
		warn(stderr, "%s", warning)
	}
	for _, r := range res.Runs {
		if r.Error != "" {
			warn(stderr, "hook %s: %s", r.Module, r.Error)
		}
	}
}

func isFollowupPreInvocation(eventName string, in event.HookInput) bool {
	return strings.EqualFold(eventName, "PreInvocation") && in.InvocationNum != nil && *in.InvocationNum > 0
}

// emitFollowupInbox delivers unread chatroom messages on mid-turn Antigravity steps without re-running guide/remember.
func emitFollowupInbox(agent, eventName string, in event.HookInput, stdout, stderr io.Writer) {
	dec, err := claims.New(claims.Options{StateDir: paths.StateDir(), Agent: agent}).Handle(context.Background(), in)
	if err != nil || dec.AdditionalContext == "" {
		emit(stdout, stderr, emptyFor(agent, eventName))
		return
	}
	doc, err := engine.RenderFor(agent, engine.Result{Event: in.Event, AdditionalContext: dec.AdditionalContext})
	if err != nil {
		warn(stderr, "%v", err)
		doc = emptyFor(agent, eventName)
	}
	emit(stdout, stderr, doc)
}

// ranAside runs non-hook helper invocations: served-model, compact command, subagent drawer rows, detached capture.
func ranAside(args []string, stdin io.Reader, stdout, stderr io.Writer) bool {
	switch {
	case len(args) > 0 && args[0] == "--served-model":
		printServedModel(stdin, stdout, stderr)
	case len(args) > 0 && args[0] == "--compact-command":
		printCompactCommand(stdin, stdout, stderr)
	case len(args) > 0 && args[0] == "--subagent-statusline":
		printSubagentStatusLine(stdin, stdout, stderr)
	case len(args) > 1 && args[1] == detachedFlag:
		runDetachedRemember(args[0], stdin, stderr)
	default:
		return false
	}
	return true
}

// listed answers the two flags that describe the binary instead of running an event.
func listed(flag, agent string, stdout, stderr io.Writer) bool {
	switch flag {
	case "--events":
		printEvents(stdout, defaultHandlers(paths.StateDir()))
	case "--describe":
		printCatalog(stdout, stderr, paths.StateDir(), paths.ConfigDir(), agent)
	default:
		return false
	}
	return true
}

// printServedModel prints the served model id for an Agent PreToolUse payload whose description lacks one, or nothing.
func printServedModel(stdin io.Reader, stdout, stderr io.Writer) {
	raw, err := io.ReadAll(stdin)
	if err != nil {
		warn(stderr, "read stdin: %v", err)
		return
	}
	in, err := engine.ParseInput(string(event.PreToolUse), raw)
	if err != nil {
		warn(stderr, "%v", err)
		return
	}
	if !in.IsAgent() {
		return
	}
	if _, served, ok := rewrite.RewriteAgentDescription(in, paths.ConfigDir(), os.Getenv); ok {
		_, _ = fmt.Fprintln(stdout, served)
	}
}

// printCompactCommand prints the rtk form of a Bash PreToolUse payload's command, or nothing when it runs as written.
func printCompactCommand(stdin io.Reader, stdout, stderr io.Writer) {
	if !rewrite.CompactOn(os.Getenv) {
		return
	}
	raw, err := io.ReadAll(stdin)
	if err != nil {
		warn(stderr, "read stdin: %v", err)
		return
	}
	in, err := engine.ParseInput(string(event.PreToolUse), raw)
	if err != nil {
		warn(stderr, "%v", err)
		return
	}
	if line := rewrite.CompactCommand(in, rewrite.Options{}); line != "" {
		_, _ = fmt.Fprintln(stdout, line)
	}
}

// emptyFor returns a dialect-safe no-op reply; Gemini PreToolUse requires empty stdout (not "{}").
func emptyFor(agent, eventName string) []byte {
	if agent == "gemini" && eventName != string(event.PostToolUse) {
		return nil
	}
	if agent == "copilot" {
		return nil
	}
	return []byte(emptyReply)
}

func emit(stdout, stderr io.Writer, doc []byte) {
	if len(doc) == 0 {
		return
	}
	if _, err := stdout.Write(doc); err != nil {
		warn(stderr, "write stdout: %v", err)
	}
}

// warn has nowhere left to report a failed stderr write, so that error is dropped.
func warn(stderr io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(stderr, ".hookd: "+format+"\n", args...)
}

// printEvents lists, one per line, the events at least one handler declares; install seeds settings.json from it.
func printEvents(stdout io.Writer, handlers []event.HookHandler) {
	declared := map[event.HookEvent]bool{}
	for _, h := range handlers {
		for _, ev := range h.Events() {
			declared[ev] = true
		}
	}
	for _, ev := range event.HookEvent("").Known() {
		if declared[ev] {
			_, _ = fmt.Fprintln(stdout, ev)
		}
	}
}
