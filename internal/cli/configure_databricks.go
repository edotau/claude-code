package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/gateway"
	"github.com/edotau/claude-code/internal/ops/configure"
	"github.com/edotau/claude-code/internal/ops/install"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/table"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
	"github.com/edotau/claude-code/internal/verb"
)

const databricksOnlyRevertKey = configure.RevertCachePrefix + "databricks-only"

// databricksHostedDisable lists first-party hosted providers disabled in Databricks-only mode so routing cannot leak.
var databricksHostedDisable = []route.ProviderID{
	route.ProviderAnthropic, route.ProviderOpenAI, route.ProviderGoogle, route.ProviderGitHub,
}

// databricksAgentDefaults holds the canonical Databricks pin for each of the five harness agents.
var databricksAgentDefaults = []table.Pin{
	{Agent: route.AgentClaude, Provider: route.ProviderDatabricks, Model: "claude-sonnet-5-5", Runner: route.RunnerCLI, Effort: route.EffortHigh},
	{Agent: route.AgentCodex, Provider: route.ProviderDatabricks, Model: "gpt-6-1-sol", Runner: route.RunnerCLI, Effort: route.EffortHigh},
	{Agent: route.AgentCopilot, Provider: route.ProviderDatabricks, Model: "claude-sonnet-5-5", Runner: route.RunnerPi, Effort: route.EffortMedium},
	{Agent: route.AgentGemini, Provider: route.ProviderDatabricks, Model: "gemini-4-argon", Runner: route.RunnerCLI, Effort: route.EffortHigh},
	{Agent: route.AgentOpencode, Provider: route.ProviderDatabricks, Model: "claude-sonnet-5-5", Runner: route.RunnerServe, Effort: route.EffortMedium},
}

type databricksOnlyReport struct {
	Mode              string   `json:"mode"`
	DryRun            bool     `json:"dry_run"`
	Changed           bool     `json:"changed"`
	Pool              string   `json:"pool,omitempty"`
	PinnedAgents      []string `json:"pinned_agents,omitempty"`
	DisabledProviders []string `json:"disabled_providers,omitempty"`
	VendorFiles       []string `json:"vendor_files,omitempty"`
	Notes             []string `json:"notes,omitempty"`
}

type dbxFileSnapshot struct {
	Existed bool   `json:"existed"`
	Content []byte `json:"content,omitempty"`
	Mode    uint32 `json:"mode,omitempty"`
}

type dbxOnlySnapshot struct {
	SavedAt      time.Time                  `json:"saved_at"`
	HasRouting   bool                       `json:"has_routing"`
	RoutingRaw   []byte                     `json:"routing_raw,omitempty"`
	HasAgents    bool                       `json:"has_agents"`
	AgentsRaw    []byte                     `json:"agents_raw,omitempty"`
	HasProviders bool                       `json:"has_providers"`
	ProvidersRaw []byte                     `json:"providers_raw,omitempty"`
	Files        map[string]dbxFileSnapshot `json:"files,omitempty"`
}

func runConfigureDatabricksOnly(ctx context.Context, a configureArgs, streams verb.IO) int {
	if a.revert {
		return withVault(ctx, streams, a, func(store *vault.Store) (databricksOnlyReport, error) {
			return revertDatabricksOnly(store, a.dryRun)
		}, formatDatabricksOnlyText)
	}
	store, err := gateway.OpenVaultStore(ctx, "")
	if err != nil {
		return verb.FailRuntime(streams, "configure "+a.name, err)
	}
	rep, err := applyDatabricksOnlyVault(store, a.dryRun)
	closeErr := store.Close() // release bbolt exclusive lock before vendor sync opens read-only snapshots
	if err != nil {
		return verb.FailRuntime(streams, "configure "+a.name, err)
	}
	if closeErr != nil {
		return verb.FailRuntime(streams, "configure "+a.name, closeErr)
	}
	applyDatabricksOnlyVendor(ctx, &rep, a.dryRun)
	return renderPage(streams, a, rep, nil, formatDatabricksOnlyText)
}

