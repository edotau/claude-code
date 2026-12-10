package planning

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/flow/plan"
	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// TaskOutcome captures the typed result of executing one plan task inside a plan workflow.
type TaskOutcome struct {
	ID         ids.OrderKey          `json:"id"`
	Agent      workflow.AgentConfig  `json:"agent"`
	Status     status.WorkStatus     `json:"status"`
	SHA        string                `json:"sha,omitempty"`
	Summary    string                `json:"summary,omitempty"`
	Unfixed    []string              `json:"unfixed,omitempty"`
	Completion *subagents.Completion `json:"completion,omitempty"`
	Verified   bool                  `json:"verified,omitempty"`
}

// WorkflowState carries plan execution progress and outcomes through GoroutinesOrchestrator.
type WorkflowState struct {
	Doc      plan.PlanDoc
	Outcomes map[ids.OrderKey]TaskOutcome
	Order    []ids.OrderKey
	Report   workflow.GoroutinesReport
}

// TaskRunner executes one plan task using its resolved workflow.AgentConfig (agent, provider, and runner options).
type TaskRunner func(ctx context.Context, doc plan.PlanDoc, task plan.Task, agentCfg workflow.AgentConfig) (TaskOutcome, error)

// TaskVerifier runs an optional sequential verification step immediately after a task completes in its lane.
type TaskVerifier func(ctx context.Context, doc plan.PlanDoc, task plan.Task, outcome TaskOutcome) error

// TaskRouteFunc optionally inspects a finished task to skip downstream tasks or spawn dynamic follow-ups.
type TaskRouteFunc func(ctx context.Context, state WorkflowState, task plan.Task, outcome TaskOutcome) (workflow.RouteDecision[WorkflowState], error)

// WorkflowOptions configures slot capacity, agent/pool defaults, verification, ticking, and routing for plan execution.
type WorkflowOptions struct {
	MaxSlots  int
	Policy    workflow.ParallelPolicy
	Roster    subagents.Roster
	Pool      *route.PoolTopology
	BaseRoute route.Overlay
	Verify    TaskVerifier
	AutoTick  bool
	Route     TaskRouteFunc
}

// TaskAgentConfig resolves a plan Task's agent, provider overlay, and runner options via workflow/agent.go.
func TaskAgentConfig(
	roster subagents.Roster, pool *route.PoolTopology, base route.Overlay, t plan.Task,
) (workflow.AgentConfig, error) {
	ov := t.Order().Route
	agentType := cmp.Or(string(t.Agent), string(ov.Agent))
	var role route.PoolRole
	if !t.Inline && pool != nil {
		role = route.PoolRoleLeaf
	}
	if agentType == "" && role == "" {
		agentType = workflow.AgentTypeClaude
	}
	cfg := workflow.ResolveAgentConfig(roster, pool, agentType, role, base, ov)
	if !cfg.Route.Valid() {
		return cfg, fmt.Errorf("plan task %s: invalid route overlay", t.ID)
	}
	if !cfg.SupportsRunner(cfg.Route.Runner) {
		return cfg, fmt.Errorf("plan task %s: agent %q does not support runner %q", t.ID, cfg.AgentType, cfg.Route.Runner)
	}
	return cfg, nil
}

// NewWorkflow compiles doc into a reusable SubWorkflow backed by GoroutinesOrchestrator for mixed sequential and
// parallel slot-filling execution across agents, providers, and runners.
func NewWorkflow(
	doc plan.PlanDoc, run TaskRunner, opts WorkflowOptions,
) (*workflow.SubWorkflow[WorkflowState], error) {
	if run == nil {
		return nil, errors.New("plan workflow: task runner is required")
	}
	doneSet, activeSet := partitionPlanTasks(doc.Tasks)
	tasks, err := buildPlanGoroutineTasks(doc, run, opts, doneSet, activeSet)
	if err != nil {
		return nil, err
	}
	sched := workflow.NewGoroutinesOrchestrator("plan-"+string(doc.ID), workflow.GoroutinesConfig[WorkflowState]{
		MaxSlots:          opts.MaxSlots,
		Policy:            opts.Policy,
		UseContextLimiter: true,
		Clone:             cloneWorkflowState,
		Merge:             mergeWorkflowState,
	}, tasks...)
	wrapped := workflow.FuncWorkflow("plan-"+string(doc.ID), func(ctx context.Context, st WorkflowState) (WorkflowState, error) {
		if st.Doc.ID == "" {
			st.Doc = doc
		}
		if st.Outcomes == nil {
			st.Outcomes = map[ids.OrderKey]TaskOutcome{}
		}
		next, rep, err := sched.DispatchReport(ctx, st)
		next.Report = rep
		return next, err
	})
	return workflow.NewSubWorkflow("plan-"+string(doc.ID), wrapped), nil
}

