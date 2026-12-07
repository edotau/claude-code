package cli

import (
	"context"
	"fmt"
	"path/filepath"

	"github.com/edotau/claude-code/internal/flow/workflow"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/tools/skilldoc"
)

// deadLoginNotes names each provider and profile the workflow routes to that has no usable login. It only informs:
// runtime preflight still decides, so a mark that has since healed never stops a pipeline here.
func deadLoginNotes(ctx context.Context, doc *skilldoc.Doc) []string {
	routes := workflow.Routes(doc)
	if len(routes) == 0 {
		return nil
	}
	store, _ := gateway.OpenVaultStore(ctx, "")
	if store != nil {
		defer func() { _ = store.Close() }()
	}
	reg, err := gateway.LoadProviderRegistry(store)
	if err != nil {
		return nil
	}
	logins, _ := inventory.NewStateStore(filepath.Join(paths.StateDir(), "providers", "login-state.json")).Load()
	acq := auth.NewAcquirer(store, nil)
	var notes []string
	seen := map[string]bool{}
	for _, nr := range routes {
		key := string(nr.Route.Provider)
		if nr.Route.Profile != "" {
			key += "/" + string(nr.Route.Profile)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if why := workflow.RouteLoginProblem(ctx, reg, acq, logins, nr.Route); why != "" {
			notes = append(notes, fmt.Sprintf("%s names %s, which has no usable login: %s", nr.Where, key, why))
		}
	}
	return notes
}
