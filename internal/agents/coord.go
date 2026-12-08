package agents

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/flow/coord"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/verb"
)

// coordValueFlags are the value flags of the agents msg, claims, asks and failures subcommands.
var coordValueFlags = []string{
	"from", "format", "type", "limit", "poll", "kind", "holder", "agent-id", "session", "subject", "log", "actor", "to", "text",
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
	follow                       bool
	poll                         time.Duration
}

func runCoordMsg(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents msg", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var a coordMsgArgs
	fs.StringVar(&a.from, "from", "", "sender (send) or reader (unread) agent handle")
	fs.StringVar(&a.format, "format", "text", "output format (text|json)")
	fs.StringVar(&a.kind, "type", "note", "message type (note|status|done|question|answer|...)")
	fs.StringVar(&a.to, "to", "", "target (@agent|#room), same as the leading positional")
	fs.StringVar(&a.text, "text", "", "message text, same as the trailing positionals; may start with a dash")
	fs.IntVar(&a.limit, "limit", 20, "history size when only a target is given")
	fs.BoolVar(&a.follow, "follow", false, "stream new messages continuously until interrupted")
	fs.BoolVar(&a.follow, "f", false, "alias for --follow")
	fs.DurationVar(&a.poll, "poll", 250*time.Millisecond, "poll interval when --follow is set")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code agents msg [@to|#room] [text...|-] [--to T] [--text S] --from <agent> [--type T] [--follow|-f] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents msg", nil, a.format); code != -1 {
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
			return verb.FailRuntime(streams, "agents msg", err)
		}
		text = strings.TrimSpace(string(raw))
	}
	return dispatchCoordMsg(ctx, store, a, target, text, streams)
}

func dispatchCoordMsg(ctx context.Context, store *coord.Store, a coordMsgArgs, target, text string, streams verb.IO) int {
	switch {
	case text != "":
		return sendCoordMsg(store, a, target, text, streams)
	case a.follow && (target != "" || a.from != ""):
		return followCoordMsgs(ctx, store, a, target, streams)
	case target != "":
		msgs, err := store.History(target, a.limit)
		return renderCoordMsgs(streams, "agents msg", msgs, err, a.format)
	case a.from != "":
		msgs, err := store.Unread(a.from)
		return renderCoordMsgs(streams, "agents msg", msgs, err, a.format)
	}
	fmt.Fprintln(streams.Err, "claude-code agents msg: need --from to read, or a target and text to send")
	return verb.ExitUsage
}

// splitCoordTarget separates a leading @agent or #room target from the message text.
func splitCoordTarget(pos []string) (target, text string) {
	if len(pos) > 0 && (strings.HasPrefix(pos[0], "@") || strings.HasPrefix(pos[0], "#")) {
		target, pos = pos[0], pos[1:]
	}
	return target, strings.TrimSpace(strings.Join(pos, " "))
}

func sendCoordMsg(store *coord.Store, a coordMsgArgs, target, text string, streams verb.IO) int {
	if strings.TrimSpace(a.from) == "" {
		fmt.Fprintln(streams.Err, "claude-code agents msg: --from is required to send")
		return verb.ExitUsage
	}
	kind := subagents.MessageType(a.kind)
	if !kind.IsValid() {
		fmt.Fprintf(streams.Err, "claude-code agents msg: invalid --type %q\n", a.kind)
		return verb.ExitUsage
	}
	target, err := msgDispatchTarget(target)
	if err != nil {
		return verb.FailRuntime(streams, "agents msg", err)
	}
	sent, err := store.SendMessage(subagents.Message{From: a.from, To: target, Type: kind, Text: text})
	if err != nil {
		return verb.FailRuntime(streams, "agents msg", err)
	}
	if a.format == "json" {
		return verb.WriteJSONExit(streams, sent)
	}
	fmt.Fprintf(streams.Out, "sent %s seq %d\n", sent.ID, sent.Seq)
	return verb.ExitOK
}

func renderCoordMsgs(streams verb.IO, cmd string, msgs []subagents.Message, err error, format string) int {
	if err != nil {
		return verb.FailRuntime(streams, cmd, err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"schema": coordMsgSchema, "messages": verb.NonNilSlice(msgs)})
	}
	if len(msgs) == 0 {
		fmt.Fprintln(streams.Out, "no messages")
		return verb.ExitOK
	}
	for _, m := range msgs {
		writeCoordMsgLine(streams.Out, m)
	}
	return verb.ExitOK
}

func writeCoordMsgLine(w io.Writer, m subagents.Message) {
	to := m.To
	if to == "" {
		to = "*"
	}
	head := fmt.Sprintf("%d %s %s -> %s [%s] ", m.Seq, coordClock(m.At), m.From, to, m.Type)
	fmt.Fprintln(w, head+verb.OneLine(m.Text))
}

