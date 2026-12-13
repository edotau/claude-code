package agents

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/ops/statusline"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/tui"
	"github.com/edotau/claude-code/internal/verb"
)

const (
	dashboardRecent   = 8
	followTailLines   = 16
	maxSessionEntries = 10
)

const agentsDashboardLine = "claude-code agents dashboard [--tree] [--status S[,S]]... [--owner SESSION] [--detail] " +
	"[--interval D] [--dir D] [--peer NAME] [--format text|json]"

type dashboardFlags struct {
	dir, format, owner string
	interval           time.Duration
	tree, detail       bool
	statuses           statusFlag
}

func parseDashboardFlags(args []string, streams verb.IO) (dashboardFlags, int) {
	var f dashboardFlags
	fs := flag.NewFlagSet("agents dashboard", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&f.dir, "dir", DispatchDir(), "dispatch record directory")
	fs.StringVar(&f.format, "format", "text", "output format (text|json)")
	fs.StringVar(&f.owner, "owner", "", "keep this host session's dispatches")
	fs.DurationVar(&f.interval, "interval", 2*time.Second, "refresh interval")
	fs.BoolVar(&f.tree, "tree", false, "print only the dispatch tree once")
	fs.BoolVar(&f.detail, "detail", false, "show dispatch details")
	fs.Var(&f.statuses, "status", "status to keep: "+joinStatuses(dispatchStatuses))
	pos, code := verb.ParseFlags(fs, args, streams, verb.UsageLine(agentsDashboardLine))
	if code != -1 {
		return f, code
	}
	if code = verb.CheckTextJSON(streams, "agents dashboard", pos, f.format); code != -1 {
		return f, code
	}
	// A filter only makes sense on the dispatch tree, so asking for one is asking for the tree.
	fs.Visit(func(flag *flag.Flag) { f.tree = f.tree || flag.Name == "status" || flag.Name == "owner" })
	return f, -1
}

// runAgentsTreeRoute answers the old `agents tree` spelling as `agents dashboard --tree`: a session started before
// the fold still polls it from the mod it loaded, and an open editor window from its extension.
func runAgentsTreeRoute(ctx context.Context, args []string, streams verb.IO) int {
	return runAgentsDashboard(ctx, append([]string{"--tree"}, args...), streams)
}

func runAgentsDashboard(ctx context.Context, args []string, streams verb.IO) int {
	f, code := parseDashboardFlags(args, streams)
	if code != -1 {
		return code
	}
	if f.tree {
		return renderDashboardTree(streams, tree.Build(readSettled(f.dir)), f)
	}
	fetch := func(ctx context.Context) (tui.Snapshot, error) { return dashboardSnapshot(ctx, f.dir), nil }
	if f.format == "json" {
		snap, _ := fetch(ctx)
		return verb.WriteJSONExit(streams, snap)
	}
	board := tui.NewDashboard(streams.Out)
	var err error
	if !ansi.IsTTY(streams.Out) {
		snap, _ := fetch(ctx)
		err = board.RenderOnce(snap)
	} else {
		ctx, stop := cancelOnSignal(ctx)
		defer stop()
		err = board.RunInteractive(ctx, streams.In, f.interval, fetch, followDispatchOutput(f.dir))
	}
	if err != nil {
		return verb.FailRuntime(streams, "agents dashboard", err)
	}
	return verb.ExitOK
}

// readSettled reads the dispatch records; when a running one's process is gone it reaps (writes lost) and rereads,
// as agents jobs does, so the board never shows a dead dispatch as running.
func readSettled(dir string) tree.ReadResult {
	read := tree.NewReader(dir).Read()
	for _, record := range read.Records {
		d := record.Dispatch
		if d != nil && d.Status == status.DispatchRunning && d.PID > 0 && d.PIDStart != "" && !proc.Alive(d.PID, d.PIDStart) {
			takeOverLost(dir, tree.NewReaper(dir).Reap().Changed)
			return tree.NewReader(dir).Read()
		}
	}
	return read
}

// dashboardSnapshot reads dispatch trees, live sessions, lanes, proxy/vault health, and today's usage.
func dashboardSnapshot(ctx context.Context, dir string) tui.Snapshot {
	now := time.Now()
	snap := tui.Snapshot{UpdatedAt: now}
	read := readSettled(dir)
	snap.Dispatches = dashboardDispatches(read, now)
	selected := dashboardTree(tree.Build(read))
	snap.DispatchTree = &selected
	for _, issue := range read.Issues {
		snap.Health.Notes = append(snap.Health.Notes, "dispatch records: "+issue.Reason)
	}
	snap.Sessions = liveHostSessions(now)
	lanes, note := dashboardLanes(ctx)
	snap.Lanes = lanes
	if note != "" {
		snap.Health.Notes = append(snap.Health.Notes, note)
	}
	state := statusline.ReadState(ctx, statusline.ReadOptions{Budget: time.Second})
	snap.Health.ProxyStatus, snap.Health.ProxyAddress = state.Proxy.Status, state.Proxy.Addr
	snap.Health.VaultStatus = dashboardVaultStatus(&snap.Health)
	snap.Usage = tui.UsageState{
		Usage: state.TodayUsage, Spend: state.TodaySpend, ActiveCount: countRunning(snap.Dispatches),
	}
	return snap
}

