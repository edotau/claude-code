package subagents

import (
	"time"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

// Review stores the detail ledger of a review stage, including its settled findings.
type Review struct {
	Schema       int             `json:"schema"`
	ID           ids.RunID       `json:"id"`
	Trace        Trace           `json:"trace"`
	Head         string          `json:"head"`
	Base         string          `json:"base"`
	Repo         string          `json:"repo"`
	Tree         string          `json:"tree,omitempty"`
	Reviewed     string          `json:"reviewed,omitempty"`
	ReviewedTree string          `json:"reviewed_tree,omitempty"`
	LaneBase     bool            `json:"lane_base,omitempty"`
	Dirty        []string        `json:"dirty,omitempty"`
	Bar          status.Severity `json:"bar"`
	Cap          int             `json:"cap"`
	Rounds       []ReviewRound   `json:"rounds"`
	Settled      []Finding       `json:"settled,omitempty"`
	Usage        meter.Usage     `json:"usage,omitzero"`
	Updated      time.Time       `json:"updated"`
}

// ReviewPhase labels a round's purpose rather than its verdict.
type ReviewPhase string

// Review phases; the flow runner defaults an omitted phase to other.
const (
	ReviewOther ReviewPhase = "other"
	ReviewSelf  ReviewPhase = "self"
	ReviewFinal ReviewPhase = "final"
)

// IsValid reports a concrete review phase.
func (p ReviewPhase) IsValid() bool {
	return p == ReviewOther || p == ReviewSelf || p == ReviewFinal
}

// ReviewRound persists its verdict; all-not_run reviewers must remain unjudged, never SHIP.
type ReviewRound struct {
	Coverage        []ShardCoverage      `json:"coverage,omitempty"`
	Advisories      []string             `json:"advisories,omitempty"`
	N               int                  `json:"n"`
	Phase           ReviewPhase          `json:"phase,omitempty"`
	Reviewers       []ReviewerRun        `json:"reviewers"`
	Findings        []Finding            `json:"findings"`
	Suppressed      []SuppressedFinding  `json:"suppressed,omitempty"`
	Verdict         status.ReviewVerdict `json:"verdict"` // SHIP needs a judgment and no open finding at or above Bar
	ReviewedSHA     string               `json:"reviewed_sha,omitempty"`
	ReviewedPatchID string               `json:"reviewed_patch_id,omitempty"`
	Usage           meter.Usage          `json:"usage,omitzero"`
	StartedAt       time.Time            `json:"started_at,omitzero"` // reviewers dispatched
	EndedAt         time.Time            `json:"ended_at,omitzero"`   // round written to the ledger; a later settle moves Updated, not this
}

type ShardCoverage struct {
	Quorum    bool     `json:"quorum,omitempty"`
	Shard     string   `json:"shard"`
	Scheduled int      `json:"scheduled"`
	Required  int      `json:"required"`
	Families  []string `json:"families"`
	Lenses    []string `json:"lenses"`
	Hedged    int      `json:"hedged"`
	Failed    int      `json:"failed"`
}

// ReviewerRun records whether a reviewer actually judged; failed or unparsable output is not_run.
type ReviewerRun struct {
	Step       ids.StepKey           `json:"step"`
	Dispatch   ids.DispatchID        `json:"dispatch,omitempty"`
	Route      route.Resolved        `json:"route"`
	Status     status.ReviewerStatus `json:"status"`
	Shard      string                `json:"shard,omitempty"`
	DurationMS float64               `json:"duration_ms,omitempty"`
	Retried    bool                  `json:"retried,omitempty"`
	SameFamily bool                  `json:"same_family,omitempty"`
	Partial    bool                  `json:"partial,omitempty"`
	Usage      meter.Usage           `json:"usage,omitzero"`
}

// Finding retains both its globally qualified ID and its human-facing Key.
type Finding struct {
	ID         ids.FindingID     `json:"id"`
	Key        ids.FindingKey    `json:"key"`
	Severity   status.Severity   `json:"severity"` // the original severity; resolution never changes it
	File       string            `json:"file"`
	Line       int               `json:"line"`
	Claim      string            `json:"claim"`
	Resolution status.Resolution `json:"resolution"`
	Cite       string            `json:"cite,omitempty"`
	CiteText   string            `json:"cite_text,omitempty"`
	Reason     string            `json:"reason,omitempty"`
	FixSpan    *graph.Span       `json:"fix_span,omitempty"`
	Reopened   bool              `json:"reopened,omitempty"`
}

// SuppressedFinding links a repeated report to the finding already settled in the ledger.
type SuppressedFinding struct {
	Finding Finding       `json:"finding"`
	Settled ids.FindingID `json:"settled"`
	Reason  string        `json:"reason"`
}
