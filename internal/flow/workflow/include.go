package workflow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// DefaultMaxDepth caps nested include / fan-out subworkflow recursion when Engine.MaxDepth is unset.
const DefaultMaxDepth = 10

// SubWorkflowError preserves hierarchical path, depth, and completed stages when a nested workflow fails.
type SubWorkflowError struct {
	Path      []string
	Stage     string
	Depth     int
	Completed []string
	Err       error
}

func (e *SubWorkflowError) Error() string {
	if e == nil {
		return ""
	}
	path := strings.Join(e.Path, "/")
	if path == "" {
		path = e.Stage
	}
	return fmt.Sprintf("subworkflow %s (depth %d): %v", path, e.Depth, e.Err)
}

// Unwrap exposes the underlying error for errors.Is / errors.As traversal.
func (e *SubWorkflowError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func (r *execution) maxDepth() int {
	if r.engine.MaxDepth > 0 {
		return r.engine.MaxDepth
	}
	return DefaultMaxDepth
}

func documentID(doc *skilldoc.Doc) (string, error) {
	if doc.Dir != "" {
		return fsx.Canonical(doc.Dir)
	}
	if doc.Name == "" {
		return "", errors.New("workflow needs a stable name or directory")
	}
	return "name:" + doc.Name, nil
}

func (r *execution) include(ctx context.Context, st skilldoc.Stage) StageReport {
	nextDepth := r.depth + 1
	nextPath := append(slices.Clone(r.path), st.Key)
	if nextDepth > r.maxDepth() {
		subErr := &SubWorkflowError{
			Path:  nextPath,
			Stage: st.Key,
			Depth: nextDepth,
			Err:   fmt.Errorf("max workflow depth %d exceeded", r.maxDepth()),
		}
		return failedStage(st.Key, subErr, false)
	}
	doc, err := r.load(ctx, st.Include)
	if err != nil {
		return failedStage(st.Key, &SubWorkflowError{Path: nextPath, Stage: st.Key, Depth: nextDepth, Err: err}, true)
	}
	inputs, err := r.stageInput(st)
	if err != nil {
		return failedStage(st.Key, err, false)
	}
	base := r.base
	base.Trace = childTrace(base.Trace, st.Key)
	subCtx, finishSession := r.forkSessionScope(ctx, "inc-"+st.Key)
	report, err := r.engine.runDoc(subCtx, doc, inputs, base, r.exec, r.stack, nextPath, nextDepth, r.schemas)
	result := StageReport{Key: st.Key, Status: report.Status, Output: report.Outputs, Included: &report}
	if err != nil {
		var existing *SubWorkflowError
		if !errors.As(err, &existing) {
			err = &SubWorkflowError{
				Path:      nextPath,
				Stage:     st.Key,
				Depth:     nextDepth,
				Completed: completedStageKeys(report),
				Err:       err,
			}
		}
		result.Error = err.Error()
		result.Cause = err
	}
	if result.Status == "" {
		result.Status = status.WorkFailed
	}
	if result.Status == status.WorkPassed {
		result = r.checkOutput(ctx, st, result)
	}
	finishSession(result.Status == status.WorkPassed && !result.NotRun)
	return result
}

func completedStageKeys(rep RunReport) []string {
	var done []string
	for _, st := range rep.Stages {
		if st.Status == status.WorkPassed {
			done = append(done, st.Key)
		}
	}
	return done
}

func (r *execution) load(ctx context.Context, name string) (*skilldoc.Doc, error) {
	if r.engine.Load != nil {
		doc, err := r.engine.Load(ctx, name)
		if err == nil && doc == nil {
			err = fmt.Errorf("include %s returned no document", name)
		}
		return doc, err
	}
	if r.doc.Dir == "" || !filepath.IsLocal(name) {
		return nil, fmt.Errorf("include %q needs a loader or a local skill name", name)
	}
	root := filepath.Dir(r.doc.Dir)
	dir := filepath.Join(root, name)
	within, err := fsx.Within(root, dir)
	if err != nil {
		return nil, err
	}
	if !within {
		return nil, errors.New("include escapes the skill root")
	}
	return skilldoc.ParseDir(dir)
}
