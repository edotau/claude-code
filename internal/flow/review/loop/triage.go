package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/lane/refs"
)

// ReviewEvent reports live progress while a review pass runs.
type ReviewEvent struct {
	Kind      string               `json:"kind"`
	Stage     string               `json:"stage,omitempty"`
	Family    string               `json:"family,omitempty"`
	Lens      string               `json:"lens,omitempty"`
	Shard     string               `json:"shard,omitempty"`
	Verdict   status.ReviewVerdict `json:"verdict,omitempty"`
	Findings  int                  `json:"findings,omitempty"`
	ElapsedMS float64              `json:"elapsed_ms,omitempty"`
	Error     string               `json:"error,omitempty"`
	At        time.Time            `json:"at"`
}

// ReviewOutputSchema returns the strict JSON Schema reviewers must satisfy.
func ReviewOutputSchema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "required": ["findings", "verdict"],
  "additionalProperties": false,
  "properties": {
    "verdict": {"type": "string", "enum": ["SHIP", "NEEDS_FIX"]},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["severity", "file", "line", "claim"],
        "additionalProperties": false,
        "properties": {
          "severity": {"type": "string", "enum": ["CRITICAL", "HIGH", "MEDIUM", "LOW"]},
          "file": {"type": "string"},
          "line": {"type": "integer", "minimum": 1},
          "claim": {"type": "string"}
        }
      }
    }
  }
}`)
}

// Triage deduplicates nearby findings on the same file, orders highest severity first, and caps to maxFindings.
func Triage(findings []subagents.Finding, bar status.Severity, maxFindings int) []subagents.Finding {
	if len(findings) == 0 {
		return []subagents.Finding{}
	}
	ordered := append([]subagents.Finding(nil), findings...)
	sort.SliceStable(ordered, func(i, j int) bool {
		ri, rj := severityRank(ordered[i].Severity), severityRank(ordered[j].Severity)
		if ri != rj {
			return ri > rj
		}
		if ordered[i].File != ordered[j].File {
			return ordered[i].File < ordered[j].File
		}
		return ordered[i].Line < ordered[j].Line
	})
	deduped := make([]subagents.Finding, 0, len(ordered))
	for _, f := range ordered {
		if bar.IsValid() && !f.Severity.AtLeast(bar) {
			continue
		}
		if duplicateFinding(deduped, f) {
			continue
		}
		deduped = append(deduped, f)
	}
	if maxFindings > 0 && len(deduped) > maxFindings {
		deduped = deduped[:maxFindings]
	}
	return deduped
}

func severityRank(s status.Severity) int {
	switch s {
	case status.SeverityCritical:
		return 4
	case status.SeverityHigh:
		return 3
	case status.SeverityMedium:
		return 2
	case status.SeverityLow:
		return 1
	default:
		return 0
	}
}

func duplicateFinding(kept []subagents.Finding, cand subagents.Finding) bool {
	for _, prev := range kept {
		if prev.File == cand.File && math.Abs(float64(prev.Line-cand.Line)) <= 3 {
			if strings.EqualFold(prev.Claim, cand.Claim) || sharedWords(prev.Claim, cand.Claim) >= 3 {
				return true
			}
		}
	}
	return false
}

func sharedWords(a, b string) int {
	set := map[string]bool{}
	for w := range strings.FieldsSeq(strings.ToLower(a)) {
		if len(w) >= 4 {
			set[w] = true
		}
	}
	n := 0
	for w := range strings.FieldsSeq(strings.ToLower(b)) {
		if set[w] {
			n++
			delete(set, w)
		}
	}
	return n
}

// SettleInLedger settles one open finding inside the patch's persisted ledger and writes it back atomically.
func SettleInLedger(
	stateDir, patchID, findingID string, res status.Resolution, cite, reason string,
) (subagents.Finding, error) {
	ledger, exists, err := ReadLedger(stateDir, patchID)
	if err != nil {
		return subagents.Finding{}, err
	}
	if !exists {
		return subagents.Finding{}, fmt.Errorf("review ledger not found for patch %s", patchID)
	}
	target, found := findOpenFinding(ledger, findingID)
	if !found {
		return subagents.Finding{}, fmt.Errorf("open finding %q not found in patch %s", findingID, patchID)
	}
	settled, err := Settle(target, res, cite, reason)
	if err != nil {
		return subagents.Finding{}, err
	}
	ledger.Settled = append(ledger.Settled, settled)
	ledger.Updated = time.Now().UTC()
	if err := WriteLedger(stateDir, ledger); err != nil {
		return subagents.Finding{}, err
	}
	return settled, nil
}

func findOpenFinding(ledger Ledger, findingID string) (subagents.Finding, bool) {
	already := map[string]bool{}
	for _, f := range ledger.Settled {
		already[string(f.ID)] = true
		already[string(f.Key)] = true
	}
	for i := len(ledger.Rounds) - 1; i >= 0; i-- {
		for _, f := range ledger.Rounds[i].Findings {
			if (string(f.ID) == findingID || string(f.Key) == findingID) && !already[string(f.ID)] {
				return f, true
			}
		}
	}
	return subagents.Finding{}, false
}

// Stamp writes the advisory refs/lanes-review/<patch-id> receipt for an existing SHIP ledger.
func Stamp(ctx context.Context, stateDir, repo, patchID string) (string, error) {
	ledger, exists, err := ReadLedger(stateDir, patchID)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("review ledger not found for patch %s", patchID)
	}
	if len(ledger.Rounds) == 0 || ledger.Rounds[len(ledger.Rounds)-1].Verdict != status.ReviewShip {
		return "", errors.New("stamp requires a SHIP verdict on the latest round")
	}
	payload, err := json.Marshal(ledger.Review)
	if err != nil {
		return "", err
	}
	if err := writeReceipt(ctx, repo, patchID, payload); err != nil {
		return "", err
	}
	return refs.ReviewRef(patchID), nil
}