func partitionPlanTasks(tasks []plan.Task) (doneSet, activeSet map[ids.OrderKey]bool) {
	doneSet = make(map[ids.OrderKey]bool, len(tasks))
	activeSet = make(map[ids.OrderKey]bool, len(tasks))
	for _, t := range tasks {
		st := plan.NormalizeStatus(t.Status)
		if st == status.WorkPassed {
			doneSet[t.ID] = true
			continue
		}
		if st != status.WorkCanceled && t.Hold == "" && !t.Manual {
			activeSet[t.ID] = true
		}
	}
	return doneSet, activeSet
}

func buildPlanGoroutineTasks(
	doc plan.PlanDoc, run TaskRunner, opts WorkflowOptions, doneSet, activeSet map[ids.OrderKey]bool,
) ([]workflow.GoroutineTask[WorkflowState], error) {
	var out []workflow.GoroutineTask[WorkflowState]
	for _, task := range doc.Tasks {
		if !activeSet[task.ID] {
			continue
		}
		agentCfg, err := TaskAgentConfig(opts.Roster, opts.Pool, opts.BaseRoute, task)
		if err != nil {
			return nil, err
		}
		after, err := resolvePlanAfter(task, doneSet, activeSet)
		if err != nil {
			return nil, err
		}
		gt := workflow.GoroutineTask[WorkflowState]{
			Key:      string(task.ID),
			Workflow: buildPlanTaskWorkflow(doc, task, agentCfg, run, opts),
			After:    after,
			Owns:     slices.Clone(task.Owns),
			Inline:   task.Inline,
			Wait: workflow.WaitSpec[WorkflowState]{
				Mode: workflow.WaitAll,
				When: planGatesReady(task, doc.Gates),
			},
			Route: planTaskRoute(task, opts.Route),
		}
		out = append(out, gt)
	}
	return out, nil
}

func resolvePlanAfter(t plan.Task, doneSet, activeSet map[ids.OrderKey]bool) ([]string, error) {
	var after []string
	for _, dep := range plan.Dependencies(t) {
		if doneSet[dep] {
			continue
		}
		if !activeSet[dep] {
			return nil, fmt.Errorf("plan task %s: dependency %s is canceled, held, or manual", t.ID, dep)
		}
		after = append(after, string(dep))
	}
	return after, nil
}

func buildPlanTaskWorkflow(
	doc plan.PlanDoc, task plan.Task, agentCfg workflow.AgentConfig, run TaskRunner, opts WorkflowOptions,
) workflow.Workflow[WorkflowState] {
	execStep := workflow.StepFunc("execute", func(ctx context.Context, st WorkflowState) (WorkflowState, error) {
		if opts.AutoTick && doc.Path != "" {
			_ = plan.Tick(doc.Path, string(task.ID), "", "")
		}
		out, err := run(ctx, doc, task, agentCfg)
		if err != nil {
			return st, err
		}
		out.ID = cmp.Or(out.ID, task.ID)
		out.Agent = agentCfg
		out.Status = cmp.Or(out.Status, status.WorkPassed)
		st = cloneWorkflowState(st)
		st.Outcomes[task.ID] = out
		return st, nil
	})
	if (opts.Verify == nil || task.Verify == "") && !opts.AutoTick {
		return workflow.FuncWorkflow(string(task.ID), execStep.Run)
	}
	steps := []workflow.SequentialStep[WorkflowState]{execStep}
	if opts.Verify != nil && task.Verify != "" {
		steps = append(steps, workflow.StepFunc("verify", func(ctx context.Context, st WorkflowState) (WorkflowState, error) {
			out := st.Outcomes[task.ID]
			if err := opts.Verify(ctx, doc, task, out); err != nil {
				return st, err
			}
			out.Verified = true
			st = cloneWorkflowState(st)
			st.Outcomes[task.ID] = out
			return st, nil
		}))
	}
	if opts.AutoTick && doc.Path != "" {
		steps = append(steps, workflow.StepFunc("tick", func(_ context.Context, st WorkflowState) (WorkflowState, error) {
			out := st.Outcomes[task.ID]
			if out.SHA != "" {
				return st, plan.Tick(doc.Path, string(task.ID), out.SHA, "")
			}
			return st, nil
		}))
	}
	return workflow.NewSequentialOrchestrator("task-"+string(task.ID), steps...)
}

