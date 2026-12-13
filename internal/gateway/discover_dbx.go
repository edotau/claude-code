package gateway

import (
	"context"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
)

func dbxServedCache() *inventory.ServedCache {
	return inventory.NewServedCache(filepath.Join(paths.StateDir(), "providers", "served-cache.json"), 0)
}

// listedModels is a login's cached listing; nil when nothing is cached, which proves nothing about its models.
func listedModels(login string) []reach.ServedModel {
	listing, _, _ := dbxServedCache().Get(login, time.Now())
	return listing
}

// DatabricksDiscoverRequest scopes one Databricks model discovery run (serving and gateway groups).
type DatabricksDiscoverRequest struct {
	Acq               *auth.Acquirer // shared with the preceding check; nil mints tokens anew
	VaultPath         string
	Profile           route.ProfileID
	Full              bool // verify all workspace endpoints, not only catalog models
	All               bool // re-probe cells even when reach.db is fresh
	AllowedPrincipals map[route.ProfileID]map[reach.AuthKind]bool
	Progress          io.Writer // per-cell progress; nil is quiet
	ErrWriter         io.Writer // notes for skipped groups; nil is quiet
}

// DatabricksDiscoverReport is a discovery run's rows, its call and skip totals and the per-login summary text.
type DatabricksDiscoverReport struct {
	Rows    []reach.Check
	Called  int
	Skipped int
	Summary string
}

// DiscoverDatabricks runs model discovery on every Databricks group for the request's profiles and principals.
func DiscoverDatabricks(ctx context.Context, req DatabricksDiscoverRequest) (DatabricksDiscoverReport, error) {
	mode := discoverSubset
	if req.Full {
		mode = discoverFull
	}
	opt := discoverOpts{
		mode: mode, all: req.All, vaultPath: req.VaultPath, allowedPrincipals: req.AllowedPrincipals,
		progress: req.Progress, acq: req.Acq,
	}
	rows, counts, err := discoverTargetRows(ctx, req.ErrWriter, route.ProviderDatabricks, req.Profile, discoverAll, opt)
	if err != nil {
		return DatabricksDiscoverReport{}, err
	}
	rep := DatabricksDiscoverReport{Rows: rows}
	for _, c := range counts {
		if c != nil {
			rep.Called += c.called
			rep.Skipped += c.skipped
		}
	}
	var b strings.Builder
	writeDiscoverSummary(&b, rows, counts)
	rep.Summary = strings.TrimRight(b.String(), "\n")
	return rep, nil
}
