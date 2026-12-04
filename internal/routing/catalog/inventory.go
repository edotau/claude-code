package catalog

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/ui/helptext"
	"github.com/edotau/claude-code/internal/routing/databricks/serving"
	"github.com/edotau/claude-code/internal/routing/models"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/route"
	"github.com/edotau/claude-code/internal/routing/served"
)

// Key identifies one served model without implying any field from another.
type Key struct {
	Provider string `json:"provider"`
	Profile  string `json:"profile"`
	Host     string `json:"host"`
	ModelID  string `json:"model_id"`
}

// Account formats k as <provider>·<profile>, matching providers.Provider.Account.
func (k Key) Account() string {
	if k.Provider == "" {
		return k.Profile
	}
	return k.Provider + "·" + k.Profile
}

// State describes whether a model is listed READY, unready, absent, or unverified.
type State string

const (
	StateReady    State = "ready"
	StateNotReady State = "not_ready"
	StateUnlisted State = "unlisted"
	StateUnknown  State = "unknown"
)

// Source names which store produced a ModelEntry.
type Source string

const (
	SourceServedCache Source = "served-cache"
	SourceSnapshot    Source = "snapshot"
	SourceLive        Source = "live"
	SourceOwnLogin    Source = "own-login"
	SourceStatic      Source = "static"
)

// ModelEntry is the canonical typed row for every model list and validation lookup.
type ModelEntry struct {
	Key
	Wire         string    `json:"wire"`
	State        State     `json:"state"`
	Valid        bool      `json:"valid"`
	Reason       string    `json:"reason,omitempty"`
	Agent        string    `json:"agent,omitempty"`
	Auth         string    `json:"auth,omitempty"`
	Task         string    `json:"task,omitempty"`
	Check        string    `json:"check,omitempty"`
	Dropped      bool      `json:"dropped,omitempty"`
	Fresh        bool      `json:"fresh"`
	FetchedAt    time.Time `json:"fetched_at,omitzero"`
	Source       Source    `json:"source"`
	AlsoOn       []Key     `json:"also_on,omitempty"`
	Name         string    `json:"name,omitempty"`
	UseCase      string    `json:"use_case,omitempty"`
	Capabilities string    `json:"capabilities,omitempty"`
	APITypes     []string  `json:"api_types,omitempty"`
	Context      int       `json:"context,omitempty"`
	Output       int       `json:"output,omitempty"`
}

// Target converts e into an overlay-safe route.Target (Route.Host is SSH-only and stays empty).
func (e ModelEntry) Target() route.Target {
	return route.Target{Provider: e.Provider, Profile: e.Profile, Model: e.ModelID}
}

// ProbeFailed reports an explicit failed/broken/missing probe; unprobed, ok, and transient stay false.
func (e ModelEntry) ProbeFailed() bool {
	return e.Check == serving.StatusFail || e.Check == serving.StatusBroken || e.Check == serving.StatusMissing
}

// PickerOK reports the unified picker rule: valid READY chat model, not owner-dropped, not probe-failed.
func (e ModelEntry) PickerOK() bool {
	return e.Valid && (e.Task == "" || e.Task == "llm/v1/chat") && !e.Dropped && !e.ProbeFailed()
}

// Cold records a queried profile that had no cached listing in the requested source.
type Cold struct {
	Key
	Hint string `json:"hint"`
}

// Query controls which profiles and store Inventory reads; zero values use all profiles, served-cache, and time.Now.
type Query struct {
	Profiles []string
	Source   Source
	Now      time.Time
}

// Inventory builds typed ModelEntry rows from cached stores without network I/O; cold profiles appear in cold.
func Inventory(ctx context.Context, reg *providers.Registry, q Query) ([]ModelEntry, []Cold) {
	if reg == nil {
		return nil, nil
	}
	profiles := q.Profiles
	if len(profiles) == 0 {
		profiles = reg.Names()
	}
	src := q.Source
	if src == "" {
		src = SourceServedCache
	}
	now := q.Now
	if now.IsZero() {
		now = time.Now()
	}
	var entries []ModelEntry
	var cold []Cold
	for _, name := range profiles {
		p := reg.Row(name)
		if p == nil {
			continue
		}
		rows, miss := profileInventory(ctx, p, src, now)
		entries = append(entries, rows...)
		if miss != nil {
			cold = append(cold, *miss)
		}
	}
	return fillAlsoOn(entries), cold
}

func profileInventory(ctx context.Context, p *providers.Provider, src Source, now time.Time) ([]ModelEntry, *Cold) {
	if p.Preset == providers.PresetDatabricks {
		return databricksInventory(ctx, p, src, now)
	}
	return staticInventory(p), nil
}

func providerKind(p *providers.Provider) string {
	return cmp.Or(p.Provider, p.Preset)
}

