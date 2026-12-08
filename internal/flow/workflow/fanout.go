package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/order"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// Slice is one stable fan-out member; writable members must declare disjoint roots and ownership.
type Slice struct {
	Key     string         `json:"key"`
	Dir     string         `json:"dir,omitempty"`
	Workdir string         `json:"workdir,omitempty"`
	Owns    []string       `json:"owns,omitempty"`
	Input   map[string]any `json:"input,omitempty"`
}

func (r *execution) fanOut(ctx context.Context, st skilldoc.Stage) StageReport {
	value, found := r.scope.Lookup(strings.Split(st.Over, "."))
	if !found {
		return failedStage(st.Key, fmt.Errorf("missing fan-out input %s", st.Over), false)
	}
	items, err := decodeSlices(value)
	if err == nil {
		items, err = r.prepareSlices(st, items)
	}
	if err != nil {
		return failedStage(st.Key, err, false)
	}
	cap := r.fanOutConcurrency(st)
	fanCtx, cancelFan := context.WithCancelCause(ctx)
	defer cancelFan(nil)
	results, _ := parallel.Map(context.WithoutCancel(fanCtx), cap, items, func(_ context.Context, item Slice) (StageReport, error) {
		if err := fanCtx.Err(); err != nil {
			return failedStage(item.Key, err, true), nil
		}
		rep := r.runSlice(fanCtx, st, item)
		if r.parallelPolicy() == ParallelFailFast && isHardStageFailure(rep) {
			cancelFan(rep.Cause)
		}
		return rep, nil
	})
	res := summarizeFanOut(st.Key, results)
	if !st.ReadOnly && r.engine.Consolidate != nil && res.Status == status.WorkPassed {
		c, err := r.engine.Consolidate(ctx, st, items, results)
		if err != nil {
			res.Status = status.WorkFailed
			res.Error = "consolidate " + st.Key + ": " + err.Error()
			res.Cause = fmt.Errorf("consolidate %s: %w", st.Key, err)
			return res
		}
		res.Consolidation = c
		if c != nil && c.Status == status.ResultFailed {
			res.Status = status.WorkFailed
			res.Error = "consolidation failed for " + st.Key
		}
	}
	return res
}

func (r *execution) fanOutConcurrency(st skilldoc.Stage) int {
	cap := st.MaxParallel
	if cap <= 0 {
		cap = r.engine.Concurrency
	}
	if cap <= 0 && r.engine.Pool != nil {
		cap = r.engine.Pool.Leaf.EffectiveMaxWorkers(5)
	}
	if cap <= 0 {
		cap = 5
	}
	return cap
}

func summarizeFanOut(key string, results []StageReport) StageReport {
	result := StageReport{Key: key, Status: status.WorkPassed, Workers: results}
	merged := make([]any, len(results))
	for i, worker := range results {
		merged[i] = worker.Output
		if worker.Placeholder != "" {
			merged[i] = map[string]any{"placeholder": worker.Placeholder, "not_run": true}
		}
		if worker.Status == status.WorkPassed || worker.Status == status.WorkSkipped || worker.Placeholder != "" {
			continue
		}
		workerCanceled := worker.Status == status.WorkCanceled && errors.Is(worker.Cause, context.Canceled)
		if result.Status == status.WorkPassed || (result.Status == status.WorkCanceled && !workerCanceled) {
			if workerCanceled {
				result.Status = status.WorkCanceled
			} else {
				result.Status = status.WorkFailed
			}
			result.Error = "fan-out member " + worker.Key + ": " + worker.Error
			if worker.Cause != nil {
				result.Cause = fmt.Errorf("fan-out member %s: %w", worker.Key, worker.Cause)
			} else {
				result.Cause = errors.New(result.Error)
			}
		}
	}
	result.Output = map[string]any{"items": merged, "merged": merged}
	return result
}

