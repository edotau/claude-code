package review

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

// The retry pause is real time; these tests exercise the retry, not the wait.
func init() { retryPause = time.Millisecond }

type reviewerFunc func(context.Context, ReviewPrompt) (ReviewOutput, error)

func (f reviewerFunc) RunReview(ctx context.Context, prompt ReviewPrompt) (ReviewOutput, error) {
	return f(ctx, prompt)
}

func BenchmarkReviewerSingle(b *testing.B) {
	cfg := Config{AuthorFamily: "claude", Families: []string{"gpt"}, Exec: reviewerFunc(
		func(_ context.Context, prompt ReviewPrompt) (ReviewOutput, error) {
			return ReviewOutput{Family: prompt.Family, Text: `{"findings":[],"verdict":"SHIP"}`}, nil
		},
	)}
	for b.Loop() {
		var round subagents.ReviewRound
		results := runParallelReviewers(b.Context(), cfg, Ledger{}, 1, 1, []string{"a"}, &round)
		if len(results) != 1 || results[0].Status != status.ReviewerJudged {
			b.Fatal("missing single-reviewer judgment")
		}
	}
}

func BenchmarkReviewerStall(b *testing.B) {
	cfg := Config{
		AuthorFamily: "claude", Families: []string{"gemini", "gpt"}, Concurrency: 2,
		ReviewerTimeout: 25 * time.Millisecond, HedgeGrace: 2 * time.Millisecond,
		Exec: reviewerFunc(func(ctx context.Context, prompt ReviewPrompt) (ReviewOutput, error) {
			if prompt.Family == "gemini" {
				<-ctx.Done()
				return ReviewOutput{}, ctx.Err()
			}
			return ReviewOutput{Family: prompt.Family, Text: `{"findings":[],"verdict":"SHIP"}`}, nil
		}),
	}
	var judged, hedged, notRun int
	for b.Loop() {
		var round subagents.ReviewRound
		results := runParallelReviewers(b.Context(), cfg, Ledger{}, 1, 1, []string{"a", "b", "c", "d"}, &round)
		if len(results) != 8 {
			b.Fatalf("got %d reviewer records, want 8", len(results))
		}
		for _, result := range results {
			switch result.Status {
			case status.ReviewerJudged:
				judged++
			case status.ReviewerHedged:
				hedged++
			case status.ReviewerNotRun:
				notRun++
			default:
				b.Fatalf("unexpected reviewer status %q", result.Status)
			}
		}
	}
	if judged != 4*b.N {
		b.Fatalf("got %d judgments, want %d", judged, 4*b.N)
	}
	b.ReportMetric(float64(judged)/float64(b.N), "judged/op")
	b.ReportMetric(float64(hedged)/float64(b.N), "hedged/op")
	b.ReportMetric(float64(notRun)/float64(b.N), "notrun/op")
}

func BenchmarkTriageCapped(b *testing.B) {
	findings := make([]subagents.Finding, 256)
	for index := range findings {
		findings[index] = subagents.Finding{File: fmt.Sprintf("pkg%d/source.go", index%8), Line: index + 1,
			Severity: status.SeverityHigh, Claim: "a distinct location needs review"}
	}
	for b.Loop() {
		if got := Triage(findings, status.SeverityHigh, DefaultMaxFindings); len(got) != DefaultMaxFindings {
			b.Fatalf("got %d findings", len(got))
		}
	}
}

func BenchmarkVerifyCleanRound(b *testing.B) {
	for b.Loop() {
		if _, ok := resolveVerifyWindows(b.Context(), ".", "HEAD", nil); ok {
			b.Fatal("empty review produced a verification window")
		}
	}
}

func TestRunReviewerDiscardsUnjudgedOutput(t *testing.T) {
	ship := `{"findings":[],"verdict":"SHIP"}`
	finding := `{"findings":[{"severity":"HIGH","file":"source.go","line":1,"claim":"lost result"}],"verdict":"NEEDS_FIX"}`
	cases := []struct {
		name   string
		output ReviewOutput
		err    error
	}{
		{"failed clean output", ReviewOutput{Family: "gpt", Text: ship}, errors.New("executor failed")},
		{"partial findings", ReviewOutput{Family: "gpt", Text: finding, Partial: true}, nil},
		{"wrong family", ReviewOutput{Family: "claude", Text: ship}, nil},
		{"missing family", ReviewOutput{Text: ship}, nil},
		{"malformed report", ReviewOutput{Family: "gpt", Text: `{"verdict":"SHIP"}`}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			exec := reviewerFunc(func(_ context.Context, prompt ReviewPrompt) (ReviewOutput, error) {
				calls++
				if prompt.Attempt != calls {
					t.Errorf("attempt = %d, want %d", prompt.Attempt, calls)
				}
				return tc.output, tc.err
			})
			result := runReviewer(t.Context(), exec, ReviewPrompt{Family: "gpt", Round: 1}, "")
			j := result.judgment
			if calls != 2 || !j.Retried || j.Status != status.ReviewerNotRun || j.Verdict != status.ReviewUnjudged ||
				j.FindingsOpen != nil || j.Error == "" || len(result.findings) != 0 {
				t.Fatalf("failed reviewer leaked judgment or findings: %+v, calls=%d", result, calls)
			}
			if got := judge(subagents.ReviewRound{Reviewers: []subagents.ReviewerRun{j.ReviewerRun}}, status.SeverityMedium); got != status.ReviewUnjudged {
				t.Fatalf("failed reviewer became %q", got)
			}
		})
	}
	verifyParallelReviewerLimiterAndTimeout(t)
}

