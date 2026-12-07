package cli

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/gitx"
	"github.com/edotau/claude-code/internal/flow/review/diff"
	"github.com/edotau/claude-code/internal/flow/review/loop"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
)

// stringList decodes either a JSON string array or a comma-separated string.
type stringList []string

func (s *stringList) UnmarshalJSON(data []byte) error {
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		*s = arr
		return nil
	}
	var raw string
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*s = splitCSV(raw)
	return nil
}

type reviewScopeIn struct {
	Repo         string     `json:"repo"`
	Base         string     `json:"base"`
	Head         string     `json:"head"`
	AuthorFamily string     `json:"author_family"`
	Reviewers    int        `json:"reviewers"`
	Families     stringList `json:"families"`
}

type reviewScopeOut struct {
	PatchID        string              `json:"patch_id"`
	Base           string              `json:"base"`
	Head           string              `json:"head"`
	Files          []string            `json:"files"`
	Reviewers      []string            `json:"reviewers"`
	StaticFindings []subagents.Finding `json:"static_findings"`
}

type reviewTriageIn struct {
	Findings    []subagents.Finding `json:"findings"`
	Bar         string              `json:"bar"`
	Level       string              `json:"level"`
	MaxFindings int                 `json:"max_findings"`
}

type reviewTriageOut struct {
	Verdict   string              `json:"verdict"`
	Findings  []subagents.Finding `json:"findings"`
	OpenCount int                 `json:"open_count"`
	Stop      string              `json:"stop"`
	Converged bool                `json:"converged"`
}

type reviewStampIn struct {
	Repo    string `json:"repo"`
	PatchID string `json:"patch_id"`
}

type reviewStampOut struct {
	Ref     string `json:"ref"`
	PatchID string `json:"patch_id"`
	Verdict string `json:"verdict"`
}

type reviewRunIn struct {
	Repo         string     `json:"repo"`
	Base         string     `json:"base"`
	Head         string     `json:"head"`
	AuthorFamily string     `json:"author_family"`
	Bar          string     `json:"bar"`
	Level        string     `json:"level"`
	MaxFindings  int        `json:"max_findings"`
	Reviewers    int        `json:"reviewers"`
	Families     stringList `json:"families"`
	Focus        stringList `json:"focus"`
	Rounds       int        `json:"rounds"`
	NoLLM        bool       `json:"no_llm"`
	Final        bool       `json:"final"`
}

type reviewRunOut struct {
	ID        string              `json:"id"`
	PatchID   string              `json:"patch_id"`
	Verdict   string              `json:"verdict"`
	OpenCount int                 `json:"open_count"`
	Converged bool                `json:"converged"`
	Findings  []subagents.Finding `json:"findings"`
	Review    subagents.Review    `json:"review"`
}

// reviewPreflightCache shares diff and static pre-pass results between review.scope and review.run for the same commit.
type reviewPreflightCache struct {
	mu      sync.RWMutex
	entries map[string]*reviewPreflight
}

func newReviewPreflightCache() *reviewPreflightCache {
	return &reviewPreflightCache{entries: map[string]*reviewPreflight{}}
}

func (c *reviewPreflightCache) get(key string) *reviewPreflight {
	if c == nil || key == "" {
		return nil
	}
	c.mu.RLock()
	pre := c.entries[key]
	c.mu.RUnlock()
	if pre == nil {
		return nil
	}
	cp := *pre
	cp.files = slices.Clone(pre.files)
	cp.staticFindings = slices.Clone(pre.staticFindings)
	return &cp
}

func (c *reviewPreflightCache) put(key string, pre *reviewPreflight) {
	if c == nil || key == "" || pre == nil {
		return
	}
	cp := *pre
	cp.files = slices.Clone(pre.files)
	cp.staticFindings = slices.Clone(pre.staticFindings)
	c.mu.Lock()
	c.entries[key] = &cp
	c.mu.Unlock()
}

func preflightCacheKey(ctx context.Context, repo, base, head string) (string, string) {
	if head == "" {
		head = "HEAD"
	}
	sha, err := gitx.RevParse(ctx, repo, head+"^{commit}")
	if err != nil || sha == "" {
		return "", ""
	}
	return repo + "|" + base + "|" + sha + "|" + workingTreeHash(ctx, repo), sha
}

