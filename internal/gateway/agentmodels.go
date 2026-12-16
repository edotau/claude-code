package gateway

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/routing/models"
)

// codexEfforts is the harness effort scale in ascending order; a bundled level outside it is not a harness fact.
var codexEfforts = []route.Effort{route.EffortMinimal, route.EffortLow, route.EffortMedium, route.EffortHigh, route.EffortXHigh}

// verifiedModel is one verified responses-wire model: the plain id and the id it is served as.
type verifiedModel struct {
	id, served route.ModelID
}

// applyAgentModels limits a Codex-on-Databricks session's model list to the verified GPT models on the responses wire.
// Call it after the session's cells are known: in runLaunch after sessionCells, and in PrepareDispatchHop.
func applyAgentModels(ctx context.Context, t *launch.Target) error {
	if !t.Route.Provider.IsDatabricksWorkspace() || t.Agent != route.AgentCodex {
		return nil
	}
	if t.Route.Runner != "" && t.Route.Runner != route.RunnerCLI {
		return nil
	}
	profiles := cellProfiles(t.Cells)
	if len(profiles) == 0 && t.Route.Profile != "" {
		profiles = []route.ProfileID{t.Route.Profile}
	}
	rows, err := verifiedRows(ctx)
	if err != nil {
		return err
	}
	verified, err := verifiedFamilyModels(rows.checks, t.Route.Provider, t.Route.Surface, t.Agent, profiles, route.WireResponses)
	if err != nil {
		return err
	}
	cat, err := LoadModelCatalog(nil)
	if err != nil {
		return err
	}
	bin, err := vendorBinPath(t.Agent, "")
	if err != nil {
		return err
	}
	path, listed, err := writeCodexCatalog(ctx, bin, cat, verified)
	if err != nil {
		return err
	}
	if !slices.Contains(listed, t.Route.Model) {
		return fmt.Errorf("codex model %s has no complete catalog entry on databricks for %v; run claude-code gateway models --discover",
			t.Route.Model, profiles)
	}
	t.CodexCatalog = path
	t.CodexFlags = append(t.CodexFlags, "-c", "model_catalog_json="+strconv.Quote(path))
	return nil
}

func isDatabricksPoolGroup(group reach.Group) bool {
	return group == reach.GroupServing || group == reach.GroupGateway
}

// WriteVerifiedCodexCatalog writes a model_catalog_json covering every verified Databricks GPT responses model.
func WriteVerifiedCodexCatalog(ctx context.Context) (string, []route.ModelID, error) {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return "", nil, err
	}
	disabled := disabledDatabricksProfiles(ctx)
	var profiles []route.ProfileID
	for _, c := range rows.checks {
		if c.Cell.Provider == route.ProviderDatabricks && isDatabricksPoolGroup(c.Cell.Group) &&
			!disabled[c.Cell.Profile] && !slices.Contains(profiles, c.Cell.Profile) {
			profiles = append(profiles, c.Cell.Profile)
		}
	}
	verified, err := verifiedFamilyModels(rows.checks, route.ProviderDatabricks, "", route.AgentCodex, profiles, route.WireResponses)
	if err != nil {
		return "", nil, err
	}
	cat, err := LoadModelCatalog(nil)
	if err != nil {
		return "", nil, err
	}
	bin, err := vendorBinPath(route.AgentCodex, "")
	if err != nil {
		return "", nil, err
	}
	return writeCodexCatalog(ctx, bin, cat, verified)
}

// VerifiedDatabricksModels returns sorted unique verified Databricks serving model IDs usable by OpenCode.
func VerifiedDatabricksModels(ctx context.Context) ([]string, error) {
	rows, err := verifiedRows(ctx)
	if err != nil {
		return nil, err
	}
	disabled := disabledDatabricksProfiles(ctx)
	var ids []route.ModelID
	for _, c := range rows.checks {
		if c.Cell.Provider == route.ProviderDatabricks && isDatabricksPoolGroup(c.Cell.Group) &&
			!disabled[c.Cell.Profile] && !slices.Contains(ids, c.Cell.Model) {
			ids = append(ids, c.Cell.Model)
		}
	}
	slices.Sort(ids)
	out := make([]string, 0, len(ids))
	for _, id := range filterModelsForAgent(route.AgentOpencode, route.RunnerCLI, ids, nil) {
		out = append(out, string(id))
	}
	return out, nil
}