func applyDatabricksOnlyVault(store *vault.Store, dryRun bool) (databricksOnlyReport, error) {
	reg, err := gateway.LoadProviderRegistry(store)
	if err != nil {
		return databricksOnlyReport{}, err
	}
	if !hasEnabledDatabricksProfile(reg) {
		return databricksOnlyReport{}, errors.New("no enabled databricks profiles configured; run claude-code databricks login")
	}
	rep := databricksOnlyReport{Mode: "databricks-only", DryRun: dryRun, Pool: string(route.PoolDatabricks)}
	if !dryRun {
		if err := saveDatabricksOnlySnapshot(store); err != nil {
			return rep, err
		}
	}
	rRep, err := configure.EditRouting(store, map[string]string{"pool": string(route.PoolDatabricks)}, dryRun)
	if err != nil {
		return rep, err
	}
	rep.Changed = rep.Changed || rRep.Changed
	agentsChanged, pinned, err := pinAllAgentsDatabricks(store, dryRun)
	if err != nil {
		return rep, err
	}
	rep.Changed, rep.PinnedAgents = rep.Changed || agentsChanged, pinned
	provChanged, disabled, err := disableHostedProviders(store, reg, dryRun)
	if err != nil {
		return rep, err
	}
	rep.Changed, rep.DisabledProviders = rep.Changed || provChanged, disabled
	return rep, nil
}

func applyDatabricksOnlyVendor(ctx context.Context, rep *databricksOnlyReport, dryRun bool) {
	steps := syncDatabricksVendorSteps(ctx, "all", dryRun, true)
	for _, s := range steps {
		if s.Status == install.Failed {
			rep.Notes = append(rep.Notes, fmt.Sprintf("%s: %s", s.Name, s.Reason))
			continue
		}
		if s.Status != install.Unchanged && s.Status != install.Skipped {
			rep.Changed = true
		}
		rep.VendorFiles = append(rep.VendorFiles, s.Path)
	}
	if !dryRun {
		if ext, _, extErr := stageVSCodeDatabricksExtension(ctx, true); extErr != nil {
			rep.Notes = append(rep.Notes, "vscode extension sync: "+extErr.Error())
		} else if ext != nil && len(ext.Linked) > 0 {
			rep.VendorFiles = append(rep.VendorFiles, ext.Linked...)
		}
	}
}

func hasEnabledDatabricksProfile(reg *registry.Registry) bool {
	spec, ok := reg.Provider(route.ProviderDatabricks)
	if !ok || spec.Disabled {
		return false
	}
	for _, prof := range reg.Accounts(route.ProviderDatabricks) {
		if !prof.Disabled {
			return true
		}
	}
	return false
}

func pinAllAgentsDatabricks(store *vault.Store, dryRun bool) (bool, []string, error) {
	records, err := gateway.LoadAgentRecords(store)
	if err != nil {
		return false, nil, err
	}
	if records.Agents == nil {
		records.Agents = map[route.AgentID]table.Pin{}
	}
	pinned := make([]string, 0, len(databricksAgentDefaults))
	for _, def := range databricksAgentDefaults {
		next := def
		if prev, ok := records.Agents[def.Agent]; ok && prev.Provider == route.ProviderDatabricks {
			next.Profile = prev.Profile
			next.Model = cmp.Or(prev.Model, def.Model)
			next.Runner = cmp.Or(prev.Runner, def.Runner)
			next.Effort = cmp.Or(prev.Effort, def.Effort)
		}
		records.Agents[def.Agent] = next
		pinned = append(pinned, string(def.Agent))
	}
	changed, err := storeAgentRecords(store, records, dryRun)
	return changed, pinned, err
}

func disableHostedProviders(store *vault.Store, reg *registry.Registry, dryRun bool) (bool, []string, error) {
	rows, err := configure.ProviderOverlayRows(store)
	if err != nil {
		return false, nil, err
	}
	disabled := make([]string, 0, len(databricksHostedDisable))
	for _, id := range databricksHostedDisable {
		row, stored := rows[id]
		if merged, ok := reg.Provider(id); ok && !stored {
			row, row.Profiles = merged, nil
		}
		row.ID = id
		row.Disabled = true
		rows[id] = registry.Normalize(row)
		disabled = append(disabled, string(id))
	}
	raw, err := registry.MarshalOverlay(rows)
	if err != nil {
		return false, nil, err
	}
	prev, _, err := store.GetOverlay(string(configure.Providers))
	if err != nil || bytes.Equal(prev, raw) || dryRun {
		return err == nil && !bytes.Equal(prev, raw), disabled, err
	}
	return true, disabled, store.SetOverlay(string(configure.Providers), raw)
}

