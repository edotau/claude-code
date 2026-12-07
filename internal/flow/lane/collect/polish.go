package collect

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/gate"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/review/diff"
)

// evidenceBytes bounds the output tail a check keeps.
const evidenceBytes = 4 << 10

// gate runs Format once and commits its changes, then Lint and Test once each; it reports and never undoes.
func (c *collector) gate(ctx context.Context) ([]subagents.Check, []string, error) {
	format, err := c.check(ctx, "format", c.opts.Format)
	if err != nil {
		return []subagents.Check{format}, nil, err
	}
	var formatted []string
	if format.Verdict != status.VerdictNotRun {
		if formatted, err = c.commitFormat(ctx); err != nil {
			return []subagents.Check{format}, nil, err
		}
	}
	checks, err := c.verify(ctx, "")
	return append([]subagents.Check{format}, checks...), formatted, err
}

// verify runs Lint then Test over the merged tree; suffix names a rerun.
func (c *collector) verify(ctx context.Context, suffix string) ([]subagents.Check, error) {
	var checks []subagents.Check
	for _, step := range [][2]string{{"lint", c.opts.Lint}, {"test", c.opts.Test}} {
		check, err := c.check(ctx, step[0]+suffix, step[1])
		checks = append(checks, check)
		if err != nil {
			return checks, err
		}
	}
	return checks, nil
}

// check records one command as a Check; only cancellation is returned as an error.
func (c *collector) check(ctx context.Context, name, command string) (subagents.Check, error) {
	check := subagents.Check{Name: name, Command: command, Exit: -1, By: subagents.ActorDispatch, At: time.Now()}
	if strings.TrimSpace(command) == "" {
		check.Verdict, check.Reason = status.VerdictNotRun, "no command configured"
		return check, nil
	}
	res, err := gate.Run(ctx, c.opts.Dir, command)
	check.Exit, check.MS, check.Evidence = res.ExitCode, res.Elapsed.Milliseconds(), tail(res.Output)
	check.Verdict = status.VerdictFail
	if res.Passed {
		check.Verdict = status.VerdictPass
	}
	if ctx.Err() != nil {
		return check, fmt.Errorf("consolidate: %s: %w", name, ctx.Err())
	}
	if err != nil {
		check.Reason = err.Error()
	}
	return check, nil
}

func tail(output string) string {
	if len(output) <= evidenceBytes {
		return output
	}
	cut := output[len(output)-evidenceBytes:]
	if i := strings.IndexByte(cut, '\n'); i >= 0 {
		return cut[i+1:]
	}
	return cut
}

// commitFormat commits what the format step changed as the consolidator's own commit.
func (c *collector) commitFormat(ctx context.Context) ([]string, error) {
	patch, err := gitx.DiffSince(ctx, c.opts.Dir, c.tip)
	if err != nil {
		return nil, fmt.Errorf("consolidate: format diff: %w", err)
	}
	if strings.TrimSpace(patch) == "" {
		return nil, nil
	}
	files, err := diff.ParsePatch(patch)
	if err != nil {
		return nil, fmt.Errorf("consolidate: format diff: %w", err)
	}
	tip, err := gitx.Commit(ctx, c.opts.Dir, "collect: format")
	if err != nil {
		return nil, fmt.Errorf("consolidate: format commit: %w", err)
	}
	c.tip = tip
	return touchedPaths(files), nil
}

// polish calls Polish once; its patch may touch only the paths already touched, and a landed patch reruns the gate.
func (c *collector) polish(ctx context.Context, report *subagents.Consolidation) (*subagents.LeafOutcome, error) {
	if c.opts.Polish == nil {
		return nil, nil
	}
	touched := polishPaths(report)
	leaf, err := c.opts.Polish(ctx, report.Base, c.tip, touched)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("consolidate: polish: %w", ctx.Err())
	}
	if err != nil {
		out := subagents.LeafOutcome{Index: leaf.Index, ID: leaf.ID, Status: status.ResultFailed,
			Apply: status.ApplyEmpty, Err: withErr(leaf.Err, leaf.ID, status.ErrFatal, "polish: "+err.Error())}
		return &out, nil
	}
	table := owners{make([]pattern, 0, len(touched))}
	for _, file := range touched {
		table[0] = append(table[0], literalPattern(file))
	}
	out, err := c.land(ctx, table, 0, leaf)
	if err != nil || out.Apply != status.ApplyApplied {
		return &out, err
	}
	checks, err := c.verify(ctx, "-polish")
	report.Gate = append(report.Gate, checks...)
	return &out, err
}

// polishPaths is every path an applied leaf or the format step changed, sorted once.
func polishPaths(report *subagents.Consolidation) []string {
	paths := slices.Clone(report.Formatted)
	for _, out := range report.Leaves {
		if out.Apply == status.ApplyApplied {
			paths = append(paths, out.Touched...)
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}
