//go:build !autofill

package plans

import (
	"path/filepath"
	"strings"
)

// AutofillInput is a ready read plus the session; the default build only lists ready tasks (autofill.go needs -tags).
type AutofillInput struct {
	ReadyInput
	Session string
}

// AutofillResult mirrors the tagged build's result; Held names each ready task, Lines are its notices.
type AutofillResult struct {
	Sent, Held, Lines []string
}

// Autofill sends nothing in the default build: with a free slot, each ready task becomes a held notice for main.
func Autofill(in AutofillInput) AutofillResult {
	if in.Slots <= 0 { // as the tagged build: no free slot, no notice
		return AutofillResult{}
	}
	rep, err := Ready(in.ReadyInput)
	if err != nil {
		return AutofillResult{Lines: []string{"plans: ready tasks unread: " + err.Error()}}
	}
	var res AutofillResult
	for _, r := range rep.Ready {
		key := strings.TrimSuffix(filepath.Base(r.Plan), ".md") + " " + r.ID
		res.Held = append(res.Held, key)
		res.Lines = append(res.Lines, "plans: autofill held "+key+": ready; autofill is not in this build, dispatch it")
	}
	return res
}