func saveDatabricksOnlySnapshot(store *vault.Store) error {
	if _, exists, err := store.GetCache(databricksOnlyRevertKey); err != nil {
		return err
	} else if exists {
		return nil // keep the original pre-databricks-only state across repeated runs
	}
	snap := dbxOnlySnapshot{SavedAt: time.Now().UTC(), Files: map[string]dbxFileSnapshot{}}
	var err error
	if snap.RoutingRaw, snap.HasRouting, err = store.GetOverlay(string(configure.Routing)); err != nil {
		return err
	}
	if snap.AgentsRaw, snap.HasAgents, err = store.GetOverlay(gateway.AgentRecordsOverlay); err != nil {
		return err
	}
	if snap.ProvidersRaw, snap.HasProviders, err = store.GetOverlay(string(configure.Providers)); err != nil {
		return err
	}
	for _, path := range databricksVendorPaths() {
		raw, rErr := os.ReadFile(path)
		if rErr == nil {
			mode := uint32(0o644)
			if fi, sErr := os.Stat(path); sErr == nil {
				mode = uint32(fi.Mode().Perm())
			}
			snap.Files[path] = dbxFileSnapshot{Existed: true, Content: raw, Mode: mode}
			bakPath := path + ".claude-code.bak"
			if _, sErr := os.Stat(bakPath); errors.Is(sErr, os.ErrNotExist) {
				_ = fsx.WriteAtomic(bakPath, raw, os.FileMode(mode))
			}
		} else if errors.Is(rErr, os.ErrNotExist) {
			snap.Files[path] = dbxFileSnapshot{Existed: false}
		} else {
			return rErr
		}
	}
	raw, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	return store.SetCache(databricksOnlyRevertKey, raw)
}

func revertDatabricksOnly(store *vault.Store, dryRun bool) (databricksOnlyReport, error) {
	raw, ok, err := store.GetCache(databricksOnlyRevertKey)
	if err != nil {
		return databricksOnlyReport{}, err
	}
	if !ok {
		return databricksOnlyReport{}, errors.New("no databricks-only snapshot to revert (run 'claude-code configure databricks --only')")
	}
	var snap dbxOnlySnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return databricksOnlyReport{}, err
	}
	rep := databricksOnlyReport{Mode: "revert", DryRun: dryRun, Changed: true}
	for path := range snap.Files {
		rep.VendorFiles = append(rep.VendorFiles, path)
	}
	slices.Sort(rep.VendorFiles)
	if dryRun {
		return rep, nil
	}
	if err := restoreOverlay(store, string(configure.Routing), snap.HasRouting, snap.RoutingRaw); err != nil {
		return rep, err
	}
	if err := restoreOverlay(store, gateway.AgentRecordsOverlay, snap.HasAgents, snap.AgentsRaw); err != nil {
		return rep, err
	}
	if err := restoreOverlay(store, string(configure.Providers), snap.HasProviders, snap.ProvidersRaw); err != nil {
		return rep, err
	}
	for _, path := range rep.VendorFiles {
		if err := revertDatabricksVendorFile(path, snap.Files[path]); err != nil {
			return rep, err
		}
	}
	return rep, store.DeleteCache(databricksOnlyRevertKey)
}

func revertDatabricksVendorFile(path string, fs dbxFileSnapshot) error {
	bakPath := path + ".claude-code.bak"
	if !fs.Existed {
		_ = os.Remove(bakPath)
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	mode := os.FileMode(cmp.Or(fs.Mode, uint32(0o644)))
	cur, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = os.Remove(bakPath)
			return nil
		}
		return err
	}
	want, ok := surgicalRevertVendor(path, cur, fs.Content)
	if !ok {
		if bak, bErr := os.ReadFile(bakPath); bErr == nil {
			want = bak
		} else {
			want = fs.Content
		}
	}
	if err := fsx.WriteAtomic(path, want, mode); err != nil {
		return err
	}
	_ = os.Remove(bakPath)
	return nil
}

func surgicalRevertVendor(path string, cur, orig []byte) ([]byte, bool) {
	switch filepath.Base(path) {
	case "config.toml":
		return surgicalRevertCodex(cur, orig)
	case "opencode.jsonc":
		return surgicalRevertOpencode(cur, orig)
	default:
		return nil, false
	}
}

