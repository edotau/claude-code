package review

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/meter"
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
	Usage     meter.Usage          `json:"usage,omitzero"`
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
        "required": ["severity", "file", "line", "claim", "fixed", "fix"],
        "additionalProperties": false,
        "properties": {
          "severity": {"type": "string", "enum": ["CRITICAL", "HIGH", "MEDIUM", "LOW"]},
          "file": {"type": "string"},
          "line": {"type": "integer", "minimum": 1},
          "claim": {"type": "string"},
          "fixed": {"type": "boolean"},
          "fix": {"type": "string"}
        }
      }
    }
  }
}`)
}

// Triage deduplicates nearby findings on the same file, orders highest severity first, and caps to maxFindings.
func Triage(findings []subagents.Finding, bar status.Severity, maxFindings int) []subagents.Finding {
	ordered := filterFindingsByBar(findings, bar)
	if len(ordered) == 0 {
		return []subagents.Finding{}
	}
	slices.SortStableFunc(ordered, compareFindings)
	capacity := len(ordered)
	if maxFindings > 0 {
		capacity = min(capacity, maxFindings)
	}
	var byFile map[string][]int
	if capacity > 16 {
		byFile = make(map[string][]int, 16)
	}
	deduped := make([]subagents.Finding, 0, capacity)
	for _, f := range ordered {
		if byFile == nil && duplicateFinding(deduped, f) {
			continue
		}
		if byFile != nil {
			if duplicateInPositions(deduped, byFile[f.File], f) {
				continue
			}
			byFile[f.File] = append(byFile[f.File], len(deduped))
		}
		deduped = append(deduped, f)
		if len(deduped) == capacity {
			break
		}
	}
	return deduped
}

func filterFindingsByBar(findings []subagents.Finding, bar status.Severity) []subagents.Finding {
	if !bar.IsValid() {
		return slices.Clone(findings)
	}
	out := make([]subagents.Finding, 0, len(findings))
	for _, f := range findings {
		if f.Severity.AtLeast(bar) {
			out = append(out, f)
		}
	}
	return out
}

func compareFindings(a, b subagents.Finding) int {
	if c := cmp.Compare(b.Severity.Rank(), a.Severity.Rank()); c != 0 {
		return c
	}
	if c := cmp.Compare(a.File, b.File); c != 0 {
		return c
	}
	return cmp.Compare(a.Line, b.Line)
}

func duplicateInPositions(kept []subagents.Finding, positions []int, cand subagents.Finding) bool {
	for _, idx := range positions {
		if nearbyDuplicate(kept[idx], cand) {
			return true
		}
	}
	return false
}

func duplicateFinding(kept []subagents.Finding, cand subagents.Finding) bool {
	for _, prev := range kept {
		if prev.File == cand.File && nearbyDuplicate(prev, cand) {
			return true
		}
	}
	return false
}

func nearbyDuplicate(prev, cand subagents.Finding) bool {
	d := prev.Line - cand.Line
	if d < -3 || d > 3 {
		return false
	}
	return strings.EqualFold(prev.Claim, cand.Claim) || sharedWords(prev.Claim, cand.Claim) >= 3
}

type wordSpan struct {
	hash uint64
	lo   uint16
	hi   uint16
}

// sharedWords counts distinct >=4-byte words shared by a and b after trimming attached punctuation, stopping at 3.
func sharedWords(a, b string) int {
	if len(a) > 65535 {
		return sharedWordsLarge(a, b)
	}
	var seen [32]wordSpan
	nSeen, overflow := collectStackWords(a, &seen)
	if overflow {
		return sharedWordsLarge(a, b)
	}
	if nSeen < 3 {
		return 0
	}
	return matchStackWords(a, b, seen[:nSeen])
}

func collectStackWords(a string, seen *[32]wordSpan) (int, bool) {
	nSeen := 0
	for i := 0; i < len(a); {
		lo, hi, next := nextWordBounds(a, i)
		i = next
		if hi-lo < 4 {
			continue
		}
		h := foldHash(a[lo:hi])
		if containsWordSpan(a, seen[:nSeen], h, a[lo:hi]) >= 0 {
			continue
		}
		if nSeen == len(seen) {
			return 0, true
		}
		seen[nSeen] = wordSpan{hash: h, lo: uint16(lo), hi: uint16(hi)}
		nSeen++
	}
	return nSeen, false
}

func matchStackWords(a, b string, seen []wordSpan) int {
	n := 0
	for i := 0; i < len(b); {
		lo, hi, next := nextWordBounds(b, i)
		i = next
		if hi-lo < 4 {
			continue
		}
		tok := b[lo:hi]
		idx := containsWordSpan(a, seen, foldHash(tok), tok)
		if idx < 0 {
			continue
		}
		n++
		if n >= 3 {
			return n
		}
		last := len(seen) - 1
		seen[idx] = seen[last]
		seen = seen[:last]
	}
	return n
}

func containsWordSpan(src string, spans []wordSpan, h uint64, tok string) int {
	for idx, sp := range spans {
		if sp.hash == h && int(sp.hi-sp.lo) == len(tok) && strings.EqualFold(src[sp.lo:sp.hi], tok) {
			return idx
		}
	}
	return -1
}

func nextWordBounds(s string, pos int) (lo, hi, next int) {
	n := len(s)
	for pos < n && isSpaceByte(s[pos]) {
		pos++
	}
	if pos >= n {
		return n, n, n
	}
	end := pos
	for end < n && !isSpaceByte(s[end]) {
		end++
	}
	lo, hi = pos, end
	for lo < hi && isTrimPunct(s[lo]) {
		lo++
	}
	for hi > lo && isTrimPunct(s[hi-1]) {
		hi--
	}
	return lo, hi, end
}

func isSpaceByte(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
}

func isTrimPunct(c byte) bool {
	switch c {
	case '.', ',', ';', ':', '!', '?', '(', ')', '[', ']', '{', '}', '"', '\'', '`':
		return true
	}
	return false
}

