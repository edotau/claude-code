package subagents

import (
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
)

// Handback is the agent's own report; Verify lists its evidence, not harness Check verdicts.
type Handback struct {
	Status   status.HandbackStatus `json:"status"`
	Summary  string                `json:"summary"`
	Files    []string              `json:"files,omitempty"`
	Verify   []string              `json:"verify,omitempty"`
	Unfixed  []string              `json:"unfixed"` // writers supply an empty list when nothing is unresolved
	DiffStat string                `json:"diff_stat,omitempty"`
	Ref      string                `json:"ref,omitempty"`
}

// Footer renders the text receipt from typed data; it is not an alternate input format.
func (h Handback) Footer() string {
	if len(h.Unfixed) == 0 {
		return "UNFIXED: none"
	}
	return "UNFIXED: " + strings.Join(h.Unfixed, "; ")
}
