package cli

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/review/loop"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/lanes/gitx"
	"github.com/edotau/claude-code/internal/lanes/lane"
	"github.com/edotau/claude-code/internal/lanes/sweep"
	"github.com/edotau/claude-code/internal/lanes/train"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/severity"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

type stateRow struct {
	Fact    string `json:"fact"`
	Command string `json:"command"`
}

// stateReport is the open local state `agents watch --state` adds: one list per kind.
type stateReport struct {
	Plans    []stateRow `json:"plans"`
	Lanes    []stateRow `json:"lanes"`
	Reviews  []stateRow `json:"reviews"`
	Landings []stateRow `json:"landings"`
	Failures []stateRow `json:"failures"`
}

// stateWidth is the widest fact row text prints (commands print whole); --format json keeps full values.
const stateWidth = 120

func printStateReport(r *stateReport) {
	printState("plans", r.Plans)
	printState("lanes", r.Lanes)
	printState("reviews", r.Reviews)
	printState("landings", r.Landings)
	printState("failures", r.Failures)
}

// printState prints each fact; a run of rows sharing one command prints it once, after the run.
func printState(name string, rows []stateRow) {
	fmt.Println(name + ":")
	if len(rows) == 0 {
		fmt.Println("  none")
		return
	}
	for i, r := range rows {
		fmt.Println(textutil.TruncateCells("  "+r.Fact, stateWidth, "..."))
		if r.Command != "" && (i+1 == len(rows) || rows[i+1].Command != r.Command) {
			fmt.Println("    " + r.Command)
		}
	}
}

func stateCommand(words ...string) string {
	return textutil.ShellJoin(append([]string{"claude-code"}, words...))
}

func collectState() (stateReport, error) {
	r := stateReport{Plans: []stateRow{}, Lanes: []stateRow{}, Reviews: []stateRow{}, Landings: []stateRow{}, Failures: []stateRow{}}
	cwd, err := os.Getwd()
	if err != nil {
		return r, err
	}
	_, main := paths.CheckoutOf(cwd)
	root := cmp.Or(main, cwd)
	if err = collectPlans(&r, root); err != nil {
		return r, err
	}
	if err = collectLanes(&r, cwd); err != nil {
		return r, err
	}
	if err = collectReviews(&r); err != nil {
		return r, err
	}
	failures, err := failureRows(worktree.FailuresDir(), false)
	if err != nil {
		return r, err
	}
	for _, f := range failures {
		fact := fmt.Sprintf("%s %s %s %s", f.ID, f.Kind, f.Subject, f.Summary)
		if f.Holder != "" {
			fact += " [claimed by " + f.Holder + "]"
		}
		r.Failures = append(r.Failures, stateRow{fact, stateCommand("failures", "claim", f.ID)})
	}
	return r, nil
}

func collectPlans(r *stateReport, root string) error {
	p, err := plans.Ready(plans.ReadyInput{Root: root, Claims: readyClaims})
	if err != nil {
		return err
	}
	for _, t := range p.Ready {
		r.Plans = append(r.Plans, stateRow{filepath.Base(t.Plan) + ": " + t.ID + " ready", t.Command})
	}
	for _, t := range p.NotReady {
		row := stateRow{filepath.Base(t.Plan) + ": " + t.ID + ": " + t.Reason, stateCommand("plan", "ready")}
		if !slices.Contains(r.Plans, row) { // a plan that repeats a task id would print the same fact twice
			r.Plans = append(r.Plans, row)
		}
	}
	return nil
}

func collectLanes(r *stateReport, cwd string) error {
	ctx := context.Background()
	store, err := lane.OpenStore(cwd)
	if err != nil {
		return err
	}
	metas, err := store.List(ctx)
	if err != nil {
		return err
	}
	g := gitx.New(store.MainDir)
	for _, m := range metas {
		r.Lanes = append(r.Lanes, laneMetaRow(ctx, g, m))
	}
	if queued, err := train.ListQueue(ctx, store.MainDir, ""); err == nil {
		for _, q := range queued {
			r.Landings = append(r.Landings, stateRow{q.Lane + ": queued (" + worktree.ShortOID(q.TipOID) + ")", stateCommand("worktree", "land", "--drain")})
		}
	}
	return nil
}

// laneMetaRow offers clean for a merged clean lane, land otherwise; a dirty merged lane gets no command.
func laneMetaRow(ctx context.Context, g *gitx.Runner, m lane.Meta) stateRow {
	safety, _ := sweep.CheckBranchSafe(ctx, g, "HEAD", m.Branch)
	dirty := laneDirtyCount(ctx, m.Path)
	busy, _ := worktree.InUseBy(m.Path)
	var flags []string
	if safety.Safe {
		flags = append(flags, "merged")
	}
	if dirty > 0 {
		flags = append(flags, fmt.Sprintf("%d dirty", dirty))
	}
	if busy != "" {
		flags = append(flags, "busy")
	}
	if len(flags) == 0 {
		flags = append(flags, "active")
	}
	fact := m.Name + ": " + strings.Join(flags, ", ")
	switch {
	case dirty > 0 && safety.Safe:
		return stateRow{fact + fmt.Sprintf(", holds %d uncommitted files", dirty), ""}
	case safety.Safe && dirty == 0 && busy == "":
		return stateRow{fact, stateCommand("worktree", "clean", m.Name)}
	case safety.Safe:
		return stateRow{fact, stateCommand("worktree", "list")}
	}
	return stateRow{fact, stateCommand("worktree", "land", m.Name)}
}

func laneDirtyCount(ctx context.Context, dir string) int {
	out, err := gitx.New(dir).Read(ctx, "status", "--porcelain")
	if err != nil {
		return 0
	}
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return 0
	}
	return len(strings.Split(trimmed, "\n"))
}

func collectReviews(r *stateReport) error {
	dir := filepath.Join(paths.StateDir(), "ask", "reviews")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.Type().IsRegular() || filepath.Ext(e.Name()) != ".json" {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		var status bytes.Buffer
		if err := loop.ReviewRoundStatus(id, "text", &status); err != nil {
			return err
		}
		if strings.HasSuffix(status.String(), "stop: clean\n") {
			continue
		}
		r.Reviews = append(r.Reviews, stateRow{id + ": " + latestRound(status.String()), stateCommand("review", "round", id)})
	}
	return nil
}

// noFindings is the zero counts a round status line prints for a round with no findings.
var noFindings = strings.Join(severity.Names(), " 0 ") + " 0,"

// latestRound is the stop line, then the last round line of a ledger's status text.
func latestRound(status string) string {
	lines := strings.Split(strings.TrimSpace(status), "\n")
	stop := lines[len(lines)-1]
	if len(lines) == 1 {
		return stop
	}
	round := lines[len(lines)-2]
	if len(lines) == 2 && strings.Contains(round, noFindings) && !strings.Contains(round, "not run 0,") {
		return stop + "; round 1 has no findings and at least one reviewer did not run"
	}
	return stop + "; " + round
}