func dashboardVaultStatus(health *tui.HealthState) string {
	_, err := os.Stat(paths.VaultPath())
	if errors.Is(err, iofs.ErrNotExist) {
		return "missing"
	}
	if err != nil {
		health.Notes = append(health.Notes, "vault: "+err.Error())
		return "error"
	}
	return "present"
}

// dashboardDispatches flattens the parent/child tree: every running tree first, then newest finished roots.
func dashboardDispatches(read tree.ReadResult, now time.Time) []tui.DispatchRow {
	built := dashboardTree(tree.Build(read))
	var out []tui.DispatchRow
	for _, g := range built.Groups {
		for _, root := range g.Roots {
			out = appendTreeRows(out, root, now)
		}
	}
	return out
}

func dashboardTree(built tree.Tree) tree.Tree {
	var running, done []*tree.Node
	for _, g := range built.Groups {
		for _, root := range g.Roots {
			if treeHasRunning(root) {
				running = append(running, root)
			} else {
				done = append(done, root)
			}
		}
	}
	slices.SortFunc(done, func(a, b *tree.Node) int {
		return compareNodeNewest(a, b)
	})
	if len(done) > dashboardRecent {
		done = done[:dashboardRecent]
	}
	built.Groups = []tree.Group{{Roots: append(running, done...)}}
	return built
}

func renderDashboardTree(streams verb.IO, built tree.Tree, f dashboardFlags) int {
	filtered := len(f.statuses) > 0 || f.owner != ""
	if filtered {
		built = tree.Filter(built, treeKeep(f.statuses, f.owner))
	}
	if f.format == "json" {
		return verb.WriteJSONExit(streams, built)
	}
	if !filtered {
		built = dashboardTree(built)
	}
	view := tree.View{Theme: ansi.ThemeNamed(streams.Out, ansi.MinimalGradient),
		Width: tui.NewDashboard(streams.Out).Width, Detail: f.detail, Now: time.Now()}
	text := tree.Render(built, view)
	if text == "" { // an empty answer is still an answer: say what was asked for and found none
		text = view.Theme.Role(ansi.RoleMuted, noDispatches(f))
	}
	verb.WriteLine(streams.Out, text)
	return verb.ExitOK
}

// noDispatches words the empty tree by the filter that emptied it.
func noDispatches(f dashboardFlags) string {
	var by []string
	if len(f.statuses) > 0 {
		by = append(by, "status "+joinStatuses(f.statuses))
	}
	if f.owner != "" {
		by = append(by, "owner "+f.owner)
	}
	if len(by) == 0 {
		return "no dispatches recorded"
	}
	return "no dispatches with " + strings.Join(by, " and ")
}

func compareNodeNewest(a, b *tree.Node) int {
	var ta, tb time.Time
	var ida, idb string
	if a.Dispatch != nil {
		ta, ida = a.Dispatch.Time, string(a.Dispatch.ID)
	}
	if b.Dispatch != nil {
		tb, idb = b.Dispatch.Time, string(b.Dispatch.ID)
	}
	if !ta.Equal(tb) {
		if ta.After(tb) {
			return -1
		}
		return 1
	}
	return strings.Compare(idb, ida)
}

func treeHasRunning(n *tree.Node) bool {
	if n.Dispatch != nil && n.Dispatch.Status == status.DispatchRunning {
		return true
	}
	return slices.ContainsFunc(n.Children, treeHasRunning)
}

func appendTreeRows(out []tui.DispatchRow, n *tree.Node, now time.Time) []tui.DispatchRow {
	if d := n.Dispatch; d != nil {
		out = append(out, dispatchRowOf(d, n.Depth, now))
	}
	for _, child := range n.Children {
		out = appendTreeRows(out, child, now)
	}
	return out
}

func dispatchRowOf(d *subagents.Dispatch, depth int, now time.Time) tui.DispatchRow {
	dur := (time.Duration(d.DurationMS) * time.Millisecond).Round(time.Millisecond)
	if d.Status == status.DispatchRunning && !d.Time.IsZero() {
		dur = max(time.Duration(0), now.Sub(d.Time)).Round(time.Second)
	}
	st := string(d.Status)
	if d.Status == status.DispatchRunning && d.PID > 0 && !proc.Alive(d.PID, d.PIDStart) {
		st = string(status.DispatchLost)
	}
	return tui.DispatchRow{
		ID: string(d.ID), Agent: cmp.Or(strings.TrimSpace(d.AgentType), string(d.Route.Agent)), Provider: string(d.Route.Provider),
		Profile: string(d.Route.Profile), Runner: string(d.Route.Runner), Role: string(d.Role),
		Model: d.Route.DisplayModel(), Status: st, Tokens: d.Usage.TotalTokens(),
		Duration: dur.String(), Depth: depth, Error: d.Error,
	}
}