func workingTreeHash(ctx context.Context, repo string) string {
	statusLines, err := gitx.StatusPorcelain(ctx, repo)
	if err != nil {
		return ""
	}
	if len(statusLines) == 0 {
		return "clean"
	}
	diffText, _ := proc.Git(ctx, repo, "diff", "HEAD")
	return textx.ShortHash([]byte(strings.Join(statusLines, "\n")+"\x00"+diffText), 16)
}

func registerReviewBuiltins(reg *workflow.Registry, gb GraphBackend) {
	cache := newReviewPreflightCache()
	workflow.RegisterTyped(reg, "review.scope", "compute patch id, changed files, static pre-pass findings, and reviewers",
		func(ctx context.Context, in reviewScopeIn) (reviewScopeOut, error) {
			return runReviewScopeBuiltin(ctx, in, gb, cache)
		})
	workflow.RegisterTyped(reg, "review.triage", "deduplicate, severity-filter, and cap review findings into one verdict",
		runReviewTriageBuiltin)
	workflow.RegisterTyped(reg, "review.stamp", "write advisory refs/lanes-review/<patch-id> receipt for a SHIP ledger",
		runReviewStampBuiltin)
	workflow.RegisterTyped(reg, "review.run", "run single-pass static pre-pass + parallel other-family review",
		func(ctx context.Context, in reviewRunIn) (reviewRunOut, error) {
			return runReviewRunBuiltin(ctx, in, gb, cache)
		})
}

func runReviewScopeBuiltin(
	ctx context.Context, in reviewScopeIn, gb GraphBackend, cache *reviewPreflightCache,
) (reviewScopeOut, error) {
	repo, err := resolveRepoOrErr(in.Repo)
	if err != nil {
		return reviewScopeOut{}, err
	}
	cfg, files, err := resolveReviewDefaults(ctx, repo, loop.Config{
		Repo: repo, Base: in.Base, Head: in.Head, AuthorFamily: in.AuthorFamily, Families: in.Families,
	})
	if err != nil {
		return reviewScopeOut{}, err
	}
	key, headSHA := preflightCacheKey(ctx, repo, cfg.Base, cfg.Head)
	if cached := cache.get(key); cached != nil {
		return scopeOutFromPreflight(cached, in, cfg.AuthorFamily), nil
	}
	var (
		wg      sync.WaitGroup
		patchID string
		patchEr error
		static  []subagents.Finding
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		patchID, patchEr = diff.PatchID(ctx, repo, cfg.Base, cfg.Head)
	}()
	go func() {
		defer wg.Done()
		static = nonNilSlice(collectStaticReviewFindings(ctx, repo, files, gb, nil))
	}()
	wg.Wait()
	if patchEr != nil {
		return reviewScopeOut{}, patchEr
	}
	pre := &reviewPreflight{
		repo: repo, base: cfg.Base, head: cfg.Head, headSHA: headSHA,
		patchID: patchID, files: nonNilSlice(files), staticFindings: static,
	}
	cache.put(key, pre)
	return scopeOutFromPreflight(pre, in, cfg.AuthorFamily), nil
}

func scopeOutFromPreflight(pre *reviewPreflight, in reviewScopeIn, author string) reviewScopeOut {
	want := resolveReviewerCount(in.Reviewers, in.Families, pre.files)
	reviewers := nonNilSlice(selectScopeReviewers(in.Families, author, want))
	return reviewScopeOut{
		PatchID: pre.patchID, Base: pre.base, Head: pre.head,
		Files: pre.files, Reviewers: reviewers, StaticFindings: pre.staticFindings,
	}
}

func selectScopeReviewers(explicit []string, author string, want int) []string {
	cands := explicit
	if len(cands) == 0 {
		cands = []string{"gpt", "gemini", "claude"}
	}
	var out []string
	normAuthor := loop.NormalizeFamily(author)
	for _, f := range cands {
		nf := loop.NormalizeFamily(f)
		if nf == "" || nf == normAuthor {
			continue
		}
		out = append(out, nf)
		if want > 0 && len(out) >= want {
			break
		}
	}
	return out
}

func runReviewTriageBuiltin(_ context.Context, in reviewTriageIn) (reviewTriageOut, error) {
	bar, err := parseSeverityBar(in.Bar, in.Level)
	if err != nil {
		return reviewTriageOut{}, err
	}
	maxF := in.MaxFindings
	if maxF == 0 {
		maxF = defaultReviewMaxFindings
	}
	triaged := nonNilSlice(loop.Triage(in.Findings, bar, maxF))
	verdict, open := verdictFromFindings(triaged, bar)
	stop := "clean"
	if open > 0 {
		stop = "handover"
	}
	return reviewTriageOut{
		Verdict: verdict, Findings: triaged, OpenCount: open, Stop: stop,
		Converged: verdict == string(status.ReviewShip) && open == 0,
	}, nil
}

