package ids

// PlanID is "YYYY-MM-DD-<slug>": the plan file's stem, also stored in its frontmatter.
type PlanID string

// OwnerTrailer is the git trailer key that names the plan task a commit carries out.
const OwnerTrailer = "Owner"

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

// Task builds the reference of one of this plan's tasks: "<PlanID>/<OrderKey>".
func (id PlanID) Task(key OrderKey) TaskRef {
	return TaskRef(string(id) + "/" + string(key))
}

// Gate builds the id of one of this plan's decisions: "<PlanID>#<GateKey>".
func (id PlanID) Gate(key GateKey) GateID {
	return GateID(string(id) + "#" + string(key))
}

// TaskRef is "<PlanID>/<OrderKey>": one plan task, the same across reruns and agents.
type TaskRef string

// Plan returns the plan part.
func (r TaskRef) Plan() PlanID {
	plan, _, _ := text(r).cutLast("/")
	return PlanID(plan)
}

// Key returns the order key part.
func (r TaskRef) Key() OrderKey {
	_, key, _ := text(r).cutLast("/")
	return OrderKey(key)
}

// IsValid reports a valid plan and a valid key.
func (r TaskRef) IsValid() bool {
	return r.Plan().IsValid() && r.Key().IsValid()
}

// Trailer returns the git trailer line "Owner: <TaskRef>".
func (r TaskRef) Trailer() string {
	return OwnerTrailer + ": " + string(r)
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