func surgicalRevertCodex(cur, orig []byte) ([]byte, bool) {
	curTree, err := vendorcfg.ParseTree(vendorcfg.FormatTOML, cur)
	if err != nil {
		return nil, false
	}
	origTree, _ := vendorcfg.ParseTree(vendorcfg.FormatTOML, orig)
	want := slices.Clone(cur)
	if want, err = revertTOMLKey(want, origTree, "model_provider"); err != nil {
		return nil, false
	}
	if want, err = revertTOMLKey(want, origTree, "model_catalog_json"); err != nil {
		return nil, false
	}
	if curTree["model_provider"] == launch.ProxyProvider {
		if want, err = revertTOMLKey(want, origTree, "model"); err != nil {
			return nil, false
		}
	}
	return revertTOMLProviderBlock(want, curTree, origTree)
}

func revertTOMLKey(doc []byte, origTree map[string]any, key string) ([]byte, error) {
	if val, ok := origTree[key]; ok {
		return vendorcfg.SpliceTOML(doc, []string{key}, val)
	}
	return vendorcfg.SpliceTOML(doc, []string{key}, vendorcfg.Remove{})
}

func revertTOMLProviderBlock(doc []byte, curTree, origTree map[string]any) ([]byte, bool) {
	origProvs, _ := origTree["model_providers"].(map[string]any)
	if val, ok := origProvs[launch.ProxyProvider]; ok {
		want, err := vendorcfg.SpliceTOML(doc, []string{"model_providers", launch.ProxyProvider}, val)
		return want, err == nil
	}
	curProvs, _ := curTree["model_providers"].(map[string]any)
	if len(curProvs) <= 1 && origTree["model_providers"] == nil {
		want, err := vendorcfg.SpliceTOML(doc, []string{"model_providers"}, vendorcfg.Remove{})
		return want, err == nil
	}
	want, err := vendorcfg.SpliceTOML(doc, []string{"model_providers", launch.ProxyProvider}, vendorcfg.Remove{})
	return want, err == nil
}

func surgicalRevertOpencode(cur, orig []byte) ([]byte, bool) {
	curTree, err := vendorcfg.ParseTree(vendorcfg.FormatJSONC, cur)
	if err != nil {
		return nil, false
	}
	origTree, _ := vendorcfg.ParseTree(vendorcfg.FormatJSONC, orig)
	want := slices.Clone(cur)
	if curModel, _ := curTree["model"].(string); strings.HasPrefix(curModel, launch.ProxyProvider+"/") {
		var val any = vendorcfg.Remove{}
		if origModel, ok := origTree["model"]; ok {
			val = origModel
		}
		if want, err = vendorcfg.SpliceJSON(want, []string{"model"}, val); err != nil {
			return nil, false
		}
	}
	origProvs, _ := origTree["providers"].(map[string]any)
	if val, ok := origProvs[launch.ProxyProvider]; ok {
		want, err = vendorcfg.SpliceJSON(want, []string{"providers", launch.ProxyProvider}, val)
		return want, err == nil
	}
	curProvs, _ := curTree["providers"].(map[string]any)
	if len(curProvs) <= 1 && origTree["providers"] == nil {
		want, err = vendorcfg.SpliceJSON(want, []string{"providers"}, vendorcfg.Remove{})
		return want, err == nil
	}
	want, err = vendorcfg.SpliceJSON(want, []string{"providers", launch.ProxyProvider}, vendorcfg.Remove{})
	return want, err == nil
}

func restoreOverlay(store *vault.Store, name string, existed bool, raw []byte) error {
	if !existed {
		return store.DeleteOverlay(name)
	}
	return store.SetOverlay(name, raw)
}

func databricksVendorPaths() []string {
	return []string{
		filepath.Join(paths.CodexHome(), "config.toml"),
		filepath.Join(paths.OpencodeConfigDir(), "opencode.jsonc"),
	}
}

// syncDatabricksVendorSteps keeps Codex and OpenCode local proxy provider blocks in sync when pinned to Databricks.
func syncDatabricksVendorSteps(ctx context.Context, agent string, dryRun, force bool) []install.Step {
	addr := resolveVSCodeProxyAddr(ctx)
	var steps []install.Step
	if (agent == "all" || agent == "codex") && (force || gateway.HasDatabricksPin(ctx, route.AgentCodex)) {
		steps = append(steps, syncCodexDatabricksStep(ctx, addr, dryRun))
	}
	if (agent == "all" || agent == "opencode") && (force || gateway.HasDatabricksPin(ctx, route.AgentOpencode)) {
		steps = append(steps, syncOpencodeDatabricksStep(ctx, addr, dryRun))
	}
	return steps
}

