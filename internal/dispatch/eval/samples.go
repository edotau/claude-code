package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/redact"
)

func (c *codingCollector) collectCell(ctx context.Context, i int) error {
	c.mu.Lock()
	cell := c.report.Cells[i]
	cell.Attempts = slices.Clone(cell.Attempts)
	c.mu.Unlock()
	var s codingSpecimen
	for _, v := range c.manifest.Specimens {
		if v.Name == cell.Case {
			s = v
		}
	}
	for phase := range 2 {
		if phase == 1 && (!c.opts.Repair || !repairable(cell.Attempts[0].State)) {
			break
		}
		prompt := s.Prompt
		if phase == 1 {
			prompt = repairPrompt(s, cell.Attempts[0], c.opts.Tools)
		}
		if len(cell.Attempts) <= phase {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			cell.Attempts = append(cell.Attempts, collectedAttempt{Phase: []string{"first", "repair"}[phase],
				State: "running", PromptHash: digest(prompt), Started: time.Now().UTC()})
			if err := c.saveCell(i, cell); err != nil {
				return err
			}
			c.dispatchAttempt(ctx, s, cell, prompt, &cell.Attempts[phase])
			if err := c.saveCell(i, cell); err != nil {
				return err
			}
		}
		a := &cell.Attempts[phase]
		if a.PromptHash != digest(prompt) {
			return errors.New("checkpoint prompt hash mismatch")
		}
		if a.State == "received" {
			c.gradeAttempt(ctx, s, a)
			if err := c.saveCell(i, cell); err != nil {
				return err
			}
		}
	}
	return nil
}

func repairable(state string) bool {
	return state == "wrong_code" || state == "invalid_patch"
}

