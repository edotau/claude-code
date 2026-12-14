package status

// Verdict is the result of one harness check; a check that did not run is never a pass.
type Verdict string

// Verdicts.
const (
	VerdictPass   Verdict = "pass"
	VerdictFail   Verdict = "fail"
	VerdictNotRun Verdict = "not_run"
)

// IsValid reports one of the three values.
func (v Verdict) IsValid() bool { return v == VerdictPass || v == VerdictFail || v == VerdictNotRun }

// HandbackStatus is the agent's own report of how its task ended.
type HandbackStatus string

// Hand-back statuses.
const (
	HandbackDone         HandbackStatus = "DONE"
	HandbackWithConcerns HandbackStatus = "DONE_WITH_CONCERNS"
	HandbackNeedsContext HandbackStatus = "NEEDS_CONTEXT"
	HandbackBlocked      HandbackStatus = "BLOCKED"
)

// IsValid reports one of the four values.
func (s HandbackStatus) IsValid() bool {
	switch s {
	case HandbackDone, HandbackWithConcerns, HandbackNeedsContext, HandbackBlocked:
		return true
	}
	return false
}

// Done reports a hand-back that says the work is complete, with or without concerns.
func (s HandbackStatus) Done() bool { return s == HandbackDone || s == HandbackWithConcerns }

// ReviewerStatus says whether one reviewer produced a judgment in one round.
type ReviewerStatus string

// Reviewer statuses.
const (
	ReviewerJudged ReviewerStatus = "judged"
	ReviewerNotRun ReviewerStatus = "not_run" // failed or unparsable after one retry; never zero findings
	ReviewerHedged ReviewerStatus = "hedged"  // canceled after a grace period because another reviewer judged its shard
)

// IsValid reports one of the three values.
func (s ReviewerStatus) IsValid() bool {
	return s == ReviewerJudged || s == ReviewerNotRun || s == ReviewerHedged
}

// ReviewVerdict is the result of one review round, also stored on a lane's review ref.
type ReviewVerdict string

// Review verdicts.
const (
	ReviewShip        ReviewVerdict = "SHIP"
	ReviewFixRequired ReviewVerdict = "FIX REQUIRED"
	ReviewBlock       ReviewVerdict = "BLOCK"
	ReviewUnjudged    ReviewVerdict = "unjudged" // no reviewer judged; never read as SHIP
)

// IsValid reports one of the four values.
func (v ReviewVerdict) IsValid() bool {
	switch v {
	case ReviewShip, ReviewFixRequired, ReviewBlock, ReviewUnjudged:
		return true
	}
	return false
}

// Resolution says how a finding was settled.
type Resolution string

// Resolutions.
const (
	ResolutionOpen     Resolution = "open"
	ResolutionFix      Resolution = "fix"
	ResolutionContest  Resolution = "contest" // needs a file:line cite
	ResolutionEscalate Resolution = "escalate"
	ResolutionTechdebt Resolution = "techdebt"
	ResolutionDropped  Resolution = "dropped"
)

// IsValid reports one of the six values.
func (r Resolution) IsValid() bool {
	switch r {
	case ResolutionOpen, ResolutionFix, ResolutionContest, ResolutionEscalate, ResolutionTechdebt, ResolutionDropped:
		return true
	}
	return false
}

// Severity ranks a finding and names the fix bar.
type Severity string

// Severities, lowest first.
const (
	SeverityLow      Severity = "LOW"      // style, naming, comments
	SeverityMedium   Severity = "MEDIUM"   // wrong only on an edge case, or a quality-cap breach
	SeverityHigh     Severity = "HIGH"     // wrong behaviour on a normal path
	SeverityCritical Severity = "CRITICAL" // data loss, security hole, crash or corruption on a normal path
)

// Rank returns 1 for LOW up to 4 for CRITICAL, and 0 for an unknown value.
func (s Severity) Rank() int {
	switch s {
	case SeverityLow:
		return 1
	case SeverityMedium:
		return 2
	case SeverityHigh:
		return 3
	case SeverityCritical:
		return 4
	}
	return 0
}

// IsValid reports one of the four values.
func (s Severity) IsValid() bool { return s.Rank() > 0 }

// AtLeast reports that s is a known severity at or above bar.
func (s Severity) AtLeast(bar Severity) bool {
	rank := s.Rank()
	return rank > 0 && rank >= bar.Rank()
}