func syncCodexDatabricksStep(ctx context.Context, addr string, dryRun bool) install.Step {
	path := filepath.Join(paths.CodexHome(), "config.toml")
	have, err := os.ReadFile(path)
	created := errors.Is(err, os.ErrNotExist)
	if err != nil && !created {
		return install.Step{Name: "codex-dbx-provider", Path: path, Status: install.Failed, Reason: err.Error()}
	}
	cfg := vendorcfg.CodexProxyConfig{
		Provider: launch.ProxyProvider,
		BaseURL:  "http://" + addr,
		Model:    "gpt-6-1-sol",
	}
	if !dryRun {
		if catPath, listed, catErr := gateway.WriteVerifiedCodexCatalog(ctx); catErr == nil {
			cfg.CatalogPath = catPath
			if len(listed) > 0 && !slices.Contains(listed, route.ModelID(cfg.Model)) {
				cfg.Model = string(listed[0])
			}
		}
	}
	want, err := vendorcfg.SpliceCodexProxyProvider(have, cfg)
	if err != nil {
		return install.Step{Name: "codex-dbx-provider", Path: path, Status: install.Failed, Reason: err.Error()}
	}
	return applyVendorSpliceStep("codex-dbx-provider", path, have, want, created, dryRun)
}

func syncOpencodeDatabricksStep(ctx context.Context, addr string, dryRun bool) install.Step {
	path := filepath.Join(paths.OpencodeConfigDir(), "opencode.jsonc")
	have, err := os.ReadFile(path)
	created := errors.Is(err, os.ErrNotExist)
	if err != nil && !created {
		return install.Step{Name: "opencode-dbx-provider", Path: path, Status: install.Failed, Reason: err.Error()}
	}
	models, _ := gateway.VerifiedDatabricksModels(ctx)
	model := "claude-sonnet-5-5"
	if len(models) > 0 && !slices.Contains(models, model) {
		model = models[0]
	}
	want, err := vendorcfg.SpliceOpencodeProxyProvider(have, vendorcfg.OpencodeRoute{
		Provider: launch.ProxyProvider,
		Base:     "http://" + addr + "/v1",
		KeyEnv:   launch.DispatchTokenEnv,
		Model:    model,
		Models:   models,
	})
	if err != nil {
		return install.Step{Name: "opencode-dbx-provider", Path: path, Status: install.Failed, Reason: err.Error()}
	}
	return applyVendorSpliceStep("opencode-dbx-provider", path, have, want, created, dryRun)
}

func applyVendorSpliceStep(name, path string, have, want []byte, created, dryRun bool) install.Step {
	if !created && bytes.Equal(have, want) {
		return install.Step{Name: name, Path: path, Status: install.Unchanged}
	}
	if dryRun {
		status := install.Replace
		if created {
			status = install.Install
		}
		return install.Step{Name: name, Path: path, Status: status, Reason: "databricks proxy provider config"}
	}
	mode := os.FileMode(0o644)
	if !created {
		if fi, err := os.Stat(path); err == nil {
			mode = fi.Mode().Perm()
		}
	}
	if err := fsx.WriteAtomic(path, want, mode); err != nil {
		return install.Step{Name: name, Path: path, Status: install.Failed, Reason: err.Error()}
	}
	done := install.Replaced
	if created {
		done = install.Installed
	}
	return install.Step{Name: name, Path: path, Status: done, Bytes: int64(len(want)), Reason: "databricks proxy provider"}
}

func formatDatabricksOnlyText(w io.Writer, rep databricksOnlyReport) {
	prefix := ""
	if rep.DryRun {
		prefix = "dry run: "
	}
	if rep.Mode == "revert" {
		fmt.Fprintf(w, "%sreverted databricks-only preset (changed: %t)\n", prefix, rep.Changed)
	} else {
		fmt.Fprintf(w, "%sdatabricks-only preset (pool: %s, changed: %t)\n", prefix, rep.Pool, rep.Changed)
		fmt.Fprintf(w, "  pinned agents:      %s\n", strings.Join(rep.PinnedAgents, ", "))
		fmt.Fprintf(w, "  disabled providers: %s\n", strings.Join(rep.DisabledProviders, ", "))
	}
	if len(rep.VendorFiles) > 0 {
		fmt.Fprintf(w, "  vendor files:       %s\n", strings.Join(rep.VendorFiles, ", "))
	}
	for _, note := range rep.Notes {
		fmt.Fprintf(w, "  note: %s\n", note)
	}
}
