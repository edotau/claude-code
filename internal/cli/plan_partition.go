package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/agent/ask"
	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/dev/codegraph"
	"github.com/edotau/claude-code/internal/dev/plans"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/router"
)

// planRoutePreview is a read-only route, with local pending load spread across the current wave.
type planRoutePreview struct {
	ID       string `json:"id"`
	Agent    string `json:"agent,omitempty"`
	Provider string `json:"provider,omitempty"`
	Profile  string `json:"profile,omitempty"`
	Model    string `json:"model,omitempty"`
	Reason   string `json:"reason,omitempty"`
}

type planPartitionPreview struct {
	plans.PlanPartition
	Routes   []planRoutePreview `json:"routes"`
	Dispatch string             `json:"wave_1_dispatch"`
}

// loadPlanPartition resolves and partitions the plan; a non-zero code is the CLI exit status.
func loadPlanPartition(file string, byDir, groupIndirect bool) (plans.PlanPartition, int) {
	var p plans.PlanPartition
	cwd, err := os.Getwd()
	if err != nil {
		return p, helptext.Fail("plan partition: %v", err)
	}
	top, _ := paths.CheckoutOf(cwd)
	if groupIndirect && top == "" {
		return p, helptext.FailUsage("plan partition: %s is not in a git checkout", cwd)
	}
	file, err = plans.ResolvePlan(top, file)
	if err != nil {
		return p, helptext.FailUsage("plan partition: %v", err)
	}
	if !byDir && top != "" {
		p, err = plans.PartitionPlanGraph(file, top, plans.PlanPartitionOpts{GroupIndirect: groupIndirect})
	} else {
		p, err = plans.PartitionPlan(file)
	}
	switch {
	case err == nil:
		return p, 0
	case errors.Is(err, codegraph.ErrRuntime):
		return p, helptext.Fail("plan partition: %v", err)
	default:
		return p, helptext.FailUsage("plan partition: %v", err)
	}
}

func partitionPlanPreview(file string, rf *ask.RouteFlags, asJSON, byDir, groupIndirect bool, viz string) int {
	p, code := loadPlanPartition(file, byDir, groupIndirect)
	if code != 0 {
		return code
	}
	if viz != "" {
		out, err := p.RenderViz(viz)
		if err != nil {
			return helptext.FailUsage("plan partition: %v", err)
		}
		fmt.Print(out)
		return 0
	}
	args, err := rf.Args()
	if err != nil {
		return helptext.FailUsage("plan partition: %v", err)
	}
	ctx, err := partitionPreviewContext(args)
	if err != nil {
		return helptext.FailUsage("plan partition: %v", err)
	}
	r := planPartitionPreview{PlanPartition: p}
	r.Routes, err = partitionPlanRoutes(ctx, p)
	if err != nil {
		return helptext.Fail("plan partition routes: %v", err)
	}
	r.Dispatch, err = partitionWaveCommand(r, args)
	if err != nil {
		return helptext.Fail("plan partition dispatch: %v", err)
	}
	if asJSON {
		return helptext.WriteJSONOrFail("plan partition", r)
	}
	printPlanPartition(r)
	return 0
}

func partitionPathFlags(pos []string, run, name, target string, readOnly, contract bool) bool {
	return len(pos) != 0 || run != "" || name != "" || target != "README.md" || readOnly || contract
}

func partitionPreviewContext(args []string) (context.Context, error) {
	ctx := agent.PeekContext(context.Background())
	if len(args) == 0 {
		return ctx, nil
	}
	opts, _, err := agent.ParseLaunchArgs(args, false)
	if err != nil {
		return ctx, err
	}
	reg, err := providers.Load()
	if err != nil {
		return ctx, err
	}
	return agent.ApplyLaunchOverlay(ctx, reg, &opts, false)
}

func partitionPlanRoutes(ctx context.Context, p plans.PlanPartition) ([]planRoutePreview, error) {
	reg, err := providers.Load()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	options := agent.AvailableOptions(reg, now)
	state := router.LoadState()
	tasks := map[string]plans.WaveTask{}
	for _, t := range p.Tasks {
		tasks[t.ID] = t
	}
	var out []planRoutePreview
	for _, wave := range p.Waves {
		pending := map[string]int{}
		for _, id := range wave {
			t := tasks[id]
			if t.Manual {
				out = append(out, planRoutePreview{ID: id, Reason: "main session / external-worktree operation (not a repo-file leaf)"})
				continue
			}
			candidates := partitionRouteCandidates(ctx, t, options, state, now)
			picked := partitionPickRoute(reg, candidates, pending, now)
			picked.ID = id
			out = append(out, picked)
		}
	}
	return out, nil
}

