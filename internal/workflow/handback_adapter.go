package workflow

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// DecodeHandback reads the final JSON object, not the human UNFIXED footer or a nested object within the payload.
func DecodeHandback(answer string) (map[string]any, error) {
	text := strings.TrimSpace(answer)
	if i := strings.LastIndexByte(text, '\n'); i >= 0 && strings.HasPrefix(strings.TrimSpace(text[i+1:]), "UNFIXED:") {
		text = text[:i]
	}
	raw, err := textx.DecodeJSONObject(text)
	if err != nil {
		if raw = textx.DecodeCall(text, "handback"); raw == nil {
			return nil, err
		}
	}
	var output map[string]any
	if err := json.Unmarshal(raw, &output); err != nil {
		return nil, err
	}
	return output, nil
}

func (r *execution) agent(ctx context.Context, st skilldoc.Stage, item *Slice) StageReport {
	spec, err := r.launchSpec(ctx, st, item)
	if err != nil {
		return failedStage(st.Key, err, false)
	}
	model := spec.Route.DisplayModel()
	var result StageReport
	for attempt := range 2 {
		spec.Trace.Dispatch = dispatchID(spec.Route.Agent)
		completion, err := r.runAgentStep(ctx, st.Key, model, spec)
		result = accumulateRetryMeters(r.accept(ctx, st, completion, err), result)
		if result.Model == "" {
			result.Model = model
		}
		if result.AgentType == "" {
			result.AgentType = spec.AgentType
		}
		if result.Provider == "" {
			result.Provider = cmp.Or(string(completion.Route.Provider), string(spec.Route.Provider))
		}
		if result.Runner == "" {
			result.Runner = cmp.Or(string(completion.Route.Runner), string(spec.Route.Runner))
		}
		result.LimitsHit = limitsReached(spec.Limits, completion)
		if !schemaFailed(result) || attempt == 1 || ctx.Err() != nil {
			break
		}
		spec.Prompt += "\nRepair the JSON hand-back only. Validation errors: " + result.Error
	}
	return result
}

func (r *execution) runAgentStep(ctx context.Context, stageKey, model string, spec subagents.LaunchSpec) (subagents.Completion, error) {
	if r.engine.OnEvent != nil {
		if sse, ok := r.exec.(subagents.StreamStepExecutor); ok {
			return sse.RunStepStream(ctx, spec, func(msg subagents.StreamMsg) {
				r.forwardDriverMsg(stageKey, spec.AgentType, string(spec.Route.Runner), model, msg)
			})
		}
	}
	return r.exec.RunStep(ctx, spec)
}

func (r *execution) forwardDriverMsg(stageKey, agentType, runner, model string, msg subagents.StreamMsg) {
	switch msg.Kind {
	case subagents.StreamText:
		if msg.Text != "" {
			r.emit(StreamEvent{Kind: EventStageDelta, Stage: stageKey, AgentType: agentType, Runner: runner, Model: model, Delta: msg.Text, At: msg.Timestamp})
		}
	case subagents.StreamThinking:
		if msg.Text != "" {
			r.emit(StreamEvent{Kind: EventStageThinking, Stage: stageKey, AgentType: agentType, Runner: runner, Model: model, Delta: msg.Text, At: msg.Timestamp})
		}
	case subagents.StreamUsage:
		if msg.Usage != nil {
			u := *msg.Usage
			r.emit(StreamEvent{Kind: EventStageUsage, Stage: stageKey, AgentType: agentType, Runner: runner, Model: model, Usage: &u, At: msg.Timestamp})
		}
	case subagents.StreamStatus:
		if msg.Text != "" {
			r.emit(StreamEvent{Kind: EventStageStatus, Stage: stageKey, AgentType: agentType, Runner: runner, Model: model, Delta: msg.Text, At: msg.Timestamp})
		}
	case subagents.StreamError:
		if msg.Text != "" {
			r.emit(StreamEvent{Kind: EventStageError, Stage: stageKey, AgentType: agentType, Runner: runner, Model: model, Error: msg.Text, At: msg.Timestamp})
		}
	case subagents.StreamToolUse:
		r.emit(StreamEvent{Kind: EventToolCall, Stage: stageKey, AgentType: agentType, Runner: runner, Model: model, ToolName: msg.ToolName, At: msg.Timestamp})
	case subagents.StreamToolResult:
		r.emit(StreamEvent{Kind: EventToolResult, Stage: stageKey, AgentType: agentType, Runner: runner, Model: model, ToolName: msg.ToolName, At: msg.Timestamp})
	}
}

