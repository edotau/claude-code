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
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/ansi"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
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
	note     string           // listing fetch state for the STATE text, e.g. a failed refresh cooling down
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
	_ = store.Close() // the registry is a copy; a close error cannot change the rows
	if err != nil {
		return failRuntime(streams, "gateway models", err)
	}
	doc := modelRows{Schema: modelRowsSchema, Rows: servedRows(reg, route.ProviderID(*provider), route.ProfileID(*profile))}
	if *format == "json" {
		return writeJSONExit(streams, doc)
	}
	formatModelRows(streams.Out, doc.Rows)
	return ExitOK
}

// servedRows reads each login's cached listing; a login with no listing has no rows, since nothing proves its models.
func servedRows(reg *registry.Registry, provider route.ProviderID, profile route.ProfileID) []modelRow {
	cache := dbxServedCache()
	now := time.Now().UTC()
	rows := []modelRow{}
	for _, spec := range reg.AllProviders() {
		if provider != "" && spec.ID != provider {
			continue
		}
		for _, prof := range reg.AllProfiles(spec.ID) {
			if profile != "" && prof.ID != profile {
				continue
			}
			entry, ok := cache.Entry(string(spec.ID.Login(prof.ID)))
			if !ok {
				continue
			}
			for _, m := range entry.Models {
				catalog := registry.CatalogModel(spec, m.ID)
				served := registry.ServedModel(spec, catalog)
				// A prefix provider lists served ids: one without the prefix is a workspace's own endpoint, served as is.
				if prefix, _ := spec.Options["model_prefix"].(string); prefix != "" && catalog == m.ID {
					served = m.ID
				}
				rows = append(rows, modelRow{
					Provider: spec.ID, Profile: prof.ID, Host: entry.Host, ModelID: catalog,
					Served: served, Wire: m.Wire, Ready: m.Ready, State: m.State,
					Fresh: entry.Fresh(now), note: listingNote(entry, now),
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