// partitionRouteCandidates uses ask's preview resolver without advancing rotation history.
func partitionRouteCandidates(ctx context.Context, t plans.WaveTask, options []agent.Option, state router.State, now time.Time) map[string]planRoutePreview {
	out := map[string]planRoutePreview{}
	for _, o := range options {
		if partitionSkipOption(o, out, state, now) {
			continue
		}
		ch, _, err := agent.PreviewRoute(ctx, agent.RouteReq{Agent: o.Agent, Model: agent.AutoModel,
			Profile: o.Profile, Provider: o.Provider, Task: t.Task, Preview: true})
		if err != nil || len(ch.Dispatches) == 0 {
			continue
		}
		d := ch.Dispatches[0]
		if d.Route.Profile != o.Profile || ch.Plan == nil || !ch.Plan.Fence.Allows(o.Profile) {
			continue
		}
		if state.ModelCoolingUntil(d.Account, d.Model).After(now) || state.ModelDead(d.Account, d.Model, now) {
			continue
		}
		out[o.Profile] = planRoutePreview{Agent: o.Agent, Provider: o.Provider, Profile: o.Profile, Model: d.Model}
	}
	return out
}

// partitionPickRoute widens the auto ranker's group with private row copies; provider/account identities stay intact.
func partitionPickRoute(reg *providers.Registry, candidates map[string]planRoutePreview, pending map[string]int, now time.Time) planRoutePreview {
	ranking := &providers.Registry{Providers: map[string]*providers.Provider{}}
	for name := range candidates {
		row := reg.Row(name)
		if row == nil {
			continue
		}
		p := *row
		p.Preset = providers.PresetDatabricks
		ranking.Providers[name] = &p
	}
	q := router.WorkspaceQuery[string]{Pending: pending,
		Findings: func(*providers.Provider, string, string, time.Time) []string { return nil },
		Cooling:  func(*providers.Provider, time.Time) bool { return false },
		Unserved: func(string, []string) error { return &plans.WaveError{Reason: "no ready route"} }}
	order, _, err := router.RankWorkspaces(ranking, q, now)
	if err != nil || len(order) == 0 {
		return planRoutePreview{Reason: "no ready route inside the overlay fence; rerun partition after credentials/cooldowns change"}
	}
	pending[order[0]]++ // preview-local only: neither account slots nor persistent rotation history is consumed
	return candidates[order[0]]
}

// partitionWaveCommand keeps source IDs in one-task manifests, launched together without the old batch's 24-job cap.
func partitionWaveCommand(r planPartitionPreview, routeArgs []string) (string, error) {
	if len(r.Waves) == 0 {
		return "# no ready tasks\n", nil
	}
	tasks := map[string]plans.WaveTask{}
	routes := map[string]planRoutePreview{}
	for _, t := range r.Tasks {
		tasks[t.ID] = t
	}
	for _, row := range r.Routes {
		routes[row.ID] = row
	}
	var out strings.Builder
	fmt.Fprintln(&out, `wave_dir=$(mktemp -d)`)
	count := 0
	for _, id := range r.Waves[0] {
		t, pick := tasks[id], routes[id]
		if pick.Reason != "" {
			fmt.Fprintf(&out, "# %s: %s\n", id, pick.Reason)
			continue
		}
		command, err := partitionLeafCommand(t, pick, routeArgs)
		if err != nil {
			return "", err
		}
		fmt.Fprint(&out, command)
		count++
		if count%r.MachineCeiling == 0 {
			fmt.Fprintln(&out, "wait")
		}
	}
	if count%r.MachineCeiling != 0 {
		fmt.Fprintln(&out, "wait")
	}
	return out.String(), nil
}

func partitionLeafCommand(t plans.WaveTask, pick planRoutePreview, routeArgs []string) (string, error) {
	// A one-task plan retains Phase N.M, so the existing runner records the original plan_task, not a synthetic ID.
	phase, _, _ := strings.Cut(strings.TrimPrefix(t.ID, "Phase "), ".")
	if _, err := fmt.Sscan(phase, &t.Wave); err != nil {
		return "", err
	}
	t.Agent, t.Profile, t.Leaf = pick.Agent, pick.Provider+"·"+pick.Profile, pick.Agent
	t.BlockedBy, t.Manual, t.Done = nil, false, false
	data, err := textutil.MarshalNoEscape(t)
	if err != nil {
		return "", err
	}
	var out strings.Builder
	fmt.Fprintf(&out, "# %s: %s %s·%s (%s)\n", t.ID, pick.Agent, pick.Provider, pick.Profile, pick.Model)
	fmt.Fprintf(&out, "wave_plan=\"$wave_dir/%s.jsonl\"\n", strings.TrimPrefix(t.ID, "Phase "))
	fmt.Fprintf(&out, "printf '%%s\\n' %s > \"$wave_plan\"\n", textutil.ShellQuote(string(data)))
	fmt.Fprint(&out, `claude-code agents dispatch --waves "$wave_plan"`)
	if len(routeArgs) > 0 {
		fmt.Fprint(&out, " "+textutil.ShellJoin(routeArgs))
	}
	fmt.Fprintln(&out, " &")
	return out.String(), nil
}

