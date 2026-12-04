package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/coord"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// NewCoordVerb returns the top-level "coord" verb for messages, claims, asks and failures.
func NewCoordVerb() Verb {
	return Verb{
		Name:    "coord",
		Summary: "agent messages, advisory claims, asks and failures",
		Run:     runCoord,
	}
}

var coordValueFlags = []string{
	"from", "format", "type", "limit", "kind", "holder", "agent-id", "session", "subject", "log", "actor", "to", "text",
}

func runCoord(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "coord",
		valueFlags: coordValueFlags,
		subs: map[string]subVerbHandler{
			"msg":      runCoordMsg,
			"claims":   runCoordClaims,
			"asks":     runCoordAsks,
			"failures": runCoordFailures,
		},
		usage: printCoordUsage,
	})
}

func printCoordUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage: claude-code coord <subcommand> [flags] [args]")
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Subcommands:")
	fmt.Fprintln(w, "  msg       send (@to|#room text), read unread, or show history")
	fmt.Fprintln(w, "  claims    add|rm|ls advisory file, order and lane claims")
	fmt.Fprintln(w, "  asks      post|resolve|ls owner asks")
	fmt.Fprintln(w, "  failures  record|claim|resolve|ls shared failures")
}

func openCoordStore() *coord.Store {
	return coord.NewStore(paths.StateDir())
}

// --- coord msg ---

// coordMsgSchema versions the read/history JSON document; it matches the stored message records' schema.
const coordMsgSchema = 2

type coordMsgArgs struct {
	from, format, kind, to, text string
	limit                        int
}

func runCoordMsg(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("coord msg", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a coordMsgArgs
	fs.StringVar(&a.from, "from", "", "sender (send) or reader (unread) agent handle")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.StringVar(&a.kind, "type", "note", "message type (note|status|done|question|answer|...)")
	fs.StringVar(&a.to, "to", "", "target (@agent|#room), same as the leading positional")
	fs.StringVar(&a.text, "text", "", "message text, same as the trailing positionals; may start with a dash")
	fs.IntVar(&a.limit, "limit", 20, "history size when only a target is given")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code coord msg [@to|#room] [text...|-] [--to T] [--text S] --from <agent> [--type T] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "coord msg", nil, a.format); code != -1 {
		return code
	}
	store := openCoordStore()
	target, text := splitCoordTarget(pos)
	if a.to != "" {
		target = a.to
	}
	if a.text != "" {
		text = strings.TrimSpace(a.text)
	}
	if text == "-" {
		raw, err := io.ReadAll(io.LimitReader(streams.In, 1<<20))
		if err != nil {
			return failRuntime(streams, "coord msg", err)
		}
		text = strings.TrimSpace(string(raw))
	}
	switch {
	case text != "":
		return sendCoordMsg(store, a, target, text, streams)
	case target != "":
		msgs, err := store.History(target, a.limit)
		return renderCoordMsgs(streams, "coord msg", msgs, err, a.format)
	case a.from != "":
		msgs, err := store.Unread(a.from)
		return renderCoordMsgs(streams, "coord msg", msgs, err, a.format)
	}
	fmt.Fprintln(streams.Err, "claude-code coord msg: need --from to read, or a target and text to send")
	return ExitUsage
}

// splitCoordTarget separates a leading @agent or #room target from the message text.
func splitCoordTarget(pos []string) (target, text string) {
	if len(pos) > 0 && (strings.HasPrefix(pos[0], "@") || strings.HasPrefix(pos[0], "#")) {
		target, pos = pos[0], pos[1:]
	}
	return target, strings.TrimSpace(strings.Join(pos, " "))
}

func sendCoordMsg(store *coord.Store, a coordMsgArgs, target, text string, streams IO) int {
	if strings.TrimSpace(a.from) == "" {
		fmt.Fprintln(streams.Err, "claude-code coord msg: --from is required to send")
		return ExitUsage
	}
	kind := subagents.MessageType(a.kind)
	if !kind.IsValid() {
		fmt.Fprintf(streams.Err, "claude-code coord msg: invalid --type %q\n", a.kind)
		return ExitUsage
	}
	sent, err := store.SendMessage(subagents.Message{From: a.from, To: target, Type: kind, Text: text})
	if err != nil {
		return failRuntime(streams, "coord msg", err)
	}
	if a.format == "json" {
		return writeJSONExit(streams, sent)
	}
	fmt.Fprintf(streams.Out, "sent %s seq %d\n", sent.ID, sent.Seq)
	return ExitOK
}

func renderCoordMsgs(streams IO, cmd string, msgs []subagents.Message, err error, format string) int {
	if err != nil {
		return failRuntime(streams, cmd, err)
	}
	if format == "json" {
		return writeJSONExit(streams, map[string]any{"schema": coordMsgSchema, "messages": nonNilSlice(msgs)})
	}
	if len(msgs) == 0 {
		fmt.Fprintln(streams.Out, "no messages")
		return ExitOK
	}
	for _, m := range msgs {
		to := m.To
		if to == "" {
			to = "*"
		}
		head := fmt.Sprintf("%d %s %s -> %s [%s] ", m.Seq, coordClock(m.At), m.From, to, m.Type)
		fmt.Fprintln(streams.Out, truncate80(head+oneLine(m.Text), 80))
	}
	return ExitOK
}

// --- coord claims ---

func runCoordClaims(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "coord claims",
		valueFlags: coordValueFlags,
		subs: map[string]subVerbHandler{
			"add": runCoordClaimAdd,
			"rm":  runCoordClaimRm,
			"ls":  runCoordClaimLs,
		},
		fallback: runCoordClaimLs,
		usage: usageLine("claude-code coord claims [add <subject> [--kind file|order|lane] [--holder H]" +
			" | rm <id> | ls] [--format text|json]"),
	})
}