func (r *execution) accept(ctx context.Context, st skilldoc.Stage, c subagents.Completion, err error) StageReport {
	if err != nil || c.Status != status.DispatchOK || len(c.ChildrenRunning) > 0 {
		return runnerFailure(st.Key, c, err)
	}
	output, decodeErr := completionOutput(c)
	result := StageReport{Key: st.Key, Status: status.WorkPassed, Model: c.Route.DisplayModel(), Completion: &c, Output: output}
	if decodeErr != nil {
		result.Status, result.Error = status.WorkFailed, decodeErr.Error()
		result.Checks = []subagents.Check{check("schema", status.VerdictFail, decodeErr.Error())}
		return result
	}
	c = adaptHandback(c, output)
	state := judgedStatus(c, st.Output.IsZero())
	if state != status.WorkPassed {
		result.Status, result.Error = state, "completion did not carry a passing hand-back and checks"
		return result
	}
	return r.checkOutput(ctx, st, result)
}

func runnerFailure(key string, c subagents.Completion, err error) StageReport {
	state := CompletionStatus(c, err)
	if err == nil {
		err = fmt.Errorf("runner ended %s: %s", c.Status, c.Error)
		if state == status.WorkCanceled {
			err = fmt.Errorf("%w: %w", err, context.Canceled)
		}
	}
	result := failedStage(key, err, true)
	result.Status, result.Model, result.Completion = state, c.Route.DisplayModel(), &c
	return result
}

func completionOutput(c subagents.Completion) (map[string]any, error) {
	output, err := DecodeHandback(c.Answer)
	if err != nil && len(c.Structured) > 0 {
		if structuredErr := json.Unmarshal(c.Structured, &output); structuredErr == nil {
			err = nil
		} else {
			err = errors.Join(err, structuredErr)
		}
	}
	if err == nil || c.Handback == nil {
		return output, err
	}
	raw, marshalErr := json.Marshal(c.Handback)
	if marshalErr != nil {
		return nil, errors.Join(err, marshalErr)
	}
	decodeErr := json.Unmarshal(raw, &output)
	return output, errors.Join(err, decodeErr)
}

// answerHandback recovers a missing plan-order hand-back from a successful completion answer.
func answerHandback(c subagents.Completion) subagents.Completion {
	if c.Handback != nil || c.Status != status.DispatchOK {
		return c
	}
	output, err := DecodeHandback(c.Answer)
	if err != nil {
		return c
	}
	return adaptHandback(c, output)
}

func adaptHandback(c subagents.Completion, output map[string]any) subagents.Completion {
	if c.Handback != nil {
		return c
	}
	raw, _ := json.Marshal(output)
	var hb subagents.Handback
	if json.Unmarshal(raw, &hb) == nil && hb.Status.IsValid() {
		c.Handback = &hb
	}
	return c
}

func judgedStatus(c subagents.Completion, requiresHandback bool) status.WorkStatus {
	if !requiresHandback && c.Handback == nil {
		c.Handback = &subagents.Handback{Status: status.HandbackDone}
	}
	return CompletionStatus(c, nil)
}

func (r *execution) checkOutput(ctx context.Context, st skilldoc.Stage, result StageReport) StageReport {
	var err error
	if !isJSONNormalized(result.Output) {
		raw, marshalErr := json.Marshal(result.Output)
		if marshalErr != nil {
			err = marshalErr
		} else {
			var norm any
			if err = json.Unmarshal(raw, &norm); err == nil {
				result.Output = norm
			}
		}
	}
	if err == nil {
		err = r.validateSchema(r.doc.Dir, st.Output, result.Output)
	}
	verdict := status.VerdictPass
	if err != nil {
		verdict = status.VerdictFail
		result.Status, result.Error, result.Cause = status.WorkFailed, err.Error(), err
	}
	if !st.Output.IsZero() {
		result.Checks = append(result.Checks, check("schema", verdict, result.Error))
	}
	if err != nil {
		return result
	}
	if needsChecker(st) {
		return r.extraChecks(ctx, st, result)
	}
	return result
}