func isOpenFinding(f subagents.Finding) bool {
	return f.Resolution == "" || f.Resolution == status.ResolutionOpen
}

func verdictFromFindings(findings []subagents.Finding, bar status.Severity) (string, int) {
	open := 0
	hasCritical := false
	for _, f := range findings {
		if !isOpenFinding(f) {
			continue
		}
		if f.Severity.AtLeast(bar) {
			open++
			if f.Severity == status.SeverityCritical {
				hasCritical = true
			}
		}
	}
	if hasCritical {
		return string(status.ReviewBlock), open
	}
	if open > 0 {
		return string(status.ReviewFixRequired), open
	}
	return string(status.ReviewShip), 0
}

func runReviewStampBuiltin(ctx context.Context, in reviewStampIn) (reviewStampOut, error) {
	repo, err := resolveRepoOrErr(in.Repo)
	if err != nil {
		return reviewStampOut{}, err
	}
	if strings.TrimSpace(in.PatchID) == "" {
		return reviewStampOut{}, errors.New("review.stamp requires patch_id")
	}
	ref, err := loop.Stamp(ctx, paths.StateDir(), repo, in.PatchID)
	if err != nil {
		return reviewStampOut{}, err
	}
	return reviewStampOut{Ref: ref, PatchID: in.PatchID, Verdict: string(status.ReviewShip)}, nil
}

func runReviewRunBuiltin(
	ctx context.Context, in reviewRunIn, gb GraphBackend, cache *reviewPreflightCache,
) (reviewRunOut, error) {
	bar, err := parseSeverityBar(in.Bar, in.Level)
	if err != nil {
		return reviewRunOut{}, err
	}
	maxF := in.MaxFindings
	if maxF == 0 {
		maxF = defaultReviewMaxFindings
	}
	cfg := loop.Config{
		Repo: in.Repo, Base: in.Base, Head: in.Head, AuthorFamily: in.AuthorFamily,
		Bar: bar, MaxFindings: maxF, Families: in.Families, Focus: in.Focus,
		Rounds: in.Rounds, NoLLM: in.NoLLM, FinalPhase: in.Final,
		ReviewerTimeout: reviewerTimeOpencode, // the longest typed reviewer time; RunReview applies each agent's own
		Limiter:         workflow.LimiterFromContext(ctx),
		OnEvent: func(ev loop.ReviewEvent) {
			workflow.EmitEvent(ctx, workflow.StreamEvent{
				Kind:      workflow.EventStageDelta,
				Stage:     firstNonEmpty(ev.Stage, "review"),
				Delta:     formatReviewEventDelta(ev),
				ElapsedMS: ev.ElapsedMS,
				Error:     ev.Error,
				At:        ev.At,
			})
		},
	}
	var pre *reviewPreflight
	if repo, repoErr := resolveRepoOrErr(in.Repo); repoErr == nil && in.Base != "" {
		key, _ := preflightCacheKey(ctx, repo, in.Base, in.Head)
		pre = cache.get(key)
	}
	review, err := execReviewLoopWith(ctx, cfg, in.Reviewers, gb, pre)
	if err != nil {
		return reviewRunOut{}, err
	}
	return buildReviewRunOut(review), nil
}

func buildReviewRunOut(review subagents.Review) reviewRunOut {
	out := reviewRunOut{
		ID: string(review.ID), Verdict: string(status.ReviewUnjudged),
		Findings: []subagents.Finding{}, Review: review,
	}
	if n := len(review.Rounds); n > 0 {
		last := review.Rounds[n-1]
		out.PatchID = last.ReviewedPatchID
		out.Verdict = string(last.Verdict)
		out.Findings = nonNilSlice(last.Findings)
		for _, f := range last.Findings {
			if isOpenFinding(f) && f.Severity.AtLeast(review.Bar) {
				out.OpenCount++
			}
		}
		out.Converged = out.Verdict == string(status.ReviewShip) && out.OpenCount == 0
	}
	return out
}

func formatReviewEventDelta(ev loop.ReviewEvent) string {
	if ev.Family != "" {
		return ev.Kind + " " + ev.Family + "/" + ev.Lens + " (" + string(ev.Verdict) + ")"
	}
	if ev.Verdict != "" {
		return ev.Kind + " (" + string(ev.Verdict) + ")"
	}
	return ev.Kind
}
