package review

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	fmt.Fprintln(w, textx.Truncate(head, 80))
	for _, round := range review.Rounds {
		fmt.Fprintf(w, "round %d: %s  reviewers: %d  findings: %d\n",
			round.N, round.Verdict, len(round.Reviewers), len(round.Findings))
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
			fmt.Fprintln(w, textx.Truncate(line, 80))
		}
		for _, f := range round.Findings {
			line := fmt.Sprintf("  %-8s %s:%d  %s", f.Severity, f.File, f.Line, f.Claim)
			fmt.Fprintln(w, textx.Truncate(line, 80))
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

// ChangedSinceBase lists tracked files that differ between the merge base and the working tree.
func ChangedSinceBase(ctx context.Context, repo, base string) ([]string, error) {
	mb, err := gitx.MergeBase(ctx, repo, base, "HEAD")
	if err != nil {
		return nil, err
	}
	return proc.GitNUL(ctx, repo, "--no-optional-locks", "diff", "--name-only", "-z",
		"--no-ext-diff", "--no-textconv", mb, "--")
}

// SimplifyFindings runs the codegraph Go quality caps per Go file and the Markdown checks over the .md files.
func SimplifyFindings(ctx context.Context, repo string, files []string) ([]analyze.Finding, error) {
	var goAbs, markdown []string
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
		}
	}
	findings, err := simplifyGoFindings(ctx, repo, goAbs)
	if err != nil || len(markdown) == 0 {
		return findings, err
	}
	md, err := analyze.CheckMarkdown(ctx, repo, markdown, "")
	return append(findings, md...), err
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

func ParseSeverityBar(bar, level string) (status.Severity, error) {
	raw := cmp.Or(level, bar)
	if raw == "" {
		return status.SeverityMedium, nil
	}
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "CRITICAL":
		return status.SeverityCritical, nil
	case "HIGH", "HIGH+":
		return status.SeverityHigh, nil
	case "MEDIUM", "MEDIUM+":
		return status.SeverityMedium, nil
	case "LOW", "ALL":
		return status.SeverityLow, nil
	default:
		return "", fmt.Errorf("unknown severity level %q", raw)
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
		if p := cmp.Or(d.NewPath, d.OldPath); p != "" {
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
		lower := strings.ToLower(filepath.ToSlash(f))
		for _, marker := range securityPathMarkers {
			if strings.Contains(lower, marker) {
				return 2
			}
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

// Reviewer time by lead agent: opencode was cut at 3 min in 51 of 137 runs (D2), gemini in 5 of 9 large shards.
// codex was cut in 3 of 50 (first text at 108 s on a large shard); a cut reviewer is not asked again, so it waits.
const (
	reviewerTimeDefault = 3 * time.Minute
	ReviewerTimeSlow    = 5 * time.Minute
	// hedgeGrace: gpt judged in 16 s at the median and gemini failed 43 of 59 calls at 334 s, so a round stops waiting.
	hedgeGrace = time.Minute
)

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