func runCoordClaimAdd(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("coord claims add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var kind, holder, agentID, format string
	fs.StringVar(&kind, "kind", "file", "claim kind (file|order|lane)")
	fs.StringVar(&holder, "holder", "", "claim holder (default: this process)")
	fs.StringVar(&agentID, "agent-id", "", "opaque subagent or dispatch id")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code coord claims add <subject>... [--kind file|order|lane] [--holder H] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "coord claims add", nil, format); code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code coord claims add: missing <subject>")
		return ExitUsage
	}
	store := openCoordStore()
	var conflicts []subagents.Claim
	for _, subject := range pos {
		c := subagents.Claim{Kind: subagents.ClaimKind(kind), Subject: subject, Holder: holder, AgentID: agentID}
		found, err := store.Claim(c)
		if err != nil {
			return failRuntime(streams, "coord claims add", err)
		}
		conflicts = append(conflicts, found...)
	}
	if format == "json" {
		return writeJSONExit(streams, map[string]any{"claimed": pos, "conflicts": nonNilSlice(conflicts)})
	}
	fmt.Fprintf(streams.Out, "claimed %d subject(s)\n", len(pos))
	for _, c := range conflicts {
		fmt.Fprintln(streams.Out, truncate80("conflict: "+formatCoordClaim(c), 80))
	}
	return ExitOK
}

func runCoordClaimRm(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("coord claims rm", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine("claude-code coord claims rm <id>... [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "coord claims rm", nil, *format); code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code coord claims rm: missing <id>")
		return ExitUsage
	}
	store := openCoordStore()
	for _, id := range pos {
		if err := store.Release(id); err != nil {
			return failRuntime(streams, "coord claims rm", err)
		}
	}
	if *format == "json" {
		return writeJSONExit(streams, map[string]any{"released": pos})
	}
	fmt.Fprintf(streams.Out, "released %d id(s)\n", len(pos))
	return ExitOK
}

func runCoordClaimLs(_ context.Context, args []string, streams IO) int {
	format, code := parseCoordListFlags("coord claims ls", args, streams, nil)
	if code != -1 {
		return code
	}
	claims, err := openCoordStore().Active()
	if err != nil {
		return failRuntime(streams, "coord claims ls", err)
	}
	if format == "json" {
		return writeJSONExit(streams, map[string]any{"claims": nonNilSlice(claims)})
	}
	if len(claims) == 0 {
		fmt.Fprintln(streams.Out, "no active claims")
	}
	for _, c := range claims {
		fmt.Fprintln(streams.Out, truncate80(formatCoordClaim(c), 80))
	}
	return ExitOK
}

func formatCoordClaim(c subagents.Claim) string {
	return fmt.Sprintf("%-5s %s  holder: %s  at: %s", c.Kind, c.Subject, c.Holder, coordClock(c.At))
}

// --- coord asks ---

func runCoordAsks(ctx context.Context, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       "coord asks",
		valueFlags: coordValueFlags,
		subs: map[string]subVerbHandler{
			"post":    runCoordAskPost,
			"resolve": runCoordAskResolve,
			"ls":      runCoordAskLs,
		},
		fallback: runCoordAskLs,
		usage: usageLine("claude-code coord asks [post <text> [--session S] | resolve <id> [note]" +
			" | ls [--all]] [--format text|json]"),
	})
}

