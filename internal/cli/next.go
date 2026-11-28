package cli

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/dev/worktree"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
)

type nextRow struct {
	Fact    string `json:"fact"`
	Command string `json:"command"`
}

type nextReport struct {
	Plans    []nextRow `json:"plans"`
	Lanes    []nextRow `json:"lanes"`
	Reviews  []nextRow `json:"reviews"`
	Landings []nextRow `json:"landings"`
	Failures []nextRow `json:"failures"`
}

func cmdNext(args []string) int {
	fs := helptext.NewFlagSet("next", helptext.Page{Usage: "claude-code next [--format text|json]",
		About: "Show open local state and commands for it."})
	format := helptext.FormatFlag(fs)
	if code, done := helptext.Parse(fs, args); done {
		return code
	}
	if fs.NArg() != 0 {
		return helptext.FailUsage("next: takes flags only")
	}
	rep, err := collectNext()
	if err != nil {
		return helptext.Fail("next: %v", err)
	}
	if *format == helptext.JSON {
		return helptext.WriteJSONOrFail("next", rep)
	}
	printNext("plans", rep.Plans)
	printNext("lanes", rep.Lanes)
	printNext("reviews", rep.Reviews)
	printNext("landings", rep.Landings)
	printNext("failures", rep.Failures)
	return 0
}

func printNext(name string, rows []nextRow) {
	fmt.Println(name + ":")
	if len(rows) == 0 {
		fmt.Println("  none")
		return
	}
	for _, r := range rows {
		fmt.Printf("  %s\n    %s\n", r.Fact, r.Command)
	}
}

func nextCommand(words ...string) string {
	return textutil.ShellJoin(append([]string{"claude-code"}, words...))
}

func collectNext() (nextReport, error) {
	r := nextReport{Plans: []nextRow{}, Lanes: []nextRow{}, Reviews: []nextRow{}, Landings: []nextRow{}, Failures: []nextRow{}}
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
		r.Failures = append(r.Failures, nextRow{fact, nextCommand("failures", "claim", f.ID)})
	}
	return r, nil
}

func collectPlans(r *nextReport, root string) error {
	p, err := plans.Ready(plans.ReadyInput{Root: root, Claims: readyClaims})
	if err != nil {
		return err
	}
	for _, t := range p.Ready {
		r.Plans = append(r.Plans, nextRow{t.Plan + ": " + t.ID + " ready", t.Command})
	}
	for _, t := range p.NotReady {
		row := nextRow{t.Plan + ": " + t.ID + ": " + t.Reason, nextCommand("plan", "ready")}
		if !slices.Contains(r.Plans, row) { // a plan that repeats a task id would print the same fact twice
			r.Plans = append(r.Plans, row)
		}
	}
	return nil
}

func collectLanes(r *nextReport, cwd string) error {
	repo, err := worktree.ResolveRepo(cwd)
	if err != nil {
		return err
	}
	lanes, err := worktree.List(repo)
	if err != nil {
		return err
	}
	for _, lane := range lanes {
		verb := "land"
		if lane.EligibleForClean() {
			verb = "clean"
		}
		fact := fmt.Sprintf("%s dirty=%t merged=%t %s", lane.Path, lane.Dirty, lane.Merged, strings.Join(lane.Problems, "; "))
		r.Lanes = append(r.Lanes, nextRow{strings.TrimSpace(fact), nextCommand("worktree", verb, filepath.Base(lane.Path))})
	}
	queued, err := worktree.ReadQueueForReport(repo.Main)
	if err != nil {
		return err
	}
	for _, q := range queued {
		r.Landings = append(r.Landings, nextRow{q.Lane + ": " + q.Reason + " " + q.Detail, nextCommand("worktree", "land", filepath.Base(q.Lane))})
	}
	return nil
}

func collectReviews(r *nextReport) error {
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
		if err := ask.ReviewRoundStatus(id, "text", &status); err != nil {
			return err
		}
		if strings.HasSuffix(status.String(), "stop: clean\n") {
			continue
		}
		fact := id + ": " + strings.ReplaceAll(strings.TrimSpace(status.String()), "\n", "; ")
		r.Reviews = append(r.Reviews, nextRow{fact, nextCommand("review", "round", id)})
	}
	return nil
}

func nextSpec() *helptext.Node {
	return &helptext.Node{Flags: []helptext.Flag{helptext.CompletionFormatFlag()}}
}
