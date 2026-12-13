package gateway

import (
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/vendorcfg"
)

const piPoolTokenEnv = "PI_POOL_TOKEN"

type piPoolAdapter struct{ pool *pi.Pool }

func (a piPoolAdapter) RunStream(
	ctx context.Context, raw json.RawMessage, onLine func(line []byte) error,
) (bool, error) {
	var req pi.PoolRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return false, err
	}
	return a.pool.Run(ctx, req, onLine)
}

func (a piPoolAdapter) Warm(cwd string, tools bool) {
	a.pool.Warm(cwd, tools)
}

func (a piPoolAdapter) Stats() daemon.WorkerStats {
	st := a.pool.Stats()
	return daemon.WorkerStats{Workers: st.Workers, Busy: st.Busy, Hits: st.Hits, Misses: st.Misses}
}

func startDaemonPiPool(addr string, store *vault.Store, signer *auth.SessionSigner) (daemon.WorkerRunner, func()) {
	resolved, err := exec.LookPath(VendorBin(PiBinName))
	if err != nil {
		return nil, func() {}
	}
	if addr == "" {
		addr = DefaultProxyAddr
	}
	specs := buildPiPoolSpecs(addr, store)
	modelsBytes, err := pi.BuildPoolModelsJSON(piPoolTokenEnv, specs)
	if err != nil {
		return nil, func() {}
	}
	agentDir, err := pi.WritePoolAgentDir(modelsBytes, PiHookBin())
	if err != nil {
		return nil, func() {}
	}
	env := os.Environ()
	if tok := mintDaemonPoolToken(store, signer, route.AgentClaude); tok != "" {
		env = append(env, piPoolTokenEnv+"="+tok)
	}
	topo := activePoolTopology(store)
	pool := pi.NewPool(resolved, agentDir, PiSessionDir(), env, topo.Leaf.EffectiveMaxWorkers(12), pi.PoolOptions{
		WarmFloor:    topo.Leaf.WarmWorkers,
		IdleTTL:      topo.Leaf.IdleTTL(),
		Logger:       logx.Default().Component("pi.pool"),
		Instructions: PiInstructionFiles(),
	})
	pool.Warm(paths.ConfigDir(), false)
	for range max(1, topo.Leaf.WarmWorkers) {
		pool.Warm(paths.ConfigDir(), true)
	}
	return piPoolAdapter{pool: pool}, func() { _ = pool.Close() }
}

// PiHookBin is the installed hook binary a Pi leaf sends its tool calls through; "" when it is not installed.
func PiHookBin() string {
	path := filepath.Join(paths.ConfigDir(), "bin", ".hookd")
	if info, err := os.Stat(path); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return ""
	}
	return path
}

// PiInstructionFiles are the standing instructions a Pi leaf gets by name: CLAUDE.md, then the core rule files.
func PiInstructionFiles() []string {
	root := paths.ConfigDir()
	files := []string{filepath.Join(root, "CLAUDE.md")}
	if manifest, err := os.ReadFile(filepath.Join(root, "rules", "manifest.json")); err == nil {
		files = append(files, vendorcfg.CoreRuleFiles(manifest, root)...)
	}
	return files
}

func activePoolTopology(store *vault.Store) route.PoolTopology {
	tbl, err := LoadRoutingTable(store)
	if err != nil {
		return route.PoolTopology{}
	}
	topo, _ := tbl.PoolTopology("")
	return topo
}

// PiSessionDir is where Pi runs keep their session files, warm or cold, so `--session <id>` can continue one.
func PiSessionDir() string { return filepath.Join(paths.StateDir(), "pi", "sessions") }

// piModelFacts are the catalog facts that shape Pi's request for one model; the warm pool and a cold run share them.
func piModelFacts(cat *models.Catalog, id route.ModelID) pi.PoolModelFacts {
	meta, _ := cat.Lookup(id)
	return pi.PoolModelFacts{
		Thinking:      meta.Thinking,
		MinEffort:     meta.MinEffort,
		NoStore:       meta.NoStore,
		ContextWindow: meta.ContextWindow,
		MaxTokens:     meta.MaxOutput,
	}
}

// ColdPiFacts reads the catalog once, and only when a cold Pi run asks for a model's facts.
func ColdPiFacts() func(route.ModelID) pi.PoolModelFacts {
	catalog := sync.OnceValue(func() *models.Catalog {
		store, err := OpenVaultReadOnly(context.Background(), "")
		if err != nil {
			return nil
		}
		defer func() { _ = store.Close() }()
		cat, _ := LoadModelCatalog(store)
		return cat
	})
	return func(id route.ModelID) pi.PoolModelFacts { return piModelFacts(catalog(), id) }
}

