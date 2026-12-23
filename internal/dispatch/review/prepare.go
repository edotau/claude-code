package review

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

type DiffReport struct {
	Repo    string          `json:"repo"`
	Base    string          `json:"base"`
	Head    string          `json:"head"`
	PatchID string          `json:"patch_id"`
	Files   []gitx.FileDiff `json:"files"`
	Shards  []DiffShard     `json:"shards"`
	Context *ReviewContext  `json:"context,omitempty"`
}

func FormatText(w io.Writer, review subagents.Review) {
	head := fmt.Sprintf("review %s  %s..%s  bar: %s", review.ID, review.Base, review.Head, review.Bar)
	if tok := review.Usage.TotalTokens(); tok > 0 {
		head += fmt.Sprintf("  tokens: %d", tok)
	}
	fmt.Fprintln(w, textx.Truncate(head, 80))
	for _, round := range review.Rounds {
		rdLine := fmt.Sprintf("round %d: %s  reviewers: %d  findings: %d",
			round.N, round.Verdict, len(round.Reviewers), len(round.Findings))
		if tok := round.Usage.TotalTokens(); tok > 0 {
			rdLine += fmt.Sprintf("  tokens: %d", tok)
		}
		fmt.Fprintln(w, rdLine)
		for _, shard := range round.Coverage {
			fmt.Fprintf(w, "  %s: %d/%d families required, %d scheduled, %d hedged, %d failed; families=%s lenses=%s\n",
				shard.Shard, len(shard.Families), shard.Required, shard.Scheduled, shard.Hedged, shard.Failed,
				strings.Join(shard.Families, ","), strings.Join(shard.Lenses, ","))
		}
		for _, note := range round.Advisories {
			fmt.Fprintf(w, "  advisory: %s\n", note)
		}
		for _, rr := range round.Reviewers {
			line := fmt.Sprintf("  reviewer %-12s %-8s %s", rr.Step, rr.Status, rr.Route.DisplayModel())
			if tok := rr.Usage.TotalTokens(); tok > 0 {
				line += fmt.Sprintf("  %dtok", tok)
			}
			fmt.Fprintln(w, textx.Truncate(line, 80))
		}
		for _, f := range round.Findings {
			line := fmt.Sprintf("  %-8s %s:%d  %s", f.Severity, f.File, f.Line, f.Claim)
			if f.Resolution == status.ResolutionFix {
				line = fmt.Sprintf("  fixed %-8s %s:%d  %s", f.Severity, f.File, f.Line, cmp.Or(f.Reason, f.Claim))
			}
			fmt.Fprintln(w, textx.Truncate(line, 80))
		}
		if n := CountFixed(round.Findings); n > 0 {
			fmt.Fprintf(w, "  %d fixed by reviewers, uncommitted in %s\n", n, review.Repo)
		}
	}
}

// FamilyAgents maps a reviewer family to the agent whose default route serves that family.
var FamilyAgents = map[string]route.AgentID{
	"claude": route.AgentClaude,
	"gpt":    route.AgentCodex,
	"gemini": route.AgentGemini,
}

// SimplifyReport is report-only: the files checked and every cap, nesting, comment and Markdown finding.
type SimplifyReport struct {
	Schema   int               `json:"schema,omitempty"`
	Repo     string            `json:"repo"`
	Base     string            `json:"base,omitempty"`
	Files    []string          `json:"files"`
	Findings []analyze.Finding `json:"findings"`
}

// ChangedSinceBase lists tracked diffs since merge-base with base plus untracked working-tree files.
func ChangedSinceBase(ctx context.Context, repo, base string) ([]string, error) {
	mb, err := gitx.MergeBase(ctx, repo, base, "HEAD")
	if err != nil {
		return nil, err
	}
	return changedSinceRef(ctx, repo, mb)
}

