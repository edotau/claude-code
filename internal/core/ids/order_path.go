package ids

import (
	"strconv"
	"strings"
)

// OrderKey is "<phase>.<n>[a-z]", "R<n>" or a slug; unique in a plan, never reused, never renumbered.
type OrderKey string

// IsValid reports one of the three forms.
func (k OrderKey) IsValid() bool {
	t := text(k)
	if t == "" {
		return false
	}
	if t[0] == 'R' {
		return t[1:].isDigits()
	}
	if t[0] >= '0' && t[0] <= '9' {
		return k.isNumbered()
	}
	return t.isSlug()
}

// isNumbered reports "<digits>.<digits>" with an optional single lower-case letter suffix.
func (k OrderKey) isNumbered() bool {
	phase, n, ok := strings.Cut(string(k), ".")
	if !ok || n == "" {
		return false
	}
	if last := n[len(n)-1]; last >= 'a' && last <= 'z' {
		n = n[:len(n)-1]
	}
	return text(phase).isDigits() && text(n).isDigits()
}

// OrderID is "<RunID>/<OrderKey>".
type OrderID string

// Run returns the run part.
func (id OrderID) Run() RunID {
	run, _, _ := strings.Cut(string(id), "/")
	return RunID(run)
}

// Key returns the order key part.
func (id OrderID) Key() OrderKey {
	_, key, _ := strings.Cut(string(id), "/")
	return OrderKey(key)
}

// IsValid reports a valid run and a valid key.
func (id OrderID) IsValid() bool {
	run, key, ok := strings.Cut(string(id), "/")
	return ok && RunID(run).IsValid() && OrderKey(key).IsValid()
}

// Stage builds the id of one of this order's stages: "<OrderID>/<StageKey>".
func (id OrderID) Stage(key StageKey) StageID {
	return StageID(string(id) + "/" + string(key))
}

// StageKey is a slug, unique in an order.
type StageKey string

// IsValid reports [a-z][a-z0-9-]*.
func (k StageKey) IsValid() bool { return text(k).isSlug() }

// StageID is "<OrderID>/<StageKey>".
type StageID string

// Order returns the order part.
func (id StageID) Order() OrderID {
	order, _, _ := text(id).cutLast("/")
	return OrderID(order)
}

// Key returns the stage key part.
func (id StageID) Key() StageKey {
	_, key, _ := text(id).cutLast("/")
	return StageKey(key)
}

// IsValid reports a valid order and a valid key.
func (id StageID) IsValid() bool {
	order, key, ok := text(id).cutLast("/")
	return ok && OrderID(order).IsValid() && StageKey(key).IsValid()
}

// Step builds the id of one step attempt round: "<StageID>/<round>.<StepKey>"; round is 1-based.
func (id StageID) Step(round int, key StepKey) StepID {
	return StepID(string(id) + "/" + strconv.Itoa(round) + "." + string(key))
}

// StepKey is a slug: a fan-out member's key, or StepMain for a single-step stage.
type StepKey string

// StepMain is the key of the only step of a stage that does not fan out.
const StepMain StepKey = "main"

// IsValid reports [a-z][a-z0-9-]*.
func (k StepKey) IsValid() bool { return text(k).isSlug() }

// StepID is "<StageID>/<round>.<StepKey>".
type StepID string

// Stage returns the stage part.
func (id StepID) Stage() StageID {
	stage, _, _ := text(id).cutLast("/")
	return StageID(stage)
}

// Round returns the 1-based round, or 0 when the id has none.
func (id StepID) Round() int {
	_, last, _ := text(id).cutLast("/")
	round, _, _ := strings.Cut(string(last), ".")
	return text(round).count()
}

// Key returns the step key part.
func (id StepID) Key() StepKey {
	_, last, _ := text(id).cutLast("/")
	_, key, _ := strings.Cut(string(last), ".")
	return StepKey(key)
}

// IsValid reports a valid stage, a round of at least 1 and a valid key.
func (id StepID) IsValid() bool {
	stage, last, ok := text(id).cutLast("/")
	if !ok {
		return false
	}
	round, key, dot := strings.Cut(string(last), ".")
	return dot && text(round).count() > 0 && StepKey(key).IsValid() && StageID(stage).IsValid()
}
