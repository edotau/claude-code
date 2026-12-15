package review

import (
	"context"
	"slices"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/gitx"
)

type ScopeOut struct {
	PatchID        string              `json:"patch_id"`
	Base           string              `json:"base"`
	Head           string              `json:"head"`
	Files          []string            `json:"files"`
	Reviewers      []string            `json:"reviewers"`
	StaticFindings []subagents.Finding `json:"static_findings"`
}

type TriageIn struct {
	Repo         string              `json:"repo,omitempty"`
	Head         string              `json:"head,omitempty"`
	Findings     []subagents.Finding `json:"findings"`
	Bar          string              `json:"bar"`
	MaxFindings  int                 `json:"max_findings"`
	CheckOverlap bool                `json:"check_overlap,omitempty"`
	NextFiles    []string            `json:"next_files,omitempty"`
}

type TriageOut struct {
	Verdict          string              `json:"verdict"`
	Findings         []subagents.Finding `json:"findings"`
	OpenCount        int                 `json:"open_count"`
	BlockingCount    int                 `json:"blocking_count"`
	AsyncCount       int                 `json:"async_count"`
	OverlapChecked   bool                `json:"overlap_checked,omitempty"`
	HeldCount        int                 `json:"held_count,omitempty"`
	OverlappingFiles []string            `json:"overlapping_files,omitempty"`
	Unblocked        bool                `json:"unblocked"`
	LoopCompleted    bool                `json:"loop_completed"`
	Stop             string              `json:"stop"`
	Converged        bool                `json:"converged"`
}

type StampIn struct {
	Repo    string `json:"repo"`
	PatchID string `json:"patch_id"`
}

type StampOut struct {
	Ref     string `json:"ref"`
	PatchID string `json:"patch_id"`
	Verdict string `json:"verdict"`
}

type RunOut struct {
	ID               string              `json:"id"`
	PatchID          string              `json:"patch_id"`
	Verdict          string              `json:"verdict"`
	OpenCount        int                 `json:"open_count"`
	FixedCount       int                 `json:"fixed_count"`
	BlockingCount    int                 `json:"blocking_count"`
	AsyncCount       int                 `json:"async_count"`
	OverlapChecked   bool                `json:"overlap_checked,omitempty"`
	HeldCount        int                 `json:"held_count,omitempty"`
	OverlappingFiles []string            `json:"overlapping_files,omitempty"`
	Unblocked        bool                `json:"unblocked"`
	LoopCompleted    bool                `json:"loop_completed"`
	Converged        bool                `json:"converged"`
	TotalTokens      int64               `json:"total_tokens"`
	Usage            meter.Usage         `json:"usage,omitzero"`
	Findings         []subagents.Finding `json:"findings"`
	Review           subagents.Review    `json:"review"`
}

// PreflightCache shares diff and static pre-pass results between review.scope and review.run for the same commit.
type PreflightCache struct {
	mu      sync.RWMutex
	entries map[string]*Preflight
}

func (c *PreflightCache) Get(key string) *Preflight {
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
	cp.Files = slices.Clone(pre.Files)
	cp.StaticFindings = slices.Clone(pre.StaticFindings)
	return &cp
}

func (c *PreflightCache) Put(key string, pre *Preflight) {
	if c == nil || key == "" || pre == nil {
		return
	}
	cp := *pre
	cp.Files = slices.Clone(pre.Files)
	cp.StaticFindings = slices.Clone(pre.StaticFindings)
	c.mu.Lock()
	c.entries[key] = &cp
	c.mu.Unlock()
}

func NewPreflightCache() *PreflightCache {
	return &PreflightCache{entries: map[string]*Preflight{}}
}

func PreflightCacheKey(ctx context.Context, repo, base, head string) (string, string) {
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

func SelectScopeReviewers(explicit []string, author string, want int) []string {
	cands := explicit
	if len(cands) == 0 {
		cands = []string{"gpt", "gemini", "claude"}
	}
	var out []string
	normAuthor := NormalizeFamily(author)
	for _, f := range cands {
		nf := NormalizeFamily(f)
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

func IsOpenFinding(f subagents.Finding) bool {
	return f.Resolution == "" || f.Resolution == status.ResolutionOpen
}

// IsBlockingFinding reports CRITICAL and HIGH bug defects that must be fixed before sequential tasks proceed.
func IsBlockingFinding(f subagents.Finding) bool {
	if !IsOpenFinding(f) {
		return false
	}
	return f.Severity == status.SeverityCritical || f.Severity == status.SeverityHigh
}

// SplitBlockingFindings partitions open findings at or above bar into blocking bugs vs non-blocking async items.
func SplitBlockingFindings(findings []subagents.Finding, bar status.Severity) (blocking, async []subagents.Finding) {
	for _, f := range findings {
		if !IsOpenFinding(f) || (bar.IsValid() && !f.Severity.AtLeast(bar)) {
			continue
		}
		if IsBlockingFinding(f) {
			blocking = append(blocking, f)
		} else {
			async = append(async, f)
		}
	}
	return blocking, async
}

// FilterFindingsForLevel deduplicates, severity-filters, and caps open findings for one review-fix sweep.
func FilterFindingsForLevel(findings []subagents.Finding, bar status.Severity, maxFindings int) []subagents.Finding {
	open := make([]subagents.Finding, 0, len(findings))
	for _, f := range findings {
		if IsOpenFinding(f) {
			open = append(open, f)
		}
	}
	return Triage(open, bar, maxFindings)
}

func VerdictFromFindings(findings []subagents.Finding, bar status.Severity) (string, int) {
	open := 0
	hasCritical := false
	for _, f := range findings {
		if !IsOpenFinding(f) {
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

func FormatEventDelta(ev ReviewEvent) string {
	if ev.Family != "" {
		return ev.Kind + " " + ev.Family + "/" + ev.Lens + " (" + string(ev.Verdict) + ")"
	}
	if ev.Verdict != "" {
		return ev.Kind + " (" + string(ev.Verdict) + ")"
	}
	return ev.Kind
}