func followCoordMsgs(ctx context.Context, store *coord.Store, a coordMsgArgs, target string, streams verb.IO) int {
	ctx, stop := cancelOnSignal(ctx)
	defer stop()
	poll := a.poll
	if poll <= 0 {
		poll = 250 * time.Millisecond
	}
	var enc *json.Encoder
	if a.format == "json" {
		enc = json.NewEncoder(streams.Out)
	}
	emit := func(msgs []subagents.Message) {
		for _, m := range msgs {
			if enc != nil {
				_ = enc.Encode(m)
			} else {
				writeCoordMsgLine(streams.Out, m)
			}
		}
	}
	var lastSeq int64
	if target != "" {
		if initMsgs, err := store.History(target, a.limit); err == nil {
			emit(initMsgs)
			for _, m := range initMsgs {
				lastSeq = max(lastSeq, m.Seq)
			}
		}
	}
	tick := time.NewTicker(poll)
	defer tick.Stop()
	for {
		batch, err := nextFollowMsgs(store, target, a.from, &lastSeq)
		if err != nil {
			return verb.FailRuntime(streams, "agents msg", err)
		}
		emit(batch)
		select {
		case <-ctx.Done():
			return verb.ExitOK
		case <-tick.C:
		}
	}
}

func nextFollowMsgs(store *coord.Store, target, from string, lastSeq *int64) ([]subagents.Message, error) {
	if target == "" {
		return store.Unread(from)
	}
	all, err := store.History(target, 0)
	if err != nil {
		return nil, err
	}
	var fresh []subagents.Message
	for _, m := range all {
		if m.Seq > *lastSeq {
			*lastSeq = m.Seq
			fresh = append(fresh, m)
		}
	}
	return fresh, nil
}

// --- coord claims ---

func runCoordClaims(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, verb.Spec{
		Name:       "agents claims",
		Modes:      true,
		ValueFlags: coordValueFlags,
		Commands: []verb.Command{
			{Name: "add", Group: "ACTIONS", Summary: "record advisory claims on files, orders or lanes", Run: runCoordClaimAdd},
			{Name: "ls", Group: "ACTIONS", Summary: "list claims; the default", Run: runCoordClaimLs},
			{Name: "rm", Group: "ACTIONS", Summary: "remove claims by id", Run: runCoordClaimRm},
		},
		Fallback: runCoordClaimLs,
	})
}

func runCoordClaimAdd(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents claims --add", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var kind, holder, agentID, format string
	fs.StringVar(&kind, "kind", "file", "claim kind (file|order|lane)")
	fs.StringVar(&holder, "holder", "", "claim holder (default: this process)")
	fs.StringVar(&agentID, "agent-id", "", "opaque subagent or dispatch id")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code agents claims --add <subject>... [--kind file|order|lane] [--holder H] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents claims --add", nil, format); code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code agents claims --add: missing <subject>")
		return verb.ExitUsage
	}
	store := openCoordStore()
	var conflicts []subagents.Claim
	for _, subject := range pos {
		c := subagents.Claim{Kind: subagents.ClaimKind(kind), Subject: subject, Holder: holder, AgentID: agentID}
		found, err := store.Claim(c)
		if err != nil {
			return verb.FailRuntime(streams, "agents claims --add", err)
		}
		conflicts = append(conflicts, found...)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"claimed": pos, "conflicts": verb.NonNilSlice(conflicts)})
	}
	fmt.Fprintf(streams.Out, "claimed %d subject(s)\n", len(pos))
	for _, c := range conflicts {
		fmt.Fprintln(streams.Out, textx.Truncate("conflict: "+formatCoordClaim(c), 80))
	}
	return verb.ExitOK
}

func runCoordClaimRm(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents claims --rm", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine("claude-code agents claims --rm <id>... [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents claims --rm", nil, *format); code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code agents claims --rm: missing <id>")
		return verb.ExitUsage
	}
	store := openCoordStore()
	for _, id := range pos {
		if err := store.Release(id); err != nil {
			return verb.FailRuntime(streams, "agents claims --rm", err)
		}
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"released": pos})
	}
	fmt.Fprintf(streams.Out, "released %d id(s)\n", len(pos))
	return verb.ExitOK
}

func runCoordClaimLs(_ context.Context, args []string, streams verb.IO) int {
	format, code := parseCoordListFlags("agents claims --ls", args, streams, nil)
	if code != -1 {
		return code
	}
	claims, err := openCoordStore().Active()
	if err != nil {
		return verb.FailRuntime(streams, "agents claims --ls", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"claims": verb.NonNilSlice(claims)})
	}
	if len(claims) == 0 {
		fmt.Fprintln(streams.Out, "no active claims")
	}
	for _, c := range claims {
		fmt.Fprintln(streams.Out, textx.Truncate(formatCoordClaim(c), 80))
	}
	return verb.ExitOK
}

