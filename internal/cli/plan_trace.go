package cli

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/dispatch/lane"
	"github.com/edotau/claude-code/internal/dispatch/review"
	"github.com/edotau/claude-code/internal/dispatch/tree"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/verb"
	"github.com/edotau/claude-code/internal/workflow"
)

// traceQuery is what every trace source reads: one owner, the state directory and the checkout.
type traceQuery struct {
	ref      ids.TaskRef
	stateDir string
	repo     string
}

// traceSource is one record kind gathered for a plan task.
type traceSource struct {
	name string
	read func(ctx context.Context, q traceQuery) ([]subagents.OwnerHit, error)
}

func runPlanTrace(ctx context.Context, args []string, streams verb.IO) int {
	fs := flag.NewFlagSet("plan trace", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	stateDir := fs.String("state-dir", "", "state directory (default: the harness state directory)")
	repo := fs.String("repo", "", "checkout root (default: the current checkout)")
	format := fs.String("format", "text", "output format (text|json)")
	usage := verb.SubUsage(fs, "<plan id>/<task id>")
	pos, code := verb.ParseFlags(fs, args, streams, usage)
	if code != -1 {
		return code
	}
	if len(pos) != 1 || !ids.TaskRef(pos[0]).IsValid() || (*format != "text" && *format != "json") {
		verb.PaintUsage(streams.Err, usage)
		return verb.ExitUsage
	}
	repoRoot, err := planRepoRoot(*repo)
	if err == nil {
		repoRoot, err = filepath.Abs(repoRoot)
	}
	if err != nil {
		return verb.FailRuntime(streams, "plan trace", err)
	}
	q := traceQuery{ref: ids.TaskRef(pos[0]), stateDir: *stateDir, repo: repoRoot}
	if q.stateDir == "" {
		q.stateDir = paths.StateDir()
	}
	trace := gatherTrace(ctx, q, streams.Err)
	if *format == "json" {
		return verb.WriteJSONExit(streams, trace)
	}
	printTraceText(streams.Out, trace)
	return verb.ExitOK
}

func gatherTrace(ctx context.Context, q traceQuery, errOut io.Writer) subagents.OwnerTrace {
	sources := []traceSource{
		{"dispatches", traceDispatches}, {"runs", traceRuns}, {"lanes", traceLanes}, {"receipts", traceReceipts},
		{"commits", traceCommits}, {"handoffs", traceHandoffs}, {"reviews", traceReviews},
	}
	trace := subagents.OwnerTrace{Schema: 1, Owner: q.ref, Hits: []subagents.OwnerHit{}}
	for _, src := range sources {
		hits, err := src.read(ctx, q)
		if err != nil {
			fmt.Fprintf(errOut, "plan trace: %s: %v\n", src.name, err)
		}
		trace.Hits = append(trace.Hits, hits...)
	}
	slices.SortStableFunc(trace.Hits, func(a, b subagents.OwnerHit) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Kind, b.Kind))
	})
	return trace
}

