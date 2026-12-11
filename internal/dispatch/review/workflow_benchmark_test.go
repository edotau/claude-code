package review

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

func benchJSONPayload() string {
	var b strings.Builder
	b.WriteString(`{"findings":[`)
	for i := range 8 {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b,
			`{"severity":"MEDIUM","file":"internal/pkg%d/handler.go","line":%d,"claim":"returned Close() error is ignored on failure path %d"}`,
			i, (i+1)*12, i,
		)
	}
	b.WriteString(`],"verdict":"NEEDS_FIX"}`)
	return b.String()
}

func benchMarkdownPayload() string {
	var b strings.Builder
	b.WriteString("# Findings\n\n")
	for i := range 8 {
		fmt.Fprintf(&b, "- **MEDIUM** `internal/pkg%d/handler.go:%d` - returned Close() error is ignored on failure path %d\n",
			i, (i+1)*12, i)
	}
	b.WriteString("\nVERDICT: NEEDS_FIX\n")
	return b.String()
}

func BenchmarkParseJSON(b *testing.B) {
	payload := benchJSONPayload()
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		findings, verdict, err := Parse(payload)
		if err != nil || verdict != status.ReviewFixRequired || len(findings) != 8 {
			b.Fatalf("Parse = (%d, %q, %v)", len(findings), verdict, err)
		}
	}
}

func BenchmarkParseFencedRepeated(b *testing.B) {
	raw := benchJSONPayload()
	fenced := "```json\n" + raw + "\n```\n```json\n" + raw + "\n```\n"
	b.SetBytes(int64(len(fenced)))
	for b.Loop() {
		findings, verdict, err := Parse(fenced)
		if err != nil || verdict != status.ReviewFixRequired || len(findings) != 8 {
			b.Fatalf("Parse fenced = (%d, %q, %v)", len(findings), verdict, err)
		}
	}
}

func BenchmarkParseMarkdown(b *testing.B) {
	payload := benchMarkdownPayload()
	b.SetBytes(int64(len(payload)))
	for b.Loop() {
		findings, verdict, err := Parse(payload)
		if err != nil || verdict != status.ReviewFixRequired || len(findings) != 8 {
			b.Fatalf("Parse markdown = (%d, %q, %v)", len(findings), verdict, err)
		}
	}
}

func BenchmarkTriageNearbyDuplicates(b *testing.B) {
	claims := []string{
		"error returned from Close(), is ignored; handle cleanup failure",
		"error returned from Close is ignored: handle cleanup failure",
		"unchecked slice bounds when header lacks separator token",
		"goroutine started without cancellation context leaks on timeout",
	}
	findings := make([]subagents.Finding, 64)
	for i := range findings {
		findings[i] = subagents.Finding{
			File:     fmt.Sprintf("internal/pkg%d/file.go", i%8),
			Line:     10 + (i/16)*2,
			Severity: status.SeverityMedium,
			Claim:    claims[(i+i/8)%len(claims)],
		}
	}
	for b.Loop() {
		got := Triage(findings, status.SeverityMedium, 0)
		if len(got) == 0 {
			b.Fatal("empty triage output")
		}
	}
}

func buildBenchContextInputs(root string) ([]gitx.FileDiff, graph.Result, *graph.CheckReport) {
	diffs := make([]gitx.FileDiff, 48)
	for i := range diffs {
		rel := fmt.Sprintf("internal/pkg%02d/file%02d.go", i%12, i)
		diffs[i] = gitx.FileDiff{
			OldPath: rel, NewPath: rel, Status: "M", Added: 4, Removed: 1,
			Raw: fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,1 +1,4 @@\n package p\n+// edit\n", rel, rel, rel, rel),
		}
	}
	hits := make([]graph.Hit, 400)
	nodes := make([]graph.Node, 48)
	for i := range nodes {
		id := graph.NodeID(fmt.Sprintf("sym:pkg%02d.Fn%02d", i%12, i))
		nodes[i] = graph.Node{ID: id, File: filepath.Join(root, diffs[i].NewPath)}
	}
	for i := range hits {
		hits[i] = graph.Hit{
			From: nodes[i%len(nodes)].ID,
			Via:  graph.EdgeCalls, Depth: 1, Tier: graph.TierExact,
		}
	}
	quality := make([]graph.QualityFinding, 320)
	for i := range quality {
		quality[i] = graph.QualityFinding{
			File: filepath.Join(root, fmt.Sprintf("internal/pkg%02d/file%02d.go", i%16, i%64)),
			Line: i + 1, Rule: "func_lines", Severity: "MEDIUM", Message: "function exceeds 50 lines",
		}
	}
	impact := graph.Result{Snapshot: graph.Snapshot{Module: "github.com/edotau/claude-code"}, Nodes: nodes, Hits: hits}
	check := &graph.CheckReport{Complete: true, Quality: quality}
	return diffs, impact, check
}