func disabledDatabricksProfiles(ctx context.Context) map[route.ProfileID]bool {
	snap, err := loadOverlaySnapshot(ctx, "")
	if err != nil || snap == nil || snap.reg == nil {
		return nil
	}
	out := map[route.ProfileID]bool{}
	for _, prof := range snap.reg.Accounts(route.ProviderDatabricks) {
		if prof.Disabled {
			out[prof.ID] = true
		}
	}
	return out
}

// Gateway routes retain gateway names; pooled routes prefer serving names when both surfaces verify a model.
func verifiedFamilyModels(
	checks []reach.Check, provider route.ProviderID, surface route.Surface,
	agent route.AgentID, profiles []route.ProfileID, wire route.Wire,
) ([]verifiedModel, error) {
	family := singleFamilyOf(agent, route.RunnerCLI)
	var out []verifiedModel
	for _, c := range checks {
		cell := c.Cell
		okRow := matchesVerifiedProfile(cell, provider, surface, profiles)
		if !okRow || modelFamilyOf(cell.Model, nil) != family || c.Wire != wire {
			continue
		}
		if idx := slices.IndexFunc(out, func(v verifiedModel) bool { return v.id == cell.Model }); idx >= 0 {
			if cell.Group == reach.GroupServing && c.Served != "" {
				out[idx].served = c.Served
			}
			continue
		}
		out = append(out, verifiedModel{id: cell.Model, served: c.Served})
	}
	slices.SortFunc(out, func(a, b verifiedModel) int { return strings.Compare(string(a.id), string(b.id)) })
	if len(out) == 0 {
		return nil, fmt.Errorf("no %s model is verified on %s for %v; run claude-code gateway models --discover --provider %s",
			family, provider, profiles, provider)
	}
	return out, nil
}

func matchesVerifiedProfile(cell reach.Cell, provider route.ProviderID, surface route.Surface, profiles []route.ProfileID) bool {
	if surface == route.SurfaceGateway || provider == route.ProviderAIGateway {
		return matchesAIGatewayProfile(cell, profiles)
	}
	return cell.Provider == route.ProviderDatabricks && isDatabricksPoolGroup(cell.Group) && slices.Contains(profiles, cell.Profile)
}

var codexBundledCache = fsx.NewStampCache[[]map[string]any](16, slices.Clone)

func readCodexBundledModels(ctx context.Context, bin string) ([]map[string]any, error) {
	resolved := bin
	if real, err := filepath.EvalSymlinks(bin); err == nil && real != "" {
		resolved = real
	}
	info, statErr := os.Stat(resolved)
	if statErr == nil {
		if cached, ok := codexBundledCache.Get(resolved, info.ModTime().UnixNano(), info.Size()); ok {
			return cached, nil
		}
	}
	raw, err := exec.CommandContext(ctx, bin, "debug", "models", "--bundled").Output()
	if err != nil {
		return nil, fmt.Errorf("codex bundled catalog: %w", err)
	}
	var bundled struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal(raw, &bundled); err != nil {
		return nil, fmt.Errorf("codex bundled catalog: %w", err)
	}
	if statErr == nil {
		codexBundledCache.Put(resolved, info.ModTime().UnixNano(), info.Size(), bundled.Models)
	}
	return bundled.Models, nil
}