func formatCoordClaim(c subagents.Claim) string {
	return fmt.Sprintf("%-5s %s  holder: %s  at: %s", c.Kind, c.Subject, c.Holder, coordClock(c.At))
}

// --- coord asks ---

func runCoordAsks(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, verb.Spec{
		Name:       "agents asks",
		Modes:      true,
		ValueFlags: coordValueFlags,
		Commands: []verb.Command{
			{Name: "ls", Group: "ACTIONS", Summary: "list open asks, or every ask with --all; the default", Run: runCoordAskLs},
			{Name: "post", Group: "ACTIONS", Summary: "post a question for the owner", Run: runCoordAskPost},
			{Name: "resolve", Group: "ACTIONS", Summary: "close an ask by id, with an optional note", Run: runCoordAskResolve},
		},
		Fallback: runCoordAskLs,
	})
}

func runCoordAskPost(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents asks --post", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	session := fs.String("session", "", "session slug owning the ask")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code agents asks --post <text...> [--session S] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents asks --post", nil, *format); code != -1 {
		return code
	}
	text := strings.TrimSpace(strings.Join(pos, " "))
	if text == "" {
		fmt.Fprintln(streams.Err, "claude-code agents asks --post: missing <text>")
		return verb.ExitUsage
	}
	ask, err := openCoordStore().OpenAsk(subagents.Ask{Session: *session, Text: text})
	if err != nil {
		return verb.FailRuntime(streams, "agents asks --post", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, ask)
	}
	fmt.Fprintf(streams.Out, "posted %s\n", ask.ID)
	return verb.ExitOK
}

func runCoordAskResolve(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents asks --resolve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code agents asks --resolve <id> [note...] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents asks --resolve", nil, *format); code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code agents asks --resolve: missing <id>")
		return verb.ExitUsage
	}
	id := ids.AskID(pos[0])
	if err := openCoordStore().ResolveAsk(id, strings.Join(pos[1:], " ")); err != nil {
		return verb.FailRuntime(streams, "agents asks --resolve", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"resolved": id})
	}
	fmt.Fprintf(streams.Out, "resolved %s\n", id)
	return verb.ExitOK
}

func runCoordAskLs(_ context.Context, args []string, streams verb.IO) int {
	var all bool
	format, code := parseCoordListFlags("agents asks --ls", args, streams, &all)
	if code != -1 {
		return code
	}
	asks, err := openCoordStore().ListAsks(!all)
	if err != nil {
		return verb.FailRuntime(streams, "agents asks --ls", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"asks": verb.NonNilSlice(asks)})
	}
	if len(asks) == 0 {
		fmt.Fprintln(streams.Out, "no asks")
	}
	for _, a := range asks {
		line := fmt.Sprintf("%s [%s] %s", a.ID, a.Status, verb.OneLine(a.Text))
		fmt.Fprintln(streams.Out, textx.Truncate(line, 80))
	}
	return verb.ExitOK
}

// --- coord failures ---

// runCoordFailures is the failure board; report/done are aliases of record/resolve, `doctor --failures` lists it too.
func runCoordFailures(ctx context.Context, args []string, streams verb.IO) int {
	return verb.Dispatch(ctx, args, streams, verb.Spec{
		Name:       "agents failures",
		Modes:      true,
		ValueFlags: coordValueFlags,
		Commands: []verb.Command{
			{Name: "claim", Group: "ACTIONS", Summary: "mark a failure as being worked on: <id> --actor A", Run: runCoordFailClaim},
			{Name: "done", Group: "ACTIONS", Summary: "close a failure by id, with an optional note", Run: runCoordFailResolve, Alias: "resolve"},
			{Name: "ls", Group: "ACTIONS", Summary: "list open failures, or every one with --all; the default", Run: RunCoordFailLs},
			{Name: "report", Group: "ACTIONS", Summary: "record a failure: <summary> --kind K --subject S", Run: runCoordFailRecord, Alias: "record"},
		},
		Fallback: RunCoordFailLs,
	})
}