func BenchmarkAnnotateContext(b *testing.B) {
	root := "/repo/claude-code"
	diffs, impact, check := buildBenchContextInputs(root)
	q := queryFunc(func(_ context.Context, q graph.Query) (graph.Result, error) {
		if q.Op == graph.OpImpact {
			return impact, nil
		}
		return graph.Result{Check: check}, nil
	})
	for b.Loop() {
		seed := ReviewContext{Repo: root, Base: "base", Head: "head", Check: check}
		rc, err := seed.annotate(b.Context(), q, diffs)
		if err != nil || len(rc.Files) != len(diffs) {
			b.Fatalf("annotate = (%d, %v)", len(rc.Files), err)
		}
	}
}

func BenchmarkContextsMultiShard(b *testing.B) {
	root := "/repo/claude-code"
	files := make([]FileContext, 24)
	spans := make([]graph.Span, 24)
	chunkLine := "+" + strings.Repeat("x", 120)
	lines := make([]string, 60)
	for i := range lines {
		lines[i] = chunkLine
	}
	body := strings.Join(lines, "\n") + "\n"
	for i := range files {
		rel := fmt.Sprintf("internal/pkg%02d/part%02d.go", i%6, i)
		raw := fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,0 +1,60 @@\n%s", rel, rel, rel, rel, body)
		files[i] = FileContext{Diff: gitx.FileDiff{OldPath: rel, NewPath: rel, Status: "M", Added: 60, Raw: raw}}
		spans[i] = graph.Span{Path: filepath.Join(root, rel)}
	}
	assembled := ReviewContext{
		Repo: root, Base: "base", Head: "head", Files: files,
		Check: &graph.CheckReport{Complete: true},
	}
	diffs := make([]gitx.FileDiff, len(files))
	for i, f := range files {
		diffs[i] = f.Diff
	}
	assembled.Shards = Shard(diffs, DefaultShardBytes)
	q := queryFunc(func(_ context.Context, _ graph.Query) (graph.Result, error) {
		return graph.Result{Chunks: []graph.Chunk{{Spans: spans}}}, nil
	})
	cfg := Config{Repo: root, Querier: q}
	for b.Loop() {
		asm := assembled
		shards, err := contexts(b.Context(), cfg, &asm)
		if err != nil || len(shards) < 2 {
			b.Fatalf("contexts = (%d, %v)", len(shards), err)
		}
	}
}

func BenchmarkShardLargeFile(b *testing.B) {
	hunks := make([]gitx.Hunk, 12)
	lines := make([]string, 140)
	for i := range lines {
		lines[i] = "+" + strings.Repeat("a", 110)
	}
	for i := range hunks {
		start := i*150 + 1
		hunks[i] = gitx.Hunk{
			OldStart: start, OldLines: 0, NewStart: start, NewLines: len(lines),
			Header: fmt.Sprintf("@@ -%d,0 +%d,%d @@ func block%d()", start, start, len(lines), i),
			Lines:  lines,
		}
	}
	big := gitx.FileDiff{OldPath: "internal/big/huge.go", NewPath: "internal/big/huge.go", Status: "M", Hunks: hunks}
	big.Raw = fileRaw(big)
	diffs := []gitx.FileDiff{big}
	for i := range 12 {
		p := fmt.Sprintf("internal/sub%02d/small.go", i)
		diffs = append(diffs, shardFile(p, 2048))
	}
	b.SetBytes(int64(len(big.Raw) + 12*2048))
	for b.Loop() {
		shards := Shard(diffs, DefaultShardBytes)
		if len(shards) < 3 {
			b.Fatalf("Shard = %d shards, want >= 3", len(shards))
		}
	}
}

