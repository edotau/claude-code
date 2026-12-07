package agents

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	drivers "github.com/edotau/claude-code/internal/driver/registry"
	"github.com/edotau/claude-code/internal/flow/lane/collect"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/lane/pool"
	"github.com/edotau/claude-code/internal/flow/pattern"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/verb"
)

// briefFlag collects one or more --brief paths; two or more run as a fan-out then consolidate.
type briefFlag []string

func (f *briefFlag) String() string { return strings.Join(*f, ",") }

func (f *briefFlag) Set(raw string) error {
	if s := strings.TrimSpace(raw); s != "" {
		*f = append(*f, s)
		return nil
	}
	return errors.New("empty --brief path")
}

// fanOutPreview is what --dry-run prints for a multi-brief dispatch.
type fanOutPreview struct {
	Policy pattern.Policy     `json:"policy"`
	Base   string             `json:"base,omitempty"`
	Leaves []fanOutLeafReview `json:"leaves"`
}

type fanOutLeafReview struct {
	Index  int             `json:"index"`
	Brief  subagents.Brief `json:"brief"`
	Plan   route.RoutePlan `json:"plan"`
	Render string          `json:"rendered,omitempty"`
}

// fanOutReport is the JSON/text result of a multi-brief dispatch.
type fanOutReport struct {
	Status        status.ResultStatus      `json:"status"`
	Policy        pattern.Policy           `json:"policy"`
	Base          string                   `json:"base,omitempty"`
	Output        subagents.Handback       `json:"output"`
	Leaves        []subagents.LeafOutcome  `json:"leaves"`
	Consolidation *subagents.Consolidation `json:"consolidation,omitempty"`
	CheckoutDrift []string                 `json:"checkout_drift,omitempty"`
	Error         *subagents.DispatchError `json:"error,omitempty"`
}

func runMultiBriefDispatch(ctx context.Context, streams verb.IO, df dispatchFlags) int {
	policy, err := parseFanOutPolicy(df.policy)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
		return verb.ExitUsage
	}
	workdir, err := resolveDispatchWorkdir(df.workdir)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	briefs, err := loadBriefs(df.briefs, workdir, streams)
	if err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
		return verb.ExitUsage
	}
	if err := checkBriefOwns(briefs); err != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", err)
		return verb.ExitUsage
	}
	repoRoot, base, beforeDirty, err := resolveFanOutBase(ctx, workdir, briefs, streams.Err)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	if df.dryRun {
		return renderFanOutDryRun(ctx, streams, df, policy, base, briefs)
	}
	return execFanOut(ctx, streams, df, policy, repoRoot, workdir, base, beforeDirty, briefs)
}

func parseFanOutPolicy(raw string) (pattern.Policy, error) {
	switch p := pattern.Policy(strings.TrimSpace(raw)); p {
	case "", pattern.FailFast:
		return pattern.FailFast, nil
	case pattern.CollectAll:
		return pattern.CollectAll, nil
	default:
		return "", fmt.Errorf("invalid --policy %q (want fail-fast|collect-all)", raw)
	}
}

func loadBriefs(pathsList []string, workdir string, streams verb.IO) ([]subagents.Brief, error) {
	briefs := make([]subagents.Brief, 0, len(pathsList))
	stdinUsed := false
	for _, p := range pathsList {
		if p == "-" {
			if stdinUsed {
				return nil, errors.New("--brief - may only be passed once")
			}
			stdinUsed = true
		}
		b, err := readBrief(p, streams.In)
		if err != nil {
			return nil, err
		}
		fillBriefRecall(&b, workdir, streams.Err)
		if _, err := b.Render(); err != nil {
			return nil, fmt.Errorf("--brief %s: %w", p, err)
		}
		briefs = append(briefs, b)
	}
	return briefs, nil
}

func checkBriefOwns(briefs []subagents.Brief) error {
	leaves := make([]collect.Leaf, len(briefs))
	for i, b := range briefs {
		leaves[i] = collect.Leaf{Index: i, ID: b.ID, Owns: b.Owns, ReadOnly: b.ReadOnly}
	}
	return collect.CheckOwns(leaves)
}