func databricksInventory(ctx context.Context, p *providers.Provider, src Source, now time.Time) ([]ModelEntry, *Cold) {
	prov, host := providerKind(p), p.EndpointHost()
	checks, _ := LoadCheckCacheFor(p.Name, host)
	dropped, _ := PickerDropped(p)
	dropSet := providers.MenuIDSet(dropped)
	if src == SourceSnapshot {
		snap, ok := serving.RecallCtx(ctx, p)
		if !ok || len(snap.Models) == 0 {
			return nil, coldRow(prov, p.Name, host)
		}
		fresh := !snap.DiscoveredAt.IsZero() && now.Sub(snap.DiscoveredAt) < serving.CacheTTL()
		return entriesFromInfos(p, snap.Models, SourceSnapshot, snap.DiscoveredAt, fresh, checks, dropSet), nil
	}
	s, ok := served.SharedHost(p.Name, host)
	if !ok || len(s.Models) == 0 {
		return nil, coldRow(prov, p.Name, host)
	}
	fresh := s.Fresh(now)
	return entriesFromServed(p, s, fresh, checks, dropSet), nil
}

func coldRow(prov, profile, host string) *Cold {
	return &Cold{
		Provider: prov, Profile: profile, Host: host,
		Hint: fmt.Sprintf("run 'claude-code models discover --profile %s --apply'", profile),
	}
}

func entriesFromServed(p *providers.Provider, s served.Served, fresh bool,
	checks map[string]serving.CheckResult, dropSet map[string]bool) []ModelEntry {
	prov, host, auth := providerKind(p), p.EndpointHost(), p.Auth.Method()
	out := make([]ModelEntry, 0, len(s.Models))
	for _, m := range s.Models {
		id := models.Strip1M(strings.TrimSpace(m.ID))
		if id == "" {
			continue
		}
		state := StateNotReady
		if m.IsReady() {
			state = StateReady
		}
		wire, ok, why := providers.WireFor(p, id)
		if !ok {
			wire = ""
		}
		out = append(out, ModelEntry{
			Provider:  prov,
			Profile:   p.Name,
			Host:      host,
			ModelID:   id,
			Wire:      wire,
			State:     state,
			Valid:     state == StateReady && wire != "" && why == "",
			Reason:    why,
			Auth:      auth,
			Task:      m.Task,
			Check:     checkStatus(checks, id),
			Dropped:   dropSet[providers.MenuID(id)],
			Fresh:     fresh,
			FetchedAt: s.FetchedAt,
			Source:    SourceServedCache,
			APITypes:  slices.Clone(m.APITypes),
			Context:   m.Context,
			Output:    m.Output,
		})
	}
	return out
}

func entriesFromInfos(p *providers.Provider, infos []providers.ModelInfo, src Source, fetched time.Time, fresh bool,
	checks map[string]serving.CheckResult, dropSet map[string]bool) []ModelEntry {
	prov, host, auth := providerKind(p), p.EndpointHost(), p.Auth.Method()
	out := make([]ModelEntry, 0, len(infos))
	for _, m := range infos {
		id := models.Strip1M(strings.TrimSpace(m.ID))
		if id == "" {
			continue
		}
		state := StateNotReady
		if m.Ready == "" || m.Ready == "READY" {
			state = StateReady
		}
		wire, ok, why := providers.WireFor(p, id)
		if !ok {
			wire = ""
		}
		out = append(out, ModelEntry{
			Provider:     prov,
			Profile:      p.Name,
			Host:         host,
			ModelID:      id,
			Wire:         wire,
			State:        state,
			Valid:        state == StateReady && wire != "" && why == "",
			Reason:       why,
			Auth:         auth,
			Task:         m.Task,
			Check:        checkStatus(checks, id),
			Dropped:      dropSet[providers.MenuID(id)],
			Fresh:        fresh,
			FetchedAt:    fetched,
			Source:       src,
			Name:         m.Name,
			UseCase:      m.UseCase,
			Capabilities: m.Capabilities,
			APITypes:     slices.Clone(m.APITypes),
			Context:      m.ContextToken,
			Output:       m.OutputToken,
		})
	}
	return out
}

// EntriesFromInfos builds ModelEntry rows for one profile's live or externally fetched listing.
func EntriesFromInfos(p *providers.Provider, infos []providers.ModelInfo, src Source, fetched time.Time) []ModelEntry {
	if p == nil {
		return nil
	}
	host := p.EndpointHost()
	checks, _ := LoadCheckCacheFor(p.Name, host)
	dropped, _ := PickerDropped(p)
	return entriesFromInfos(p, infos, src, fetched, true, checks, providers.MenuIDSet(dropped))
}