func runCoordAskPost(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("coord asks post", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	session := fs.String("session", "", "session slug owning the ask")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code coord asks post <text...> [--session S] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "coord asks post", nil, *format); code != -1 {
		return code
	}
	text := strings.TrimSpace(strings.Join(pos, " "))
	if text == "" {
		fmt.Fprintln(streams.Err, "claude-code coord asks post: missing <text>")
		return ExitUsage
	}
	ask, err := openCoordStore().OpenAsk(subagents.Ask{Session: *session, Text: text})
	if err != nil {
		return failRuntime(streams, "coord asks post", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, ask)
	}
	fmt.Fprintf(streams.Out, "posted %s\n", ask.ID)
	return ExitOK
}

func runCoordAskResolve(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("coord asks resolve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code coord asks resolve <id> [note...] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "coord asks resolve", nil, *format); code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code coord asks resolve: missing <id>")
		return ExitUsage
	}
	id := ids.AskID(pos[0])
	if err := openCoordStore().ResolveAsk(id, strings.Join(pos[1:], " ")); err != nil {
		return failRuntime(streams, "coord asks resolve", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, map[string]any{"resolved": id})
	}
	fmt.Fprintf(streams.Out, "resolved %s\n", id)
	return ExitOK
}

func runCoordAskLs(_ context.Context, args []string, streams IO) int {
	var all bool
	format, code := parseCoordListFlags("coord asks ls", args, streams, &all)
	if code != -1 {
		return code
	}
	asks, err := openCoordStore().ListAsks(!all)
	if err != nil {
		return failRuntime(streams, "coord asks ls", err)
	}
	if format == "json" {
		return writeJSONExit(streams, map[string]any{"asks": nonNilSlice(asks)})
	}
	if len(asks) == 0 {
		fmt.Fprintln(streams.Out, "no asks")
	}
	for _, a := range asks {
		line := fmt.Sprintf("%s [%s] %s", a.ID, a.Status, oneLine(a.Text))
		fmt.Fprintln(streams.Out, truncate80(line, 80))
	}
	return ExitOK
}

// --- coord failures ---

func runCoordFailures(ctx context.Context, args []string, streams IO) int {
	return runFailures(ctx, "coord failures", args, streams)
}

// NewFailuresVerb exposes the shared failure board at top level; `coord failures` stays the same handler.
func NewFailuresVerb() Verb {
	return Verb{
		Name:    "failures",
		Summary: "list, report, claim and close shared failures",
		Run: func(ctx context.Context, args []string, streams IO) int {
			return runFailures(ctx, "failures", args, streams)
		},
	}
}

// runFailures serves both spellings; report/done are the top-level names for record/resolve.
func runFailures(ctx context.Context, name string, args []string, streams IO) int {
	return dispatchSubVerb(ctx, args, streams, subVerbSpec{
		name:       name,
		valueFlags: coordValueFlags,
		subs: map[string]subVerbHandler{
			"record":  runCoordFailRecord,
			"report":  runCoordFailRecord,
			"claim":   runCoordFailClaim,
			"resolve": runCoordFailResolve,
			"done":    runCoordFailResolve,
			"ls":      runCoordFailLs,
		},
		fallback: runCoordFailLs,
		usage: func(w io.Writer) {
			fmt.Fprintf(w, "Usage: claude-code %s <subcommand> [--format text|json]\n\n", name)
			fmt.Fprintln(w, "Subcommands:")
			fmt.Fprintln(w, "  ls [--all]                        list open (or all) failures; the default")
			fmt.Fprintln(w, "  report <summary> --kind K --subject S [--log L]  record one (alias: record)")
			fmt.Fprintln(w, "  claim <id> --actor A              mark a failure as being worked on")
			fmt.Fprintln(w, "  done <id> [note]                  close a failure (alias: resolve)")
		},
	})
}