func foldHash(s string) uint64 {
	const offset64, prime64 = 14695981039346656037, 1099511628211
	h := uint64(offset64)
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		h ^= uint64(c)
		h *= prime64
	}
	return h
}

func sharedWordsLarge(a, b string) int {
	set := make(map[string]bool, 16)
	for i := 0; i < len(a); {
		lo, hi, next := nextWordBounds(a, i)
		i = next
		if hi-lo >= 4 {
			set[strings.ToLower(a[lo:hi])] = true
		}
	}
	if len(set) < 3 {
		return 0
	}
	n := 0
	for i := 0; i < len(b); {
		lo, hi, next := nextWordBounds(b, i)
		i = next
		if hi-lo < 4 {
			continue
		}
		w := strings.ToLower(b[lo:hi])
		if set[w] {
			n++
			if n >= 3 {
				return n
			}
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

// citedLine is the text at a file:line citation in repo, or "" when it cannot be read.
func citedLine(repo, cite string) string {
	i := strings.LastIndexByte(cite, ':')
	line, err := strconv.Atoi(cite[i+1:])
	rel, ok := safeRepoRelSlash(repo, cite[:max(i, 0)])
	if err != nil || !ok {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(repo, filepath.FromSlash(rel)))
	if err != nil {
		return ""
	}
	lines := strings.Split(string(raw), "\n")
	if line < 1 || line > len(lines) {
		return ""
	}
	return strings.TrimSpace(lines[line-1])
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
	if res == status.ResolutionContest {
		settled.CiteText = citedLine(ledger.Repo, cite)
	}
	ledger.Settled = append(ledger.Settled, settled)
	refreshSettledVerdict(&ledger)
	ledger.Updated = time.Now().UTC()
	if err := WriteLedger(stateDir, ledger); err != nil {
		return subagents.Finding{}, err
	}
	return settled, nil
}

func refreshSettledVerdict(ledger *Ledger) {
	if len(ledger.Rounds) == 0 {
		return
	}
	last := &ledger.Rounds[len(ledger.Rounds)-1]
	verdict := judgeRound(*last, ledger.Bar, settledIDs(ledger.Settled))
	if roundInterrupted(ledger.Notes, last.N) {
		if verdict == status.ReviewShip {
			last.Verdict = status.ReviewUnjudged
		}
		return
	}
	if verdict == status.ReviewShip && priorOpen(*ledger) {
		verdict = status.ReviewFixRequired
	}
	last.Verdict = verdict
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