func verifyParallelReviewerLimiterAndTimeout(t *testing.T) {
	t.Helper()
	sem := make(chan struct{}, 1)
	var inFlight, peak, acquired, released atomic.Int32
	limiter := func(ctx context.Context) (func(), error) {
		select {
		case sem <- struct{}{}:
			acquired.Add(1)
			return func() { released.Add(1); <-sem }, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	exec := reviewerFunc(func(_ context.Context, p ReviewPrompt) (ReviewOutput, error) {
		if cur := inFlight.Add(1); cur > peak.Load() {
			peak.Store(cur)
		}
		defer inFlight.Add(-1)
		return ReviewOutput{Family: p.Family, Text: `{"findings":[],"verdict":"SHIP"}`}, nil
	})
	cfg := Config{
		AuthorFamily: "claude", Families: []string{"gpt", "gemini"},
		Concurrency: 4, Limiter: limiter, Exec: exec,
	}
	var round subagents.ReviewRound
	judgments := runParallelReviewers(t.Context(), cfg, Ledger{}, 1, 1, []string{"shard-a"}, &round)
	if len(judgments) != 2 || peak.Load() > 1 || acquired.Load() != 2 || released.Load() != 2 {
		t.Fatalf("limiter failed: judgments=%d peak=%d acq=%d rel=%d", len(judgments), peak.Load(), acquired.Load(), released.Load())
	}
	verifyReviewerTimeoutAndCanceledLimiter(t)
}

func verifyReviewerTimeoutAndCanceledLimiter(t *testing.T) {
	t.Helper()
	hangExec := reviewerFunc(func(ctx context.Context, p ReviewPrompt) (ReviewOutput, error) {
		<-ctx.Done()
		return ReviewOutput{Family: p.Family}, ctx.Err()
	})
	var round subagents.ReviewRound
	cfg := Config{
		AuthorFamily: "claude", Families: []string{"gpt"},
		ReviewerTimeout: time.Millisecond, Exec: hangExec,
	}
	judgments := runParallelReviewers(t.Context(), cfg, Ledger{}, 1, 1, []string{"shard-a"}, &round)
	if len(judgments) != 1 || judgments[0].Verdict != status.ReviewUnjudged || !strings.Contains(judgments[0].Error, "deadline exceeded") {
		t.Fatalf("ReviewerTimeout judgment = %+v, want unjudged deadline exceeded", judgments)
	}
	var called atomic.Int32
	var events []string
	cfgCanceled := Config{
		AuthorFamily: "claude", Families: []string{"gpt"},
		Limiter: func(context.Context) (func(), error) { return nil, context.Canceled },
		Exec: reviewerFunc(func(_ context.Context, p ReviewPrompt) (ReviewOutput, error) {
			called.Add(1)
			return ReviewOutput{Family: p.Family}, nil
		}),
		OnEvent: func(ev ReviewEvent) { events = append(events, ev.Kind) },
	}
	var round2 subagents.ReviewRound
	j2 := runParallelReviewers(t.Context(), cfgCanceled, Ledger{}, 1, 1, []string{"shard-a"}, &round2)
	if len(j2) != 1 || called.Load() != 0 || j2[0].Status != status.ReviewerNotRun || len(events) != 2 {
		t.Fatalf("canceled limiter = %+v called=%d events=%v", j2, called.Load(), events)
	}
}

func shardFile(path string, size int) gitx.FileDiff {
	return gitx.FileDiff{NewPath: path, Raw: strings.Repeat("+", size-1) + "\n"}
}

func TestPackOrderedFillsByteBudget(t *testing.T) {
	quarter := DefaultShardBytes / 4
	cases := []struct {
		name  string
		sizes []int
		want  []int
	}{
		{"small files", []int{20, 30, 40}, []int{3}},
		{"exact budget", []int{quarter, quarter, quarter, quarter}, []int{4}},
		{"overflow", []int{quarter, quarter, quarter, quarter, 1}, []int{4, 1}},
	}
	paths := []string{"z/a.go", "b/b.go", "a/c.go", "b/d.go", "x/e.go"}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var files []gitx.FileDiff
			for i, size := range tc.sizes {
				files = append(files, shardFile(paths[i], size))
			}
			assertPacked(t, packOrdered(files), files, tc.want)
		})
	}
}

type queryFunc func(context.Context, graph.Query) (graph.Result, error)

func (f queryFunc) Query(ctx context.Context, q graph.Query) (graph.Result, error) {
	return f(ctx, q)
}

