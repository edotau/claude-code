package cli

import (
	"context"
	"errors"
	"flag"
	"io"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/tui"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/flow/lane/manager"
	"github.com/edotau/claude-code/internal/ops/statusline"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// dashboardRecent is how many finished dispatches follow the running ones.
const dashboardRecent = 8

func runAgentsDashboard(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("agents dashboard", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dir := fs.String("dir", dispatchDir(), "dispatch record directory")
	interval := fs.Duration("interval", 2*time.Second, "refresh interval")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams,
		usageLine("claude-code agents dashboard [--interval D] [--dir D] [--format text|json]"))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "agents dashboard", pos, *format); code != -1 {
		return code
	}
	fetch := func(ctx context.Context) (tui.Snapshot, error) { return dashboardSnapshot(ctx, *dir), nil }
	if *format == "json" {
		snap, _ := fetch(ctx)
		return writeJSONExit(streams, snap)
	}
	board := tui.NewDashboard(streams.Out)
	var err error
	if !ansi.IsTTY(streams.Out) { // a pipe gets one snapshot: the refresh loop needs a screen to clear
		snap, _ := fetch(ctx)
		err = board.RenderOnce(snap)
	} else {
		ctx, stop := cancelOnSignal(ctx)
		defer stop()
		err = board.Run(ctx, *interval, fetch)
	}
	if err != nil {
		return failRuntime(streams, "agents dashboard", err)
	}
	return ExitOK
}

// dashboardSnapshot reads dispatch records, this repository's lanes, proxy and vault state and today's usage.
func dashboardSnapshot(ctx context.Context, dir string) tui.Snapshot {
	snap := tui.Snapshot{UpdatedAt: time.Now()}
	read := tree.NewReader(dir).Read()
	snap.Dispatches = dashboardDispatches(read.Records)
	for _, issue := range read.Issues {
		snap.Health.Notes = append(snap.Health.Notes, "dispatch records: "+issue.Reason)
	}
	lanes, note := dashboardLanes(ctx)
	snap.Lanes = lanes
	if note != "" {
		snap.Health.Notes = append(snap.Health.Notes, note)
	}
	state := statusline.Read(ctx, "")
	snap.Health.ProxyStatus, snap.Health.ProxyAddress = state.Proxy.Status, state.Proxy.Addr
	snap.Health.VaultStatus = "present"
	if _, err := os.Stat(filepath.Join(paths.StateDir(), "vault.db")); errors.Is(err, iofs.ErrNotExist) {
		snap.Health.VaultStatus = "missing"
	} else if err != nil {
		snap.Health.VaultStatus = "error"
		snap.Health.Notes = append(snap.Health.Notes, "vault: "+err.Error())
	}
	snap.Usage = tui.UsageState{Usage: state.TodayUsage, Spend: state.TodaySpend, ActiveCount: countRunning(snap.Dispatches)}
	return snap
}

// dashboardDispatches lists every running dispatch, then the newest finished ones up to dashboardRecent.
func dashboardDispatches(records []tree.Record) []tui.DispatchRow {
	var running, done []tui.DispatchRow
	for _, rec := range records {
		if rec.Dispatch == nil {
			continue
		}
		d := rec.Dispatch
		row := tui.DispatchRow{ID: string(d.ID), Role: string(d.Role), Model: string(d.Route.Model),
			Status: string(d.Status), Tokens: d.Usage.TotalTokens()}
		if d.Status == status.DispatchRunning {
			running = append(running, row)
		} else {
			done = append(done, row)
		}
	}
	if len(done) > dashboardRecent {
		done = done[len(done)-dashboardRecent:]
	}
	return append(running, done...)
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

// dashboardLanes lists the lanes of the repository holding the working directory; outside one it returns a note.
func dashboardLanes(ctx context.Context) ([]tui.LaneRow, string) {
	repo, err := paths.RepoRoot("")
	if err != nil {
		return nil, "lanes: not inside a repository"
	}
	states, err := manager.Inspect(ctx, repo)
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
