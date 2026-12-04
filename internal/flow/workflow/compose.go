package workflow

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// ParallelPolicy controls whether a parallel workflow fails on any member error or keeps partial results.
type ParallelPolicy string

const (
	ParallelAllMustPass ParallelPolicy = "all"
	ParallelBestEffort  ParallelPolicy = "best_effort"
)

// Step describes one Go-authored builtin stage for Sequential, Parallel, or DAG builders.
type Step struct {
	Key       string
	Use       string
	Handler   Handler
	Needs     []string
	When      string
	InputFrom map[string]string
	OnFail    skilldoc.OnFail
}

// LoopCondition decides whether another iteration should run given the 1-based iteration count and last report.
type LoopCondition func(ctx context.Context, iteration int, last RunReport) (bool, error)

// LoopReport captures every iteration run by RunLoop and whether convergence was reached.
type LoopReport struct {
	Iterations int         `json:"iterations"`
	Converged  bool        `json:"converged"`
	Last       RunReport   `json:"last"`
	History    []RunReport `json:"history"`
}

// Sequential builds a doc and handler map where each step depends on the previous step.
func Sequential(name string, steps ...Step) (*skilldoc.Doc, map[string]Handler) {
	chained := make([]Step, len(steps))
	copy(chained, steps)
	for i := 1; i < len(chained); i++ {
		chained[i].Needs = append(slices.Clone(chained[i].Needs), chained[i-1].Key)
	}
	return DAG(name, chained...)
}

// Parallel builds a doc and handler map whose steps run concurrently under policy.
func Parallel(name string, policy ParallelPolicy, steps ...Step) (*skilldoc.Doc, map[string]Handler) {
	items := make([]Step, len(steps))
	copy(items, steps)
	if policy == ParallelBestEffort {
		for i := range items {
			if items[i].OnFail.Then == "" {
				items[i].OnFail = skilldoc.OnFail{Then: "placeholder", Text: "partial"}
			}
		}
	}
	return DAG(name, items...)
}

// DAG builds a declarative skilldoc.Doc and matching handler map from Go-authored steps.
func DAG(name string, steps ...Step) (*skilldoc.Doc, map[string]Handler) {
	doc := &skilldoc.Doc{Name: name, Stages: make([]skilldoc.Stage, len(steps))}
	handlers := make(map[string]Handler, len(steps))
	for i, s := range steps {
		use := s.Use
		if use == "" {
			use = s.Key
		}
		if s.Handler != nil {
			handlers[use] = s.Handler
		}
		doc.Stages[i] = skilldoc.Stage{
			Key: s.Key, Kind: skilldoc.StageBuiltin, Use: use,
			Needs: slices.Clone(s.Needs), When: s.When, InputFrom: maps.Clone(s.InputFrom), OnFail: s.OnFail,
		}
	}
	return doc, handlers
}

// RunLoop executes doc up to maxIter times until cond returns false, outputs["converged"] is true, or ctx cancels.
func (e *Engine) RunLoop(
	ctx context.Context, doc *skilldoc.Doc, vars Vars, exec Executor, maxIter int, cond LoopCondition,
) (LoopReport, error) {
	if maxIter <= 0 {
		return LoopReport{}, errors.New("workflow: maxIter must be positive")
	}
	var out LoopReport
	cur := maps.Clone(vars)
	if cur == nil {
		cur = Vars{}
	}
	for iter := 1; iter <= maxIter; iter++ {
		if err := ctx.Err(); err != nil {
			return out, err
		}
		cur["iteration"] = iter
		rep, err := e.Run(ctx, doc, cur, exec)
		out.Iterations = iter
		out.Last = rep
		out.History = append(out.History, rep)
		if err != nil {
			return out, fmt.Errorf("workflow loop iteration %d: %w", iter, err)
		}
		if rep.Status != status.WorkPassed {
			return out, nil
		}
		cur["prev"] = rep.Outputs
		if converged(rep.Outputs) {
			out.Converged = true
			return out, nil
		}
		if cond != nil {
			cont, condErr := cond(ctx, iter, rep)
			if condErr != nil {
				return out, condErr
			}
			if !cont {
				out.Converged = true
				return out, nil
			}
		}
	}
	return out, nil
}

func converged(outputs map[string]any) bool {
	if done, ok := outputs["converged"].(bool); ok && done {
		return true
	}
	for _, val := range outputs {
		if m, ok := val.(map[string]any); ok {
			if done, ok := m["converged"].(bool); ok && done {
				return true
			}
		}
	}
	return false
}
