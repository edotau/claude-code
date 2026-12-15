// Package subagents defines orchestration records and runtime contracts without I/O or global state.
package subagents

import (
	"cmp"
	"encoding/json"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
)

// BriefRole describes the work requested of an agent, independently of its route.
type BriefRole string

// Brief roles; a reviewer works like an author, with tools and edits on any runner.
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

// DispatchIDEnv names the dispatch a process runs inside; its record holds the trace and depth.
const DispatchIDEnv = "CLAUDE_CODE_DISPATCH_ID"

// OwnerEnv names the plan task a process works on; a session outside a plan task has none.
const OwnerEnv = "CLAUDE_CODE_OWNER"

// Trace retains work IDs, the plan task (Owner) stable across reruns, dispatch ancestry, level, and worker identity.
type Trace struct {
	Run        ids.RunID      `json:"run,omitempty"`
	Order      ids.OrderID    `json:"order,omitempty"`
	Owner      ids.TaskRef    `json:"owner,omitempty"`
	Stage      ids.StageID    `json:"stage,omitempty"`
	Step       ids.StepID     `json:"step,omitempty"`
	Dispatch   ids.DispatchID `json:"dispatch,omitempty"`
	Parent     ids.DispatchID `json:"parent,omitempty"`
	Root       ids.DispatchID `json:"root,omitempty"`
	Depth      int            `json:"depth,omitempty"`
	Level      int            `json:"level,omitempty"`
	Worker     bool           `json:"worker,omitempty"`
	Lane       ids.LaneName   `json:"lane,omitempty"`
	TaskKey    string         `json:"task_key,omitempty"`
	TakeoverOf ids.DispatchID `json:"takeover_of,omitempty"`
}

// Child advances depth and level by value under the same sub-tree root; the caller marks workers.
func (t Trace) Child(dispatch ids.DispatchID) Trace {
	if t.Root == "" {
		t.Root = cmp.Or(t.Dispatch, dispatch)
	}
	t.Parent = t.Dispatch
	t.Dispatch = dispatch
	t.Depth++
	t.Level++
	t.Worker = false
	t.TakeoverOf = ""
	return t
}

// HitKind names the record type an OwnerHit points at.
type HitKind string

// Owner hit kinds.
const (
	HitDispatch HitKind = "dispatch"
	HitRun      HitKind = "run"
	HitLane     HitKind = "lane"
	HitReceipt  HitKind = "receipt"
	HitCommit   HitKind = "commit"
	HitHandoff  HitKind = "handoff"
	HitReview   HitKind = "review"
)

// IsValid reports a defined hit kind.
func (k HitKind) IsValid() bool {
	switch k {
	case HitDispatch, HitRun, HitLane, HitReceipt, HitCommit, HitHandoff, HitReview:
		return true
	}
	return false
}

// OwnerHit is one record that carries the owner it was found under.
type OwnerHit struct {
	Kind   HitKind   `json:"kind"`
	ID     string    `json:"id"`
	At     time.Time `json:"at,omitzero"`
	Detail string    `json:"detail,omitempty"`
}

// OwnerTrace is the output of plan trace: every record found for one plan task.
type OwnerTrace struct {
	Schema int         `json:"schema"`
	Owner  ids.TaskRef `json:"owner"`
	Hits   []OwnerHit  `json:"hits"`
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
	Schema      int               `json:"schema"`
	ID          ids.RunID         `json:"id"`
	Kind        RunKind           `json:"kind"`
	Plan        ids.PlanID        `json:"plan,omitempty"`
	PlanPath    string            `json:"plan_path,omitempty"`
	Repo        string            `json:"repo"`
	Base        string            `json:"base"`
	Runner      string            `json:"runner"`
	RunnerPID   int               `json:"runner_pid,omitempty"`
	RunnerStart string            `json:"runner_start,omitempty"`
	Rev         int               `json:"rev"`
	Created     time.Time         `json:"created"`
	Status      status.WorkStatus `json:"status"` // snapshot of the owner's log, not the agent's self-report
	Route       route.Overlay     `json:"route,omitzero"`
	Budget      meter.BudgetSpec  `json:"budget,omitzero"`
	Orders      []Order           `json:"orders"`
	Edges       []Edge            `json:"edges"`
	Groups      []Group           `json:"groups,omitempty"`
	Waves       [][]ids.OrderKey  `json:"waves"`
	Collectors  []Collector       `json:"collectors,omitempty"`
	Gate        string            `json:"gate,omitempty"`
	Dirty       map[string]string `json:"dirty,omitempty"`
}