func countRunning(rows []tui.DispatchRow) int {
	n := 0
	for _, r := range rows {
		if r.Status == string(status.DispatchRunning) {
			n++
		}
	}
	return n
}

type hostSessionFile struct {
	PID        int    `json:"pid"`
	SessionID  string `json:"sessionId"`
	CWD        string `json:"cwd"`
	StartedAt  int64  `json:"startedAt"`
	Entrypoint string `json:"entrypoint"`
}

// liveHostSessions scans <ConfigDir>/sessions/*.json for running Claude Code sessions.
func liveHostSessions(now time.Time) []tui.SessionRow {
	dir := filepath.Join(paths.ConfigDir(), "sessions")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var rows []tui.SessionRow
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var sf hostSessionFile
		if json.Unmarshal(raw, &sf) != nil || sf.PID <= 0 {
			continue
		}
		if _, err := proc.StartTime(sf.PID); err != nil {
			continue
		}
		rows = append(rows, formatSessionRow(sf, now))
	}
	slices.SortFunc(rows, func(a, b tui.SessionRow) int { return strings.Compare(a.ID, b.ID) })
	if len(rows) > maxSessionEntries {
		rows = rows[:maxSessionEntries]
	}
	return rows
}

func formatSessionRow(sf hostSessionFile, now time.Time) tui.SessionRow {
	id := sf.SessionID
	if len(id) > 8 {
		id = id[:8]
	}
	age := ""
	if sf.StartedAt > 0 {
		started := time.UnixMilli(sf.StartedAt)
		age = max(time.Duration(0), now.Sub(started)).Round(time.Minute).String()
	}
	return tui.SessionRow{
		ID: id, PID: sf.PID, CWD: filepath.Base(sf.CWD), Entrypoint: sf.Entrypoint, Age: age,
	}
}

// followDispatchOutput tails streamed text, tool calls, and errors from a dispatch's events file.
func followDispatchOutput(dir string) tui.DetailFunc {
	return func(id string) string {
		lines := tailDispatchEvents(filepath.Join(dir, id+".events.jsonl"))
		if len(lines) > 0 {
			return strings.Join(lines, "\n")
		}
		row := lookupDispatches(tree.NewReader(dir).Read(), []string{id})[0]
		if row.Dispatch == nil {
			return ""
		}
		if row.Dispatch.Error != "" {
			return fmt.Sprintf("error (%s): %s", row.Dispatch.ErrorKind, row.Dispatch.Error)
		}
		return row.Dispatch.PartialOutput
	}
}

func tailDispatchEvents(path string) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	var text strings.Builder
	var lines []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		var env event.StreamEnvelope
		if json.Unmarshal(sc.Bytes(), &env) != nil {
			continue
		}
		lines = appendStreamPreview(lines, &text, env)
	}
	if sc.Err() != nil {
		return nil
	}
	if s := strings.TrimSpace(text.String()); s != "" {
		lines = append(lines, strings.Split(s, "\n")...)
	}
	if len(lines) > followTailLines {
		lines = lines[len(lines)-followTailLines:]
	}
	return lines
}

func appendStreamPreview(lines []string, text *strings.Builder, env event.StreamEnvelope) []string {
	switch env.Kind {
	case subagents.StreamText:
		text.WriteString(env.Text)
	case subagents.StreamToolUse:
		if s := strings.TrimSpace(text.String()); s != "" {
			lines = append(lines, strings.Split(s, "\n")...)
			text.Reset()
		}
		lines = append(lines, "[tool] "+env.ToolName)
	case subagents.StreamStatus, subagents.StreamError:
		lines = append(lines, "["+string(env.Kind)+"] "+strings.TrimSpace(env.Text))
	}
	return lines
}

// dashboardLanes lists the lanes of the repository holding the working directory; outside one it returns a note.
func dashboardLanes(ctx context.Context) ([]tui.LaneRow, string) {
	repo, err := paths.RepoRoot("")
	if err != nil {
		return nil, "lanes: not inside a repository"
	}
	states, err := lane.Inspect(ctx, repo)
	if err != nil {
		return nil, "lanes: " + err.Error()
	}
	rows := make([]tui.LaneRow, 0, len(states))
	for _, s := range states {
		marks := []string{string(s.Status)}
		flags := []bool{s.Dirty, s.Queued, s.Landed}
		for i, mark := range []string{"dirty", "queued", "landed"} {
			if flags[i] {
				marks = append(marks, mark)
			}
		}
		rows = append(rows, tui.LaneRow{Name: string(s.Name), Branch: s.Branch, Role: string(s.Role),
			Status: strings.Join(marks, " ")})
	}
	return rows, ""
}

// treeKeep matches a record on every given filter; an empty filter matches all.
func treeKeep(statuses statusFlag, owner string) func(*subagents.Dispatch) bool {
	return func(d *subagents.Dispatch) bool {
		return (len(statuses) == 0 || slices.Contains(statuses, d.Status)) && (owner == "" || d.Owner == owner)
	}
}
