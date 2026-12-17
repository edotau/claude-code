package eval

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

//go:embed probe.go.txt
var codingProbe []byte

const (
	scriptBase = "62eb52c4fce32cabc45dc33a21b6f76791001b6f"
	cursorBase = "6842fc0cc07f1bd0471a411603e86100d6adada5"
	cursorFix  = "9dc2ad614464def3139bb1ff97bc4939ce87b394"
	indexFix   = "60b9b12c4c43f956133a9ce883b3603dce675981"
)

type codingAttempt struct {
	Commit     string `json:"commit"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Tokens     *int64 `json:"total_tokens,omitempty"`
}

type codingTask struct {
	First  codingAttempt  `json:"first"`
	Repair *codingAttempt `json:"repair,omitempty"`
}

type codingRun struct {
	Model  string     `json:"model"`
	Runner string     `json:"runner"`
	Script codingTask `json:"script"`
	Cursor codingTask `json:"cursor"`
	Index  codingTask `json:"index"`
}

type codingGrade struct {
	Case  string `json:"case"`
	Phase string `json:"phase"`
	codingAttempt
	Passed  bool    `json:"passed"`
	Detail  string  `json:"detail,omitempty"`
	GradeMS float64 `json:"grade_ms"`
}

type codingScore struct {
	Model     string        `json:"model"`
	Runner    string        `json:"runner"`
	Tasks     int           `json:"tasks"`
	FirstPass int           `json:"first_pass"`
	Repairs   int           `json:"repairs"`
	Repaired  int           `json:"repaired"`
	Solved    int           `json:"solved"`
	TimeMS    int64         `json:"duration_ms"`
	Tokens    int64         `json:"total_tokens"`
	Results   []codingGrade `json:"results"`
}

type CodingReport struct {
	Schema   int           `json:"schema"`
	Controls []codingGrade `json:"controls"`
	Scores   []codingScore `json:"scores"`
}

func (r CodingReport) Render(w io.Writer) {
	for _, c := range r.Controls {
		fmt.Fprintf(w, "control %s %s %.9s passed=%t %.1fms\n", c.Case, c.Phase, c.Commit, c.Passed, c.GradeMS)
	}
	if len(r.Scores) == 0 {
		fmt.Fprintln(w, "No model attempts measured.")
	}
	for _, s := range r.Scores {
		fmt.Fprintf(w, "%s %s first=%d/%d repaired=%d/%d solved=%d/%d %dms %d tokens\n",
			s.Model, s.Runner, s.FirstPass, s.Tasks, s.Repaired, s.Repairs, s.Solved, s.Tasks, s.TimeMS, s.Tokens)
	}
}

func readRuns(path string) ([]codingRun, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var in struct {
		Schema int         `json:"schema"`
		Runs   []codingRun `json:"runs"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return nil, err
	}
	if dec.Decode(new(any)) != io.EOF || in.Schema != 1 || len(in.Runs) == 0 {
		return nil, errors.New("expected one schema 1 object with nonempty runs")
	}
	for i, run := range in.Runs {
		if strings.TrimSpace(run.Model) == "" || strings.TrimSpace(run.Runner) == "" {
			return nil, fmt.Errorf("run %d: missing model or runner", i+1)
		}
		for _, task := range []codingTask{run.Script, run.Cursor, run.Index} {
			if !task.First.valid() || (task.Repair != nil && !task.Repair.valid()) {
				return nil, fmt.Errorf("run %d: each task requires a full SHA, positive duration_ms and nonnegative total_tokens", i+1)
			}
		}
	}
	return in.Runs, nil
}

func (a codingAttempt) valid() bool {
	_, err := hex.DecodeString(a.Commit)
	return err == nil && len(a.Commit) == 40 && a.DurationMS > 0 && a.Tokens != nil && *a.Tokens >= 0
}

func ReplayCoding(ctx context.Context, dir, path string) (CodingReport, error) {
	return replayCoding(ctx, dir, path, grade)
}

type codingGrader func(context.Context, string, string, string, codingAttempt) (codingGrade, error)

func codingControls(ctx context.Context, dir string, evaluate codingGrader) ([]codingGrade, error) {
	var results []codingGrade
	for _, c := range []struct{ name, base, fix, failure string }{
		{"script", scriptBase, cursorBase, "interpreter: want b"},
		{"cursor", cursorBase, cursorFix, "unordered replay:"},
		{"index", cursorFix, indexFix, "index budget:"},
	} {
		broken, err := evaluate(ctx, dir, c.name, "broken", codingAttempt{Commit: c.base})
		if err != nil {
			return nil, fmt.Errorf("%s broken control: %w", c.name, err)
		}
		fixed, err := evaluate(ctx, dir, c.name, "fixed", codingAttempt{Commit: c.fix})
		if err != nil {
			return nil, fmt.Errorf("%s fixed control: %w", c.name, err)
		}
		if broken.Passed || !strings.Contains(broken.Detail, c.failure) || !fixed.Passed {
			return nil, fmt.Errorf("%s control mismatch: broken=%q fixed=%q", c.name, broken.Detail, fixed.Detail)
		}
		results = append(results, broken, fixed)
	}
	return results, nil
}