func seedMultiFileVerifyRepo(b *testing.B) (string, string, []subagents.Finding) {
	b.Helper()
	repo := b.TempDir()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=bench", "GIT_AUTHOR_EMAIL=bench@example.com",
			"GIT_COMMITTER_NAME=bench", "GIT_COMMITTER_EMAIL=bench@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			b.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit("init", "-q")
	var findings []subagents.Finding
	for fIdx := range 8 {
		rel := fmt.Sprintf("pkg%d/file%d.go", fIdx%4, fIdx)
		abs := filepath.Join(repo, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			b.Fatal(err)
		}
		var sb strings.Builder
		sb.WriteString("package p\n")
		for line := 2; line <= 45; line++ {
			fmt.Fprintf(&sb, "var v%02d = %d\n", line, fIdx*100+line)
		}
		if err := os.WriteFile(abs, []byte(sb.String()), 0o600); err != nil {
			b.Fatal(err)
		}
		findings = append(findings,
			subagents.Finding{ID: ids.FindingID(fmt.Sprintf("f-%d-a", fIdx)), Severity: status.SeverityHigh, File: rel, Line: 15, Claim: "defect a"},
		)
		if fIdx < 4 {
			findings = append(findings,
				subagents.Finding{ID: ids.FindingID(fmt.Sprintf("f-%d-b", fIdx)), Severity: status.SeverityMedium, File: rel, Line: 32, Claim: "defect b"},
			)
		}
	}
	runGit("add", ".")
	runGit("commit", "-q", "-m", "seed")
	return repo, runGit("rev-parse", "HEAD"), findings
}

func BenchmarkResolveVerifyWindows(b *testing.B) {
	repo, sha, findings := seedMultiFileVerifyRepo(b)
	b.ResetTimer()
	for b.Loop() {
		windows, ok := resolveVerifyWindows(b.Context(), repo, sha, findings)
		if !ok || len(windows) != len(findings) {
			b.Fatalf("resolveVerifyWindows = (%d, %v)", len(windows), ok)
		}
	}
}

func BenchmarkReviewerThreeFamilyStall(b *testing.B) {
	cfg := Config{
		AuthorFamily: "claude", Families: []string{"gemini", "qwen", "gpt"}, Concurrency: 2,
		ReviewerTimeout: 25 * time.Millisecond, HedgeGrace: 2 * time.Millisecond,
		Exec: reviewerFunc(func(ctx context.Context, prompt ReviewPrompt) (ReviewOutput, error) {
			switch prompt.Family {
			case "gemini":
				<-ctx.Done()
				return ReviewOutput{}, ctx.Err()
			case "qwen":
				select {
				case <-time.After(3 * time.Millisecond):
				case <-ctx.Done():
					return ReviewOutput{}, ctx.Err()
				}
			}
			return ReviewOutput{Family: prompt.Family, Text: `{"findings":[],"verdict":"SHIP"}`}, nil
		}),
	}
	for b.Loop() {
		var round subagents.ReviewRound
		results := runParallelReviewers(b.Context(), cfg, Ledger{}, 1, 1, []string{"a", "b", "c", "d"}, &round)
		if len(results) != 12 {
			b.Fatalf("got %d results, want 12", len(results))
		}
	}
}

func BenchmarkReviewerWorkConserving(b *testing.B) {
	cfg := Config{
		AuthorFamily: "claude", Families: []string{"gpt", "gemini"}, Concurrency: 6,
		ReviewerTimeout: 50 * time.Millisecond, HedgeGrace: 50 * time.Millisecond,
		Exec: reviewerFunc(func(ctx context.Context, prompt ReviewPrompt) (ReviewOutput, error) {
			if prompt.Family == "gemini" {
				select {
				case <-time.After(2 * time.Millisecond):
				case <-ctx.Done():
					return ReviewOutput{}, ctx.Err()
				}
			}
			return ReviewOutput{Family: prompt.Family, Text: `{"findings":[],"verdict":"SHIP"}`}, nil
		}),
	}
	shards := []string{"s1", "s2", "s3", "s4", "s5", "s6"}
	for b.Loop() {
		var round subagents.ReviewRound
		results := runParallelReviewers(b.Context(), cfg, Ledger{}, 1, 1, shards, &round)
		if len(results) != 12 {
			b.Fatalf("got %d results, want 12", len(results))
		}
	}
}

