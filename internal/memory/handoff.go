package memory

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
)

// Handoff is the typed session state a resuming session reads; MergeHandoff folds a new report into it.
type Handoff struct {
	Session     string        `json:"session" jsonschema:"description=session id"`
	Task        string        `json:"task" jsonschema:"description=what the session is doing; kept once set"`
	Scope       HandoffScope  `json:"scope" jsonschema:"description=files and actions the work may touch"`
	Files       []HandoffFile `json:"files" jsonschema:"description=files read or changed, with the revision seen"`
	Discoveries []string      `json:"discoveries" jsonschema:"description=facts learned; append only"`
	WorkDone    []HandoffWork `json:"work_done" jsonschema:"description=finished steps; append only"`
	Status      HandoffStatus `json:"status" jsonschema:"description=where the work stands now"`
	Next        []HandoffStep `json:"next" jsonschema:"description=remaining steps in order"`
}

// HandoffScope bounds the work: what it owns, what it must not touch, what the owner authorized.
type HandoffScope struct {
	Owns       []string `json:"owns" jsonschema:"description=paths this work edits"`
	Excludes   []string `json:"excludes" jsonschema:"description=paths this work must not touch"`
	Authorized []string `json:"authorized" jsonschema:"description=actions the owner approved"`
}

// HandoffFile is one file the session touched; Path+Symbol is its merge key.
type HandoffFile struct {
	Path   string `json:"path" jsonschema:"description=repo-relative file path"`
	Symbol string `json:"symbol" jsonschema:"description=function or type, empty for the whole file"`
	Rev    string `json:"rev" jsonschema:"description=commit or hash the file was read at"`
}

// HandoffWork is one finished step; Corrects names an earlier row this one supersedes.
type HandoffWork struct {
	What     string `json:"what" jsonschema:"description=what was done"`
	Commit   string `json:"commit" jsonschema:"description=commit hash, empty when uncommitted"`
	At       string `json:"at" jsonschema:"description=ISO 8601 time"`
	Corrects string `json:"corrects" jsonschema:"description=the earlier row this one corrects, empty when none"`
}

// HandoffStatus is the latest checked state of the work.
type HandoffStatus struct {
	Rev       string         `json:"rev" jsonschema:"description=revision the status was taken at"`
	At        string         `json:"at" jsonschema:"description=ISO 8601 time"`
	Checks    []HandoffCheck `json:"checks" jsonschema:"description=checks run and their results"`
	Blockers  []string       `json:"blockers" jsonschema:"description=what stops progress; empty when none"`
	NextOwner string         `json:"next_owner" jsonschema:"description=who continues"`
}

// HandoffCheck is one command run against Scope and what it returned.
type HandoffCheck struct {
	Command string `json:"command" jsonschema:"description=command run"`
	Scope   string `json:"scope" jsonschema:"description=packages or files it covered"`
	Result  string `json:"result" jsonschema:"description=pass, fail or the output tail"`
}

// HandoffStep is one remaining step and what it waits on.
type HandoffStep struct {
	Step  string `json:"step" jsonschema:"description=what to do"`
	Needs string `json:"needs" jsonschema:"description=what must exist first, empty when none"`
}

// HandoffSchema is the JSON schema of Handoff, built by the generator behind wire.HandbackSchema.
func HandoffSchema() string { return wire.SchemaFor[Handoff]() }

// MergeHandoff folds next into old without mutating either: work rows only grow, status and next are replaced.
func MergeHandoff(old, next Handoff) Handoff {
	out := Handoff{Session: old.Session, Task: old.Task}
	if next.Session != "" {
		out.Session = next.Session
	}
	if out.Task == "" {
		out.Task = next.Task
	}
	out.Scope = HandoffScope{
		Owns:       union(old.Scope.Owns, next.Scope.Owns),
		Excludes:   union(old.Scope.Excludes, next.Scope.Excludes),
		Authorized: union(old.Scope.Authorized, next.Scope.Authorized),
	}
	out.Files = slices.Clone(old.Files)
	for _, f := range next.Files {
		i := slices.IndexFunc(out.Files, func(o HandoffFile) bool { return o.Path == f.Path && o.Symbol == f.Symbol })
		if i < 0 {
			out.Files = append(out.Files, f)
		} else {
			out.Files[i].Rev = f.Rev
		}
	}
	out.Discoveries = union(old.Discoveries, next.Discoveries)
	out.WorkDone = slices.Clone(old.WorkDone)
	for _, w := range next.WorkDone {
		if !slices.Contains(out.WorkDone, w) {
			out.WorkDone = append(out.WorkDone, w)
		}
	}
	out.Status, out.Next = cloneStatus(old.Status), slices.Clone(old.Next)
	if !isZeroStatus(next.Status) {
		out.Status = cloneStatus(next.Status)
	}
	if next.Next != nil { // an explicit empty list means every step is done; an omitted one keeps the old steps
		out.Next = slices.Clone(next.Next)
	}
	return out
}

