package pipeline

import (
	"errors"
	"fmt"

	"github.com/edotau/claude-code/internal/routing/agentconfig"
)

// Validate checks p's shape and derives every effective overlay, so a bad key or fence fails before any stage runs.
func (p Pipeline) Validate() error {
	if p.ID == "" {
		return errors.New("pipeline: id is required")
	}
	if len(p.Stages) == 0 {
		return fmt.Errorf("pipeline %s: at least one stage is required", p.ID)
	}
	// Checked alone: a stage that overrides a bad pipeline key would otherwise hide it from the merged check.
	if _, err := p.Overlay.Derive(agentconfig.Overlay{}, agentconfig.HopAppend); err != nil {
		return fmt.Errorf("pipeline %s: overlay: %w", p.ID, err)
	}
	seen := map[string]bool{}
	for i, st := range p.Stages {
		if err := validateStage(p.Overlay, st, seen); err != nil {
			return fmt.Errorf("pipeline %s: stage %d: %w", p.ID, i, err)
		}
		if st.OnFail == nil {
			continue
		}
		if err := validateRepair(p.Overlay, *st.OnFail, seen); err != nil {
			return fmt.Errorf("pipeline %s: stage %s: onFail: %w", p.ID, st.ID, err)
		}
	}
	return nil
}

// validateRepair checks one repair loop; seen is the pipeline's stage ids, which the repair stage joins.
func validateRepair(base agentconfig.Overlay, loop RepairLoop, seen map[string]bool) error {
	if loop.MaxRounds < 1 {
		return fmt.Errorf("maxRounds %d: want at least 1", loop.MaxRounds)
	}
	if loop.Repair.OnFail != nil {
		return errors.New("repair: a repair stage takes no onFail of its own")
	}
	if err := validateStage(base, loop.Repair, seen); err != nil {
		return fmt.Errorf("repair: %w", err)
	}
	return nil
}

// validateStage checks one stage against the pipeline overlay and records its id in seen.
func validateStage(base agentconfig.Overlay, st Stage, seen map[string]bool) error {
	switch {
	case st.ID == "":
		return errors.New("id is required")
	case seen[st.ID]:
		return fmt.Errorf("id %s is used twice", st.ID)
	case (st.Skill == "") == (st.Builtin == ""):
		return fmt.Errorf("%s: set exactly one of skill or builtin", st.ID)
	case len(st.Routes) > 0 && len(st.FanOut) > 0:
		return fmt.Errorf("%s: routes and fanOut are mutually exclusive", st.ID)
	case len(st.FanOut) > 0 && !st.ReadOnly:
		return fmt.Errorf("%s: a fanOut stage must be readOnly", st.ID)
	}
	seen[st.ID] = true
	if err := validateFanOut(st.FanOut); err != nil {
		return fmt.Errorf("%s: %w", st.ID, err)
	}
	if _, err := EffectiveFanOut(base, st); err != nil {
		return err
	}
	_, err := EffectiveRoutes(base, st)
	return err
}

func validateFanOut(dispatches []Dispatch) error {
	seen := map[string]bool{}
	for i, d := range dispatches {
		switch {
		case d.ID == "":
			return fmt.Errorf("fanOut %d: id is required", i)
		case seen[d.ID]:
			return fmt.Errorf("fanOut id %s is used twice", d.ID)
		case len(d.Routes) == 0:
			return fmt.Errorf("fanOut %s: at least one route is required", d.ID)
		}
		seen[d.ID] = true
	}
	return nil
}

// stageOverlay is base with the stage's overlay appended; Derive copies, so neither input changes.
func stageOverlay(base agentconfig.Overlay, st Stage) (agentconfig.Overlay, error) {
	eff, err := base.Derive(st.Overlay, agentconfig.HopAppend)
	if err != nil {
		return agentconfig.Overlay{}, fmt.Errorf("%s: overlay: %w", st.ID, err)
	}
	return eff, nil
}

// deriveRoutes lays each fallback delta over eff; label names the owner in errors.
func deriveRoutes(eff agentconfig.Overlay, deltas []agentconfig.Overlay, label string) ([]agentconfig.Overlay, error) {
	out := make([]agentconfig.Overlay, 0, len(deltas))
	for i, delta := range deltas {
		route, err := eff.Derive(delta, agentconfig.HopFallback)
		if err != nil {
			return nil, fmt.Errorf("%s: route %d: %w", label, i, err)
		}
		out = append(out, route)
	}
	return out, nil
}

// EffectiveRoutes is the stage's ordered candidate overlays; a stage without Routes yields its one stage overlay.
func EffectiveRoutes(base agentconfig.Overlay, stage Stage) ([]agentconfig.Overlay, error) {
	eff, err := stageOverlay(base, stage)
	if err != nil {
		return nil, err
	}
	if len(stage.Routes) == 0 {
		return []agentconfig.Overlay{eff}, nil
	}
	return deriveRoutes(eff, stage.Routes, stage.ID)
}

// EffectiveFanOut is the stage's fan-out dispatches in input order, each with its derived candidate overlays.
func EffectiveFanOut(base agentconfig.Overlay, stage Stage) ([]ResolvedDispatch, error) {
	eff, err := stageOverlay(base, stage)
	if err != nil {
		return nil, err
	}
	out := make([]ResolvedDispatch, 0, len(stage.FanOut))
	for _, d := range stage.FanOut {
		routes, err := deriveRoutes(eff, d.Routes, stage.ID+": fanOut "+d.ID)
		if err != nil {
			return nil, err
		}
		out = append(out, ResolvedDispatch{ID: d.ID, Focus: d.Focus, Routes: routes})
	}
	return out, nil
}