func changedSinceRef(ctx context.Context, repo, ref string) ([]string, error) {
	var group sync.WaitGroup
	var tracked, untracked []string
	var trackedErr, untrackedErr error
	group.Go(func() {
		tracked, trackedErr = proc.GitNUL(ctx, repo, "--no-optional-locks", "diff", "--name-only", "-z",
			"--no-ext-diff", "--no-textconv", ref, "--")
	})
	group.Go(func() {
		untracked, untrackedErr = proc.GitNUL(ctx, repo, "--no-optional-locks", "ls-files", "--others", "--exclude-standard", "-z")
	})
	group.Wait()
	if err := cmp.Or(trackedErr, untrackedErr); err != nil {
		return nil, err
	}
	all := append(tracked, untracked...)
	slices.Sort(all)
	return slices.Compact(all), nil
}

// SimplifyFindings runs Go quality caps, Markdown lint, and non-Go comment checks over files on disk.
func SimplifyFindings(ctx context.Context, repo string, files []string) ([]analyze.Finding, error) {
	var goAbs, markdown, otherCode []string
	for _, file := range files {
		abs := file
		if !filepath.IsAbs(abs) {
			abs = filepath.Join(repo, file)
		}
		switch {
		case strings.HasSuffix(file, ".go"):
			goAbs = append(goAbs, abs)
		case strings.HasSuffix(file, ".md"):
			if _, err := os.Stat(abs); err == nil {
				markdown = append(markdown, abs)
			}
		case isCommentCheckedCode(file):
			if _, err := os.Stat(abs); err == nil {
				otherCode = append(otherCode, abs)
			}
		}
	}
	findings, err := simplifyGoFindings(ctx, repo, goAbs)
	if err != nil {
		return findings, err
	}
	if len(markdown) > 0 {
		md, mdErr := analyze.CheckMarkdown(ctx, repo, markdown, "")
		findings = append(findings, md...)
		if mdErr != nil {
			return findings, mdErr
		}
	}
	if len(otherCode) > 0 {
		cm, cmErr := simplifyCommentFindings(ctx, repo, otherCode)
		findings = append(findings, cm...)
		return findings, cmErr
	}
	return findings, nil
}

// SimplifyFindingsAt checks files at committed ref head when the tree is dirty or differs from head.
func SimplifyFindingsAt(ctx context.Context, repo, head string, files []string) ([]analyze.Finding, error) {
	if !useCommittedTree(ctx, repo, head) {
		return SimplifyFindings(ctx, repo, files)
	}
	var findings []analyze.Finding
	for _, file := range files {
		if !strings.HasSuffix(file, ".go") {
			continue
		}
		rel := repoRelPath(repo, file)
		src, err := proc.Git(ctx, repo, "--no-optional-locks", "show", head+":"+rel)
		if err != nil {
			continue
		}
		findings = append(findings, analyze.LintGoSource(rel, []byte(src))...)
	}
	return findings, nil
}

func useCommittedTree(ctx context.Context, repo, head string) bool {
	if strings.TrimSpace(head) == "" {
		return false
	}
	targetOID, err := gitx.RevParse(ctx, repo, head+"^{commit}")
	if err != nil {
		return false
	}
	headOID, err := gitx.RevParse(ctx, repo, "HEAD^{commit}")
	if err != nil || targetOID != headOID {
		return true
	}
	entries, err := gitx.StatusPorcelain(ctx, repo)
	return err == nil && len(entries) > 0
}

func repoRelPath(repo, file string) string {
	if filepath.IsAbs(file) && repo != "" {
		if rel, err := filepath.Rel(repo, file); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.ToSlash(rel)
		}
	}
	return filepath.ToSlash(file)
}

func isCommentCheckedCode(file string) bool {
	switch strings.ToLower(filepath.Ext(file)) {
	case ".ts", ".tsx", ".js", ".mjs", ".py", ".sh":
		return true
	}
	return false
}

