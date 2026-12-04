package ids

// GateKey is "D<n>": one decision in a plan.
type GateKey string

// IsValid reports "D" followed by digits.
func (k GateKey) IsValid() bool {
	return len(k) > 1 && k[0] == 'D' && text(k[1:]).isDigits()
}

// GateID is "<PlanID>#<GateKey>".
type GateID string

// Plan returns the plan part.
func (id GateID) Plan() PlanID {
	plan, _, _ := text(id).cutLast("#")
	return PlanID(plan)
}

// Key returns the gate key part.
func (id GateID) Key() GateKey {
	_, key, _ := text(id).cutLast("#")
	return GateKey(key)
}

// IsValid reports a valid plan and a valid key.
func (id GateID) IsValid() bool {
	return id.Plan().IsValid() && id.Key().IsValid()
}

// FindingKey is "<StepKey>-<round>-<n>": the n-th finding one reviewer raised in one round.
type FindingKey string

// Step returns the reviewer's step key.
func (k FindingKey) Step() StepKey {
	head, _, _ := text(k).cutLast("-")
	step, _, _ := head.cutLast("-")
	return StepKey(step)
}

// Round returns the 1-based round, or 0 when the key has none.
func (k FindingKey) Round() int {
	head, _, _ := text(k).cutLast("-")
	_, round, _ := head.cutLast("-")
	return round.count()
}

// N returns the 1-based finding number, or 0 when the key has none.
func (k FindingKey) N() int {
	_, n, _ := text(k).cutLast("-")
	return n.count()
}

// IsValid reports a valid step key and both counters at least 1.
func (k FindingKey) IsValid() bool {
	return k.Step().IsValid() && k.Round() > 0 && k.N() > 0
}

// FindingID is "<StageID>#<FindingKey>".
type FindingID string

// Stage returns the review stage part.
func (id FindingID) Stage() StageID {
	stage, _, _ := text(id).cutLast("#")
	return StageID(stage)
}

// Key returns the finding key part.
func (id FindingID) Key() FindingKey {
	_, key, _ := text(id).cutLast("#")
	return FindingKey(key)
}

// IsValid reports a valid stage and a valid key.
func (id FindingID) IsValid() bool {
	return id.Stage().IsValid() && id.Key().IsValid()
}
