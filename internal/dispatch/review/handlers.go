package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/gitx"
	"github.com/edotau/claude-code/internal/workflow"
)

// BuiltinDeps supplies the codegraph querier and CLI review loop executor to workflow review builtins.
type BuiltinDeps struct {
	Querier graph.Querier
	Loop    func(ctx context.Context, cfg Config, wantReviewers int, pre *Preflight) (subagents.Review, error)
}

type reviewScopeIn struct {
	Repo         string              `json:"repo"`
	Base         string              `json:"base"`
	Head         string              `json:"head"`
	AuthorFamily string              `json:"author_family"`
	Reviewers    int                 `json:"reviewers"`
	Families     workflow.StringList `json:"families"`
}

type reviewRunIn struct {
	Quorum       int                 `json:"quorum"`
	RequireAll   bool                `json:"require_all"`
	Repo         string              `json:"repo"`
	Base         string              `json:"base"`
	Head         string              `json:"head"`
	AuthorFamily string              `json:"author_family"`
	Bar          string              `json:"bar"`
	MaxFindings  int                 `json:"max_findings"`
	Reviewers    int                 `json:"reviewers"`
	Families     workflow.StringList `json:"families"`
	Focus        workflow.StringList `json:"focus"`
	Pool         string              `json:"pool"`
	Rounds       int                 `json:"rounds"`
	NoLLM        bool                `json:"no_llm"`
	Final        bool                `json:"final"`
	CheckOverlap bool                `json:"check_overlap"`
	NextFiles    workflow.StringList `json:"next_files"`
}

// CollectStatic runs quality caps, Markdown lint, and layer checks concurrently on changed files.
func CollectStatic(
	ctx context.Context, repo string, files []string, q graph.Querier, emit func(ReviewEvent),
) ([]subagents.Finding, *graph.CheckReport) {
	return CollectStaticAt(ctx, repo, "", files, q, emit)
}

// CollectStaticAt runs static quality and layer checks concurrently, reading committed head when set.
func CollectStaticAt(
	ctx context.Context, repo, head string, files []string, q graph.Querier, emit func(ReviewEvent),
) ([]subagents.Finding, *graph.CheckReport) {
	started := time.Now()
	var (
		wg       sync.WaitGroup
		simpOut  []subagents.Finding
		layerOut []subagents.Finding
		check    *graph.CheckReport
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		raw, err := SimplifyFindingsAt(ctx, repo, head, files)
		if err != nil {
			simpOut = append(simpOut, subagents.Finding{
				Severity: status.SeverityMedium, File: repo, Line: 1,
				Claim: fmt.Sprintf("[static:simplify] check failed: %v", err),
			})
			return
		}
		for _, f := range raw {
			simpOut = append(simpOut, subagents.Finding{
				Severity: NormalizeStaticSeverity(f.Severity),
				File:     f.File, Line: max(f.Line, 1),
				Claim: fmt.Sprintf("[%s] %s", f.Rule, f.Message),
			})
		}
	}()
	go func() {
		defer wg.Done()
		layerOut, check = collectLayerViolations(ctx, repo, files, q)
	}()
	wg.Wait()
	out := append(simpOut, layerOut...)
	if emit != nil {
		emit(ReviewEvent{
			Kind: "static_done", Stage: "static", Findings: len(out),
			ElapsedMS: float64(time.Since(started)) / float64(time.Millisecond), At: time.Now().UTC(),
		})
	}
	return out, check
}

// RegisterBuiltins binds review.scope, review.triage, review.stamp, and review.run onto reg.
func RegisterBuiltins(reg *workflow.Registry, deps BuiltinDeps) {
	cache := NewPreflightCache()
	workflow.RegisterTyped(reg, "review.scope", "compute patch id, changed files, static pre-pass findings, and reviewers",
		func(ctx context.Context, in reviewScopeIn) (ScopeOut, error) {
			return runReviewScopeBuiltin(ctx, in, deps.Querier, cache)
		})
	workflow.RegisterTyped(reg, "review.triage", "deduplicate, severity-filter, and cap review findings into one verdict",
		func(ctx context.Context, in TriageIn) (TriageOut, error) {
			return runReviewTriageBuiltin(ctx, in, deps.Querier)
		})
	workflow.RegisterTyped(reg, "review.stamp", "write advisory refs/lanes-review/<patch-id> receipt for a SHIP ledger",
		runReviewStampBuiltin)
	workflow.RegisterTyped(reg, "review.run", "run single-pass static pre-pass + parallel other-family review",
		func(ctx context.Context, in reviewRunIn) (RunOut, error) {
			return runReviewRunBuiltin(ctx, in, deps, cache)
		})
}

