package table

import (
	"fmt"
	"maps"
	"slices"

	"github.com/edotau/claude-code/internal/core/route"
)

// Pin is an agent's default target; an omitted profile permits any inventory profile of its provider.
type Pin struct {
	Agent    route.AgentID    `json:"agent"`
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile,omitempty"`
	Model    route.ModelID    `json:"model"`
	Runner   route.Runner     `json:"runner,omitempty"`
	Effort   route.Effort     `json:"effort,omitempty"`
}

// WithPins overlays validated agent pins without modifying the receiver or retaining the caller's map.
func (t *Table) WithPins(pins map[route.AgentID]Pin) (*Table, error) {
	out := &Table{pool: route.PoolAuto}
	if t != nil {
		*out = *t
	}
	out.pins = maps.Clone(out.pins)
	if out.pins == nil {
		out.pins = make(map[route.AgentID]Pin)
	}
	for agent, pin := range pins {
		if pin.Agent == "" {
			pin.Agent = agent
		}
		if pin.Agent != agent {
			return nil, fmt.Errorf("pin key %q disagrees with agent %q", agent, pin.Agent)
		}
		if err := validatePin(pin); err != nil {
			return nil, err
		}
		out.pins[agent] = pin
	}
	return out, nil
}

func validatePin(pin Pin) error {
	if !pin.Agent.Valid() || !pin.Provider.Valid() || !pin.Model.Valid() {
		return fmt.Errorf("invalid pin coordinates: %q/%q/%q", pin.Agent, pin.Provider, pin.Model)
	}
	if pin.Profile != "" && !pin.Profile.Valid() {
		return fmt.Errorf("pin %q: invalid profile %q", pin.Agent, pin.Profile)
	}
	return validateExecution(pin)
}

func validateExecution(pin Pin) error {
	if pin.Runner != "" && !pin.Runner.Valid() {
		return fmt.Errorf("pin %q: invalid runner %q", pin.Agent, pin.Runner)
	}
	if pin.Effort != "" && !pin.Effort.Valid() {
		return fmt.Errorf("pin %q: invalid effort %q", pin.Agent, pin.Effort)
	}
	return nil
}

func validateFallbacks(fallbacks map[route.AgentID][]Pin) error {
	for agent, pins := range fallbacks {
		if !agent.Valid() {
			return fmt.Errorf("invalid fallback agent %q", agent)
		}
		for i, pin := range pins {
			if pin.Agent == "" {
				pin.Agent = agent
			}
			if pin.Agent != agent {
				return fmt.Errorf("record fallback for %q names agent %q", agent, pin.Agent)
			}
			if err := validatePin(pin); err != nil {
				return err
			}
			pins[i] = pin
		}
	}
	return nil
}

// Pin returns one agent's configured default, if present.
func (t *Table) Pin(agent route.AgentID) (Pin, bool) {
	if t == nil {
		return Pin{}, false
	}
	pin, ok := t.pins[agent]
	return pin, ok
}

// Pins returns all pins in agent-name order, never map iteration order.
func (t *Table) Pins() []Pin {
	if t == nil {
		return nil
	}
	agents := slices.Sorted(maps.Keys(t.pins))
	out := make([]Pin, 0, len(agents))
	for _, agent := range agents {
		out = append(out, t.pins[agent])
	}
	return out
}

// Fallbacks returns the record's ordered same-agent fallbacks.
func (t *Table) Fallbacks(agent route.AgentID) []Pin {
	if t == nil {
		return nil
	}
	return slices.Clone(t.fallbacks[agent])
}
