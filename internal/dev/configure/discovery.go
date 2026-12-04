package configure

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/driver/gemini"
	"github.com/edotau/claude-code/internal/routing/agentid"
	"github.com/edotau/claude-code/internal/routing/catalog"
	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// discovery.go is the one entry point that lists the models an agent can use on a profile.

// ModelMode is how fresh a read must be; Models turns it into each agent's own parameters.
type ModelMode int

const (
	RecallModels   ModelMode = iota // sealed snapshot, no identity call; a live listing only when none is remembered
	VerifiedModels                  // identity validated, then the snapshot or a live listing; nothing is written
	RefreshModels                   // identity validated, always a live listing, never a stale snapshot
)

// ModelQuery names whose models to list; every other parameter is set per agent inside Models.
type ModelQuery struct {
	Agent   string // a roster name
	Profile string // "" = the agent's pin, else the session profile
	Mode    ModelMode
}

// ModelResult is one discovery read; Provider, Raw and Snapshot serve callers that probe or seal.
type ModelResult struct {
	Agent   string               `json:"agent"`
	Profile string               `json:"profile,omitempty"`
	Models  []catalog.ModelEntry `json:"models"`

	Provider *providers.Provider   `json:"-"` // the resolved profile
	Raw      []providers.ModelInfo `json:"-"` // every row the source listed, before the agent filter
	Snapshot *serving.Snapshot     `json:"-"` // Verified and Refresh only: the snapshot a caller may seal
}

// CanDiscover reports whether DiscoverModels serves agent.
func CanDiscover(agent string) bool {
	return slices.Contains([]string{agentid.Claude, agentid.Codex, agentid.Copilot, agentid.OpenCode, agentid.Gemini}, agent)
}

// DiscoverModels lists q.Agent's models on q.Profile: one query and one result shape for every agent.
func DiscoverModels(ctx context.Context, q ModelQuery) (ModelResult, error) {
	res := ModelResult{Agent: q.Agent}
	if !CanDiscover(q.Agent) {
		return res, fmt.Errorf("discovery: unknown agent %q", q.Agent)
	}
	p, err := catalog.Profile(ctx, q.Agent, q.Profile)
	if q.Agent == agentid.Gemini { // agy lists its own models; a pinned gateway profile lists its served ones
		if err != nil {
			return res, fmt.Errorf("gemini profile: %w", err)
		}
		return geminiModels(ctx, res, p, q.Mode == RefreshModels)
	}
	if err != nil {
		return res, profileErr(q, err)
	}
	if p == nil {
		return res, profileErr(q, fmt.Errorf("no profile pinned for %s; pass --profile", q.Agent))
	}
	res.Provider, res.Profile = p, p.Name
	dialects := agent.SchemaFor(q.Agent).CLI.Dialects
	if q.Agent == agentid.Claude {
		dialects = []string{providers.ProtocolAnthropic}
	}
	return serve(ctx, res, q.Mode, dialects)
}

// geminiModels is agy's model list (p may be nil: no pinned profile).
func geminiModels(ctx context.Context, res ModelResult, p *providers.Provider, refresh bool) (ModelResult, error) {
	list, err := gemini.AgyModels(ctx, p, refresh)
	if p != nil {
		res.Provider, res.Profile = p, p.Name
	}
	res.Models = list
	return res, err
}

// profileErr keeps opencode sync's one-line resolve failure; every other read returns the cause.
func profileErr(q ModelQuery, err error) error {
	if q.Agent == agentid.OpenCode && q.Mode != RecallModels {
		return errors.New("cannot resolve profile; check the provider configuration")
	}
	return err
}

// serve is the shared serving read: Recall is catalog.Served, Verified and Refresh are serving.Discover.
func serve(ctx context.Context, res ModelResult, mode ModelMode, dialects []string) (ModelResult, error) {
	p := res.Provider
	if mode != RecallModels {
		snap, err := serving.Discover(ctx, p, mode == RefreshModels)
		if err != nil {
			return res, err
		}
		res.Snapshot, res.Raw = &snap, snap.Models
	} else if infos, _, _, err := catalog.Served(ctx, p); err != nil {
		return res, err
	} else {
		res.Raw = infos
	}
	fetched := time.Now().UTC()
	if res.Snapshot != nil && !res.Snapshot.DiscoveredAt.IsZero() {
		fetched = res.Snapshot.DiscoveredAt
	}
	src := catalog.SourceLive
	if res.Snapshot != nil {
		src = catalog.SourceSnapshot
	}
	usable := catalog.UsableIn(p, res.Raw, dialects)
	res.Models = catalog.View(catalog.EntriesFromInfos(p, usable, src, fetched), res.Agent, nil)
	return res, nil
}