func runReviewScopeBuiltin(
	ctx context.Context, in reviewScopeIn, q graph.Querier, cache *PreflightCache,
) (ScopeOut, error) {
	repo, err := workflow.RepoRoot(in.Repo)
	if err != nil {
		return ScopeOut{}, err
	}
	cfg, files, err := ResolveDefaults(ctx, repo, Config{
		Repo: repo, Base: in.Base, Head: in.Head, AuthorFamily: in.AuthorFamily, Families: in.Families,
	})
	if err != nil {
		return ScopeOut{}, err
	}
	key, headSHA := PreflightCacheKey(ctx, repo, cfg.Base, cfg.Head)
	if cached := cache.Get(key); cached != nil {
		return scopeOutFromPreflight(cached, in, cfg.AuthorFamily), nil
	}
	var (
		wg      sync.WaitGroup
		patchID string
		patchEr error
		static  []subagents.Finding
		check   *graph.CheckReport
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		patchID, patchEr = gitx.PatchID(ctx, repo, cfg.Base, cfg.Head)
	}()
	go func() {
		defer wg.Done()
		static, check = CollectStaticAt(ctx, repo, cfg.Head, files, q, nil)
	}()
	wg.Wait()
	if patchEr != nil {
		return ScopeOut{}, patchEr
	}
	pre := &Preflight{
		Repo: repo, Base: cfg.Base, Head: cfg.Head, HeadSHA: headSHA,
		PatchID: patchID, Files: workflow.NonNil(files), StaticFindings: workflow.NonNil(static), Check: check,
	}
	cache.Put(key, pre)
	return scopeOutFromPreflight(pre, in, cfg.AuthorFamily), nil
}

func scopeOutFromPreflight(pre *Preflight, in reviewScopeIn, author string) ScopeOut {
	want := ResolveReviewerCount(in.Reviewers, in.Families, pre.Files)
	reviewers := workflow.NonNil(SelectScopeReviewers(in.Families, author, want))
	return ScopeOut{
		PatchID: pre.PatchID, Base: pre.Base, Head: pre.Head,
		Files: pre.Files, Reviewers: reviewers, StaticFindings: pre.StaticFindings,
	}
}

func runReviewTriageBuiltin(ctx context.Context, in TriageIn, q graph.Querier) (TriageOut, error) {
	bar, err := ParseSeverityBar(in.Bar)
	if err != nil {
		return TriageOut{}, err
	}
	maxF := in.MaxFindings
	if maxF == 0 {
		maxF = DefaultMaxFindings
	}
	repo, _ := workflow.RepoRoot(in.Repo)
	triaged := workflow.NonNil(TriageAndVerifyInRepo(
		ctx, OpenOptInJev(paths.StateDir()), repo, in.Head, in.Findings, bar, maxF,
	))
	verdict, open := VerdictFromFindings(triaged, bar)
	split := SplitFindingsWithOverlap(ctx, OverlapInput{
		Enabled: in.CheckOverlap, Repo: repo, Findings: triaged, Bar: bar, NextFiles: in.NextFiles, Querier: q,
	})
	stop := "clean"
	if len(split.Blocking) > 0 {
		stop = "handover"
	} else if len(split.Async)+len(split.Held) > 0 {
		stop = "async_loop"
	}
	return TriageOut{
		Verdict: verdict, Findings: triaged, OpenCount: open,
		BlockingCount: len(split.Blocking), AsyncCount: len(split.Async),
		OverlapChecked: in.CheckOverlap, HeldCount: len(split.Held), OverlappingFiles: split.OverlappingFiles,
		Unblocked: len(split.Blocking) == 0, LoopCompleted: open == 0,
		Stop: stop, Converged: verdict == string(status.ReviewShip) && open == 0,
	}, nil
}

func runReviewStampBuiltin(ctx context.Context, in StampIn) (StampOut, error) {
	repo, err := workflow.RepoRoot(in.Repo)
	if err != nil {
		return StampOut{}, err
	}
	if strings.TrimSpace(in.PatchID) == "" {
		return StampOut{}, errors.New("review.stamp requires patch_id")
	}
	ref, err := Stamp(ctx, paths.StateDir(), repo, in.PatchID)
	if err != nil {
		return StampOut{}, err
	}
	return StampOut{Ref: ref, PatchID: in.PatchID, Verdict: string(status.ReviewShip)}, nil
}