// UnmarshalJSON reads the legacy owner, owner_pid and owner_start keys when the runner keys are absent.
func (r *Run) UnmarshalJSON(b []byte) error {
	type plain Run
	var legacy struct {
		Owner      *string `json:"owner"`
		OwnerPID   *int    `json:"owner_pid"`
		OwnerStart *string `json:"owner_start"`
		Runner     *string `json:"runner"`
		RunnerPID  *int    `json:"runner_pid"`
		RunnerBeg  *string `json:"runner_start"`
	}
	if err := json.Unmarshal(b, (*plain)(r)); err != nil {
		return err
	}
	if err := json.Unmarshal(b, &legacy); err != nil {
		return err
	}
	if legacy.Runner == nil && legacy.Owner != nil {
		r.Runner = *legacy.Owner
	}
	if legacy.RunnerPID == nil && legacy.OwnerPID != nil {
		r.RunnerPID = *legacy.OwnerPID
	}
	if legacy.RunnerBeg == nil && legacy.OwnerStart != nil {
		r.RunnerStart = *legacy.OwnerStart
	}
	return nil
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
	Predecessors []OrderEvidence   `json:"predecessors,omitempty"`
	ID           ids.OrderID       `json:"id,omitempty"`
	Key          ids.OrderKey      `json:"key"`
	Title        string            `json:"title"`
	Phase        string            `json:"phase,omitempty"`
	Owns         []string          `json:"owns,omitempty"`
	After        []ids.OrderKey    `json:"after,omitempty"`
	Gates        []ids.GateKey     `json:"gates,omitempty"`
	Hold         string            `json:"hold,omitempty"`
	Flow         string            `json:"flow,omitempty"`
	Route        route.Overlay     `json:"route,omitzero"`
	Budget       meter.BudgetSpec  `json:"budget,omitzero"`
	Status       status.WorkStatus `json:"status,omitempty"`
	Lane         ids.LaneName      `json:"lane,omitempty"`
	BaseRef      string            `json:"base_ref,omitempty"`
	Verify       string            `json:"verify,omitempty"`
	Findings     string            `json:"findings,omitempty"`
	Brief        *Brief            `json:"brief,omitempty"`
	Manual       bool              `json:"manual,omitempty"`
	Inline       bool              `json:"inline,omitempty"`
}

type OrderEvidence struct {
	Identity  string       `json:"identity,omitempty"`
	Pending   bool         `json:"pending,omitempty"`
	Collector string       `json:"collector,omitempty"`
	Tip       string       `json:"tip,omitempty"`
	Schema    int          `json:"schema"`
	Key       ids.OrderKey `json:"key"`
	Commit    string       `json:"commit"`
	Check     string       `json:"check,omitempty"`
	Summary   string       `json:"summary,omitempty"`
	Unfixed   []string     `json:"unfixed,omitempty"`
	Decisions []string     `json:"decisions,omitempty"`
}

type Integration struct {
	Status    string `json:"status"`
	Partial   bool   `json:"partial"`
	Collector string `json:"collector,omitempty"`
	Reviewed  string `json:"reviewed,omitempty"`
	Landed    string `json:"landed,omitempty"`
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
	ActorPlan     Actor = "plan"
	ActorDispatch Actor = "dispatch"
	ActorReaper   Actor = "reaper"
	ActorLand     Actor = "land"
	ActorPerson   Actor = "person"
)

// IsValid reports a defined actor.
func (a Actor) IsValid() bool {
	switch a {
	case ActorPlan, ActorDispatch, ActorReaper, ActorLand, ActorPerson:
		return true
	}
	return false
}

// UnmarshalText reads the legacy "owner" actor as ActorPlan.
func (a *Actor) UnmarshalText(b []byte) error {
	if string(b) == "owner" {
		*a = ActorPlan
		return nil
	}
	*a = Actor(b)
	return nil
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
