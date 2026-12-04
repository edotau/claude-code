// Package team holds proxy teams: which work kind a team serves, where it is hosted, its budget and overlay.
package team

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

// SchemaVersion is the proxy-teams document layout this package reads.
const SchemaVersion = 1

// Shared is the team served by the shared daemon when nothing more specific matches.
const Shared Name = "shared"

// Name names a team.
type Name string

// WorkKind is what a caller is doing; Of derives it in a fixed order.
type WorkKind string

// Work kinds.
const (
	KindInteractive WorkKind = "interactive"
	KindSingle      WorkKind = "single"
	KindLane        WorkKind = "lane"
	KindNested      WorkKind = "nested"
	KindCarried     WorkKind = "carried"
	KindGroup       WorkKind = "group"
	KindMemory      WorkKind = "memory"
)

// Host is where a team's proxy runs.
type Host string

// Team hosts.
const (
	HostDaemon   Host = "daemon"
	HostRun      Host = "run"
	HostDetached Host = "detached"
	HostAsk      Host = "ask"
)

// Lifetime is derived from Host and kept for display.
type Lifetime string

// Lifetimes, one per host.
const (
	LifeShared   Lifetime = "shared"
	LifeRun      Lifetime = "run"
	LifeStanding Lifetime = "standing"
	LifeAsk      Lifetime = "ask"
)

// Borrow says when a team serves another team's overflow.
type Borrow string

// Borrow modes.
const (
	BorrowNever Borrow = "never"
	BorrowIdle  Borrow = "idle"
	BorrowAny   Borrow = "any"
)

// LifetimeOf maps a host to its lifetime.
func LifetimeOf(h Host) Lifetime {
	switch h {
	case HostRun:
		return LifeRun
	case HostDetached:
		return LifeStanding
	case HostAsk:
		return LifeAsk
	}
	return LifeShared
}

// Team is one row of the proxy-teams document.
type Team struct {
	Name        Name          `json:"name"`
	Kinds       []WorkKind    `json:"kinds,omitempty"`
	Host        Host          `json:"host"`
	Lifetime    Lifetime      `json:"lifetime,omitempty"`
	Reserved    int           `json:"reserved,omitempty"` // 0-16
	Borrow      Borrow        `json:"borrow,omitempty"`
	Fallback    []Name        `json:"fallback,omitempty"`
	Default     bool          `json:"default,omitempty"`
	TokenBudget int64         `json:"token_budget,omitempty"` // per day; 0 = unbounded
	Overlay     route.Overlay `json:"overlay,omitzero"`       // routing selectors layered on the caller's ask
}

// Facts are the trace facts Of reads; interactive, group, memory, carried, nested, lane, else single.
type Facts struct {
	Interactive, Group, Memory, Carried, Nested, Lane bool
}

// Of derives the work kind in the fixed order.
func Of(f Facts) WorkKind {
	order := []struct {
		on   bool
		kind WorkKind
	}{
		{f.Interactive, KindInteractive}, {f.Group, KindGroup}, {f.Memory, KindMemory},
		{f.Carried, KindCarried}, {f.Nested, KindNested}, {f.Lane, KindLane},
	}
	for _, o := range order {
		if o.on {
			return o.kind
		}
	}
	return KindSingle
}

// Scope is one live scoped proxy record.
type Scope struct {
	Schema  int       `json:"schema"`
	Ref     string    `json:"ref"` // "<team>@<id>"
	Team    Name      `json:"team"`
	ID      string    `json:"id"`
	PID     int       `json:"pid"`
	Start   string    `json:"start"`
	Port    int       `json:"port"`
	Build   string    `json:"build,omitempty"`
	Started time.Time `json:"started"`
	Exe     string    `json:"exe,omitempty"`
	Host    Host      `json:"host"`
}

// RefOf builds a scope reference.
func RefOf(team Name, id string) string { return string(team) + "@" + id }

type document struct {
	Schema int    `json:"schema"`
	Teams  []Team `json:"teams"`
}

