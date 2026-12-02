package memory

import (
	"strings"
	"testing"
)

// Merge keeps work history, replaces status and next, and both renderings come out of the embedded template.
func TestHandoffMergeAndRender(t *testing.T) {
	old := Handoff{
		Session: "aaaa1111", Task: "speed up recall",
		Scope:    HandoffScope{Owns: []string{"internal/agent/instruction"}},
		Files:    []HandoffFile{{Path: "query.go", Symbol: "Search", Rev: "abc1234"}},
		WorkDone: []HandoffWork{{What: "added benchmarks", Commit: "abc1234"}, {What: "stamp check", Commit: "def5678"}},
		Status:   HandoffStatus{Rev: "def5678", Blockers: []string{"land gate"}},
		Next:     []HandoffStep{{Step: "ranking"}},
	}
	next := Handoff{
		Task:     "a different task",
		Files:    []HandoffFile{{Path: "query.go", Symbol: "Search", Rev: "fff9999"}, {Path: "store.go"}},
		WorkDone: []HandoffWork{{What: "stamp check", Commit: "def5678"}, {What: "ranking floor", Commit: "fff9999", Corrects: "stamp check"}},
		Status:   HandoffStatus{Rev: "fff9999", Checks: []HandoffCheck{{Command: "go vet", Scope: "./internal/agent/instruction", Result: "pass"}}},
		Next:     []HandoffStep{{Step: "triggers", Needs: "ranking landed"}},
	}
	got := MergeHandoff(old, next)
	if got.Task != "speed up recall" || len(got.WorkDone) != 3 || got.WorkDone[0].What != "added benchmarks" {
		t.Fatalf("merge lost the task or work history: task %q, work %+v", got.Task, got.WorkDone)
	}
	if len(got.Files) != 2 || got.Files[0].Rev != "fff9999" || got.Status.Rev != "fff9999" || len(got.Status.Blockers) != 0 || got.Next[0].Step != "triggers" {
		t.Fatalf("merge = files %+v status %+v next %+v; want merged files, replaced status and next", got.Files, got.Status, got.Next)
	}
	if len(old.WorkDone) != 2 || old.Files[0].Rev != "abc1234" {
		t.Fatalf("merge mutated its input: %+v", old)
	}
	if done := MergeHandoff(got, Handoff{Next: []HandoffStep{}}); len(done.Next) != 0 || len(MergeHandoff(got, Handoff{}).Next) != 1 {
		t.Fatalf("an explicit empty next must clear the steps and an omitted one keep them: %+v", done.Next)
	}
	blocked := MergeHandoff(got, Handoff{Status: HandoffStatus{Blockers: []string{"gate"}}})
	if cleared := MergeHandoff(blocked, Handoff{Status: HandoffStatus{Blockers: []string{}}}); len(cleared.Status.Blockers) != 0 {
		t.Fatalf("an explicit empty blockers list must clear them: %+v", cleared.Status)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := (Handoff{}).Validate(); err == nil {
		t.Error("Validate accepted an empty task")
	}
	assertHandoffRender(t, got)
}

// assertHandoffRender checks the full and brief renderings and the schema of a merged handoff.
func assertHandoffRender(t *testing.T, got Handoff) {
	t.Helper()
	full, brief := got.Markdown(), got.Brief(1)
	for _, want := range []string{"# Session aaaa1111 handoff", "## Files", "store.go", "added benchmarks", "(corrects: stamp check)", "check go vet", "triggers — needs ranking landed"} {
		if !strings.Contains(full, want) {
			t.Errorf("Markdown missing %q:\n%s", want, full)
		}
	}
	if strings.Contains(brief, "## Files") || strings.Contains(brief, "added benchmarks") || !strings.Contains(brief, "(2 earlier rows omitted)") || !strings.Contains(brief, "ranking floor") {
		t.Errorf("Brief(1) should show only the newest work row and no files:\n%s", brief)
	}
	if schema := HandoffSchema(); !strings.Contains(schema, `"work_done"`) || !strings.Contains(schema, `"next_owner"`) {
		t.Errorf("schema lacks the handoff fields: %s", schema)
	}
}