func runCoordFailRecord(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("coord failures record", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f subagents.Failure
	var kind, format string
	fs.StringVar(&kind, "kind", string(subagents.FailureDispatch), "failure kind (audit|lane_gate|dispatch|...)")
	fs.StringVar(&f.Subject, "subject", "", "failing subject (lane, file, endpoint)")
	fs.StringVar(&f.Log, "log", "", "log excerpt or path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code coord failures record <summary...> [--kind K] [--subject S] [--log L] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "coord failures record", nil, format); code != -1 {
		return code
	}
	f.Kind = subagents.FailureKind(kind)
	f.Summary = strings.TrimSpace(strings.Join(pos, " "))
	if f.Summary == "" || !f.Kind.IsValid() {
		fmt.Fprintln(streams.Err, "claude-code coord failures record: missing <summary> or invalid --kind")
		return ExitUsage
	}
	rec, err := openCoordStore().RecordFailure(f)
	if err != nil {
		return failRuntime(streams, "coord failures record", err)
	}
	if format == "json" {
		return writeJSONExit(streams, rec)
	}
	fmt.Fprintf(streams.Out, "recorded %s\n", rec.ID)
	return ExitOK
}

func runCoordFailClaim(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("coord failures claim", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	actor := fs.String("actor", "", "agent or dispatch id taking the failure")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code coord failures claim <id> --actor A [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "coord failures claim", nil, *format); code != -1 {
		return code
	}
	if len(pos) != 1 || strings.TrimSpace(*actor) == "" {
		fmt.Fprintln(streams.Err, "claude-code coord failures claim: need exactly one <id> and --actor")
		return ExitUsage
	}
	if err := openCoordStore().ClaimFailure(pos[0], *actor); err != nil {
		return failRuntime(streams, "coord failures claim", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, map[string]any{"claimed": pos[0], "actor": *actor})
	}
	fmt.Fprintf(streams.Out, "claimed %s for %s\n", pos[0], *actor)
	return ExitOK
}

func runCoordFailResolve(_ context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("coord failures resolve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(
		"claude-code coord failures resolve <id> [note...] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "coord failures resolve", nil, *format); code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code coord failures resolve: missing <id>")
		return ExitUsage
	}
	if err := openCoordStore().ResolveFailure(pos[0], strings.Join(pos[1:], " ")); err != nil {
		return failRuntime(streams, "coord failures resolve", err)
	}
	if *format == "json" {
		return writeJSONExit(streams, map[string]any{"resolved": pos[0]})
	}
	fmt.Fprintf(streams.Out, "resolved %s\n", pos[0])
	return ExitOK
}

func runCoordFailLs(_ context.Context, args []string, streams IO) int {
	var all bool
	format, code := parseCoordListFlags("coord failures ls", args, streams, &all)
	if code != -1 {
		return code
	}
	failures, err := openCoordStore().ListFailures(!all)
	if err != nil {
		return failRuntime(streams, "coord failures ls", err)
	}
	if format == "json" {
		return writeJSONExit(streams, map[string]any{"failures": nonNilSlice(failures)})
	}
	if len(failures) == 0 {
		fmt.Fprintln(streams.Out, "no failures")
	}
	for _, f := range failures {
		line := fmt.Sprintf("%s [%s] %s: %s", f.ID, f.State, f.Subject, oneLine(f.Summary))
		fmt.Fprintln(streams.Out, truncate80(line, 80))
	}
	return ExitOK
}

// parseCoordListFlags parses [--format text|json] plus [--all] when all is non-nil; code -1 means proceed.
func parseCoordListFlags(cmd string, args []string, streams IO, all *bool) (string, int) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	line := "claude-code " + cmd + " [--format text|json]"
	if all != nil {
		fs.BoolVar(all, "all", false, "include closed entries")
		line = "claude-code " + cmd + " [--all] [--format text|json]"
	}
	pos, code := parseFlags(fs, args, streams, usageLine(line))
	if code != -1 {
		return "", code
	}
	return *format, checkTextJSON(streams, cmd, pos, *format)
}

func coordClock(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("01-02 15:04")
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// --- shared sub-verb helpers (used by databricks, usage, statusline and coord) ---

type subVerbHandler func(ctx context.Context, args []string, streams IO) int

// subVerbSpec describes one dispatch level; fallback runs when no subcommand is named (nil = usage error).
type subVerbSpec struct {
	name       string
	valueFlags []string
	subs       map[string]subVerbHandler
	fallback   subVerbHandler
	usage      func(io.Writer)
}

func dispatchSubVerb(ctx context.Context, args []string, streams IO, spec subVerbSpec) int {
	sub, rest, help := extractSubcommand(args, spec.valueFlags)
	if sub == "help" || (sub == "" && help) {
		paintUsage(streams.Out, spec.usage)
		return ExitOK
	}
	if sub == "" {
		if spec.fallback != nil {
			return spec.fallback(ctx, rest, streams)
		}
		paintUsage(streams.Err, spec.usage)
		return ExitUsage
	}
	fn, ok := spec.subs[sub]
	if !ok {
		fmt.Fprintf(streams.Err, "claude-code %s: unknown subcommand %q\n\n", spec.name, sub)
		paintUsage(streams.Err, spec.usage)
		return ExitUsage
	}
	return fn(ctx, rest, streams)
}

func usageLine(line string) func(io.Writer) {
	return func(w io.Writer) { fmt.Fprintln(w, "Usage: "+line) }
}

// checkTextJSON rejects stray positionals (pos non-empty) and any --format other than text|json; -1 means ok.
func checkTextJSON(streams IO, cmd string, pos []string, format string) int {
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

func failRuntime(streams IO, cmd string, err error) int {
	fmt.Fprintf(streams.Err, "claude-code %s: %v\n", cmd, err)
	return ExitRuntime
}

func nonNilSlice[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
