// Package table owns immutable routing defaults, ordered tier candidates and agent pins.
package table

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/edotau/claude-code/internal/core/route"
)

// TierEntry is one ordered candidate for a tier/pool; profiles come only from the closed inventory.
type TierEntry struct {
	Agent    route.AgentID    `json:"agent"`
	Provider route.ProviderID `json:"provider"`
	Model    route.ModelID    `json:"model"`
	Runner   route.Runner     `json:"runner,omitempty"`
	Effort   route.Effort     `json:"effort,omitempty"`
}

// Defaults indexes ordered candidates by tier then pool.
type Defaults map[route.Tier]map[route.Pool][]TierEntry

// Table is a snapshot. Rotation is advanced by the dispatch owner, never by a planning read.
type Table struct {
	pool       route.Pool
	classifier []string
	tiers      Defaults
	pins       map[route.AgentID]Pin
	fallbacks  map[route.AgentID][]Pin
	runners    []RunnerDefault
	pools      route.PoolCatalog
	cursor     uint64
}

// RunnerDefault makes one runner the default for a verified cell (agent, provider, model family) when a request
// names no runner. A row is added only with its evidence; a cell without a row keeps the agent's own runner.
type RunnerDefault struct {
	Agent    route.AgentID    `json:"agent"`
	Provider route.ProviderID `json:"provider"`
	Family   string           `json:"family"`
	Runner   route.Runner     `json:"runner"`
	Evidence string           `json:"evidence"` // the report that verified the cell
	Verified string           `json:"verified"` // the date of that report, YYYY-MM-DD
}

// RunnerDefault answers the default runner of a cell; false when the cell has no row.
func (t *Table) RunnerDefault(agent route.AgentID, provider route.ProviderID, family string) (route.Runner, bool) {
	if t == nil {
		return "", false
	}
	for _, d := range t.runners {
		if d.Agent == agent && d.Provider == provider && d.Family == family {
			return d.Runner, true
		}
	}
	return "", false
}

// WithRunnerDefaults returns a copy that carries rows; the receiver is unchanged.
func (t *Table) WithRunnerDefaults(rows []RunnerDefault) (*Table, error) {
	if err := validateRunnerDefaults(rows); err != nil {
		return nil, err
	}
	next := *t
	next.runners = slices.Clone(rows)
	return &next, nil
}

// RunnerDefaults returns every row, in file order; nil when the table's source named none (an empty list is not nil).
func (t *Table) RunnerDefaults() []RunnerDefault {
	if t == nil {
		return nil
	}
	return slices.Clone(t.runners)
}

func validateRunnerDefaults(rows []RunnerDefault) error {
	for _, d := range rows {
		if !d.Agent.Valid() || d.Provider == "" || d.Family == "" || !d.Runner.Valid() || d.Runner == route.RunnerAuto {
			return fmt.Errorf("routing table: invalid runner default %+v (want agent, provider, family and a concrete runner)", d)
		}
		if d.Evidence == "" || d.Verified == "" {
			return fmt.Errorf("routing table: runner default %s@%s/%s needs its evidence and date", d.Agent, d.Provider, d.Family)
		}
	}
	return nil
}