func staticInventory(p *providers.Provider) []ModelEntry {
	prov, host, auth := providerKind(p), p.EndpointHost(), p.Auth.Method()
	seen := make(map[string]bool, len(p.Models))
	var ids []string
	for _, raw := range p.Models {
		id := models.Strip1M(strings.TrimSpace(raw))
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]ModelEntry, 0, len(ids))
	for _, id := range ids {
		wire, ok, why := providers.WireFor(p, id)
		if !ok {
			wire = ""
		}
		out = append(out, ModelEntry{
			Provider: prov,
			Profile:  p.Name,
			Host:     host,
			ModelID:  id,
			Wire:     wire,
			State:    StateUnknown,
			Valid:    false,
			Reason:   why,
			Auth:     auth,
			Source:   SourceStatic,
		})
	}
	return out
}

func checkStatus(checks map[string]serving.CheckResult, id string) string {
	if r, ok := checks[ID(id)]; ok {
		return r.Status
	}
	if r, ok := checks[id]; ok {
		return r.Status
	}
	return ""
}

// fillAlsoOn attaches other READY rows serving the same model id, preserving entry order.
func fillAlsoOn(entries []ModelEntry) []ModelEntry {
	if len(entries) < 2 {
		return entries
	}
	byID := make(map[string][]Key, len(entries))
	for _, e := range entries {
		if e.State != StateReady {
			continue
		}
		k := ID(e.ModelID)
		byID[k] = append(byID[k], e.Key)
	}
	for i := range entries {
		others := byID[ID(entries[i].ModelID)]
		if len(others) == 0 {
			continue
		}
		var also []Key
		for _, k := range others {
			if k.Profile != entries[i].Profile {
				also = append(also, k)
			}
		}
		entries[i].AlsoOn = also
	}
	return entries
}

// View returns a copy of entries classified for agent; nil classify keeps existing Wire and Reason.
func View(entries []ModelEntry, agent string, classify func(ModelEntry) (wire, reason string)) []ModelEntry {
	out := make([]ModelEntry, len(entries))
	for i, e := range entries {
		e.Agent = agent
		if classify != nil {
			e.Wire, e.Reason = classify(e)
		}
		e.Valid = e.State == StateReady && e.Wire != "" && e.Reason == ""
		out[i] = e
	}
	return out
}

// Serving returns Keys of fresh READY (or static) entries matching model whose Profile is not in exclude.
func Serving(entries []ModelEntry, model string, exclude []string) []Key {
	model = models.Strip1M(strings.TrimSpace(model))
	if model == "" {
		return nil
	}
	seen := make(map[string]bool)
	var out []Key
	for _, e := range entries {
		ready := (e.State == StateReady && e.Fresh) || (e.Source == SourceStatic && e.State == StateUnknown)
		if !ready || seen[e.Profile] || slices.Contains(exclude, e.Profile) {
			continue
		}
		if matchesModel(e.ModelID, model) {
			seen[e.Profile] = true
			out = append(out, e.Key)
		}
	}
	return out
}

func matchesModel(listed, asked string) bool {
	if listed == asked || listed == models.DatabricksPrefix+asked || asked == models.DatabricksPrefix+listed {
		return true
	}
	return models.SameModel(listed, asked)
}

// Warm lists p's endpoints under a 20s timeout and writes the host-scoped served cache.
func Warm(ctx context.Context, p *providers.Provider) error {
	if p == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	infos, err := providers.ListModels(ctx, p)
	if err != nil {
		return err
	}
	return serving.WarmServedFor(p, infos, time.Now())
}

// WriteEntries prints entries as JSON or an aligned table with the seven canonical columns first.
func WriteEntries(w io.Writer, entries []ModelEntry, format string) error {
	if format == helptext.JSON {
		if entries == nil {
			entries = []ModelEntry{}
		}
		return helptext.WriteJSON(w, entries)
	}
	cols := [8]string{"PROVIDER", "PROFILE", "HOST", "MODEL_ID", "WIRE", "STATE", "VALID", "REASON"}
	rows := make([][8]string, len(entries))
	widths := [8]int{}
	for j, h := range cols {
		widths[j] = len(h)
	}
	for i, e := range entries {
		rows[i] = [8]string{e.Provider, e.Profile, e.Host, e.ModelID, e.Wire, string(e.State), validCell(e.Valid), e.Reason}
		for j, cell := range rows[i] {
			widths[j] = max(widths[j], len(cell))
		}
	}
	if err := writeRow(w, cols, widths); err != nil {
		return err
	}
	for _, r := range rows {
		if err := writeRow(w, r, widths); err != nil {
			return err
		}
	}
	return nil
}

func validCell(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func writeRow(w io.Writer, r [8]string, widths [8]int) error {
	line := fmt.Sprintf("%-*s  %-*s  %-*s  %-*s  %-*s  %-*s  %-*s  %s",
		widths[0], r[0], widths[1], r[1], widths[2], r[2], widths[3], r[3],
		widths[4], r[4], widths[5], r[5], widths[6], r[6], r[7])
	_, err := fmt.Fprintln(w, strings.TrimRight(line, " "))
	return err
}
