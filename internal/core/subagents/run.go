// Package subagents defines orchestration records and runtime contracts without I/O or global state.
package subagents

import (
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

// BriefRole describes the work requested of an agent, independently of its route.
type BriefRole string

// Brief roles.
const (
	RoleAuthor       BriefRole = "author"
	RoleReviewer     BriefRole = "reviewer"
	RoleResearcher   BriefRole = "researcher"
	RolePlanner      BriefRole = "planner"
	RoleOrchestrator BriefRole = "orchestrator"
	RoleRepair       BriefRole = "repair"
)

// IsValid reports a defined brief role.
func (r BriefRole) IsValid() bool {
	switch r {
	case RoleAuthor, RoleReviewer, RoleResearcher, RolePlanner, RoleOrchestrator, RoleRepair:
		return true
	}
	return false
}

// Trace uses full path IDs; standalone dispatches may omit the run, order, stage and step.
type Trace struct {
	Run        ids.RunID      `json:"run,omitempty"`
	Order      ids.OrderID    `json:"order,omitempty"`
	Stage      ids.StageID    `json:"stage,omitempty"`
	Step       ids.StepID     `json:"step,omitempty"`
	Dispatch   ids.DispatchID `json:"dispatch,omitempty"`
	Parent     ids.DispatchID `json:"parent,omitempty"`
	Lane       ids.LaneName   `json:"lane,omitempty"`
	TakeoverOf ids.DispatchID `json:"takeover_of,omitempty"`
}

// Child derives a sub-dispatch trace by value, retaining the owning step and lane.
func (t Trace) Child(dispatch ids.DispatchID) Trace {
	t.Parent = t.Dispatch
	t.Dispatch = dispatch
	t.TakeoverOf = ""
	return t
}

// RunKind names the source of a run's work definitions.
type RunKind string

// Run kinds.
const (
	RunPlan     RunKind = "plan"
	RunBatch    RunKind = "batch"
	RunPipeline RunKind = "pipeline"
	RunReview   RunKind = "review"
	RunLoop     RunKind = "loop"
)

// IsValid reports a defined run kind.
func (k RunKind) IsValid() bool {
	switch k {
	case RunPlan, RunBatch, RunPipeline, RunReview, RunLoop:
		return true
	}
	return false
}

// Run is a namespace of work; Waves are computed from Edges, never authored.
type Run struct {
	Schema     int               `json:"schema"`
	ID         ids.RunID         `json:"id"`
	Kind       RunKind           `json:"kind"`
	Plan       ids.PlanID        `json:"plan,omitempty"`
	PlanPath   string            `json:"plan_path,omitempty"`
	Repo       string            `json:"repo"`
	Base       string            `json:"base"`
	Owner      string            `json:"owner"`
	OwnerPID   int               `json:"owner_pid,omitempty"`
	OwnerStart string            `json:"owner_start,omitempty"`
	Rev        int               `json:"rev"`
	Created    time.Time         `json:"created"`
	Status     status.WorkStatus `json:"status"` // snapshot of the owner's log, not the agent's self-report
	Route      route.Overlay     `json:"route,omitzero"`
	Budget     meter.BudgetSpec  `json:"budget,omitzero"`
	Orders     []Order           `json:"orders"`
	Edges      []Edge            `json:"edges"`
	Groups     []Group           `json:"groups,omitempty"`
	Waves      [][]ids.OrderKey  `json:"waves"`
	Collectors []Collector       `json:"collectors,omitempty"`
	Gate       string            `json:"gate,omitempty"`
	Dirty      map[string]string `json:"dirty,omitempty"`
}

// Group records an ownership-overlap component, not a concurrency slot.
type Group struct {
	Key     ids.GroupKey   `json:"key"`
	Members []ids.OrderKey `json:"members"`
	Paths   []string       `json:"paths"`
}

// Collector names the lane that gathers a phase's member lanes.
type Collector struct {
	Phase   string         `json:"phase"`
	Lane    ids.LaneName   `json:"lane"`
	Members []ids.LaneName `json:"members"`
}

// Order is one authored work definition; ID and Status may be filled by a runtime projection.
type Order struct {
	ID       ids.OrderID       `json:"id,omitempty"`
	Key      ids.OrderKey      `json:"key"`
	Title    string            `json:"title"`
	Phase    string            `json:"phase,omitempty"`
	Owns     []string          `json:"owns,omitempty"`
	After    []ids.OrderKey    `json:"after,omitempty"`
	Gates    []ids.GateKey     `json:"gates,omitempty"`
	Hold     string            `json:"hold,omitempty"`
	Flow     string            `json:"flow,omitempty"`
	Stages   []Stage           `json:"stages"`
	Route    route.Overlay     `json:"route,omitzero"`
	Budget   meter.BudgetSpec  `json:"budget,omitzero"`
	Status   status.WorkStatus `json:"status,omitempty"`
	Lane     ids.LaneName      `json:"lane,omitempty"`
	BaseRef  string            `json:"base_ref,omitempty"`
	Verify   string            `json:"verify,omitempty"`
	Findings string            `json:"findings,omitempty"`
	Brief    string            `json:"brief,omitempty"`
	Manual   bool              `json:"manual,omitempty"`
	Inline   bool              `json:"inline,omitempty"`
}

// StageKind distinguishes an agent skill from an in-process handler.
type StageKind string

// Stage kinds.
const (
	StageSkill   StageKind = "skill"
	StageBuiltin StageKind = "builtin"
)

// IsValid reports a defined stage kind.
func (k StageKind) IsValid() bool { return k == StageSkill || k == StageBuiltin }

// Stage is one purpose in an order; a missing Steps list denotes a single main step.
type Stage struct {
	ID        ids.StageID       `json:"id,omitempty"`
	Key       ids.StageKey      `json:"key"`
	Kind      StageKind         `json:"kind"`
	Use       string            `json:"use"`
	Prompt    string            `json:"prompt,omitempty"`
	Role      BriefRole         `json:"role,omitempty"`
	ReadOnly  bool              `json:"read_only,omitempty"` // required for fan-out; checked by the flow decoder
	Route     route.Overlay     `json:"route,omitzero"`
	Routes    []route.Overlay   `json:"routes,omitempty"`
	Budget    meter.BudgetSpec  `json:"budget,omitzero"`
	Abilities map[Ability]Via   `json:"abilities,omitempty"`
	Status    status.WorkStatus `json:"status,omitempty"`
	Steps     []StepDef         `json:"steps,omitempty"`
	OnFail    *Repair           `json:"on_fail,omitempty"`
	Repair    bool              `json:"repair,omitempty"`
	Uses      []string          `json:"uses,omitempty"`
}

// StepDef is an authored fan-out member; runtime rounds use Step instead.
type StepDef struct {
	Key    ids.StepKey     `json:"key"`
	Focus  string          `json:"focus,omitempty"`
	Routes []route.Overlay `json:"routes,omitempty"`
}

// RestartScope names what a repair asks the flow runner to repeat.
type RestartScope string

// Restart scopes; an absent scope is interpreted as stage by the flow runner.
const (
	RestartStage RestartScope = "stage"
	RestartStep  RestartScope = "step"
	RestartRest  RestartScope = "rest"
)

// IsValid reports a concrete restart scope.
func (s RestartScope) IsValid() bool {
	return s == RestartStage || s == RestartStep || s == RestartRest
}

// Repair refers to a sibling stage marked Repair, rather than nesting another stage definition.
type Repair struct {
	MaxRounds int          `json:"max_rounds"`
	Stage     ids.StageKey `json:"stage"`
	Scope     RestartScope `json:"scope,omitempty"`
}

// Step is one member of a stage round; only its last attempt may supply the accepted Outcome.
type Step struct {
	Trace    Trace             `json:"trace"`
	Status   status.WorkStatus `json:"status"`
	Attempts []ids.DispatchID  `json:"attempts"`
	Outcome  *Completion       `json:"outcome,omitempty"`
}

// EdgeKind names why the destination waits for the source.
type EdgeKind string

// Dependency kinds; indirect edges order waves without merging ownership groups.
const (
	EdgeBlockedBy EdgeKind = "blocked_by"
	EdgeGate      EdgeKind = "gate"
	EdgeOverlap   EdgeKind = "overlap"
	EdgeIndirect  EdgeKind = "indirect"
	EdgeSequence  EdgeKind = "sequence"
	EdgeRepair    EdgeKind = "repair"
	EdgeStacked   EdgeKind = "stacked"
	EdgeCollect   EdgeKind = "collect"
)

// IsValid reports a defined dependency kind.
func (k EdgeKind) IsValid() bool {
	switch k {
	case EdgeBlockedBy, EdgeGate, EdgeOverlap, EdgeIndirect, EdgeSequence, EdgeRepair, EdgeStacked, EdgeCollect:
		return true
	}
	return false
}

// EdgeSource distinguishes authored dependencies from derived ones.
type EdgeSource string

// Edge sources.
const (
	SourceAuthored EdgeSource = "authored"
	SourceComputed EdgeSource = "computed"
)

// IsValid reports a defined edge source.
func (s EdgeSource) IsValid() bool { return s == SourceAuthored || s == SourceComputed }

// Edge carries relative order, stage, gate or lane references according to Kind.
type Edge struct {
	From     string     `json:"from"`
	To       string     `json:"to"`
	Kind     EdgeKind   `json:"kind"`
	Source   EdgeSource `json:"source"`
	Evidence []string   `json:"evidence,omitempty"` // shared paths or importing symbols, including indirect edges
}

// Gate is a plan decision affecting only Blocks; it is not a hook safety gate.
type Gate struct {
	ID          ids.GateID        `json:"id,omitempty"`
	Key         ids.GateKey       `json:"key"`
	Question    string            `json:"question"`
	Options     []Option          `json:"options"`
	Recommended string            `json:"recommended,omitempty"`
	Blocks      []ids.OrderKey    `json:"blocks"`
	Status      status.GateStatus `json:"status"`
	Answer      string            `json:"answer,omitempty"`
	AnsweredAt  time.Time         `json:"answered_at,omitzero"`
	AnsweredBy  string            `json:"answered_by,omitempty"`
}

// Option is one lettered answer to an owner decision.
type Option struct {
	Letter string `json:"letter"`
	Text   string `json:"text"`
}

// Actor identifies who recorded a check or work transition.
type Actor string

// Actors.
const (
	ActorOwner    Actor = "owner"
	ActorDispatch Actor = "dispatch"
	ActorReaper   Actor = "reaper"
	ActorLand     Actor = "land"
	ActorPerson   Actor = "person"
)

// IsValid reports a defined actor.
func (a Actor) IsValid() bool {
	switch a {
	case ActorOwner, ActorDispatch, ActorReaper, ActorLand, ActorPerson:
		return true
	}
	return false
}

// Check is a harness judgment, distinct from an agent's own hand-back; not_run requires Reason.
type Check struct {
	Name     string         `json:"name"`
	Verdict  status.Verdict `json:"verdict"`
	Reason   string         `json:"reason,omitempty"`
	Command  string         `json:"command,omitempty"`
	Exit     int            `json:"exit"` // -1 when the command could not start
	MS       int64          `json:"ms,omitempty"`
	Evidence string         `json:"evidence,omitempty"`
	By       Actor          `json:"by"`
	At       time.Time      `json:"at"`
}