// Teams is the merged team table plus per-team token spend; it is safe for concurrent use.
type Teams struct {
	mu    sync.Mutex
	teams map[Name]Team
	spent map[Name]int64
	day   string
	now   func() time.Time
}

// Load merges defaults with an overlay by name; a nil overlay is allowed, and the shared team always exists.
func Load(defaultsJSON, overlayJSON []byte) (*Teams, error) {
	t := &Teams{teams: map[Name]Team{}, spent: map[Name]int64{}, now: time.Now}
	for _, raw := range [][]byte{defaultsJSON, overlayJSON} {
		if len(raw) == 0 {
			continue
		}
		if err := t.merge(raw); err != nil {
			return nil, err
		}
	}
	if _, ok := t.teams[Shared]; !ok {
		t.teams[Shared] = Team{Name: Shared, Host: HostDaemon, Lifetime: LifeShared, Borrow: BorrowAny, Default: true}
	}
	return t, nil
}

func (t *Teams) merge(raw []byte) error {
	var doc document
	if err := json.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("team: decode proxy-teams: %w", err)
	}
	if doc.Schema > SchemaVersion {
		return fmt.Errorf("team: proxy-teams schema %d is newer than %d", doc.Schema, SchemaVersion)
	}
	for _, row := range doc.Teams {
		if err := validate(row); err != nil {
			return err
		}
		row.Lifetime = LifetimeOf(row.Host)
		t.teams[row.Name] = row
	}
	return nil
}

func validate(row Team) error {
	switch {
	case row.Name == "":
		return errors.New("team: row without a name")
	case row.Reserved < 0 || row.Reserved > 16:
		return fmt.Errorf("team: %s reserved %d is outside 0-16", row.Name, row.Reserved)
	case row.TokenBudget < 0:
		return fmt.Errorf("team: %s token budget is negative", row.Name)
	case !row.Overlay.Valid():
		return fmt.Errorf("team: %s overlay has an invalid selector", row.Name)
	}
	switch row.Host {
	case HostDaemon, HostRun, HostDetached, HostAsk:
		return nil
	}
	return fmt.Errorf("team: %s host %q is unknown", row.Name, row.Host)
}

// Get returns one team.
func (t *Teams) Get(name Name) (Team, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	row, ok := t.teams[name]
	return row, ok
}

// Names lists team names sorted.
func (t *Teams) Names() []Name {
	t.mu.Lock()
	defer t.mu.Unlock()
	return slices.Sorted(maps.Keys(t.teams))
}

// Count is the number of teams.
func (t *Teams) Count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.teams)
}

// For returns the first team, by name, that lists kind, else the default team, else shared.
func (t *Teams) For(kind WorkKind) Team {
	t.mu.Lock()
	defer t.mu.Unlock()
	var fallback *Team
	for _, name := range slices.Sorted(maps.Keys(t.teams)) {
		row := t.teams[name]
		if slices.Contains(row.Kinds, kind) {
			return row
		}
		if row.Default && fallback == nil {
			fallback = &row
		}
	}
	if fallback != nil {
		return *fallback
	}
	return t.teams[Shared]
}

// Charge adds tokens to a team's local-day spend and reports whether it is still inside its budget.
func (t *Teams) Charge(name Name, tokens int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rollDay()
	t.spent[name] += max(tokens, 0)
	row := t.teams[name]
	return row.TokenBudget == 0 || t.spent[name] <= row.TokenBudget
}

// Remaining is the team's unspent local-day budget; -1 means unbounded.
func (t *Teams) Remaining(name Name) int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rollDay()
	row := t.teams[name]
	if row.TokenBudget == 0 {
		return -1
	}
	return max(row.TokenBudget-t.spent[name], 0)
}

func (t *Teams) rollDay() {
	day := t.now().Format(time.DateOnly)
	if day != t.day {
		t.day, t.spent = day, map[Name]int64{}
	}
}