func planGatesReady(task plan.Task, gates map[ids.GateKey]status.GateStatus) func(WorkflowState) bool {
	if len(task.Gates) == 0 {
		return nil
	}
	keys := slices.Clone(task.Gates)
	return func(st WorkflowState) bool {
		g := gates
		if len(st.Doc.Gates) > 0 {
			g = st.Doc.Gates
		}
		for _, k := range keys {
			if g[k] != status.GateAnswered && g[k] != status.GateDropped {
				return false
			}
		}
		return true
	}
}

func planTaskRoute(task plan.Task, fn TaskRouteFunc) workflow.RouteFunc[WorkflowState] {
	if fn == nil {
		return nil
	}
	return func(ctx context.Context, state WorkflowState, taskState WorkflowState) (workflow.RouteDecision[WorkflowState], error) {
		return fn(ctx, state, task, taskState.Outcomes[task.ID])
	}
}

func cloneWorkflowState(st WorkflowState) WorkflowState {
	cp := st
	cp.Outcomes = maps.Clone(st.Outcomes)
	if cp.Outcomes == nil {
		cp.Outcomes = map[ids.OrderKey]TaskOutcome{}
	}
	cp.Order = slices.Clone(st.Order)
	return cp
}

func mergeWorkflowState(
	_ context.Context, current WorkflowState, finished workflow.GoroutineTaskOutcome[WorkflowState],
) (WorkflowState, error) {
	current = cloneWorkflowState(current)
	for id, out := range finished.State.Outcomes {
		if _, existed := current.Outcomes[id]; !existed {
			current.Order = append(current.Order, id)
		}
		current.Outcomes[id] = out
	}
	return current, nil
}

// ToDoc compiles open PlanDoc tasks into a declarative skilldoc.Doc via workflow.DAG with resolved agent configs.
func ToDoc(
	doc plan.PlanDoc, roster subagents.Roster, pool *route.PoolTopology, base route.Overlay,
) (*skilldoc.Doc, error) {
	doneSet, activeSet := partitionPlanTasks(doc.Tasks)
	var steps []workflow.Step
	for _, task := range doc.Tasks {
		if !activeSet[task.ID] {
			continue
		}
		cfg, err := TaskAgentConfig(roster, pool, base, task)
		if err != nil {
			return nil, err
		}
		needs, err := resolvePlanAfter(task, doneSet, activeSet)
		if err != nil {
			return nil, err
		}
		steps = append(steps, workflow.Step{
			Key:       string(task.ID),
			Kind:      skilldoc.StageAgent,
			Prose:     task.Title,
			AgentType: cfg.AgentType,
			PoolRole:  cfg.Role,
			ReadOnly:  cfg.ReadOnly && len(task.Owns) == 0,
			Route:     cfg.Route,
			Uses:      cfg.Uses,
			Needs:     needs,
		})
	}
	dagDoc, _ := workflow.DAG(string(doc.ID), steps...)
	return dagDoc, nil
}

// AuthorState carries context across the Explore (+ optional gemini) -> Plan -> optional codex authoring workflow.
type AuthorState struct {
	Goal          string
	Targets       []string
	ScoutNotes    map[string]string
	DraftMarkdown string
	AuditVerdict  string
	Doc           plan.PlanDoc
}

// AuthorOptions configures the Explore, gemini, Plan, and codex agents used to author and audit a dated plan.
type AuthorOptions struct {
	Runtime      workflow.AgentRuntime
	DeepResearch bool
	Audit        bool
	ScoutOverlay route.Overlay
	PlanOverlay  route.Overlay
	AuditOverlay route.Overlay
}

