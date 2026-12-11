package review

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/tools/gitx"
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
	ordered := slices.Clone(findings)
	slices.SortStableFunc(ordered, func(a, b subagents.Finding) int {
		if c := cmp.Compare(b.Severity.Rank(), a.Severity.Rank()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.File, b.File); c != 0 {
			return c
		}
		return cmp.Compare(a.Line, b.Line)
	})
	capacity := len(ordered)
	if maxFindings > 0 {
		capacity = min(capacity, maxFindings)
	}
	deduped := make([]subagents.Finding, 0, capacity)
	for _, f := range ordered {
		if bar.IsValid() && !f.Severity.AtLeast(bar) {
			continue
		}
		if duplicateFinding(deduped, f) {
			continue
		}
		deduped = append(deduped, f)
		if len(deduped) == maxFindings {
			break
		}
	}
	return deduped
}

func duplicateFinding(kept []subagents.Finding, cand subagents.Finding) bool {
	for _, prev := range kept {
		d := prev.Line - cand.Line
		if prev.File == cand.File && d >= -3 && d <= 3 {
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
	var settled subagents.Finding
	err := withLedgerLock(stateDir, patchID, func() error {
		var updateErr error
		settled, updateErr = settleLocked(stateDir, patchID, findingID, res, cite, reason)
		return updateErr
	})
	return settled, err
}

func settleLocked(stateDir, patchID, findingID string, res status.Resolution, cite, reason string) (subagents.Finding, error) {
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
	for _, round := range slices.Backward(ledger.Rounds) {
		for _, f := range round.Findings {
			if f.Resolution != status.ResolutionOpen {
				continue
			}
			if (string(f.ID) == findingID || string(f.Key) == findingID) && !already[string(f.ID)] && !already[string(f.Key)] {
				return f, true
			}
		}
	}
	return subagents.Finding{}, false
}

// Stamp writes the advisory refs/lanes-review/<patch-id> receipt for an existing SHIP ledger.
func Stamp(ctx context.Context, stateDir, repo, patchID string) (string, error) {
	err := withLedgerLock(stateDir, patchID, func() error { return stampLocked(ctx, stateDir, repo, patchID) })
	if err != nil {
		return "", err
	}
	return gitx.ReviewRef(patchID), nil
}

func stampLocked(ctx context.Context, stateDir, repo, patchID string) error {
	ledger, exists, err := ReadLedger(stateDir, patchID)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("review ledger not found for patch %s", patchID)
	}
	if len(ledger.Rounds) == 0 || ledger.Rounds[len(ledger.Rounds)-1].Verdict != status.ReviewShip {
		return errors.New("stamp requires a SHIP verdict on the latest round")
	}
	payload, err := json.Marshal(ledger.Review)
	if err != nil {
		return err
	}
	return writeReceipt(ctx, repo, patchID, payload)
}
