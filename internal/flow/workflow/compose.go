package workflow

import (
	"maps"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// ParallelPolicy controls whether a parallel workflow fails on any member error or keeps partial results.
type ParallelPolicy string

const (
	ParallelAllMustPass ParallelPolicy = "all"
	ParallelFailFast    ParallelPolicy = "fail_fast"
	ParallelBestEffort  ParallelPolicy = "best_effort"
)

// Step describes one Go-authored stage for Sequential, Parallel, or DAG builders.
type Step struct {
	Key        string
	Kind       skilldoc.StageKind
	Use        string
	Include    string
	Prose      string
	AgentType  string
	PoolRole   route.PoolRole
	ReadOnly   bool
	Route      route.Overlay
	Timeout    time.Duration
	AutoMemory bool
	Uses       []string
	Handler    Handler
	Needs      []string
	When       string
	InputFrom  map[string]string
	OnFail     skilldoc.OnFail
}

// SubWorkflowStep creates a declarative include step referencing another workflow document.
func SubWorkflowStep(key, includePath string, needs ...string) Step {
	return Step{Key: key, Include: includePath, Needs: slices.Clone(needs)}
}

// AgentStep creates a declarative agent stage with an inline prompt.
func AgentStep(key, prose string, needs ...string) Step {
	return Step{Key: key, Kind: skilldoc.StageAgent, Prose: prose, ReadOnly: true, Needs: slices.Clone(needs)}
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
	doc, handlers := DAG(name, items...)
	doc.Front.Parallel = string(policy)
	return doc, handlers
}

// DAG builds a declarative skilldoc.Doc and matching handler map from Go-authored steps.
func DAG(name string, steps ...Step) (*skilldoc.Doc, map[string]Handler) {
	doc := &skilldoc.Doc{Name: name, Stages: make([]skilldoc.Stage, len(steps))}
	handlers := make(map[string]Handler, len(steps))
	for i, s := range steps {
		kind := s.Kind
		if kind == "" {
			kind = skilldoc.StageBuiltin
		}
		use := s.Use
		if use == "" && kind == skilldoc.StageBuiltin && s.Include == "" {
			use = s.Key
		}
		if s.Handler != nil && use != "" {
			handlers[use] = s.Handler
		}
		st := skilldoc.Stage{
			Key: s.Key, Kind: kind, Use: use, Include: s.Include, Prose: s.Prose,
			AgentType: s.AgentType, PoolRole: s.PoolRole,
			ReadOnly: s.ReadOnly, Route: s.Route, Timeout: s.Timeout, AutoMemory: s.AutoMemory,
			Uses: slices.Clone(s.Uses), Needs: slices.Clone(s.Needs), When: s.When,
			InputFrom: maps.Clone(s.InputFrom), OnFail: s.OnFail,
		}
		if s.When != "" {
			if w, err := skilldoc.ParseWhen(s.When); err == nil {
				st.Cond = &w
			}
		}
		doc.Stages[i] = st
	}
	return doc, handlers
}