func printTraceText(w io.Writer, trace subagents.OwnerTrace) {
	if len(trace.Hits) == 0 {
		fmt.Fprintf(w, "no records for %s\n", trace.Owner)
		return
	}
	for _, h := range trace.Hits {
		at := ""
		if !h.At.IsZero() {
			at = h.At.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", h.Kind, h.ID, at, h.Detail)
	}
}

func traceDispatches(_ context.Context, q traceQuery) ([]subagents.OwnerHit, error) {
	var hits []subagents.OwnerHit
	for _, rec := range tree.NewReader(filepath.Join(q.stateDir, "dispatch")).Read().Records {
		d := rec.Dispatch
		if d == nil || d.Trace.Owner != q.ref {
			continue
		}
		hits = append(hits, subagents.OwnerHit{Kind: subagents.HitDispatch, ID: string(d.ID), At: d.Time,
			Detail: fmt.Sprintf("%s %s", d.Route.Agent, d.Status)})
	}
	return hits, nil
}

func traceRuns(_ context.Context, q traceQuery) ([]subagents.OwnerHit, error) {
	found, err := workflow.TransitionsByOwner(q.stateDir, q.ref)
	hits := make([]subagents.OwnerHit, 0, len(found))
	for _, t := range found {
		id := string(t.Trace.Order)
		if id == "" {
			id = string(t.Trace.Run) + "#" + strconv.FormatInt(t.Seq, 10)
		}
		hits = append(hits, subagents.OwnerHit{Kind: subagents.HitRun, ID: id, At: t.At,
			Detail: fmt.Sprintf("%s->%s by %v", t.From, t.To, t.By)})
	}
	return hits, err
}

func traceLanes(ctx context.Context, q traceQuery) ([]subagents.OwnerHit, error) {
	found, err := lane.ByOwner(ctx, q.repo, q.ref)
	hits := make([]subagents.OwnerHit, 0, len(found))
	for _, l := range found {
		hits = append(hits, subagents.OwnerHit{Kind: subagents.HitLane, ID: string(l.Name), At: l.CreatedAt,
			Detail: string(l.Status)})
	}
	return hits, err
}

func traceReceipts(_ context.Context, q traceQuery) ([]subagents.OwnerHit, error) {
	start, err := time.Parse(time.DateOnly, q.ref.Plan().Date())
	if err != nil {
		return nil, err
	}
	var hits []subagents.OwnerHit
	collect := func(r subagents.LandReceipt) error {
		if r.Trace.Owner == q.ref {
			hits = append(hits, subagents.OwnerHit{Kind: subagents.HitReceipt, ID: string(r.Lane), At: r.At,
				Detail: fmt.Sprintf("%s %s", r.Result, r.TipOID)})
		}
		return nil
	}
	now := time.Now().UTC()
	for m := time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC); !m.After(now); m = m.AddDate(0, 1, 0) {
		if err := gitx.ScanLedger(q.stateDir, paths.RepoName(q.repo), m, collect); err != nil {
			return hits, err
		}
	}
	return hits, nil
}

func traceCommits(ctx context.Context, q traceQuery) ([]subagents.OwnerHit, error) {
	found, err := gitx.TrailerCommits(ctx, q.repo, ids.OwnerTrailer, string(q.ref))
	hits := make([]subagents.OwnerHit, 0, len(found))
	for _, c := range found {
		hits = append(hits, subagents.OwnerHit{Kind: subagents.HitCommit, ID: c.SHA, At: c.At, Detail: c.Subject})
	}
	return hits, err
}

func traceHandoffs(ctx context.Context, q traceQuery) ([]subagents.OwnerHit, error) {
	dir := resolvePlanPaths(ctx, q.repo, "", "").Handoffs
	files, _ := filepath.Glob(filepath.Join(dir, "*.md"))
	archived, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), "archive", "handoffs", "*.md"))
	files = append(files, archived...)
	var hits []subagents.OwnerHit
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return hits, err
		}
		var h memo.HandoffHeader
		h.Parse(string(data))
		if h.Owner != q.ref {
			continue
		}
		hit := subagents.OwnerHit{Kind: subagents.HitHandoff, ID: filepath.Base(file),
			Detail: strings.TrimSpace(fmt.Sprintf("%s for %s %s", h.Status, h.Target.Agent, h.Target.Provider))}
		if info, err := os.Stat(file); err == nil {
			hit.At = info.ModTime()
		}
		hits = append(hits, hit)
	}
	return hits, nil
}

func traceReviews(_ context.Context, q traceQuery) ([]subagents.OwnerHit, error) {
	found, err := review.LedgersByOwner(q.stateDir, q.ref)
	hits := make([]subagents.OwnerHit, 0, len(found))
	for _, l := range found {
		detail := ""
		if n := len(l.Rounds); n > 0 {
			detail = string(l.Rounds[n-1].Verdict)
		}
		hits = append(hits, subagents.OwnerHit{Kind: subagents.HitReview, ID: l.PatchID, At: l.Updated, Detail: detail})
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		err = fmt.Errorf("%d review ledgers unreadable, first: %w", len(joined.Unwrap()), joined.Unwrap()[0])
	}
	return hits, err
}
