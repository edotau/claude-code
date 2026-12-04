package workflow

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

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
	doc, err := r.load(ctx, st.Include)
	if err != nil {
		return failedStage(st.Key, err, true)
	}
	inputs, err := r.stageInput(st)
	if err != nil {
		return failedStage(st.Key, err, false)
	}
	base := r.base
	base.Trace = childTrace(base.Trace, st.Key)
	report, err := r.engine.runDoc(ctx, doc, inputs, base, r.exec, r.stack)
	result := StageReport{Key: st.Key, Status: report.Status, Output: report.Outputs, Included: &report}
	if err != nil {
		result.Error = err.Error()
	}
	if result.Status == "" {
		result.Status = status.WorkFailed
	}
	if result.Status == status.WorkPassed {
		result = r.checkOutput(ctx, st, result)
	}
	return result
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