func decodeSlices(value any) ([]Slice, error) {
	if direct, ok := decodeDirectSlices(value); ok {
		return finalizeSlices(direct)
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	var nodes []json.RawMessage
	if err := json.Unmarshal(raw, &nodes); err != nil {
		return nil, fmt.Errorf("fan-out over must be a list: %w", err)
	}
	out := make([]Slice, len(nodes))
	for i, node := range nodes {
		var name string
		if json.Unmarshal(node, &name) == nil {
			out[i] = Slice{Dir: name}
		} else if err := json.Unmarshal(node, &out[i]); err != nil {
			return nil, err
		}
		if out[i].Key == "" {
			out[i].Key = "slice-" + textx.ShortHash(node, 12)
		}
	}
	return finalizeSlices(out)
}

func decodeDirectSlices(value any) ([]Slice, bool) {
	switch v := value.(type) {
	case []Slice:
		return slices.Clone(v), true
	case []string:
		out := make([]Slice, len(v))
		for i, name := range v {
			out[i] = Slice{Dir: name, Key: "slice-" + textx.ShortHash([]byte(`"`+name+`"`), 12)}
		}
		return out, true
	default:
		return nil, false
	}
}

func finalizeSlices(out []Slice) ([]Slice, error) {
	for i := range out {
		item := &out[i]
		if item.Key == "" {
			raw, _ := json.Marshal(item)
			item.Key = "slice-" + textx.ShortHash(raw, 12)
		}
		if !ids.StepKey(item.Key).IsValid() {
			return nil, fmt.Errorf("invalid fan-out key %q", item.Key)
		}
	}
	return out, nil
}

func (r *execution) prepareSlices(st skilldoc.Stage, items []Slice) ([]Slice, error) {
	seen := make(map[string]bool, len(items))
	canon := make(map[string]string, 4)
	for i := range items {
		item := &items[i]
		if seen[item.Key] {
			return nil, fmt.Errorf("duplicate fan-out key %s", item.Key)
		}
		seen[item.Key] = true
		prepared, err := r.prepareSlice(st, *item, canon)
		if err != nil {
			return nil, err
		}
		*item = prepared
		if !st.ReadOnly {
			if err := disjoint(*item, items[:i]); err != nil {
				return nil, err
			}
		}
	}
	return items, nil
}

func (r *execution) prepareSlice(st skilldoc.Stage, item Slice, canon map[string]string) (Slice, error) {
	if item.Workdir == "" && item.Dir != "" {
		if err := localPath(item.Dir); err != nil {
			return item, err
		}
		item.Workdir = filepath.Join(r.base.Workdir, item.Dir)
	}
	if item.Workdir == "" {
		item.Workdir = r.base.Workdir
	}
	canonical, ok := canon[item.Workdir]
	if !ok {
		var err error
		if canonical, err = fsx.Canonical(item.Workdir); err != nil {
			return item, err
		}
		canon[item.Workdir] = canonical
	}
	item.Workdir = canonical
	if len(item.Owns) == 0 && len(st.Owns) == 0 {
		if !st.ReadOnly {
			return item, fmt.Errorf("worker %s needs owns", item.Key)
		}
		return item, nil
	}
	var err error
	child := r.forSlice(item)
	if len(item.Owns) == 0 {
		item.Owns, err = child.resolveOwns(st)
	}
	if err != nil {
		return item, err
	}
	if !st.ReadOnly && len(item.Owns) == 0 {
		return item, fmt.Errorf("worker %s needs owns", item.Key)
	}
	return item, child.validateOwns(item.Owns)
}

func disjoint(item Slice, before []Slice) error {
	for _, other := range before {
		if order.PathsOverlap(item.Workdir, other.Workdir) {
			return fmt.Errorf("workers %s and %s overlap workdirs", other.Key, item.Key)
		}
		for _, a := range item.Owns {
			for _, b := range other.Owns {
				if order.PathsOverlap(a, b) {
					return fmt.Errorf("workers %s and %s overlap owns: %s / %s", other.Key, item.Key, a, b)
				}
			}
		}
	}
	return nil
}

func (r *execution) forSlice(item Slice) *execution {
	child := *r
	child.inputs = maps.Clone(r.inputs)
	child.reports = maps.Clone(r.reports)
	if child.reports == nil {
		child.reports = map[string]StageReport{}
	}
	maps.Copy(child.inputs, item.Input)
	child.inputs["item"], child.inputs["dir"] = item, item.Dir
	child.scope = maps.Clone(r.scope)
	child.scope["inputs"] = map[string]any(child.inputs)
	child.base = r.base
	child.base.Workdir = item.Workdir
	child.base.Abilities = append(slices.Clone(r.base.Abilities), subagents.AbilityPlan{
		Ability: subagents.AbilityFanOut, Asked: subagents.ViaHarness, Used: subagents.ViaHarness, Applied: true})
	return &child
}

func (r *execution) runSlice(ctx context.Context, st skilldoc.Stage, item Slice) StageReport {
	child := r.forSlice(item)
	child.base.Trace = childTrace(r.base.Trace, st.Key+"-"+item.Key)
	sctx, finishSession := r.forkSessionScope(ctx, st.Key+"-"+item.Key)
	child.sessionID = SessionFromContext(sctx)
	var rep StageReport
	if len(st.Steps) > 0 {
		rep = r.runSliceSteps(sctx, child, st, item)
	} else {
		child.path = append(slices.Clone(r.path), st.Key, item.Key)
		st.Kind, st.Owns = skilldoc.StageAgent, item.Owns
		rep = child.sliceAgent(sctx, st, item)
	}
	finishSession(rep.Status == status.WorkPassed && !rep.NotRun)
	return rep
}

func (r *execution) runSliceSteps(ctx context.Context, child *execution, st skilldoc.Stage, item Slice) StageReport {
	nextDepth := r.depth + 1
	nextPath := append(slices.Clone(r.path), st.Key, item.Key)
	if nextDepth > r.maxDepth() {
		return failedStage(item.Key, &SubWorkflowError{
			Path: nextPath, Stage: st.Key, Depth: nextDepth,
			Err: fmt.Errorf("max workflow depth %d exceeded", r.maxDepth()),
		}, false)
	}
	child.path, child.depth = nextPath, nextDepth
	doc := *r.doc
	doc.Stages = st.Steps
	child.doc = &doc
	report, err := child.run(ctx)
	result := StageReport{Key: item.Key, Status: report.Status, Output: workerOutput(report), Included: &report, Cause: err}
	if err != nil {
		result.Error = err.Error()
	}
	if result.Status == status.WorkPassed {
		result = child.checkOutput(ctx, st, result)
	}
	return applyPlaceholder(st, result, ctx, r.parallelPolicy())
}

func (r *execution) forkSessionScope(ctx context.Context, label string) (context.Context, func(commit bool)) {
	sf := SessionForkerFromContext(ctx)
	parentSID := r.sessionID
	if sf == nil || parentSID == "" {
		return ctx, func(bool) {}
	}
	childSID := parentSID + "__" + textx.ShortHash([]byte(parentSID+"/"+label), 10)
	if err := sf.ForkSession(parentSID, childSID); err != nil {
		return ctx, func(bool) {}
	}
	return WithSession(ctx, childSID), func(commit bool) {
		if commit {
			_ = sf.CommitSession(context.WithoutCancel(ctx), childSID, parentSID)
		} else {
			_ = sf.ClearSession(context.WithoutCancel(ctx), childSID)
		}
	}
}

// A nested worker's final producing stage is its hand-back; intermediate outputs remain in Included.
func workerOutput(report RunReport) any {
	for _, stage := range slices.Backward(report.Stages) {
		if stage.Status == status.WorkPassed && stage.Output != nil {
			return stage.Output
		}
	}
	return report.Outputs
}

func (r *execution) sliceAgent(ctx context.Context, st skilldoc.Stage, item Slice) StageReport {
	var result StageReport
	retries := r.retryLimit(st)
	for attempt := 0; ; attempt++ {
		result = r.agent(ctx, st, &item)
		if attempt >= retries || retryFinished(result, ctx) || !r.cooldown(ctx, item.Key, attempt) {
			break
		}
	}
	result.Key = item.Key
	return applyPlaceholder(st, result, ctx, r.parallelPolicy())
}

func applyPlaceholder(st skilldoc.Stage, result StageReport, ctx context.Context, policy ParallelPolicy) StageReport {
	if result.Status == status.WorkPassed || ctx.Err() != nil {
		return result
	}
	if st.OnFail.Then == "placeholder" {
		result.NotRun, result.Placeholder = true, st.OnFail.Text
	} else if st.OnFail.Then == "" && policy == ParallelBestEffort && result.Status != status.WorkBlocked {
		result.NotRun, result.Placeholder = true, "partial"
	}
	return result
}

func (r *execution) postOrder(ctx context.Context, st skilldoc.Stage) StageReport {
	var items []Slice
	var err error
	if r.engine.PostOrder != nil {
		items, err = r.engine.PostOrder(ctx, st, r.inputs)
	} else {
		dirs, found := r.scope.Lookup([]string{"scope", "dirs"})
		if !found {
			dirs, found = r.scope.Lookup([]string{"inputs", "dirs"})
		}
		if !found {
			return failedStage(st.Key, errors.New("post_order requires scope.dirs or a traversal hook"), false)
		}
		items, err = decodeSlices(dirs)
	}
	if err != nil {
		return failedStage(st.Key, err, false)
	}
	slices.SortStableFunc(items, func(a, b Slice) int { return depth(b.Dir) - depth(a.Dir) })
	result := StageReport{Key: st.Key, Status: status.WorkPassed}
	for _, item := range items {
		if item.Workdir == "" {
			item.Workdir = r.base.Workdir
		}
		child := r.forSlice(item)
		child.inputs["children"] = result.Workers
		child.scope[st.Key] = map[string]any{"interface": result.Workers}
		worker := child.sliceAgent(ctx, st, item)
		worker.Key = item.Key
		result.Workers = append(result.Workers, worker)
		if worker.Status != status.WorkPassed {
			result.Status, result.Error = worker.Status, worker.Error
			break
		}
	}
	result.Output = map[string]any{"items": result.Workers}
	return result
}

func depth(dir string) int {
	clean := filepath.ToSlash(filepath.Clean(dir))
	if clean == "." || clean == "/" {
		return 0
	}
	return strings.Count(strings.Trim(clean, "/"), "/") + 1
}

func childTrace(t subagents.Trace, key string) subagents.Trace {
	if t.Run != "" {
		t.Order = t.Run.Order(ids.OrderKey("child-" + textx.ShortHash([]byte(string(t.Order)+"/"+key), 16)))
	}
	t.Stage, t.Step, t.Dispatch = "", "", ""
	return t
}