func replayCoding(ctx context.Context, dir, path string, evaluate codingGrader) (CodingReport, error) {
	report := CodingReport{Schema: 1, Scores: []codingScore{}}
	runs, err := readRuns(path)
	if err != nil {
		return report, err
	}
	report.Controls, err = codingControls(ctx, dir, evaluate)
	if err != nil {
		return report, err
	}
	type route struct{ model, runner string }
	index := make(map[route]int)
	for _, run := range runs {
		key := route{run.Model, run.Runner}
		if _, ok := index[key]; !ok {
			index[key] = len(report.Scores)
			report.Scores = append(report.Scores, codingScore{Model: run.Model, Runner: run.Runner})
		}
		s := &report.Scores[index[key]]
		for i, task := range []codingTask{run.Script, run.Cursor, run.Index} {
			if err := s.score(ctx, dir, []string{"script", "cursor", "index"}[i], task, evaluate); err != nil {
				return report, err
			}
		}
	}
	return report, nil
}

func (s *codingScore) score(ctx context.Context, dir, name string, task codingTask, evaluate codingGrader) error {
	s.Tasks++
	first, err := evaluate(ctx, dir, name, "first", task.First)
	if err != nil {
		return err
	}
	s.record(first)
	if first.Passed {
		if task.Repair != nil {
			return fmt.Errorf("%s %s %s: repair supplied after first pass", s.Model, s.Runner, name)
		}
		s.FirstPass++
	} else if task.Repair != nil {
		repair, err := evaluate(ctx, dir, name, "repair", *task.Repair)
		if err != nil {
			return err
		}
		s.record(repair)
		s.Repairs++
		if repair.Passed {
			s.Repaired++
		}
	}
	s.Solved = s.FirstPass + s.Repaired
	return nil
}

func (s *codingScore) record(g codingGrade) {
	s.Results = append(s.Results, g)
	s.TimeMS += g.DurationMS
	if g.Tokens != nil {
		s.Tokens += *g.Tokens
	}
}

func grade(ctx context.Context, dir, name, phase string, a codingAttempt) (g codingGrade, err error) {
	start := time.Now()
	g = codingGrade{Case: name, Phase: phase, codingAttempt: a}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	tmp, err := os.MkdirTemp("", "coding-eval-")
	if err != nil {
		return g, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(tmp)) }()
	archive := filepath.Join(tmp, "source.tar")
	if _, err := command(ctx, dir, "git", "archive", "--output="+archive, a.Commit, "go.mod", "go.sum", "internal"); err != nil {
		return g, err
	}
	if _, err := command(ctx, tmp, "tar", "-xf", archive); err != nil {
		return g, err
	}
	if err := os.WriteFile(filepath.Join(tmp, "probe.go"), codingProbe, 0600); err != nil {
		return g, err
	}
	binary := filepath.Join(tmp, "probe")
	build, err := proc.Run(ctx, proc.Spec{Dir: tmp, Name: "go", Args: []string{"build", "-mod=readonly", "-o", binary, "probe.go"}})
	if err != nil {
		if build.ExitCode == 1 && ctx.Err() == nil && bytes.HasPrefix(build.Stderr, []byte("# ")) {
			g.Detail = "compile failure: " + strings.TrimSpace(string(build.Stderr))
			g.GradeMS = float64(time.Since(start)) / float64(time.Millisecond)
			return g, nil
		}
		return g, fmt.Errorf("%s %s: %w: %s", name, a.Commit, err, build.Stderr)
	}
	if err := runCodingProbe(ctx, tmp, binary, name, &g); err != nil {
		return g, err
	}
	g.GradeMS = float64(time.Since(start)) / float64(time.Millisecond)
	return g, nil
}

func runCodingProbe(ctx context.Context, dir, binary, name string, g *codingGrade) error {
	env := append(os.Environ(), "CLAUDE_CONFIG_DIR="+filepath.Join(dir, "config"))
	res, err := proc.Run(ctx, proc.Spec{Dir: dir, Name: binary, Args: []string{name}, Env: env})
	if err != nil {
		if ctx.Err() != nil || res.ExitCode < 0 {
			return fmt.Errorf("%s %s: %w", name, g.Commit, err)
		}
		g.Detail = fmt.Sprintf("probe exit %d: %s", res.ExitCode, strings.TrimSpace(string(res.Stderr)))
		return nil
	}
	detail, ok := strings.CutSuffix(string(res.Stdout), "complete\n")
	if !ok {
		g.Detail = "incomplete probe: " + strings.TrimSpace(string(res.Stdout))
		return nil
	}
	g.Detail = strings.TrimSpace(detail)
	g.Passed = g.Detail == ""
	return nil
}

func command(ctx context.Context, dir, name string, args ...string) (string, error) {
	res, err := proc.Run(ctx, proc.Spec{Dir: dir, Name: name, Args: args})
	if err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(string(res.Stderr)))
	}
	return string(res.Stdout), nil
}