func resolveFanOutBase(ctx context.Context, workdir string, briefs []subagents.Brief, errw io.Writer) (string, string, []string, error) {
	repoRoot, err := paths.RepoRoot(workdir)
	if err != nil {
		if anyWritable(briefs) {
			return "", "", nil, fmt.Errorf("multi-brief write dispatch requires a git checkout: %w", err)
		}
		return "", "", nil, nil
	}
	base := ""
	for _, b := range briefs {
		if s := strings.TrimSpace(b.Base); s != "" {
			base = s
			break
		}
	}
	if base == "" {
		if base, err = gitx.RevParse(ctx, repoRoot, "HEAD^{commit}"); err != nil {
			return "", "", nil, fmt.Errorf("resolve HEAD base: %w", err)
		}
	}
	for i := range briefs {
		if briefs[i].Base == "" && !briefs[i].ReadOnly {
			briefs[i].Base = base
		}
	}
	dirty, err := gitx.StatusPorcelain(ctx, repoRoot)
	if err == nil && len(dirty) > 0 {
		fmt.Fprintf(errw, "claude-code agents dispatch: checkout has %d uncommitted entries; leaves start from %s (notice only)\n",
			len(dirty), shortSHA(base))
	}
	return repoRoot, base, dirty, nil
}

func anyWritable(briefs []subagents.Brief) bool {
	for _, b := range briefs {
		if !b.ReadOnly {
			return true
		}
	}
	return false
}

func renderFanOutDryRun(
	ctx context.Context, streams verb.IO, df dispatchFlags, policy pattern.Policy, base string, briefs []subagents.Brief,
) int {
	prev := fanOutPreview{Policy: policy, Base: base, Leaves: make([]fanOutLeafReview, len(briefs))}
	code := verb.ExitOK
	for i, b := range briefs {
		plan, err := resolveBriefRoute(ctx, b, df)
		if err != nil || len(plan.Hops) == 0 {
			code = verb.ExitRuntime
		}
		rendered, _ := b.Render()
		prev.Leaves[i] = fanOutLeafReview{Index: i, Brief: b, Plan: plan, Render: rendered}
	}
	if df.rf.Format == "json" {
		if jc := verb.WriteJSONExit(streams, prev); jc != verb.ExitOK {
			return jc
		}
		return code
	}
	fmt.Fprintf(streams.Out, "fan-out: leaves=%d  policy=%s  base=%s\n", len(briefs), policy, shortSHA(base))
	for _, l := range prev.Leaves {
		formatDispatchRouteText(streams.Out, fmt.Sprintf("leaf %d", l.Index), l.Plan)
	}
	return code
}

func execFanOut(
	ctx context.Context, streams verb.IO, df dispatchFlags, policy pattern.Policy,
	repoRoot, workdir, base string, beforeDirty []string, briefs []subagents.Brief,
) int {
	reg, closeReg, err := NewDriverRegistry()
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	defer closeReg()
	mgr, err := newFanOutPool(repoRoot, len(briefs))
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	runner, err := pattern.New(pattern.Config{
		Launch:    fanOutLauncher(reg, df, workdir),
		Lease:     fanOutLeaser(mgr),
		Diff:      gitx.DiffSince,
		CheckOwns: checkBriefOwns,
	})
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	steps := make([]pattern.Step[struct{}, subagents.Handback], len(briefs))
	for i, b := range briefs {
		steps[i] = pattern.Leaf[struct{}, subagents.Handback](runner, b)
	}
	opts := pattern.Options[subagents.Handback]{Policy: policy, Merge: mergeHandbacks}
	if anyWritable(briefs) {
		opts.Consolidate = fanOutConsolidator(mgr, df.collector, base)
	}
	fan, err := pattern.FanOut(runner, opts, steps...)
	if err != nil {
		return verb.FailRuntime(streams, "agents dispatch", err)
	}
	res, runErr := fan.Run(ctx, pattern.Brief[struct{}]{Brief: subagents.Brief{Base: base}})
	report := fanOutReport{
		Status: res.Status, Policy: policy, Base: base, Output: res.Output,
		Leaves: res.Leaves, Consolidation: res.Consolidation, Error: res.Err,
		CheckoutDrift: checkoutDrift(ctx, repoRoot, beforeDirty),
	}
	return writeFanOutReport(streams, df.rf.Format, report, runErr)
}

func newFanOutPool(repoRoot string, count int) (*pool.Manager, error) {
	if repoRoot == "" {
		return nil, nil
	}
	return pool.New(repoRoot, pool.Options{Slots: max(pattern.DefaultSlots+1, count+1)})
}

