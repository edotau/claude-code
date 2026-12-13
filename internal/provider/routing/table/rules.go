// Package table owns immutable routing defaults, ordered tier candidates and agent pins.
package table

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"

	"github.com/google/jsonschema-go/jsonschema"

	"github.com/edotau/claude-code/internal/core/meter"
	"github.com/edotau/claude-code/internal/core/route"
)

// TierEntry is one ordered candidate for a tier/pool; profiles come only from the closed inventory.
type TierEntry struct {
	Agent    route.AgentID    `json:"agent"`
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile,omitempty"`
	Model    route.ModelID    `json:"model"`
	Runner   route.Runner     `json:"runner,omitempty"`
	Effort   route.Effort     `json:"effort,omitempty"`
}

// Defaults indexes ordered candidates by tier then pool.
type Defaults map[route.Tier]map[route.Pool][]TierEntry

// Table is a snapshot. Rotation is advanced by the dispatch owner, never by a planning read.
type Table struct {
	pool       route.Pool
	fallback   route.FallbackMode
	classifier []string
	tiers      Defaults
	pins       map[route.AgentID]Pin
	fallbacks  map[route.AgentID][]Pin
	runners    []RunnerDefault
	pools      route.PoolCatalog
	cursor     uint64
	// subscription holds the subscription-first billing bars and the leaf switch.
	subscription meter.SubscriptionPolicy
}

// Subscription returns the subscription-first billing policy; zero bars mean the defaults.
func (t *Table) Subscription() meter.SubscriptionPolicy {
	if t == nil {
		return meter.SubscriptionPolicy{}
	}
	return t.subscription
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
	if provider == route.ProviderAIGateway {
		return t.RunnerDefault(agent, route.ProviderDatabricks, family)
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

type tableDocument struct {
	Schema     int                     `json:"schema"`
	Pool       route.Pool              `json:"pool,omitempty"`
	Classifier []string                `json:"classifier,omitempty"`
	Fallback   route.FallbackMode      `json:"fallback,omitempty"`
	Tiers      Defaults                `json:"tiers,omitempty"`
	Pins       map[route.AgentID]Pin   `json:"pins,omitempty"`
	Fallbacks  map[route.AgentID][]Pin `json:"fallbacks,omitempty"`
	Runners    []RunnerDefault         `json:"runner_defaults,omitempty"`
	Pools      route.PoolCatalog       `json:"agent_pools,omitzero"`
	Cursor     uint64                  `json:"cursor,omitempty"`
	// Subscription tunes subscription-first billing: hold_at, leaf_below and the leaves switch.
	Subscription meter.SubscriptionPolicy `json:"subscription,omitzero"`
}

// SchemaJSON renders the JSON Schema for routing table documents via google/jsonschema-go.
func SchemaJSON() ([]byte, error) {
	s, err := jsonschema.For[tableDocument](nil)
	if err != nil {
		return nil, fmt.Errorf("routing table: build schema: %w", err)
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("routing table: marshal schema: %w", err)
	}
	return append(raw, '\n'), nil
}

// LoadJSON reads {schema, pool, tiers, pins, fallbacks, runner_defaults, agent_pools, cursor}, rejecting unknown keys.
func LoadJSON(raw []byte) (*Table, error) {
	var doc tableDocument
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil, errors.New("routing table must be a JSON object")
	}
	if err := decodeStrictTable(trimmed, &doc); err != nil {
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
	if doc.Fallback != "" && !doc.Fallback.Valid() {
		return nil, fmt.Errorf("routing table: invalid fallback %q", doc.Fallback)
	}
	if err := validateTableDoc(doc); err != nil {
		return nil, err
	}
	t := &Table{
		pool: doc.Pool, fallback: doc.Fallback, classifier: slices.Clone(doc.Classifier),
		tiers: doc.Tiers, cursor: doc.Cursor, fallbacks: doc.Fallbacks, runners: doc.Runners, pools: doc.Pools.Clone(),
		subscription: doc.Subscription,
	}
	return t.WithPins(doc.Pins)
}

func validateTableDoc(doc tableDocument) error {
	if err := validateDefaults(doc.Tiers); err != nil {
		return err
	}
	if !doc.Pools.Valid() {
		return errors.New("routing table: invalid agent_pools topology")
	}
	if err := validateFallbacks(doc.Fallbacks); err != nil {
		return err
	}
	if err := validateSubscription(doc.Subscription); err != nil {
		return err
	}
	return validateRunnerDefaults(doc.Runners)
}

// validateSubscription bounds the utilization bars to (0,1]; zero stays "unset" so Resolved supplies the default.
func validateSubscription(p meter.SubscriptionPolicy) error {
	bars := []struct {
		name string
		v    float64
	}{{"hold_at", p.HoldAt}, {"leaf_below", p.LeafBelow}}
	for _, b := range bars {
		if b.v < 0 || b.v > 1 {
			return fmt.Errorf("routing table: subscription.%s %g is outside (0,1]; write a utilization fraction such "+
				"as 0.95, or omit it for the default", b.name, b.v)
		}
	}
	if p.HoldAt > 0 && p.LeafBelow > 0 && p.HoldAt < p.LeafBelow {
		return fmt.Errorf("routing table: subscription.hold_at %g is below subscription.leaf_below %g; leaves must "+
			"leave the subscription before it is held", p.HoldAt, p.LeafBelow)
	}
	return nil
}

func decodeStrictTable(raw []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("unexpected trailing JSON content")
	}
	return nil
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

// WithMissingPoolTiers fills any (tier, pool) missing from t with shipped's list; existing lists stay untouched.
func (t *Table) WithMissingPoolTiers(shipped *Table) *Table {
	if t == nil || shipped == nil || len(shipped.tiers) == 0 {
		return t
	}
	merged := make(Defaults, len(t.tiers))
	for tier, pools := range t.tiers {
		cp := make(map[route.Pool][]TierEntry, len(pools))
		for pool, entries := range pools {
			cp[pool] = slices.Clone(entries)
		}
		merged[tier] = cp
	}
	changed := false
	for tier, pools := range shipped.tiers {
		if merged[tier] == nil {
			merged[tier] = map[route.Pool][]TierEntry{}
		}
		for pool, entries := range pools {
			if _, exists := merged[tier][pool]; !exists {
				merged[tier][pool] = slices.Clone(entries)
				changed = true
			}
		}
	}
	if !changed {
		return t
	}
	next := *t
	next.tiers = merged
	return &next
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
		if err := validatePin(Pin(entry)); err != nil {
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

// DefaultFallback supplies the configured policy when the request does not override it.
func (t *Table) DefaultFallback() route.FallbackMode {
	if t == nil || t.fallback == "" {
		return route.FallbackNone
	}
	return t.fallback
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