// writeCodexCatalog writes the catalog codex reads from model_catalog_json and returns the ids it lists. A model's
// limits and reasoning range come from the harness catalog; the fields only codex knows come from codex's bundled entry
// of the same model. A model missing either is left out and logged. The file name carries a hash of the content.
func writeCodexCatalog(ctx context.Context, bin string, cat *models.Catalog, verified []verifiedModel) (string, []route.ModelID, error) {
	bundledModels, err := readCodexBundledModels(ctx, bin)
	if err != nil {
		return "", nil, err
	}
	var entries []map[string]any
	var listed []route.ModelID
	for _, v := range verified {
		e, err := codexEntry(v, cat, bundledModels, len(entries)+1)
		if err != nil {
			slog.Warn("codex catalog: model left out", "model", v.id, "reason", err)
			continue
		}
		entries, listed = append(entries, e), append(listed, v.id)
	}
	if len(entries) == 0 {
		return "", nil, fmt.Errorf("no verified model has a complete codex catalog entry; run claude-code gateway models --discover")
	}
	doc, err := json.Marshal(map[string]any{"models": entries})
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(doc)
	path := filepath.Join(paths.StateDir(), "codex", "catalog-"+hex.EncodeToString(sum[:6])+".json")
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Size() == int64(len(doc)) {
		return path, listed, nil
	}
	return path, listed, fsx.WriteAtomicNoSync(path, doc, 0o600)
}

// codexEntry builds one entry from harness facts, filling what the harness lacks from the same model's bundled entry.
func codexEntry(v verifiedModel, cat *models.Catalog, bundled []map[string]any, priority int) (map[string]any, error) {
	meta, known := cat.Lookup(v.id)
	if known && !meta.Reasoning {
		return nil, fmt.Errorf("harness catalog marks %s as not reasoning; codex needs a reasoning range", v.id)
	}
	src := bundledTwin(bundled, v.id)
	if src == nil {
		return nil, fmt.Errorf("codex bundles no entry for %s", v.id)
	}
	levels, err := reasoningLevels(src, meta.MinEffort)
	if err != nil {
		return nil, err
	}
	e := make(map[string]any, len(src))
	maps.Copy(e, src)
	e["slug"], e["display_name"] = string(v.id), string(cmp.Or(v.served, v.id))
	e["description"] = "Databricks endpoint " + string(v.served)
	if meta.ContextWindow > 0 {
		e["context_window"], e["max_context_window"] = meta.ContextWindow, meta.ContextWindow
	}
	e["supported_reasoning_levels"] = levels
	e["visibility"], e["priority"], e["upgrade"], e["availability_nux"] = "list", priority, nil, nil
	return e, nil
}

// bundledTwin finds codex's entry for the same model, or the nearest bundled GPT series template when unbundled.
func bundledTwin(bundled []map[string]any, id route.ModelID) map[string]any {
	want := string(id)
	for _, b := range bundled {
		slug, _ := b["slug"].(string)
		if strings.ReplaceAll(slug, ".", "-") == want {
			return b
		}
	}
	if !strings.HasPrefix(want, "gpt-") {
		return nil
	}
	wantParts := strings.Split(want, "-")
	var best map[string]any
	bestMatch := 1 // require at least "gpt-<major>" (2 shared tokens) before falling back to a series template
	for _, b := range bundled {
		slug, _ := b["slug"].(string)
		norm := strings.ReplaceAll(slug, ".", "-")
		if !strings.HasPrefix(norm, "gpt-") {
			continue
		}
		if n := sharedPrefixTokens(wantParts, strings.Split(norm, "-")); n > bestMatch {
			bestMatch, best = n, b
		}
	}
	return best
}

func sharedPrefixTokens(a, b []string) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

// reasoningLevels keeps the bundled levels on the harness scale at or above minEffort; the bundled default must remain.
func reasoningLevels(src map[string]any, minEffort route.Effort) ([]any, error) {
	all, _ := src["supported_reasoning_levels"].([]any)
	def, _ := src["default_reasoning_level"].(string)
	floor := slices.Index(codexEfforts, minEffort)
	var out []any
	kept := false
	for _, l := range all {
		m, _ := l.(map[string]any)
		name, _ := m["effort"].(string)
		at := slices.Index(codexEfforts, route.Effort(name))
		if at < 0 || at < floor {
			continue
		}
		out, kept = append(out, l), kept || name == def
	}
	if !kept {
		return nil, fmt.Errorf("bundled default effort %q is outside the harness range", def)
	}
	return out, nil
}
