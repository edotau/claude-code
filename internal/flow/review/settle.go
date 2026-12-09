package review

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

var testWork = regexp.MustCompile(`(?i)\b(tests?|testing|coverage|untested|uncovered)\b|_test\.`)

// Settle returns a copy; callers persist it in their ledger, and the original severity is never changed.
func Settle(finding subagents.Finding, resolution status.Resolution, cite, reason string) (subagents.Finding, error) {
	if !finding.Severity.IsValid() || !validLocation(finding.File, finding.Line) {
		return finding, errors.New("settle: invalid finding severity or location")
	}
	if finding.Resolution != status.ResolutionOpen {
		return finding, errors.New("settle: finding is not open; resolve each finding once")
	}
	if err := validResolution(finding, resolution, cite, reason); err != nil {
		return finding, err
	}
	finding.Resolution, finding.Cite, finding.Reason = resolution, cite, strings.TrimSpace(reason)
	return finding, nil
}

func validResolution(finding subagents.Finding, resolution status.Resolution, cite, reason string) error {
	if !resolution.IsValid() || resolution == status.ResolutionOpen {
		return fmt.Errorf("settle: invalid resolution %q", resolution)
	}
	if strings.TrimSpace(reason) == "" {
		return errors.New("settle: resolution requires a reason or evidence")
	}
	if finding.Severity.AtLeast(status.SeverityHigh) &&
		resolution != status.ResolutionFix && resolution != status.ResolutionContest {
		return errors.New("settle: CRITICAL/HIGH require fix or a factual contest")
	}
	if resolution == status.ResolutionContest && !validCitation(cite) {
		return errors.New("settle: contest requires a repository-relative file:line citation")
	}
	return validDebt(finding, resolution, reason)
}

func validDebt(finding subagents.Finding, resolution status.Resolution, reason string) error {
	// R39: test work is not a techdebt filing; ambiguous test-related claims must use another resolution.
	if resolution == status.ResolutionTechdebt && testWork.MatchString(finding.Claim+" "+reason) {
		return errors.New("settle: R39 forbids filing missing tests as techdebt")
	}
	return nil
}
