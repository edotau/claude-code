package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/cli/tui"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
)

// modelRowsSchema is the layout of `gateway models --format json`.
const modelRowsSchema = 1

// modelRow is one served model of one login: the one row shape for a model list, keyed by provider, profile and host.
type modelRow struct {
	Provider route.ProviderID `json:"provider"`
	Profile  route.ProfileID  `json:"profile"`
	Host     string           `json:"host,omitempty"`
	ModelID  route.ModelID    `json:"model_id"`
	Served   route.ModelID    `json:"served"`
	Wire     route.Wire       `json:"wire"`
	Ready    bool             `json:"ready"`
	State    string           `json:"state,omitempty"`
	Fresh    bool             `json:"fresh"`
	Task     string           `json:"task,omitempty"` // the listing's task type; a value without "chat" is not a chat model
	Limits   *modelLimits     `json:"limits,omitempty"`
	note     string           // listing fetch state for the STATE text, e.g. a failed refresh cooling down
}

// modelLimits holds both observations of a model's token limits, each under its source; neither replaces the other.
type modelLimits struct {
	Listed  tokenLimits `json:"listed,omitzero"`  // what the provider's own listing reported for this login
	Catalog tokenLimits `json:"catalog,omitzero"` // the catalog fact; the proxy caps output tokens by this one
}

// tokenLimits is one observation; zero means that source said nothing.
type tokenLimits struct {
	ContextWindow int `json:"context_window,omitempty"`
	MaxOutput     int `json:"max_output,omitempty"`
}

// limitsOf pairs the listing's numbers with the catalog's; nil when neither source has one.
func limitsOf(listed reach.ServedModel, cat *models.Catalog, id route.ModelID) *modelLimits {
	meta, _ := cat.Lookup(id)
	l := modelLimits{
		Listed:  tokenLimits{ContextWindow: listed.ContextWindow, MaxOutput: listed.MaxOutput},
		Catalog: tokenLimits{ContextWindow: meta.ContextWindow, MaxOutput: meta.MaxOutput},
	}
	if l == (modelLimits{}) {
		return nil
	}
	return &l
}

type modelRows struct {
	Schema int        `json:"schema"`
	Rows   []modelRow `json:"rows"`
}

const gatewayModelsLine = "claude-code gateway models [--provider P] [--profile P] [--format text|json]"

func runGatewayModels(ctx context.Context, args []string, streams IO) int {
	fs := flag.NewFlagSet("gateway models", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	provider := fs.String("provider", "", "only this provider")
	profile := fs.String("profile", "", "only this profile")
	format := fs.String("format", "text", "output format (text|json)")
	pos, code := parseFlags(fs, args, streams, usageLine(gatewayModelsLine))
	if code != -1 {
		return code
	}
	if code := checkTextJSON(streams, "gateway models", pos, *format); code != -1 {
		return code
	}
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return failRuntime(streams, "gateway models", err)
	}
	reg, err := loadProviderRegistry(store)
	cat, _ := loadModelCatalog(store) // without a catalog the rows carry the listing's limits alone
	_ = store.Close()                 // the registry is a copy; a close error cannot change the rows
	if err != nil {
		return failRuntime(streams, "gateway models", err)
	}
	doc := modelRows{Schema: modelRowsSchema, Rows: servedRows(reg, cat, route.ProviderID(*provider), route.ProfileID(*profile))}
	if *format == "json" {
		return writeJSONExit(streams, doc)
	}
	formatModelRows(streams.Out, doc.Rows)
	return ExitOK
}

// servedRows reads each login's cached listing; a login with no listing has no rows, since nothing proves its models.
func servedRows(reg *registry.Registry, cat *models.Catalog, provider route.ProviderID, profile route.ProfileID) []modelRow {
	cache := dbxServedCache()
	now := time.Now().UTC()
	rows := []modelRow{}
	for _, spec := range reg.AllProviders() {
		if provider != "" && spec.ID != provider {
			continue
		}
		for _, prof := range reg.Accounts(spec.ID) {
			if profile != "" && prof.ID != profile {
				continue
			}
			entry, ok := cache.Entry(string(spec.ID.Login(prof.ID)))
			if !ok {
				continue
			}
			for _, m := range entry.Models {
				catalog := registry.CatalogModel(spec, m.ID)
				rows = append(rows, modelRow{
					Provider: spec.ID, Profile: prof.ID, Host: entry.Host, ModelID: catalog,
					Served: registry.ServedIn(spec, catalog, entry.Models), Wire: m.Wire, Ready: m.Ready, State: m.State,
					Fresh: entry.Fresh(now), Task: m.Task, Limits: limitsOf(m, cat, catalog), note: listingNote(entry, now),
				})
			}
		}
	}
	slices.SortFunc(rows, func(a, b modelRow) int {
		return strings.Compare(string(a.Provider)+"\x00"+string(a.Profile)+"\x00"+string(a.ModelID),
			string(b.Provider)+"\x00"+string(b.Profile)+"\x00"+string(b.ModelID))
	})
	return rows
}

// listingNote names a failing listing refresh; the cached models stay served until a fetch succeeds.
func listingNote(entry inventory.ServedEntry, now time.Time) string {
	if entry.Failures == 0 {
		return ""
	}
	if !entry.CoolingDown(now) {
		return fmt.Sprintf("listing fetch failed %dx, retry due", entry.Failures)
	}
	return fmt.Sprintf("listing fetch failed %dx, retry in %s", entry.Failures, entry.RetryAt.Sub(now).Round(time.Second))
}

func formatModelRows(w io.Writer, rows []modelRow) {
	theme := tui.NewScreen(w).Theme()
	if len(rows) == 0 {
		fmt.Fprintln(w, theme.Dim("no served-model listing is cached; a route plan or `claude-code databricks check` fills it"))
		return
	}
	t := ansi.Table{Columns: []string{"PROVIDER", "PROFILE", "MODEL", "SERVED AS", "WIRE", "STATE"}, Theme: theme}
	for _, r := range rows {
		state := "ready"
		switch {
		case r.Task != "" && !strings.Contains(r.Task, "chat"):
			state = "not chat (" + r.Task + ")"
		case !r.Ready && r.State != "":
			state = r.State
		case !r.Ready:
			state = "not ready"
		}
		switch {
		case r.note != "":
			state += " (" + r.note + ")"
		case !r.Fresh:
			state += " (stale listing)"
		}
		t.Rows = append(t.Rows, []string{string(r.Provider), string(r.Profile), string(r.ModelID), string(r.Served), string(r.Wire), state})
	}
	writeLine(w, t.Render())
	fmt.Fprintln(w, theme.Dim(fmt.Sprintf("%d rows", len(rows))))
}
