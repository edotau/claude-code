package eval

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func codingInput(t *testing.T, runs []codingRun) string {
	t.Helper()
	data, err := json.Marshal(struct {
		Schema int         `json:"schema"`
		Runs   []codingRun `json:"runs"`
	}{1, runs})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "attempts.json")
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func codingFixture() codingRun {
	tokens := int64(7)
	task := codingTask{First: codingAttempt{Commit: indexFix, DurationMS: 10, Tokens: &tokens}}
	return codingRun{Model: "example-model", Runner: "pi", Script: task, Cursor: task, Index: task}
}

func TestCodingInputRejectsIncompleteMeasurements(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*codingRun)
	}{
		{"missing model", func(r *codingRun) { r.Model = " " }},
		{"missing runner", func(r *codingRun) { r.Runner = "" }},
		{"missing task", func(r *codingRun) { r.Index = codingTask{} }},
		{"short sha", func(r *codingRun) { r.Script.First.Commit = "HEAD" }},
		{"missing tokens", func(r *codingRun) { r.Script.First.Tokens = nil }},
		{"negative tokens", func(r *codingRun) { n := int64(-1); r.Script.First.Tokens = &n }},
		{"zero duration", func(r *codingRun) { r.Cursor.First.DurationMS = 0 }},
		{"bad repair", func(r *codingRun) { r.Cursor.Repair = &codingAttempt{} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := codingFixture()
			tc.change(&run)
			if _, err := readRuns(codingInput(t, []codingRun{run})); err == nil {
				t.Fatal("invalid measurement accepted")
			}
		})
	}
}

func TestCodingInputStrictJSON(t *testing.T) {
	path := codingInput(t, []codingRun{codingFixture()})
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		string(data) + "{}", strings.Replace(string(data), `"schema":1`, `"schema":2`, 1),
		strings.Replace(string(data), `"schema":1`, `"schema":1,"surprise":true`, 1), `{"schema":1,"runs":[]}`,
	} {
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readRuns(path); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func fixtureGrader(_ context.Context, _, name, phase string, a codingAttempt) (codingGrade, error) {
	g := codingGrade{Case: name, Phase: phase, codingAttempt: a, Passed: true}
	if phase == "broken" || a.Commit == scriptBase {
		g.Passed = false
		g.Detail = map[string]string{"script": "interpreter: want b", "cursor": "unordered replay:", "index": "index budget:"}[name]
	}
	return g, nil
}

func TestCodingScoresSeparateControlsAndRoutes(t *testing.T) {
	run := codingFixture()
	repair := run.Script.First
	run.Script.First.Commit, run.Script.Repair = scriptBase, &repair
	other := codingFixture()
	other.Runner = "serve"
	report, err := replayCoding(t.Context(), "", codingInput(t, []codingRun{run, run, other}), fixtureGrader)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Controls) != 6 || len(report.Scores) != 2 {
		t.Fatalf("unexpected groups: %+v", report)
	}
	pi, serve := report.Scores[0], report.Scores[1]
	if pi.Tasks != 6 || pi.FirstPass != 4 || pi.Repairs != 2 || pi.Repaired != 2 || pi.Solved != 6 || pi.Tokens != 56 || pi.TimeMS != 80 {
		t.Fatalf("repair accounting: %+v", pi)
	}
	if serve.Tasks != 3 || serve.FirstPass != 3 || serve.Repairs != 0 || serve.Tokens != 21 {
		t.Fatalf("runner accounting: %+v", serve)
	}
}

func TestCodingControlsNeverProduceModelScores(t *testing.T) {
	report, err := replayCoding(t.Context(), "", "", fixtureGrader)
	if err != nil || len(report.Scores) != 0 || len(report.Controls) != 6 {
		t.Fatalf("%+v, %v", report, err)
	}
	var output strings.Builder
	report.Render(&output)
	if !strings.Contains(output.String(), "No model attempts measured.") {
		t.Fatal(output.String())
	}
}

func TestCodingRejectsRepairAfterPassAndBadControl(t *testing.T) {
	run := codingFixture()
	run.Script.Repair = &run.Script.First
	if _, err := replayCoding(t.Context(), "", codingInput(t, []codingRun{run}), fixtureGrader); err == nil {
		t.Fatal("repair after a first pass accepted")
	}
	for _, infra := range []bool{false, true} {
		grader := func(_ context.Context, _, _, _ string, _ codingAttempt) (codingGrade, error) {
			if infra {
				return codingGrade{}, errors.New("compiler unavailable")
			}
			return codingGrade{Passed: true}, nil
		}
		if _, err := replayCoding(t.Context(), "", "", grader); err == nil {
			t.Fatal("invalid control accepted")
		}
	}
}

func TestCodingProbeGradesCrashesAndRequiresCompletion(t *testing.T) {
	for _, tc := range []struct {
		source string
		pass   bool
		detail string
	}{
		{"echo complete", true, ""},
		{"echo wrong; echo complete", false, "wrong"},
		{"echo partial", false, "incomplete probe"},
		{"echo panic >&2; exit 2", false, "probe exit 2"},
	} {
		dir := t.TempDir()
		path := filepath.Join(dir, "probe")
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+tc.source+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
		var g codingGrade
		if err := runCodingProbe(t.Context(), dir, path, "script", &g); err != nil {
			t.Fatal(err)
		}
		if g.Passed != tc.pass || !strings.Contains(g.Detail, tc.detail) {
			t.Fatalf("grade = %+v", g)
		}
	}
}

func TestCodingProbeCancellationIsNotModelFailure(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	var g codingGrade
	if err := runCodingProbe(ctx, t.TempDir(), "/bin/sh", "script", &g); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation = %v", err)
	}
}