func fanOutLeaser(mgr *pool.Manager) pattern.LeaseFunc {
	return func(ctx context.Context, base string) (string, func(), error) {
		if mgr == nil {
			return "", nil, errors.New("worktree pool unavailable outside a git repo")
		}
		lease, err := acquirePoolLease(ctx, mgr, base)
		if err != nil {
			return "", nil, err
		}
		return lease.Path, func() { _ = lease.Release(context.Background()) }, nil
	}
}

func acquirePoolLease(ctx context.Context, mgr *pool.Manager, rev string) (*pool.Lease, error) {
	for {
		lease, err := mgr.TryAcquire(ctx, rev, 1)
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, pool.ErrBusy) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func fanOutLauncher(reg *drivers.Registry, df dispatchFlags, fallbackDir string) pattern.LaunchFunc {
	return func(ctx context.Context, b subagents.Brief, workdir string, schema []byte) (subagents.Completion, error) {
		plan, err := resolveBriefRoute(ctx, b, df)
		if err != nil || len(plan.Hops) == 0 {
			return subagents.Completion{}, fmt.Errorf("no route: %s", cmp.Or(plan.Reason, errString(err)))
		}
		prompt, err := b.Render()
		if err != nil {
			return subagents.Completion{}, err
		}
		dir := cmp.Or(workdir, fallbackDir)
		res, runErr := RunDispatch(ctx, reg, DispatchRun{
			Plan: plan, Workdir: dir, Prompt: prompt, role: b.Role,
			parent: idsOrEnv(df.parent), dispatchID: b.ID,
			timeout: cmp.Or(b.Budget.Deadline, df.timeout), tools: df.tools,
			OutputSchema: schema, retry: plan.Request.Overlay.Fallback != route.FallbackNone,
		})
		if runErr != nil && res.Completion.Status == "" {
			return res.Completion, runErr
		}
		return res.Completion, nil
	}
}

func resolveBriefRoute(ctx context.Context, b subagents.Brief, df dispatchFlags) (route.RoutePlan, error) {
	rf := df.rf
	agent := cmp.Or(string(b.Route.Agent), df.agent, string(route.AgentClaude))
	rf.Provider = cmp.Or(string(b.Route.Provider), rf.Provider)
	rf.Profile = cmp.Or(string(b.Route.Profile), rf.Profile)
	rf.Model = cmp.Or(string(b.Route.Model), rf.Model)
	rf.Runner = cmp.Or(string(b.Route.Runner), rf.Runner)
	rf.Tier = cmp.Or(string(b.Route.Tier), rf.Tier)
	rf.Effort = cmp.Or(string(b.Route.Effort), rf.Effort)
	rf.Pool = cmp.Or(string(b.Route.Pool), rf.Pool)
	rf.Fallback = cmp.Or(string(b.Route.Fallback), rf.Fallback)
	rf.Task = b.Goal
	in, err := gateway.LoadPickInput(ctx, agent, gateway.WithProfileProvider(ctx, rf))
	if err != nil {
		return route.RoutePlan{Reason: err.Error()}, err
	}
	return pick.Plan(in)
}

func fanOutConsolidator(mgr *pool.Manager, collectorDir, base string) func(context.Context, []pattern.Part) (subagents.Consolidation, error) {
	return func(ctx context.Context, parts []pattern.Part) (subagents.Consolidation, error) {
		dir := collectorDir
		release := func() {}
		if dir == "" {
			if mgr == nil {
				return subagents.Consolidation{}, errors.New("collector worktree requires a git repo")
			}
			lease, err := acquirePoolLease(ctx, mgr, base)
			if err != nil {
				return subagents.Consolidation{}, fmt.Errorf("lease collector: %w", err)
			}
			dir = lease.Path
			release = func() { _ = lease.Release(context.Background()) }
		}
		defer release()
		leaves := partsToCollectLeaves(parts)
		opts := collect.Options{
			Dir: dir, Format: "make format", Lint: "go vet ./...", Test: "go build ./...",
			Redispatch: func(rctx context.Context, index int, _ subagents.MergeConflict, newBase string) (collect.Leaf, error) {
				p, err := parts[index].Rerun(rctx, newBase)
				if err != nil {
					return collect.Leaf{}, err
				}
				return partToCollectLeaf(index, p), nil
			},
		}
		return collect.Consolidate(ctx, opts, leaves)
	}
}

func partsToCollectLeaves(parts []pattern.Part) []collect.Leaf {
	leaves := make([]collect.Leaf, len(parts))
	for i, p := range parts {
		leaves[i] = partToCollectLeaf(i, p)
	}
	return leaves
}

func partToCollectLeaf(index int, p pattern.Part) collect.Leaf {
	return collect.Leaf{
		Index: index, ID: p.Outcome.ID, Owns: p.Brief.Owns, ReadOnly: p.Brief.ReadOnly,
		Base: p.Brief.Base, Patch: p.Patch, Status: p.Outcome.Status,
		Route: p.Outcome.Route, Usage: p.Outcome.Usage, Err: p.Outcome.Err,
	}
}

func mergeHandbacks(a, b subagents.Handback) (subagents.Handback, error) {
	out := subagents.Handback{
		Status:  worseHandbackStatus(a.Status, b.Status),
		Summary: strings.TrimSpace(strings.Join(nonEmptyStrings(a.Summary, b.Summary), "\n")),
		Files:   appendUniqueStrings(a.Files, b.Files),
		Verify:  appendUniqueStrings(a.Verify, b.Verify),
		Unfixed: appendUniqueStrings(a.Unfixed, b.Unfixed),
		Done:    a.Done && b.Done,
		Changes: append(slices.Clone(a.Changes), b.Changes...),
	}
	if out.Unfixed == nil {
		out.Unfixed = []string{}
	}
	return out, nil
}

func worseHandbackStatus(a, b status.HandbackStatus) status.HandbackStatus {
	rank := func(s status.HandbackStatus) int {
		switch s {
		case status.HandbackBlocked:
			return 3
		case status.HandbackNeedsContext:
			return 2
		case status.HandbackWithConcerns:
			return 1
		default:
			return 0
		}
	}
	if rank(b) > rank(a) {
		return b
	}
	return cmp.Or(a, b, status.HandbackDone)
}

func writeFanOutReport(streams verb.IO, format string, report fanOutReport, runErr error) int {
	if runErr != nil {
		fmt.Fprintf(streams.Err, "claude-code agents dispatch: %v\n", runErr)
	}
	code := verb.ExitOK
	if runErr != nil || report.Status != status.ResultOK {
		code = verb.ExitRuntime
	}
	if format == "json" {
		if jc := verb.WriteJSONExit(streams, report); jc != verb.ExitOK {
			return jc
		}
		return code
	}
	fmt.Fprintf(streams.Out, "fan-out: status=%s  policy=%s  leaves=%d\n", report.Status, report.Policy, len(report.Leaves))
	if c := report.Consolidation; c != nil {
		fmt.Fprintf(streams.Out, "consolidation: status=%s  base=%s  tip=%s\n", c.Status, shortSHA(c.Base), shortSHA(c.Tip))
		for _, l := range c.Leaves {
			fmt.Fprintf(streams.Out, "  [%d] %s  status=%s  apply=%s\n", l.Index, l.ID, l.Status, l.Apply)
		}
	}
	if len(report.CheckoutDrift) > 0 {
		fmt.Fprintf(streams.Err, "notice: checkout changed outside leased worktrees (%d entries)\n", len(report.CheckoutDrift))
	}
	return code
}

func checkoutDrift(ctx context.Context, repoRoot string, before []string) []string {
	if repoRoot == "" {
		return nil
	}
	after, err := gitx.StatusPorcelain(ctx, repoRoot)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{}, len(before))
	for _, line := range before {
		seen[line] = struct{}{}
	}
	var drift []string
	for _, line := range after {
		if _, ok := seen[line]; !ok {
			drift = append(drift, line)
		}
	}
	return drift
}

func idsOrEnv(parent string) ids.DispatchID {
	return ids.DispatchID(cmp.Or(strings.TrimSpace(parent), strings.TrimSpace(os.Getenv(DispatchIDEnv))))
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return cmp.Or(sha, "-")
}

func errString(err error) string {
	if err == nil {
		return "no hop"
	}
	return err.Error()
}

func nonEmptyStrings(vals ...string) []string {
	var out []string
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func appendUniqueStrings(a, b []string) []string {
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}