// NewAuthorWorkflow composes Explore (+ optional parallel gemini) scouts -> Plan architect -> optional codex audit
// using workflow/agent.go roster definitions and runner options.
func NewAuthorWorkflow(opts AuthorOptions) *workflow.SubWorkflow[AuthorState] {
	exploreCfg := opts.Runtime.ResolveConfig(workflow.AgentTypeExplore, "", opts.ScoutOverlay)
	exploreWf := authorAgentStep("explore", opts.Runtime, exploreCfg, func(s AuthorState) string {
		return fmt.Sprintf("Scout codebase for plan goal: %s\nTargets: %s", s.Goal, strings.Join(s.Targets, ", "))
	}, func(s AuthorState, answer string) AuthorState {
		s = cloneAuthorState(s)
		s.ScoutNotes["explore"] = answer
		return s
	})
	branches := []workflow.ParallelBranch[AuthorState]{workflow.BranchWorkflow(exploreWf)}
	if opts.DeepResearch {
		geminiCfg := opts.Runtime.ResolveConfig(workflow.AgentTypeGemini, "", opts.ScoutOverlay)
		geminiWf := authorAgentStep("gemini", opts.Runtime, geminiCfg, func(s AuthorState) string {
			return fmt.Sprintf("Deep research for plan goal: %s\nTargets: %s", s.Goal, strings.Join(s.Targets, ", "))
		}, func(s AuthorState, answer string) AuthorState {
			s = cloneAuthorState(s)
			s.ScoutNotes["gemini"] = answer
			return s
		})
		branches = append(branches, workflow.BranchWorkflow(geminiWf))
	}
	scouts := workflow.NewParallelOrchestrator("plan-scouts", workflow.ParallelConfig[AuthorState]{
		Policy: workflow.ParallelBestEffort,
		Clone:  cloneAuthorState,
		Merge:  mergeAuthorScouts,
	}, branches...)
	planCfg := opts.Runtime.ResolveConfig(workflow.AgentTypePlan, "", opts.PlanOverlay)
	architect := authorAgentStep("architect", opts.Runtime, planCfg, formatArchitectPrompt, applyArchitectDraft)
	codexCfg := opts.Runtime.ResolveConfig(workflow.AgentTypeCodex, "", opts.AuditOverlay)
	auditWf := authorAgentStep("audit", opts.Runtime, codexCfg, func(s AuthorState) string {
		return "Audit drafted plan (READY | NEEDS CLARIFICATION):\n" + s.DraftMarkdown
	}, func(s AuthorState, answer string) AuthorState {
		s.AuditVerdict = strings.TrimSpace(answer)
		return s
	})
	auditStep := workflow.StepWorkflow(auditWf)
	auditStep.When = func(AuthorState) bool { return opts.Audit }
	return workflow.NewSequentialSubWorkflow("plan-author",
		workflow.StepWorkflow[AuthorState](scouts),
		workflow.StepWorkflow[AuthorState](architect),
		auditStep,
	)
}

func authorAgentStep(
	key string, rt workflow.AgentRuntime, cfg workflow.AgentConfig,
	promptFn func(AuthorState) string, applyFn func(AuthorState, string) AuthorState,
) workflow.Workflow[AuthorState] {
	return workflow.NewAgentWorkflow(key, rt, cfg,
		func(_ context.Context, st AuthorState) (workflow.AgentCall, error) {
			return workflow.AgentCall{Key: key, Config: cfg, Prompt: promptFn(st), ReadOnly: true}, nil
		},
		func(_ context.Context, st AuthorState, comp subagents.Completion) (AuthorState, error) {
			return applyFn(st, comp.Answer), nil
		},
	)
}

func cloneAuthorState(s AuthorState) AuthorState {
	s.Targets = slices.Clone(s.Targets)
	s.ScoutNotes = maps.Clone(s.ScoutNotes)
	if s.ScoutNotes == nil {
		s.ScoutNotes = map[string]string{}
	}
	return s
}

func mergeAuthorScouts(base AuthorState, results []workflow.ParallelBranchResult[AuthorState]) (AuthorState, error) {
	out := cloneAuthorState(base)
	for _, r := range results {
		if r.Err == nil {
			maps.Copy(out.ScoutNotes, r.State.ScoutNotes)
		}
	}
	return out, nil
}

func formatArchitectPrompt(s AuthorState) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Write a dated plan for goal: %s\n", s.Goal)
	for k, v := range s.ScoutNotes {
		fmt.Fprintf(&b, "\n## Scout (%s)\n%s\n", k, v)
	}
	return b.String()
}

func applyArchitectDraft(s AuthorState, answer string) AuthorState {
	s.DraftMarkdown = answer
	if doc, err := plan.Parse("draft.md", []byte(answer)); err == nil {
		s.Doc = doc
	}
	return s
}
