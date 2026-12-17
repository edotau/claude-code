// Package docsweep orchestrates graph-scoped docstring cleanup, stale filtering, [TAG] reports, and lane verification.
package docsweep

import (
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/workflow"
)

// DocCandidate holds one removed or relocated comment evaluated by a sweep worker.
type DocCandidate struct {
	Symbol      string `json:"symbol"`
	File        string `json:"file"`
	Line        int    `json:"line"`
	Tag         string `json:"tag"`
	Claim       string `json:"claim"`
	Disposition string `json:"disposition"`
	Evidence    string `json:"evidence"`
}

// ScopeIn configures graph expansion, comment scanning, and optional lane provisioning.
type ScopeIn struct {
	Root         string              `json:"root"`
	Subtree      workflow.StringList `json:"subtree"`
	Targets      workflow.StringList `json:"targets,omitempty"`
	Diff         string              `json:"diff"`
	Depth        *int                `json:"depth"`
	MaxLanes     int                 `json:"max_lanes"`
	Slug         string              `json:"slug"`
	TargetBranch string              `json:"target_branch"`
	DryRun       bool                `json:"dry_run"`
}

// ScopeOut summarizes expanded files, dirty comment targets, the collector lane, and its fan-out slices.
type ScopeOut struct {
	Root            string           `json:"root"`
	Slug            string           `json:"slug"`
	TargetBranch    string           `json:"target_branch"`
	CollectorLane   string           `json:"collector_lane"`
	CollectorDir    string           `json:"collector_dir"`
	CollectorBranch string           `json:"collector_branch"`
	SubtreeRoots    []string         `json:"subtree_roots"`
	TouchedFiles    []string         `json:"touched_files"`
	DirtyFiles      []string         `json:"dirty_files"`
	CleanSkipped    int              `json:"clean_skipped"`
	ViolationCount  int              `json:"violation_count"`
	LaneCount       int              `json:"lane_count"`
	EarlyDone       bool             `json:"early_done"`
	Slices          []workflow.Slice `json:"slices"`
}

// CommitIn names the collector checkout the workers edited and the files a round may commit.
type CommitIn struct {
	CollectorDir string   `json:"collector_dir"`
	Slug         string   `json:"slug"`
	DirtyFiles   []string `json:"dirty_files"`
	WorkerItems  []any    `json:"worker_items"`
	Iteration    int      `json:"iteration"`
	EarlyDone    bool     `json:"early_done"`
}

// CommitOut reports the one commit a round makes of every worker's edits on the collector lane.
type CommitOut struct {
	Files     int    `json:"files"`
	CommitOID string `json:"commit_oid"`
	Passed    bool   `json:"passed"`
	Summary   string `json:"summary"`
}

// ReportIn carries worker doc candidates and subtree_index entries for stale filtering and tagged report writing.
type ReportIn struct {
	Root         string                   `json:"root"`
	WorktreeDir  string                   `json:"worktree_dir"`
	BankDir      string                   `json:"bank_dir"`
	DBPath       string                   `json:"db_path"`
	Slug         string                   `json:"slug"`
	CustomTag    string                   `json:"tag"`
	DryRun       bool                     `json:"dry_run"`
	EarlyDone    bool                     `json:"early_done"`
	WorkerItems  []any                    `json:"worker_items"`
	Candidates   []DocCandidate           `json:"candidates"`
	SubtreeIndex []subagents.SubtreeEntry `json:"subtree_index,omitempty"`
}

// ReportOut summarizes filtered, deduplicated, and indexed [TAG] memory report entries.
type ReportOut struct {
	ReportPath      string   `json:"report_path"`
	SubtreeEntries  int      `json:"subtree_entries"`
	TotalCandidates int      `json:"total_candidates"`
	RetainedCount   int      `json:"retained_count"`
	DroppedStale    int      `json:"dropped_stale"`
	DroppedTrivial  int      `json:"dropped_trivial"`
	Deduplicated    int      `json:"deduplicated"`
	TagsUsed        []string `json:"tags_used"`
	Indexed         bool     `json:"indexed"`
}

// FinishIn configures post-sweep compliance verification, regression testing, and optional landing.
type FinishIn struct {
	Root          string   `json:"root"`
	CollectorLane string   `json:"collector_lane"`
	CollectorDir  string   `json:"collector_dir"`
	TargetBranch  string   `json:"target_branch"`
	DirtyFiles    []string `json:"dirty_files"`
	EarlyDone     bool     `json:"early_done"`
	Land          bool     `json:"land"`
	Iteration     int      `json:"iteration"`
}

// FinishOut reports comment compliance, code verification, and optional merge-train landing status.
type FinishOut struct {
	Passed              bool   `json:"passed"`
	RemainingViolations int    `json:"remaining_violations"`
	VerifyOK            bool   `json:"verify_ok"`
	Landed              bool   `json:"landed"`
	ReceiptRef          string `json:"receipt_ref"`
	Summary             string `json:"summary"`
}