func runCoordFailRecord(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents failures --report", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var f subagents.Failure
	var kind, format string
	fs.StringVar(&kind, "kind", string(subagents.FailureDispatch), "failure kind (audit|lane_gate|dispatch|...)")
	fs.StringVar(&f.Subject, "subject", "", "failing subject (lane, file, endpoint)")
	fs.StringVar(&f.Log, "log", "", "log excerpt or path")
	fs.StringVar(&format, "format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code agents failures --report <summary...> [--kind K] [--subject S] [--log L] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents failures --report", nil, format); code != -1 {
		return code
	}
	f.Kind = subagents.FailureKind(kind)
	f.Summary = strings.TrimSpace(strings.Join(pos, " "))
	if f.Summary == "" || !f.Kind.IsValid() {
		fmt.Fprintln(streams.Err, "claude-code agents failures --report: missing <summary> or invalid --kind")
		return verb.ExitUsage
	}
	rec, err := openCoordStore().RecordFailure(f)
	if err != nil {
		return verb.FailRuntime(streams, "agents failures --report", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, rec)
	}
	fmt.Fprintf(streams.Out, "recorded %s\n", rec.ID)
	return verb.ExitOK
}

func runCoordFailClaim(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents failures --claim", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	actor := fs.String("actor", "", "agent or dispatch id taking the failure")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code agents failures --claim <id> --actor A [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents failures --claim", nil, *format); code != -1 {
		return code
	}
	if len(pos) != 1 || strings.TrimSpace(*actor) == "" {
		fmt.Fprintln(streams.Err, "claude-code agents failures --claim: need exactly one <id> and --actor")
		return verb.ExitUsage
	}
	if err := openCoordStore().ClaimFailure(pos[0], *actor); err != nil {
		return verb.FailRuntime(streams, "agents failures --claim", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"claimed": pos[0], "actor": *actor})
	}
	fmt.Fprintf(streams.Out, "claimed %s for %s\n", pos[0], *actor)
	return verb.ExitOK
}

func runCoordFailResolve(_ context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("agents failures --done", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(
		"claude-code agents failures --done <id> [note...] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := verb.CheckTextJSON(streams, "agents failures --done", nil, *format); code != -1 {
		return code
	}
	if len(pos) == 0 {
		fmt.Fprintln(streams.Err, "claude-code agents failures --done: missing <id>")
		return verb.ExitUsage
	}
	if err := openCoordStore().ResolveFailure(pos[0], strings.Join(pos[1:], " ")); err != nil {
		return verb.FailRuntime(streams, "agents failures --done", err)
	}
	if *format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"resolved": pos[0]})
	}
	fmt.Fprintf(streams.Out, "resolved %s\n", pos[0])
	return verb.ExitOK
}

func RunCoordFailLs(_ context.Context, args []string, streams verb.IO) int {
	var all bool
	format, code := parseCoordListFlags("agents failures --ls", args, streams, &all)
	if code != -1 {
		return code
	}
	failures, err := openCoordStore().ListFailures(!all)
	if err != nil {
		return verb.FailRuntime(streams, "agents failures --ls", err)
	}
	if format == "json" {
		return verb.WriteJSONExit(streams, map[string]any{"failures": verb.NonNilSlice(failures)})
	}
	if len(failures) == 0 {
		fmt.Fprintln(streams.Out, "no failures")
	}
	for _, f := range failures {
		line := fmt.Sprintf("%s [%s] %s: %s", f.ID, f.State, f.Subject, verb.OneLine(f.Summary))
		fmt.Fprintln(streams.Out, textx.Truncate(line, 80))
	}
	return verb.ExitOK
}

// parseCoordListFlags parses [--format text|json] plus [--all] when all is non-nil; code -1 means proceed.
func parseCoordListFlags(cmd string, args []string, streams verb.IO, all *bool) (string, int) {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	format := fs.String("format", "text", "output format (text|json)")
	line := "claude-code " + cmd + " [--format text|json]"
	if all != nil {
		fs.BoolVar(all, "all", false, "include closed entries")
		line = "claude-code " + cmd + " [--all] [--format text|json]"
	}
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(line))
	if code != -1 {
		return "", code
	}
	return *format, verb.CheckTextJSON(streams, cmd, pos, *format)
}

func coordClock(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.Local().Format("01-02 15:04")
}

// msgDispatchTarget turns an @<dispatch id> address into @<agent> (the inbox its holder reads); others pass through.
func msgDispatchTarget(target string) (string, error) {
	id := ids.DispatchID(strings.TrimPrefix(target, "@"))
	if !strings.HasPrefix(target, "@") || !id.IsValid() {
		return target, nil
	}
	dir := DispatchDir()
	d := lookupDispatches(tree.NewReader(dir).Read(), []string{string(id)})[0].Dispatch
	if d == nil {
		return "", fmt.Errorf("no dispatch record %q in %s", id, dir)
	}
	if d.Route.Agent != "" {
		return "@" + string(d.Route.Agent), nil
	}
	return "@" + id.Agent(), nil
}