func TestOrderedShardsPacksGraphOrder(t *testing.T) {
	root := t.TempDir()
	files := []gitx.FileDiff{
		shardFile("z/a.go", DefaultShardBytes/4), shardFile("b/b.go", DefaultShardBytes/4),
		shardFile("a/c.go", DefaultShardBytes/4), shardFile("x/d.go", DefaultShardBytes/4),
		shardFile("x/e.go", 1),
	}
	calls := 0
	querier := queryFunc(func(_ context.Context, q graph.Query) (graph.Result, error) {
		calls++
		if q.Op != graph.OpChunks || q.Root != root || !q.ReadOnlySync || q.Sync != graph.SyncSkip ||
			q.By != graph.SplitLevel || !q.Tests || q.Limit != graph.Unbounded ||
			!reflect.DeepEqual(q.Targets, []string{"z/a.go", "b/b.go", "a/c.go", "x/d.go", "x/e.go"}) {
			t.Errorf("chunk query = %+v", q)
		}
		return graph.Result{Chunks: []graph.Chunk{{Spans: []graph.Span{
			{Path: filepath.Join(root, "a", "c.go")}, {Path: "b/b.go"}, {Path: "z/a.go"},
		}}}, Notes: []string{"graph note"}, Unresolved: []string{"x/d.go"}}, nil
	})
	want := []gitx.FileDiff{files[2], files[1], files[0], files[3], files[4]}
	notes := []string{"existing note"}
	shards, err := orderedShards(t.Context(), Config{Repo: root, Querier: querier}, files, &notes)
	if err != nil || calls != 1 {
		t.Fatalf("orderedShards: %v, query calls=%d", err, calls)
	}
	assertPacked(t, shards, want, []int{4, 1})
	if !reflect.DeepEqual(notes, []string{"existing note", "graph note", "chunk target unresolved: x/d.go"}) {
		t.Fatalf("notes = %v", notes)
	}
}

func assertPacked(t *testing.T, shards []DiffShard, want []gitx.FileDiff, counts []int) {
	t.Helper()
	if len(shards) != len(counts) {
		t.Fatalf("got %d shards, want file counts %v", len(shards), counts)
	}
	var got []gitx.FileDiff
	for i, shard := range shards {
		bytes := 0
		for _, file := range shard.Files {
			bytes += len(file.Raw)
		}
		if len(shard.Files) != counts[i] || shard.Bytes != bytes || shard.Bytes > DefaultShardBytes {
			t.Fatalf("shard %d: files=%d bytes=%d; want files=%d bytes=%d within budget", i, len(shard.Files), shard.Bytes, counts[i], bytes)
		}
		got = append(got, shard.Files...)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("packing reordered, dropped, duplicated or changed files")
	}
}

func TestLoopOrchestratorStateChainingAndAsync(t *testing.T) {
	fCrit := subagents.Finding{ID: "f1", Severity: status.SeverityCritical, File: "a.go", Line: 1, Claim: "nil crash"}
	fHigh := subagents.Finding{ID: "f2", Severity: status.SeverityHigh, File: "a.go", Line: 2, Claim: "wrong error"}
	fMed1 := subagents.Finding{ID: "f3", Severity: status.SeverityMedium, File: "a.go", Line: 3, Claim: "long func"}
	fMed2 := subagents.Finding{ID: "f4", Severity: status.SeverityMedium, File: "a.go", Line: 4, Claim: "long comment"}
	blocking, async := SplitBlockingFindings([]subagents.Finding{fCrit, fHigh, fMed1, fMed2}, status.SeverityMedium)
	if len(blocking) != 2 || len(async) != 2 {
		t.Fatalf("SplitBlockingFindings = (%d blocking, %d async); want (2, 2)", len(blocking), len(async))
	}

	dir := t.TempDir()
	orch := NewLoopOrchestrator("review-fixer", 3, dir, func(_ context.Context, st LoopState) (LoopState, error) {
		st.Resolved = append(st.Resolved, string(st.Open[0].ID))
		st.Open = st.Open[1:]
		st.LoopCompleted = len(st.Open) == 0
		return st, nil
	})
	res := <-orch.StartAsync(t.Context(), LoopState{PatchID: "patch-chain", Lane: "review-fixes", Open: async})
	if res.Err != nil || !res.State.LoopCompleted || res.State.Iteration != 2 || len(res.State.Resolved) != 2 {
		t.Fatalf("StartAsync chained = (%+v, %v); want completed at iter 2", res.State, res.Err)
	}
	if loaded, ok, err := ReadLoopState(dir, "patch-chain"); err != nil || !ok || !loaded.LoopCompleted {
		t.Fatalf("ReadLoopState = (%+v, ok=%v, err=%v)", loaded, ok, err)
	}

	capped := NewLoopOrchestrator("review-fixer", 2, dir, func(_ context.Context, st LoopState) (LoopState, error) {
		return st, nil
	})
	out, err := capped.Dispatch(t.Context(), LoopState{PatchID: "patch-cap", Lane: "review-fixes", Open: []subagents.Finding{fMed1}})
	if err != nil || !out.LoopCompleted || len(out.Open) != 0 || len(out.Deferred) != 1 {
		t.Fatalf("capped Dispatch = (%+v, %v); want deferred non-blocking item", out, err)
	}
}