// union is a then the entries of b not already present, in order, as a new slice.
func union(a, b []string) []string {
	out := slices.Clone(a)
	for _, s := range b {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// isZeroStatus reports an omitted status; explicit empty lists count as a supplied one, so they can clear blockers.
func isZeroStatus(s HandoffStatus) bool {
	return s.Rev == "" && s.At == "" && s.Checks == nil && s.Blockers == nil && s.NextOwner == ""
}

func cloneStatus(s HandoffStatus) HandoffStatus {
	s.Checks, s.Blockers = slices.Clone(s.Checks), slices.Clone(s.Blockers)
	return s
}

// Validate names the first defect: an empty task, work row or file path, or a NUL byte in any string.
func (h Handoff) Validate() error {
	if strings.TrimSpace(h.Task) == "" {
		return errors.New("handoff: task is empty")
	}
	for i, w := range h.WorkDone {
		if strings.TrimSpace(w.What) == "" {
			return fmt.Errorf("handoff: work_done[%d].what is empty", i)
		}
	}
	for i, f := range h.Files {
		if strings.TrimSpace(f.Path) == "" {
			return fmt.Errorf("handoff: files[%d].path is empty", i)
		}
	}
	for _, s := range h.strings() {
		if strings.ContainsRune(s, 0) {
			return fmt.Errorf("handoff: a field contains a NUL byte near %q", strings.ToValidUTF8(s[:min(len(s), 40)], "?"))
		}
	}
	return nil
}

// strings lists every string the handoff holds.
func (h Handoff) strings() []string {
	all := []string{h.Session, h.Task, h.Status.Rev, h.Status.At, h.Status.NextOwner}
	all = append(all, h.Scope.Owns...)
	all = append(all, h.Scope.Excludes...)
	all = append(all, h.Scope.Authorized...)
	all = append(all, h.Discoveries...)
	all = append(all, h.Status.Blockers...)
	for _, f := range h.Files {
		all = append(all, f.Path, f.Symbol, f.Rev)
	}
	for _, w := range h.WorkDone {
		all = append(all, w.What, w.Commit, w.At, w.Corrects)
	}
	for _, c := range h.Status.Checks {
		all = append(all, c.Command, c.Scope, c.Result)
	}
	for _, n := range h.Next {
		all = append(all, n.Step, n.Needs)
	}
	return all
}

// Markdown is the full handoff, every section.
func (h Handoff) Markdown() string { return h.render(true, len(h.WorkDone)) }

// Brief is the resume view: task, scope, status, next and the newest maxWork work rows.
func (h Handoff) Brief(maxWork int) string { return h.render(false, maxWork) }

func (h Handoff) render(full bool, maxWork int) string {
	work := h.WorkDone
	omitted := ""
	if maxWork = max(maxWork, 0); len(work) > maxWork {
		omitted = fmt.Sprintf("(%d earlier rows omitted)", len(work)-maxWork)
		work = work[len(work)-maxWork:]
	}
	return assets.MemoryHandoff(map[string]any{
		"ID": h.Session, "Task": h.Task, "Full": full, "Omitted": omitted,
		"Scope":       h.scopeLines(),
		"Files":       rows(h.Files, func(f HandoffFile) string { return joinNonEmpty(" ", f.Path, f.Symbol, f.Rev) }),
		"Discoveries": slices.Clone(h.Discoveries),
		"Work":        rows(work, workLine),
		"Status":      h.statusLines(),
		"Next":        rows(h.Next, func(n HandoffStep) string { return joinNonEmpty(" — needs ", n.Step, n.Needs) }),
	})
}

func (h Handoff) scopeLines() []string {
	var out []string
	for _, p := range []struct {
		name string
		list []string
	}{{"owns", h.Scope.Owns}, {"excludes", h.Scope.Excludes}, {"authorized", h.Scope.Authorized}} {
		if len(p.list) > 0 {
			out = append(out, p.name+": "+strings.Join(p.list, ", "))
		}
	}
	return out
}

func (h Handoff) statusLines() []string {
	s := h.Status
	var out []string
	if s.Rev != "" || s.At != "" {
		out = append(out, "at "+joinNonEmpty(" ", s.Rev, s.At))
	}
	for _, c := range s.Checks {
		out = append(out, "check "+joinNonEmpty(" ", c.Command, c.Scope)+" → "+c.Result)
	}
	if len(s.Blockers) > 0 {
		out = append(out, "blockers: "+strings.Join(s.Blockers, "; "))
	}
	if s.NextOwner != "" {
		out = append(out, "next owner: "+s.NextOwner)
	}
	return out
}

func workLine(w HandoffWork) string {
	line := joinNonEmpty(" ", w.What, w.Commit, w.At)
	if w.Corrects != "" {
		line += " (corrects: " + w.Corrects + ")"
	}
	return line
}

func rows[T any](in []T, f func(T) string) []string {
	out := make([]string, len(in))
	for i, v := range in {
		out[i] = f(v)
	}
	return out
}

func joinNonEmpty(sep string, parts ...string) string {
	return strings.Join(slices.DeleteFunc(slices.Clone(parts), func(s string) bool { return s == "" }), sep)
}