func BenchmarkSettleAndSuppressRound(b *testing.B) {
	stateDir := b.TempDir()
	patchID := "0123456789abcdef0123456789abcdef01234567"
	id := ids.RunID("run-20261211T063000.000-012345")
	stage := id.Order("review").Stage("review")
	f1 := subagents.Finding{
		ID: ids.FindingID(string(stage) + "#gpt-correctness-shard-1-1-1"), Key: "gpt-correctness-shard-1-1-1",
		Severity: status.SeverityHigh, File: "pkg/a.go", Line: 14,
		Claim: "returned Close() error is ignored on failure path", Resolution: status.ResolutionOpen,
	}
	for b.Loop() {
		seed := Ledger{
			Review: subagents.Review{
				Schema: 1, ID: id, Repo: "/repo", Bar: status.SeverityMedium,
				Trace: subagents.Trace{Run: id, Order: id.Order("review"), Stage: stage},
				Rounds: []subagents.ReviewRound{{
					N: 1, Verdict: status.ReviewFixRequired,
					Reviewers: []subagents.ReviewerRun{{Step: "gpt-correctness-shard-1", Shard: "shard-1", Status: status.ReviewerJudged}},
					Findings:  []subagents.Finding{f1},
				}},
			},
			PatchID: patchID,
		}
		if err := WriteLedger(stateDir, seed); err != nil {
			b.Fatalf("WriteLedger: %v", err)
		}
		if _, err := SettleInLedger(stateDir, patchID, string(f1.ID), status.ResolutionContest, "pkg/a.go:12", "guarded above"); err != nil {
			b.Fatalf("SettleInLedger: %v", err)
		}
		after, ok, err := ReadLedger(stateDir, patchID)
		if err != nil || !ok || after.Rounds[0].Verdict != status.ReviewShip {
			b.Fatalf("expected SHIP after settling all findings, got (%+v, %v, %v)", after, ok, err)
		}
		rep := subagents.Finding{
			ID: ids.FindingID(string(stage) + "#gpt-correctness-shard-1-2-1"), Key: "gpt-correctness-shard-1-2-1",
			Severity: status.SeverityHigh, File: "pkg/a.go", Line: 15,
			Claim: "returned Close error is ignored: handle failure path", Resolution: status.ResolutionOpen,
		}
		kept, sup := suppressSettledFindings([]subagents.Finding{rep}, after.Settled)
		if len(kept) != 0 || len(sup) != 1 {
			b.Fatalf("suppressSettledFindings = (%d kept, %d suppressed), want (0, 1)", len(kept), len(sup))
		}
	}
}

func BenchmarkTriageAndVerifySkipsBelowBar(b *testing.B) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unexpected Jev RPC for below-bar findings", http.StatusInternalServerError)
	}))
	defer srv.Close()
	findings := make([]subagents.Finding, 16)
	for i := range findings {
		findings[i] = subagents.Finding{
			ID: ids.FindingID(fmt.Sprintf("low-%d", i)), Severity: status.SeverityLow,
			File: "a.go", Line: (i + 1) * 10, Claim: fmt.Sprintf("distinct minor style item %d", i),
		}
	}
	client, err := jev.NewClient(srv.URL+"/v1/systemone", time.Second)
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		got := TriageAndVerifyInRepo(b.Context(), client, "", "", findings, status.SeverityHigh, DefaultMaxFindings)
		if len(got) != 0 {
			b.Fatalf("got %d findings, want 0", len(got))
		}
	}
}

func BenchmarkHedgePreservesGenuineError(b *testing.B) {
	cfg := Config{
		AuthorFamily: "claude", Families: []string{"gemini", "gpt"}, Concurrency: 2,
		ReviewerTimeout: 25 * time.Millisecond, HedgeGrace: 4 * time.Millisecond,
		Exec: reviewerFunc(func(ctx context.Context, prompt ReviewPrompt) (ReviewOutput, error) {
			if prompt.Family == "gemini" {
				if prompt.Shard == "shard-1" {
					return ReviewOutput{Family: "claude", Text: `{"findings":[],"verdict":"SHIP"}`}, nil
				}
				<-ctx.Done()
				return ReviewOutput{}, ctx.Err()
			}
			return ReviewOutput{Family: prompt.Family, Text: `{"findings":[],"verdict":"SHIP"}`}, nil
		}),
	}
	for b.Loop() {
		var round subagents.ReviewRound
		results := runParallelReviewers(b.Context(), cfg, Ledger{}, 1, 1, []string{"a", "b"}, &round)
		if len(results) != 4 || results[0].Status != status.ReviewerNotRun || results[1].Status != status.ReviewerHedged {
			b.Fatalf("expected [not_run, hedged, judged, judged], got %+v", results)
		}
	}
}
