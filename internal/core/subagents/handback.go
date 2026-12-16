package subagents

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
)

// PreviousHandback introduces the earlier step's report in the prompt of the step that continues it.
const PreviousHandback = "Previous step's hand-back (JSON)"

// Handback is the agent's own report; Verify lists its evidence, not Check verdicts; Changes and SubtreeIndex carry on.
type Handback struct {
	Status       status.HandbackStatus `json:"status"`
	Summary      string                `json:"summary"`
	Files        []string              `json:"files,omitempty"`
	Verify       []string              `json:"verify,omitempty"`
	Unfixed      []string              `json:"unfixed"`
	DiffStat     string                `json:"diff_stat,omitempty"`
	Ref          string                `json:"ref,omitempty"`
	Done         bool                  `json:"done,omitempty"`
	NeedsOwns    []string              `json:"needs_owns,omitempty"`
	Changes      []Change              `json:"changes,omitempty"`
	SubtreeIndex []SubtreeEntry        `json:"subtree_index,omitempty"`
}

// Change is one edit the agent made and the assumption that makes it safe.
type Change struct {
	File       string `json:"file"`
	Line       int    `json:"line,omitempty"`
	What       string `json:"what"`
	Assumption string `json:"assumption,omitempty"`
}

// SubtreeEntry is what the agent verified about one directory or file it read or owned, cited as [file:symbol].
type SubtreeEntry struct {
	Path        string   `json:"path"`
	Summary     string   `json:"summary"`
	Interface   []string `json:"interface,omitempty"`
	Invariants  []string `json:"invariants,omitempty"`
	KeyFiles    []string `json:"key_files,omitempty"`
	SideEffects []string `json:"side_effects,omitempty"`
}

// Footer renders the text receipt from typed data; it is not an alternate input format.
func (h Handback) Footer() string {
	if len(h.Unfixed) == 0 {
		return "UNFIXED: none"
	}
	return "UNFIXED: " + strings.Join(h.Unfixed, "; ")
}
