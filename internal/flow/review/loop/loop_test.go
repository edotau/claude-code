package loop

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/review/diff"
)

func TestValidateReportRequiresConsistentJudgment(t *testing.T) {
	finding := wireFinding{Severity: status.SeverityMedium, File: "source.go", Line: 1, Claim: "lost result"}
	cases := []struct {
		name   string
		report wireReview
		want   status.ReviewVerdict
	}{
		{"clean ship", wireReview{Findings: []wireFinding{}, Verdict: "SHIP"}, status.ReviewShip},
		{"needs fix", wireReview{Findings: []wireFinding{finding}, Verdict: "NEEDS_FIX"}, status.ReviewFixRequired},
		{"ship with findings", wireReview{Findings: []wireFinding{finding}, Verdict: "SHIP"}, ""},
		{"null findings", wireReview{Verdict: "SHIP"}, ""},
		{"empty needs fix", wireReview{Findings: []wireFinding{}, Verdict: "NEEDS_FIX"}, ""},
		{"missing verdict", wireReview{Findings: []wireFinding{}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := validateReport(tc.report)
			if tc.want == "" {
				if err == nil || got != "" {
					t.Fatalf("inconsistent report accepted: %q, %v", got, err)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("validateReport = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestJudgeNotRunIsolation(t *testing.T) {
	judged := subagents.ReviewerRun{Status: status.ReviewerJudged}
	notRun := subagents.ReviewerRun{Status: status.ReviewerNotRun}
	cases := []struct {
		name       string
		runs       []subagents.ReviewerRun
		severity   status.Severity
		resolution status.Resolution
		want       status.ReviewVerdict
	}{
		{"no reviewers", nil, "", "", status.ReviewUnjudged},
		{"none judged", []subagents.ReviewerRun{notRun, notRun}, "", "", status.ReviewUnjudged},
		{"missing last", []subagents.ReviewerRun{judged, notRun}, "", "", status.ReviewUnjudged},
		{"missing first", []subagents.ReviewerRun{notRun, judged}, "", "", status.ReviewUnjudged},
		{"invalid status", []subagents.ReviewerRun{judged, {}}, "", "", status.ReviewUnjudged},
		{"clean complete", []subagents.ReviewerRun{judged, judged}, "", "", status.ReviewShip},
		{"at bar", []subagents.ReviewerRun{judged}, status.SeverityMedium, status.ResolutionOpen, status.ReviewFixRequired},
		{"above bar", []subagents.ReviewerRun{judged}, status.SeverityHigh, status.ResolutionOpen, status.ReviewFixRequired},
		{"critical", []subagents.ReviewerRun{judged}, status.SeverityCritical, status.ResolutionOpen, status.ReviewFixRequired},
		{"finding wins", []subagents.ReviewerRun{judged, notRun}, status.SeverityMedium, status.ResolutionOpen, status.ReviewFixRequired},
		{"finding without reviewers", nil, status.SeverityHigh, status.ResolutionOpen, status.ReviewFixRequired},
		{"below bar", []subagents.ReviewerRun{judged}, status.SeverityLow, status.ResolutionOpen, status.ReviewShip},
		{"resolved", []subagents.ReviewerRun{judged}, status.SeverityHigh, status.ResolutionFix, status.ReviewShip},
		{"resolved but incomplete", []subagents.ReviewerRun{judged, notRun}, status.SeverityHigh, status.ResolutionFix, status.ReviewUnjudged},
		{"low but incomplete", []subagents.ReviewerRun{judged, notRun}, status.SeverityLow, status.ResolutionOpen, status.ReviewUnjudged},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			round := subagents.ReviewRound{Reviewers: tc.runs}
			if tc.severity != "" {
				round.Findings = []subagents.Finding{{Severity: tc.severity, Resolution: tc.resolution}}
			}
			if got := judge(round, status.SeverityMedium); got != tc.want {
				t.Fatalf("judge = %q, want %q", got, tc.want)
			}
		})
	}
}

type reviewerFunc func(context.Context, ReviewPrompt) (ReviewOutput, error)

func (f reviewerFunc) RunReview(ctx context.Context, prompt ReviewPrompt) (ReviewOutput, error) {
	return f(ctx, prompt)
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

func shardFile(path string, size int) diff.FileDiff {
	return diff.FileDiff{NewPath: path, Raw: strings.Repeat("+", size-1) + "\n"}
}

func TestPackOrderedFillsByteBudget(t *testing.T) {
	quarter := diff.DefaultShardBytes / 4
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
			var files []diff.FileDiff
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
	files := []diff.FileDiff{
		shardFile("z/a.go", diff.DefaultShardBytes/4), shardFile("b/b.go", diff.DefaultShardBytes/4),
		shardFile("a/c.go", diff.DefaultShardBytes/4), shardFile("x/d.go", diff.DefaultShardBytes/4),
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
	want := []diff.FileDiff{files[2], files[1], files[0], files[3], files[4]}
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

func assertPacked(t *testing.T, shards []diff.DiffShard, want []diff.FileDiff, counts []int) {
	t.Helper()
	if len(shards) != len(counts) {
		t.Fatalf("got %d shards, want file counts %v", len(shards), counts)
	}
	var got []diff.FileDiff
	for i, shard := range shards {
		bytes := 0
		for _, file := range shard.Files {
			bytes += len(file.Raw)
		}
		if len(shard.Files) != counts[i] || shard.Bytes != bytes || shard.Bytes > diff.DefaultShardBytes {
			t.Fatalf("shard %d: files=%d bytes=%d; want files=%d bytes=%d within budget", i, len(shard.Files), shard.Bytes, counts[i], bytes)
		}
		got = append(got, shard.Files...)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("packing reordered, dropped, duplicated or changed files")
	}
}
