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
	pool      route.Pool
	tiers     Defaults
	pins      map[route.AgentID]Pin
	fallbacks map[route.AgentID][]Pin
	cursor    uint64
}

// LoadJSON reads {schema, pool, tiers, pins, fallbacks, cursor}; omitted pool means claude.
func LoadJSON(raw []byte) (*Table, error) {
	var doc struct {
		Schema    int                     `json:"schema"`
		Pool      route.Pool              `json:"pool"`
		Tiers     Defaults                `json:"tiers"`
		Pins      map[route.AgentID]Pin   `json:"pins"`
		Fallbacks map[route.AgentID][]Pin `json:"fallbacks"`
		Cursor    uint64                  `json:"cursor"`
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
	t := &Table{pool: doc.Pool, tiers: doc.Tiers, cursor: doc.Cursor, fallbacks: doc.Fallbacks}
	if err := validateFallbacks(doc.Fallbacks); err != nil {
		return nil, err
	}
	return t.WithPins(doc.Pins)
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