func runReviewRunBuiltin(
	ctx context.Context, in reviewRunIn, deps BuiltinDeps, cache *PreflightCache,
) (RunOut, error) {
	bar, err := ParseSeverityBar(in.Bar)
	if err != nil {
		return RunOut{}, err
	}
	maxF := in.MaxFindings
	if maxF == 0 {
		maxF = DefaultMaxFindings
	}
	cfg := Config{
		Repo: in.Repo, Base: in.Base, Head: in.Head, AuthorFamily: in.AuthorFamily,
		Bar: bar, MaxFindings: maxF, Families: in.Families, Focus: in.Focus, Pool: route.Pool(in.Pool),
		Quorum: in.Quorum, RequireAll: in.RequireAll,
		Rounds: in.Rounds, NoLLM: in.NoLLM, FinalPhase: in.Final,
		ReviewerTimeout: ReviewerTimeSlow, // the longest typed reviewer time; RunReview applies each agent's own
		Limiter:         workflow.LimiterFromContext(ctx),
		OnEvent: func(ev ReviewEvent) {
			workflow.EmitEvent(ctx, workflow.StreamEvent{
				Kind:      workflow.EventStageDelta,
				Stage:     cmp.Or(ev.Stage, "review"),
				Delta:     FormatEventDelta(ev),
				ElapsedMS: ev.ElapsedMS,
				Error:     ev.Error,
				At:        ev.At,
			})
		},
	}
	var pre *Preflight
	if repo, repoErr := workflow.RepoRoot(in.Repo); repoErr == nil && in.Base != "" {
		key, _ := PreflightCacheKey(ctx, repo, in.Base, in.Head)
		pre = cache.Get(key)
	}
	rev, err := deps.Loop(ctx, cfg, in.Reviewers, pre)
	if err != nil {
		return RunOut{}, err
	}
	return BuildRunOut(ctx, rev, in.CheckOverlap, in.NextFiles, deps.Querier), nil
}

// BuildRunOut projects a completed review run into the structured workflow builtin output with overlap counts.
func BuildRunOut(
	ctx context.Context, rev subagents.Review, checkOverlap bool, nextFiles []string, q graph.Querier,
) RunOut {
	out := RunOut{
		ID: string(rev.ID), Verdict: string(status.ReviewUnjudged),
		TotalTokens: rev.Usage.TotalTokens(), Usage: rev.Usage,
		Findings: []subagents.Finding{}, Review: rev,
	}
	if n := len(rev.Rounds); n > 0 {
		last := rev.Rounds[n-1]
		out.PatchID = last.ReviewedPatchID
		out.Verdict = string(last.Verdict)
		out.Findings = workflow.NonNil(last.Findings)
		split := SplitFindingsWithOverlap(ctx, OverlapInput{
			Enabled: checkOverlap, Repo: rev.Repo, Findings: last.Findings, Bar: rev.Bar, NextFiles: nextFiles, Querier: q,
		})
		out.FixedCount = CountFixed(last.Findings)
		out.BlockingCount = len(split.Blocking)
		out.AsyncCount = len(split.Async)
		out.OverlapChecked = checkOverlap
		out.HeldCount = len(split.Held)
		out.OverlappingFiles = split.OverlappingFiles
		out.OpenCount = out.BlockingCount + out.AsyncCount + out.HeldCount
		out.Unblocked = out.BlockingCount == 0
		out.LoopCompleted = out.OpenCount == 0
		out.Converged = out.Verdict == string(status.ReviewShip) && out.OpenCount == 0
	}
	return out
}

func collectLayerViolations(ctx context.Context, repo string, files []string, q graph.Querier) ([]subagents.Finding, *graph.CheckReport) {
	if q == nil || len(files) == 0 {
		return nil, nil
	}
	res, err := q.Query(ctx, graph.Query{Op: graph.OpCheck, Root: repo}.Normalized())
	if noRules := (*graph.NoRulesError)(nil); errors.As(err, &noRules) {
		return nil, nil // the review context notes the skipped layer check
	}
	if err != nil {
		return []subagents.Finding{{
			Severity: status.SeverityMedium, File: repo, Line: 1,
			Claim: fmt.Sprintf("[static:layers] check failed: %v", err),
		}}, nil
	}
	if res.Check == nil {
		return nil, nil
	}
	changed := map[string]bool{}
	for _, f := range files {
		changed[filepath.ToSlash(f)] = true
	}
	var out []subagents.Finding
	for _, v := range res.Check.Violations {
		rel := filepath.ToSlash(v.File)
		if rel != "" && !changed[rel] {
			continue
		}
		out = append(out, subagents.Finding{
			Severity: status.SeverityHigh, File: cmp.Or(rel, string(v.From)), Line: max(v.Line, 1),
			Claim: fmt.Sprintf("[layer:%s] %s (%s) -> %s (%s)", v.Kind, v.From, v.FromLayer, v.To, v.ToLayer),
		})
	}
	return out, res.Check
}