func isJSONNormalized(v any) bool {
	switch x := v.(type) {
	case nil, string, bool, float64:
		return true
	case map[string]any:
		for _, val := range x {
			if !isJSONNormalized(val) {
				return false
			}
		}
		return true
	case []any:
		for _, item := range x {
			if !isJSONNormalized(item) {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (r *execution) extraChecks(ctx context.Context, st skilldoc.Stage, result StageReport) StageReport {
	if r.engine.Check == nil {
		for _, name := range st.Check {
			if name != "schema" {
				result.Checks = append(result.Checks, check(name, status.VerdictNotRun, "no checker registered"))
			}
		}
		return result
	}
	checks, err := r.engine.Check(ctx, st, result.Output)
	result.Checks = append(result.Checks, checks...)
	if err != nil {
		result.Status, result.Error, result.Cause = status.WorkFailed, err.Error(), err
	}
	byName := map[string]subagents.Check{}
	for _, c := range checks {
		byName[c.Name] = c
	}
	for _, name := range st.Check {
		if name == "schema" {
			continue
		}
		c, ok := byName[name]
		if !ok {
			c = check(name, status.VerdictNotRun, "checker did not report this check")
			result.Checks = append(result.Checks, c)
		}
		if c.Verdict != status.VerdictPass {
			result.Status = status.WorkFailed
			result.Cause = errors.Join(result.Cause, errors.New(c.Name+": "+c.Reason))
			result.Error = result.Cause.Error()
		}
	}
	return result
}

func needsChecker(st skilldoc.Stage) bool {
	for _, name := range st.Check {
		if name != "schema" {
			return true
		}
	}
	return false
}

func schemaFailed(result StageReport) bool {
	for _, c := range result.Checks {
		if c.Name == "schema" && c.Verdict == status.VerdictFail {
			return true
		}
	}
	return false
}

func check(name string, verdict status.Verdict, reason string) subagents.Check {
	return subagents.Check{Name: name, Verdict: verdict, Reason: reason, By: subagents.ActorPlan, At: time.Now().UTC()}
}

type compiledSchema struct {
	raw      []byte
	validate func(any) error
}

type schemaCache struct {
	mu    sync.RWMutex
	items map[string]compiledSchema
}

func newSchemaCache() *schemaCache {
	return &schemaCache{}
}

func (r *execution) compileSchema(dir string, ref skilldoc.SchemaRef) (compiledSchema, error) {
	if ref.IsZero() {
		return compiledSchema{}, nil
	}
	key := schemaCacheKey(dir, ref)
	if r.schemas != nil {
		r.schemas.mu.RLock()
		ent, ok := r.schemas.items[key]
		r.schemas.mu.RUnlock()
		if ok {
			return ent, nil
		}
	}
	if err := schemaPath(dir, ref); err != nil {
		return compiledSchema{}, err
	}
	schema, err := ref.Compile(dir)
	if err != nil || schema == nil {
		return compiledSchema{}, err
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		return compiledSchema{}, err
	}
	raw, err := json.Marshal(schema)
	if err != nil {
		return compiledSchema{}, err
	}
	ent := compiledSchema{raw: raw, validate: resolved.Validate}
	if r.schemas != nil {
		r.schemas.mu.Lock()
		if r.schemas.items == nil {
			r.schemas.items = make(map[string]compiledSchema)
		}
		r.schemas.items[key] = ent
		r.schemas.mu.Unlock()
	}
	return ent, nil
}

func (r *execution) validateSchema(dir string, ref skilldoc.SchemaRef, output any) error {
	if ref.IsZero() {
		return nil
	}
	ent, err := r.compileSchema(dir, ref)
	if err != nil || ent.validate == nil {
		return err
	}
	return ent.validate(output)
}

func schemaCacheKey(dir string, ref skilldoc.SchemaRef) string {
	if ref.Path != "" {
		return dir + "\x00path:" + ref.Path
	}
	keys := make([]string, 0, len(ref.Fields))
	for k := range ref.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(dir)
	b.WriteString("\x00fields:")
	for _, k := range keys {
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(ref.Fields[k])
		b.WriteByte(';')
	}
	return b.String()
}

func schemaPath(dir string, ref skilldoc.SchemaRef) error {
	if ref.Path == "" {
		return nil
	}
	if err := localPath(ref.Path); err != nil {
		return err
	}
	return contained(dir, filepath.Join(dir, ref.Path))
}

func stageTrace(t subagents.Trace, key string, item *Slice) subagents.Trace {
	if t.Run == "" {
		return t
	}
	if t.Order == "" {
		t.Order = t.Run.Order("workflow")
	}
	t.Stage = t.Order.Stage(ids.StageKey(key))
	step := ids.StepMain
	if item != nil {
		step = ids.StepKey(item.Key)
	}
	t.Step = t.Stage.Step(1, step)
	return t
}
