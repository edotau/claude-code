package workflow

import (
	"fmt"
	"strings"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// AgentFactoryOptions configures a constructor-wired AgentFactory with zero global singletons.
type AgentFactoryOptions struct {
	AgentsDir string
	Roster    subagents.Roster
	Pool      *route.PoolTopology
	Resolve   RouteResolver
	Exec      Executor
	Drivers   []subagents.Driver
	Prepare   HopPreparer
	Base      subagents.LaunchSpec
	Memory    memo.Store
	Handler   subagents.AgentHandler
}

// AgentFactory constructs config-aware agents directly from agents/<name>.md definitions and wraps SubWorkflowAgents.
type AgentFactory struct {
	opts    AgentFactoryOptions
	roster  subagents.Roster
	handler subagents.AgentHandler
}

// NewAgentFactory creates an AgentFactory; nil Handler defaults to NewUnifiedAgentHandler.
func NewAgentFactory(opts AgentFactoryOptions) *AgentFactory {
	roster := opts.Roster
	if len(roster) == 0 {
		roster = LoadRosterDir(opts.AgentsDir)
	}
	handler := opts.Handler
	if handler == nil {
		handler = NewUnifiedAgentHandler(UnifiedHandlerConfig{
			Roster:    roster,
			AgentsDir: opts.AgentsDir,
			Pool:      opts.Pool,
			Resolve:   opts.Resolve,
			Exec:      opts.Exec,
			Drivers:   opts.Drivers,
			Prepare:   opts.Prepare,
			Base:      opts.Base,
		})
	}
	return &AgentFactory{opts: opts, roster: roster, handler: handler}
}

// EffectiveRoster returns the loaded agents/*.md roster slice.
func (f *AgentFactory) EffectiveRoster() subagents.Roster { return f.roster }

// CreateAgent loads agents/<name>.md into a ready-to-run ConfiguredAgent with its RoleConfig and AgentHandler bound.
func (f *AgentFactory) CreateAgent(name string) (*ConfiguredAgent, error) {
	return f.CreateAgentWithOverlay(name, route.Overlay{})
}

// CreateAgentWithOverlay loads agents/<name>.md and merges ov onto its resolved RoleConfig.
func (f *AgentFactory) CreateAgentWithOverlay(name string, ov route.Overlay) (*ConfiguredAgent, error) {
	key := strings.TrimSpace(name)
	if key == "" {
		return nil, fmt.Errorf("agent factory: empty agent name")
	}
	entry, ok := f.roster.Lookup(key)
	if !ok {
		ag := route.AgentID(strings.ToLower(key))
		if !ag.Valid() {
			return nil, fmt.Errorf("agent factory: unknown agent %q", name)
		}
		entry = subagents.RosterEntry{Name: string(ag)}
	} else if probs := entry.Validate(); len(probs) > 0 {
		return nil, fmt.Errorf("agent factory: invalid roster %q: %s", entry.Name, strings.Join(probs, "; "))
	}
	cfg := ResolveRoleConfig(f.roster, f.opts.Pool, entry.Name, "", route.Overlay{}, ov)
	cfg = withOverlay(cfg, ov)
	return NewConfiguredAgent(entry, cfg, f.roster, f.handler), nil
}

// WrapSubWorkflow wraps any Workflow[subagents.AgentState] as a SubWorkflowAgent inheriting factory memory and roster.
func (f *AgentFactory) WrapSubWorkflow(
	name, desc string, wf Workflow[subagents.AgentState], opts ...SubWorkflowAgentOption,
) *SubWorkflowAgent {
	all := make([]SubWorkflowAgentOption, 0, len(opts)+2)
	if f.opts.Memory != nil {
		all = append(all, WithSubAgentMemory(f.opts.Memory))
	}
	if entry, ok := f.roster.Lookup(name); ok {
		all = append(all, WithSubAgentRoster(entry), WithSubAgentConfig(RoleConfigFromRoster(entry)))
	}
	all = append(all, opts...)
	return NewSubWorkflowAgent(name, desc, wf, all...)
}