// LoadJSON reads {schema, pool, tiers, pins, fallbacks, runner_defaults, agent_pools, cursor}.
func LoadJSON(raw []byte) (*Table, error) {
	var doc struct {
		Schema     int                     `json:"schema"`
		Pool       route.Pool              `json:"pool"`
		Classifier []string                `json:"classifier"`
		Tiers      Defaults                `json:"tiers"`
		Pins       map[route.AgentID]Pin   `json:"pins"`
		Fallbacks  map[route.AgentID][]Pin `json:"fallbacks"`
		Runners    []RunnerDefault         `json:"runner_defaults"`
		Pools      route.PoolCatalog       `json:"agent_pools"`
		Cursor     uint64                  `json:"cursor"`
	}
	if len(bytes.TrimSpace(raw)) == 0 || bytes.TrimSpace(raw)[0] != '{' {
		return nil, errors.New("routing table must be a JSON object")
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("routing table: %w", err)
	}
	if doc.Schema != 0 && doc.Schema != 1 {
		return nil, fmt.Errorf("routing table: unsupported schema %d", doc.Schema)
	}
	if doc.Pool == "" {
		doc.Pool = route.PoolClaude
	}
	if !doc.Pool.Valid() {
		return nil, fmt.Errorf("routing table: invalid pool %q", doc.Pool)
	}
	if err := validateDefaults(doc.Tiers); err != nil {
		return nil, err
	}
	if !doc.Pools.Valid() {
		return nil, errors.New("routing table: invalid agent_pools topology")
	}
	t := &Table{
		pool: doc.Pool, classifier: slices.Clone(doc.Classifier),
		tiers: doc.Tiers, cursor: doc.Cursor, fallbacks: doc.Fallbacks, runners: doc.Runners, pools: doc.Pools.Clone(),
	}
	if err := validateFallbacks(doc.Fallbacks); err != nil {
		return nil, err
	}
	if err := validateRunnerDefaults(doc.Runners); err != nil {
		return nil, err
	}
	return t.WithPins(doc.Pins)
}

// Pools returns a deep copy of the configured pool catalog.
func (t *Table) Pools() route.PoolCatalog {
	if t == nil {
		return route.PoolCatalog{}
	}
	return t.pools.Clone()
}

// PoolTopology looks up name (or the catalog default when empty).
func (t *Table) PoolTopology(name string) (route.PoolTopology, bool) {
	if t == nil {
		return route.PoolTopology{}, false
	}
	return t.pools.Lookup(name)
}

// WithPools returns a copy of t carrying catalog; the receiver is unchanged.
func (t *Table) WithPools(c route.PoolCatalog) (*Table, error) {
	if !c.Valid() {
		return nil, errors.New("routing table: invalid agent_pools topology")
	}
	next := *t
	next.pools = c.Clone()
	return &next, nil
}

func validateDefaults(defaults Defaults) error {
	for tier, pools := range defaults {
		if !tier.Valid() {
			return fmt.Errorf("routing table: invalid tier %q", tier)
		}
		for pool, entries := range pools {
			if !pool.Valid() {
				return fmt.Errorf("routing table: invalid pool %q", pool)
			}
			if err := validateEntries(entries); err != nil {
				return fmt.Errorf("routing table %s/%s: %w", tier, pool, err)
			}
		}
	}
	return nil
}

func validateEntries(entries []TierEntry) error {
	for _, entry := range entries {
		p := Pin{Agent: entry.Agent, Provider: entry.Provider, Model: entry.Model,
			Runner: entry.Runner, Effort: entry.Effort}
		if err := validatePin(p); err != nil {
			return err
		}
	}
	return nil
}

// DefaultPool supplies the configured pool; an absent table considers all inventory entries.
func (t *Table) DefaultPool() route.Pool {
	if t == nil {
		return route.PoolAuto
	}
	return t.pool
}

// Classifier returns a copy of the configured classifier chain (e.g. ["jev", "fast"]).
func (t *Table) Classifier() []string {
	if t == nil {
		return nil
	}
	return slices.Clone(t.classifier)
}

// Entries returns a rotated copy; an auto pool's defaults apply when a pool has no explicit list.
func (t *Table) Entries(tier route.Tier, pool route.Pool) []TierEntry {
	if t == nil {
		return nil
	}
	entries, exists := t.tiers[tier][pool]
	if !exists {
		entries = t.tiers[tier][route.PoolAuto]
	}
	if len(entries) == 0 {
		return nil
	}
	start := int(t.cursor % uint64(len(entries)))
	out := slices.Clone(entries[start:])
	return append(out, entries[:start]...)
}

// WithCursor returns a new snapshot; callers persist this only when a dispatch commits its lead.
func (t *Table) WithCursor(cursor uint64) *Table {
	if t == nil {
		return &Table{pool: route.PoolAuto, cursor: cursor}
	}
	out := *t
	out.cursor = cursor
	return &out
}

// Cursor reads the rotation position without advancing it.
func (t *Table) Cursor() uint64 {
	if t == nil {
		return 0
	}
	return t.cursor
}