func simplifyCommentFindings(ctx context.Context, repo string, files []string) ([]analyze.Finding, error) {
	rep, err := analyze.CheckComments(ctx, analyze.CommentScanOptions{Root: repo, Paths: files})
	if err != nil {
		return nil, err
	}
	out := make([]analyze.Finding, 0, len(rep.Violations))
	for _, v := range rep.Violations {
		out = append(out, analyze.Finding{
			File: v.File, Line: max(v.StartLine, 1), Rule: "comment_" + string(v.Violation),
			Severity: "LOW", Message: string(v.Violation) + ": " + textx.Truncate(v.Text, 80),
		})
	}
	return out, nil
}

func simplifyGoFindings(ctx context.Context, repo string, goAbs []string) ([]analyze.Finding, error) {
	if len(goAbs) < 4 {
		var findings []analyze.Finding
		for _, abs := range goAbs {
			found, err := analyze.LintGoFileRel(repo, abs)
			if err != nil {
				return findings, err
			}
			findings = append(findings, found...)
		}
		return findings, nil
	}
	parts := make([][]analyze.Finding, len(goAbs))
	indices := make([]int, len(goAbs))
	for i := range goAbs {
		indices[i] = i
	}
	err := parallel.ForEach(ctx, min(len(goAbs), 8), indices, func(_ context.Context, i int) error {
		found, lerr := analyze.LintGoFileRel(repo, goAbs[i])
		parts[i] = found
		return lerr
	})
	var findings []analyze.Finding
	for _, part := range parts {
		findings = append(findings, part...)
	}
	return findings, err
}

const DefaultMaxFindings = 10

func ParseSeverityBar(bar string) (status.Severity, error) {
	if bar == "" {
		return status.SeverityMedium, nil
	}
	switch strings.ToUpper(strings.TrimSpace(bar)) {
	case "CRITICAL":
		return status.SeverityCritical, nil
	case "HIGH", "HIGH+":
		return status.SeverityHigh, nil
	case "MEDIUM", "MEDIUM+":
		return status.SeverityMedium, nil
	case "LOW", "ALL":
		return status.SeverityLow, nil
	default:
		return "", fmt.Errorf("unknown severity bar %q", bar)
	}
}

func NewStreamEmitter(w io.Writer) func(ReviewEvent) {
	var mu sync.Mutex
	enc := json.NewEncoder(w)
	return func(ev ReviewEvent) {
		mu.Lock()
		_ = enc.Encode(ev)
		mu.Unlock()
	}
}

func WriteStreamFinal(w io.Writer, review subagents.Review) {
	verdict := status.ReviewUnjudged
	count := 0
	if n := len(review.Rounds); n > 0 {
		verdict = review.Rounds[n-1].Verdict
		count = len(review.Rounds[n-1].Findings)
	}
	_ = json.NewEncoder(w).Encode(struct {
		Kind     string               `json:"kind"`
		Verdict  status.ReviewVerdict `json:"verdict"`
		Findings int                  `json:"findings"`
		Review   subagents.Review     `json:"review"`
		At       time.Time            `json:"at"`
	}{Kind: "review_complete", Verdict: verdict, Findings: count, Review: review, At: time.Now().UTC()})
}

// Preflight carries pre-resolved diff and static findings from review.scope into review.run.
type Preflight struct {
	Repo           string
	Base           string
	Head           string
	HeadSHA        string
	PatchID        string
	Files          []string
	StaticFindings []subagents.Finding
	Check          *graph.CheckReport
}

func ResolveDefaults(ctx context.Context, repo string, cfg Config) (Config, []string, error) {
	if cfg.Head == "" {
		cfg.Head = "HEAD"
	}
	if cfg.AuthorFamily == "" {
		cfg.AuthorFamily = cmp.Or(os.Getenv("CLAUDE_CODE_AUTHOR_FAMILY"), "claude")
	}
	if cfg.Base == "" {
		base, err := inferReviewBase(ctx, repo, cfg.Head)
		if err != nil {
			return cfg, nil, err
		}
		cfg.Base = base
	}
	diffs, err := Collect(ctx, repo, cfg.Base, cfg.Head)
	if err != nil {
		return cfg, nil, err
	}
	files := make([]string, 0, len(diffs))
	for _, d := range diffs {
		if p := fileKey(d); p != "" {
			files = append(files, p)
		}
	}
	return cfg, files, nil
}