func (c *codingCollector) dispatchAttempt(ctx context.Context, s codingSpecimen, cell codingCell, prompt string, a *collectedAttempt) {
	dir, err := os.MkdirTemp("", "coding-request-")
	if err != nil {
		a.State, a.Outcome, a.Reason = "not_run", "not_run", "temporary_directory_failed"
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if c.opts.Tools {
		if err := specimenRepo(ctx, c.opts.Dir, dir, s); err != nil {
			a.State, a.Outcome, a.Reason = "not_run", "not_run", "source_preparation_failed"
			return
		}
	}
	callCtx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()
	start := time.Now()
	req := CodingRequest{Model: cell.Model, Runner: cell.Runner, Prompt: prompt, Workdir: dir, Tools: c.opts.Tools}
	a.CodingResponse = c.opts.Run(callCtx, req)
	a.ElapsedMS = max(1, time.Since(start).Milliseconds())
	c.finalizeAttemptState(ctx, callCtx, dir, s, a)
}

func (c *codingCollector) finalizeAttemptState(
	ctx, callCtx context.Context, dir string, s codingSpecimen, a *collectedAttempt,
) {
	a.State = "received"
	if a.Outcome != "" {
		a.State = a.Outcome
	}
	if !validAttemptState(a.State) {
		a.State, a.Outcome, a.Reason = "transport_error", "transport_error", "invalid_dispatch_outcome"
	}
	if callCtx.Err() != nil {
		a.State, a.Outcome, a.Reason = "transport_error", "transport_error", "timeout_or_cancelled"
	}
	if ctx.Err() != nil {
		a.State, a.Outcome, a.Reason = "not_run", "not_run", "interrupted_call_unknown"
	}
	if !c.opts.Tools && a.Provenance.ToolsObserved {
		a.State, a.Outcome, a.Reason = "transport_error", "transport_error", "tools_observed_protocol_violation"
	}
	if c.opts.Tools && a.State == "received" {
		patch, err := extractWorkspacePatch(ctx, dir, s.Allowed)
		if err != nil {
			a.State, a.Detail = "invalid_patch", err.Error()
			return
		}
		a.Text = patch
	}
}

func extractWorkspacePatch(ctx context.Context, dir string, allowed []string) (string, error) {
	st, err := specimenGit(ctx, dir, "status", "--porcelain")
	if err != nil {
		return "", errors.New("workspace status check failed")
	}
	trimmed := strings.TrimSpace(st)
	if trimmed == "" {
		return "", errors.New("workspace produced no edits")
	}
	for row := range strings.SplitSeq(trimmed, "\n") {
		if len(row) < 4 || strings.TrimSpace(row[:2]) != "M" || !slices.Contains(allowed, strings.TrimSpace(row[3:])) {
			return "", errors.New("workspace modified or created disallowed paths")
		}
	}
	args := append([]string{"diff", "--no-ext-diff", "--no-color", "HEAD", "--"}, allowed...)
	diff, err := specimenGit(ctx, dir, args...)
	if err != nil || strings.TrimSpace(diff) == "" {
		return "", errors.New("workspace diff is empty")
	}
	return diff, nil
}

func (c *codingCollector) gradeAttempt(ctx context.Context, s codingSpecimen, a *collectedAttempt) {
	patch, err := responsePatch(a.Text, s.Allowed)
	if err != nil {
		a.State, a.Detail = "invalid_patch", err.Error()
		return
	}
	a.Patch = patch
	dir, err := os.MkdirTemp("", "coding-candidate-")
	if err != nil {
		a.State, a.Detail = "grade_error", "temporary_directory_failed"
		return
	}
	defer func() { _ = os.RemoveAll(dir) }()
	gradeCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if err := specimenRepo(gradeCtx, c.opts.Dir, dir, s); err != nil {
		a.State, a.Detail = "grade_error", "source_preparation_failed"
		return
	}
	a.Candidate, err = applyCandidate(gradeCtx, dir, s, patch)
	if err != nil {
		a.State, a.Detail = "grade_error", "candidate_preparation_failed"
		var rejection patchRejection
		if errors.As(err, &rejection) && gradeCtx.Err() == nil {
			a.State, a.Detail = "invalid_patch", rejection.Error()
		}
		return
	}
	g, err := grade(gradeCtx, dir, s.Name, a.Phase, codingAttempt{Commit: a.Candidate})
	if err != nil {
		a.State, a.Detail = "grade_error", "probe_infrastructure_failed"
		return
	}
	g.Detail = cleanFeedback(g.Detail, dir)
	a.Grade, a.Detail, a.State = &g, g.Detail, "wrong_code"
	if g.Passed {
		a.State = "passed"
	}
}

func cleanFeedback(text, dir string) string {
	text = strings.ReplaceAll(text, filepath.Clean(dir), "<candidate>")
	text = redact.NewScrubber().String(text)
	if len(text) > 4000 {
		text = text[:4000]
	}
	return text
}

type collectedScore struct {
	Model          string `json:"model"`
	Runner         string `json:"runner"`
	Expected       int    `json:"expected"`
	FirstGraded    int    `json:"first_graded"`
	FirstPass      int    `json:"first_pass"`
	Repairs        int    `json:"repairs"`
	Repaired       int    `json:"repaired"`
	RepairGraded   int    `json:"repair_graded"`
	Gradable       int    `json:"gradable"`
	Solved         int    `json:"solved"`
	Transport      int    `json:"transport_errors"`
	InvalidPatches int    `json:"invalid_patches"`
	Ungraded       int    `json:"ungraded"`
	ElapsedMS      int64  `json:"elapsed_ms"`
	Tokens         *int64 `json:"total_tokens"`
	ReportedTokens int64  `json:"reported_tokens"`
	UnknownUsage   int    `json:"unknown_usage_attempts"`
}

func scoreCollection(cells []codingCell) []collectedScore {
	var out []collectedScore
	index := map[string]int{}
	for _, cell := range cells {
		key := cell.Model + "/" + cell.Runner
		i, ok := index[key]
		if !ok {
			i = len(out)
			index[key] = i
			out = append(out, collectedScore{Model: cell.Model, Runner: cell.Runner})
		}
		out[i].addCell(cell)
	}
	for i := range out {
		s := &out[i]
		if s.UnknownUsage == 0 && s.ElapsedMS > 0 {
			n := s.ReportedTokens
			s.Tokens = &n
		}
	}
	return out
}

func (s *collectedScore) addCell(cell codingCell) {
	s.Expected++
	if len(cell.Attempts) == 0 {
		s.Ungraded++
		return
	}
	for i, a := range cell.Attempts {
		s.ElapsedMS += a.ElapsedMS
		if a.Usage == nil {
			s.UnknownUsage++
		} else {
			s.ReportedTokens += a.Usage.TotalTokens()
		}
		s.Transport += boolInt(a.State == "transport_error")
		s.InvalidPatches += boolInt(a.State == "invalid_patch")
		if i == 0 {
			s.FirstGraded += boolInt(a.State == "passed" || repairable(a.State))
			s.FirstPass += boolInt(a.State == "passed")
		} else {
			s.Repairs++
			s.RepairGraded += boolInt(a.State == "passed" || repairable(a.State))
			s.Repaired += boolInt(a.State == "passed")
		}
	}
	last := cell.Attempts[len(cell.Attempts)-1]
	s.Solved += boolInt(last.State == "passed")
	if last.State == "passed" || repairable(last.State) {
		s.Gradable++
	} else {
		s.Ungraded++
	}
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}
