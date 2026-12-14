package ids

// PlanID is "YYYY-MM-DD-<slug>": the plan file's stem, also stored in its frontmatter.
type PlanID string

// planDateLen is the byte length of the "YYYY-MM-DD" prefix.
const planDateLen = len("2006-01-02")

// Date returns the "YYYY-MM-DD" prefix, or "" when the id is not valid.
func (id PlanID) Date() string {
	if !id.IsValid() {
		return ""
	}
	return string(id[:planDateLen])
}

// Slug returns the part after the date, or "" when the id is not valid.
func (id PlanID) Slug() string {
	if !id.IsValid() {
		return ""
	}
	return string(id[planDateLen+1:])
}

// IsValid reports a date prefix followed by a slug of [a-z0-9][a-z0-9-]*.
func (id PlanID) IsValid() bool {
	if len(id) < planDateLen+2 || id[4] != '-' || id[7] != '-' || id[planDateLen] != '-' {
		return false
	}
	d, slug := text(id[:planDateLen]), text(id[planDateLen+1:])
	return d[:4].isDigits() && d[5:7].isDigits() && d[8:].isDigits() && slug[0] != '-' && slug.isWord(false)
}

// Lane builds the lane name of one of this plan's orders: "<plan slug>-<order key>".
func (id PlanID) Lane(key OrderKey) LaneName {
	return LaneName(id.Slug() + "-" + string(key))
}

// Gate builds the id of one of this plan's decisions: "<PlanID>#<GateKey>".
func (id PlanID) Gate(key GateKey) GateID {
	return GateID(string(id) + "#" + string(key))
}

// RunID is "run-<stamp>-<6hex>": the root of one execution of a plan, a batch, a loop or a review.
type RunID string

// runPrefix starts every run id.
const runPrefix = "run-"

// Stamp returns the start stamp, or "" when the id is not valid.
func (id RunID) Stamp() string {
	if !id.IsValid() {
		return ""
	}
	return string(id[len(runPrefix) : len(runPrefix)+stampLen])
}

// IsValid reports the prefix, a stamp, a dash and six lower-case hex digits.
func (id RunID) IsValid() bool {
	if len(id) != len(runPrefix)+stampLen+7 || id[:len(runPrefix)] != runPrefix {
		return false
	}
	rest := text(id[len(runPrefix):])
	return rest[:stampLen].isStamp() && rest[stampLen] == '-' && rest[stampLen+1:].isHex(6)
}

// Order builds the id of one of this run's orders: "<RunID>/<OrderKey>".
func (id RunID) Order(key OrderKey) OrderID {
	return OrderID(string(id) + "/" + string(key))
}