func buildPiPoolSpecs(addr string, store *vault.Store) []pi.PoolProviderSpec {
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return nil
	}
	cat, err := LoadModelCatalog(store)
	if err != nil {
		return nil
	}
	allModels := collectPoolModelsFor(reg, cat)
	if len(allModels) == 0 {
		return nil
	}
	dbxModels, gwModels := verifiedWorkspacePoolModels(context.Background(), reg)
	facts := map[string]pi.PoolModelFacts{}
	for _, id := range slices.Concat(allModels, dbxModels, gwModels) {
		if _, ok := cat.Lookup(route.ModelID(id)); ok {
			facts[id] = piModelFacts(cat, route.ModelID(id))
		}
	}
	wires := []route.Wire{route.WireAnthropic, route.WireResponses, route.WireOpenAI, route.WireGemini}
	var out []pi.PoolProviderSpec
	for _, spec := range reg.AllProviders() {
		if spec.Disabled {
			continue
		}
		listed := piPoolModelsFor(spec.ID, allModels, dbxModels, gwModels)
		for _, prof := range reg.Accounts(spec.ID) {
			if prof.Disabled {
				continue
			}
			out = appendProfilePiSpecs(out, addr, spec.ID, prof.ID, wires, listed, allModels, facts)
		}
	}
	return out
}

func piWireBaseURL(base string, w route.Wire) string {
	switch w {
	case route.WireOpenAI:
		return base + "/v1"
	case route.WireResponses:
		return base + "/codex/v1"
	default:
		return base
	}
}

func appendProfilePiSpecs(
	out []pi.PoolProviderSpec, addr string, provID route.ProviderID, profID route.ProfileID,
	wires []route.Wire, listed, allModels []string, facts map[string]pi.PoolModelFacts,
) []pi.PoolProviderSpec {
	for _, w := range wires {
		out = append(out, pi.PoolProviderSpec{
			Wire: w, Profile: profID, BaseURL: piWireBaseURL(launch.ProxyBase(addr, profID), w),
			Models: listed, Facts: facts,
		})
		if provID == route.ProviderDatabricks {
			gwBase := launch.ProxyBaseForSurface(addr, profID, route.SurfaceGateway)
			out = append(out, pi.PoolProviderSpec{
				Wire: w, Profile: profID, Surface: route.SurfaceGateway,
				BaseURL: piWireBaseURL(gwBase, w), Models: allModels, Facts: facts,
			})
		}
	}
	return out
}

func piPoolModelsFor(provider route.ProviderID, all, dbx, gw []string) []string {
	switch provider {
	case route.ProviderDatabricks:
		return dbx
	case route.ProviderAIGateway:
		return gw
	default:
		return all
	}
}

func verifiedWorkspacePoolModels(ctx context.Context, reg *registry.Registry) (dbxModels, gwModels []string) {
	log := logx.Default().Component("pi.pool")
	rows, err := verifiedRows(ctx)
	if err != nil {
		log.Warn("not verified: run claude-code gateway models --discover", "err", err)
		return nil, nil
	}
	dbxEnabled := map[route.ProfileID]bool{}
	for _, prof := range reg.Accounts(route.ProviderDatabricks) {
		dbxEnabled[prof.ID] = !prof.Disabled
	}
	dbxSet := map[string]bool{}
	for _, c := range rows.checks {
		if c.Cell.Provider == route.ProviderDatabricks && dbxEnabled[c.Cell.Profile] {
			dbxSet[string(c.Cell.Model)] = true
		}
	}
	if len(dbxSet) == 0 {
		log.Warn("not verified: run claude-code gateway models --discover")
	}
	gwSet := map[string]bool{}
	for _, c := range rows.checks {
		if c.Cell.Provider == route.ProviderDatabricks && c.Cell.Group == reach.GroupGateway && dbxEnabled[c.Cell.Profile] {
			dbxSet[string(c.Cell.Model)] = true
			gwSet[string(c.Cell.Model)] = true
		}
	}
	return slices.Sorted(maps.Keys(dbxSet)), slices.Sorted(maps.Keys(gwSet))
}

func collectPoolModels(store *vault.Store, cat interface{ IDs() []route.ModelID }) []string {
	reg, _ := LoadProviderRegistry(store)
	return collectPoolModelsFor(reg, cat)
}

func collectPoolModelsFor(reg *registry.Registry, cat interface{ IDs() []route.ModelID }) []string {
	set := make(map[string]any, 64)
	for _, id := range cat.IDs() {
		set[string(id)] = struct{}{}
	}
	addServedModelsFor(reg, set)
	out := make([]string, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// DaemonPiPoolRun returns a PoolRunFunc backed by the running proxy daemon's warm Pi pool; nil falls back to cold Pi.
func DaemonPiPoolRun(ctx context.Context) pi.PoolRunFunc {
	addr, tok, ok := daemonClientAuth(ctx, route.AgentClaude)
	if !ok {
		return nil
	}
	client := daemon.NewWorkerClient(addr, tok)
	return func(ctx context.Context, req pi.PoolRequest, onLine func(line []byte) error) error {
		return client.RunStream(ctx, req, onLine)
	}
}

// WarmDaemonPiPool asks the running proxy daemon to pre-start a tools-enabled Pi worker in cwd (best-effort).
func WarmDaemonPiPool(ctx context.Context, cwd string) {
	dir := strings.TrimSpace(cwd)
	if dir == "" {
		return
	}
	wctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	addr, tok, ok := daemonClientAuth(wctx, route.AgentClaude)
	if !ok {
		return
	}
	_ = daemon.NewWorkerClient(addr, tok).Warm(wctx, dir, true)
}