func inferReviewBase(ctx context.Context, repo, head string) (string, error) {
	headSHA, err := gitx.RevParse(ctx, repo, head+"^{commit}")
	if err != nil {
		return "", err
	}
	if mb, err := gitx.MergeBase(ctx, repo, "main", head); err == nil && mb != "" && mb != headSHA {
		return mb, nil
	}
	return head + "~1", nil
}

var securityPathMarkers = []string{
	"auth/", "vault/", "redact/", "proxy/", "ssh/", "remote/", "secret", "token", "crypto",
}

func ResolveReviewerCount(requested int, explicitFamilies, files []string) int {
	if len(explicitFamilies) > 0 {
		return len(explicitFamilies)
	}
	if requested > 0 {
		return requested
	}
	for _, f := range files {
		if contextTouchesSecurityPath(filepath.ToSlash(f)) {
			return 2
		}
	}
	return 1
}

func NormalizeStaticSeverity(sev status.Severity) status.Severity {
	if sev.IsValid() {
		return sev
	}
	return status.SeverityMedium
}

type HoistedPlan struct {
	Plan    route.RoutePlan
	Catalog *models.Catalog
}

// reviewerTimeDefault leaves a reviewer time to confirm and fix; hedgeGrace is as long, so no fix is cut halfway.
const (
	reviewerTimeDefault = 10 * time.Minute
	ReviewerTimeSlow    = 15 * time.Minute
	hedgeGrace          = ReviewerTimeSlow
)

// ReviewerTime returns the wait for the plan's lead agent: opencode, gemini and codex get ReviewerTimeSlow.
func ReviewerTime(plan route.RoutePlan) time.Duration {
	if len(plan.Hops) == 0 {
		return reviewerTimeDefault
	}
	switch plan.Hops[0].Route.Agent {
	case route.AgentOpencode, route.AgentGemini, route.AgentCodex:
		return ReviewerTimeSlow
	}
	return reviewerTimeDefault
}

// SmallShardContextBytes caps the serialized shard context size eligible for medium-effort non-security review.
const SmallShardContextBytes = 32 << 10

// PromptEffort steps simplify shards and small non-security shards down to medium effort; high-risk lenses keep high.
func PromptEffort(p ReviewPrompt) route.Effort {
	if p.Phase == subagents.ReviewFinal {
		return ""
	}
	switch p.Lens {
	case "security", "robustness", "bugs":
		return ""
	case "simplify":
		if len(p.Context) <= DefaultShardBytes {
			return route.EffortMedium
		}
	default:
		if len(p.Context) <= SmallShardContextBytes && !contextTouchesSecurityPath(p.Context) {
			return route.EffortMedium
		}
	}
	return ""
}

func contextTouchesSecurityPath(raw string) bool {
	lower := strings.ToLower(raw)
	for _, marker := range securityPathMarkers {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// WithPlanEffort returns a copy of plan whose hops step down to effort when effort is non-empty.
func WithPlanEffort(plan route.RoutePlan, effort route.Effort) route.RoutePlan {
	if effort == "" || len(plan.Hops) == 0 {
		return plan
	}
	hops := make([]route.Hop, len(plan.Hops))
	for i, h := range plan.Hops {
		h.Route = h.Route.Clone()
		if h.Route.Effort == "" || h.Route.Effort == route.EffortHigh || h.Route.Effort == route.EffortXHigh {
			h.Route.Effort = effort
		}
		hops[i] = h
	}
	plan.Hops = hops
	return plan
}