func printPlanPartition(r planPartitionPreview) {
	fmt.Printf("plan: %s\n", r.Path)
	fmt.Printf("machine ceiling: %d (4 x CPUs); account slots spread load, never cap wave width; dispatch remains subject to free memory\n", r.MachineCeiling)
	if r.ReviewSignal != "" {
		fmt.Printf("plan review: cross-family (signal: %s)\n", r.ReviewSignal)
	}
	fmt.Println("lanes (computed | tasks | hand-written Lanes table):")
	for _, lane := range r.Lanes {
		fmt.Printf("  %s | %s | %s\n", lane.ID, strings.Join(lane.Tasks, ", "), cmp.Or(strings.Join(lane.Table, ", "), "not listed"))
	}
	fmt.Println("collectors (one review after the phase's lanes merge):")
	for _, c := range r.Collectors {
		fmt.Printf("  %s: %s\n", c.Phase, strings.Join(c.Lanes, ", "))
	}
	printPartitionWaves("dependency levels (Blocked by only)", r.Levels)
	printPartitionWaves("waves (one writer per lane; ready tasks in numeric ID order)", r.Waves)
	fmt.Printf("critical path (%d tasks, remaining Blocked-by graph): %s\n", len(r.CriticalPath), strings.Join(r.CriticalPath, " -> "))
	fmt.Println("blocks two or more:")
	for _, id := range slices.Sorted(maps.Keys(r.Blockers)) {
		fmt.Printf("  %s -> %s\n", id, strings.Join(r.Blockers[id], ", "))
	}
	for _, id := range slices.Sorted(maps.Keys(r.Held)) {
		fmt.Printf("held: %s: %s\n", id, r.Held[id])
	}
	for _, file := range slices.Sorted(maps.Keys(r.Hot)) {
		fmt.Printf("hot: %s queued %d: %s\n", file, len(r.Hot[file]), strings.Join(r.Hot[file], ", "))
	}
	printIndirectOverlaps(r.Indirect)
	printPartitionTable(r)
	fmt.Println("spread (read-only preview; effective overlay fence respected; cooling routes skipped, no rotation stamps):")
	for _, row := range r.Routes {
		if row.Reason != "" {
			fmt.Printf("  %s: %s\n", row.ID, row.Reason)
			continue
		}
		fmt.Printf("  %s: %s %s·%s %s\n", row.ID, row.Agent, row.Provider, row.Profile, row.Model)
	}
	for _, note := range r.Notes {
		fmt.Println("note: " + note)
	}
	fmt.Println("note: wave-1 commands use one-task JSONL plans retaining source IDs, run concurrently up to the machine ceiling. The source plan is unchanged. Re-run partition as leaves land; future routes are previews, not reservations.")
	fmt.Println("wave-1 dispatch (generated plan; nothing has run):")
	fmt.Print(r.Dispatch)
}

// printPartitionTable prints one row per open task, then the collector's review and land rows.
func printPartitionTable(r planPartitionPreview) {
	routes := map[string]planRoutePreview{}
	for _, row := range r.Routes {
		routes[row.ID] = row
	}
	fmt.Println("dispatch table (task | owned files | blocked by | agent | profile):")
	for _, t := range r.Tasks {
		if t.Done {
			continue
		}
		pick := routes[t.ID]
		agentName, profile := cmp.Or(pick.Agent, t.Agent, "main session"), cmp.Or(pick.Profile, t.Profile, "-")
		if pick.Profile != "" && pick.Provider != "" {
			profile = pick.Provider + "·" + pick.Profile
		}
		fmt.Printf("  %s | %s | %s | %s | %s\n", t.ID, cmp.Or(strings.Join(t.Owns, ", "), "-"),
			cmp.Or(strings.Join(t.BlockedBy, ", "), "-"), agentName, profile)
	}
	for _, c := range r.Collectors {
		prev := "lanes " + strings.Join(c.Lanes, ", ") // each collector step waits on the one before it
		for _, step := range []string{"review", "land"} {
			fmt.Printf("  %s %s | - | %s | main session | -\n", c.Phase, step, prev)
			prev = c.Phase + " " + step
		}
	}
}

func printIndirectOverlaps(overlaps []codegraph.IndirectOverlap) {
	if len(overlaps) == 0 {
		return
	}
	fmt.Println("indirect overlaps (1-hop blast radius across lanes; consider Blocked by):")
	for _, ov := range overlaps {
		fmt.Printf("  %s -> %s (%s: %s)\n", ov.FromTask, ov.ToTask, ov.Reason, strings.Join(ov.Files, ", "))
	}
}

func printPartitionWaves(label string, waves [][]string) {
	fmt.Println(label + ":")
	for i, ids := range waves {
		fmt.Printf("  %d (width %d): %s\n", i+1, len(ids), strings.Join(ids, ", "))
	}
}

func partitionSkipOption(o agent.Option, picked map[string]planRoutePreview, state router.State, now time.Time) bool {
	return !o.Ready || picked[o.Profile].Profile != "" || state.CoolingUntil(o.Provider+"·"+o.Profile).After(now)
}
