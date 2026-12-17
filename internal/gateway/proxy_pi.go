package gateway

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/edotau/claude-code/internal/observe/price"
	"github.com/edotau/claude-code/internal/platform/jev"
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

// piPoolAdapter serves the Pi pool to the daemon; a warm request also refills the idle OpenCode servers.
type piPoolAdapter struct {
	pool   *pi.Pool
	rewarm func(dir string) int
}

func (a piPoolAdapter) RunStream(
	ctx context.Context, raw json.RawMessage, onLine func(line []byte) error,
) (bool, error) {
	var req pi.PoolRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return false, err
	}
	return a.pool.Run(ctx, req, onLine)
}

func (a piPoolAdapter) Warm(req daemon.WarmRequest) daemon.WarmReply {
	var out daemon.WarmReply
	out.Ready, out.Started = a.pool.Ensure(req.Cwd, req.Tools, max(1, req.Count))
	if a.rewarm != nil {
		out.Servers = a.rewarm(req.Cwd)
	}
	return out
}

func (a piPoolAdapter) Drop(dirs []string) int { return a.pool.Drop(dirs) }

func (a piPoolAdapter) Stats() daemon.WorkerStats {
	st := a.pool.Stats()
	return daemon.WorkerStats{Workers: st.Workers, Busy: st.Busy, Hits: st.Hits, Misses: st.Misses}
}

func (a piPoolAdapter) Steer(ctx context.Context, dispatchID, message string) error {
	return a.pool.Steer(ctx, dispatchID, message)
}

// piModelsWatchEvery is how often the daemon checks vault-v1.db for a models or providers overlay change.
const piModelsWatchEvery = 5 * time.Second

func startDaemonPiPool(
	addr string, store *vault.Store, signer *auth.SessionSigner, ipc pi.IPCHandlers, rewarm func(dir string) int,
) (daemon.WorkerRunner, func()) {
	resolved, err := exec.LookPath(VendorBin(PiBinName))
	if err != nil {
		return nil, func() {}
	}
	if addr == "" {
		addr = DefaultProxyAddr
	}
	watch := newPiModelsWatch(paths.VaultPath(), addr)
	modelsBytes, err := watch.prime(store)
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
	log := logx.Default().Component("pi.pool")
	pool := pi.NewPool(resolved, agentDir, PiSessionDir(), env, topo.Leaf.EffectiveMaxWorkers(12), pi.PoolOptions{
		WarmFloor:    topo.Leaf.WarmWorkers,
		IdleTTL:      topo.Leaf.IdleTTL(),
		Logger:       log,
		Instructions: PiInstructionFiles(),
		IPC:          ipc,
		Records:      CoworkerDir(),
	})
	watch.update = pool.UpdateModels
	stopWatch := watch.start(piModelsWatchEvery, log)
	pool.Warm(paths.ConfigDir(), false)
	for range max(1, topo.Leaf.WarmWorkers) {
		pool.Warm(paths.ConfigDir(), true)
	}
	return piPoolAdapter{pool: pool, rewarm: rewarm}, func() { stopWatch(); _ = pool.Close() }
}

// piModelsWatch rewrites the warm pool's models.json when the vault's models or providers overlay changes.
type piModelsWatch struct {
	vaultPath string
	addr      string
	update    func(models []byte) error
	mod       time.Time
	size      int64
	digest    string
	models    string
}

func newPiModelsWatch(vaultPath, addr string) *piModelsWatch {
	return &piModelsWatch{vaultPath: vaultPath, addr: addr}
}

// prime records the boot vault's stamp and overlay digest and returns the models.json built from it.
func (w *piModelsWatch) prime(store *vault.Store) ([]byte, error) {
	if info, err := os.Stat(w.vaultPath); err == nil {
		w.mod, w.size = info.ModTime(), info.Size()
	}
	w.digest = overlayDigest(store)
	models, err := pi.BuildPoolModelsJSON(piPoolTokenEnv, buildPiPoolSpecs(w.addr, store))
	w.models = string(models)
	return models, err
}

// check rebuilds models.json once vault-v1.db changed and its overlay digest moved; true when the file was rewritten.
func (w *piModelsWatch) check(ctx context.Context) (bool, error) {
	info, err := os.Stat(w.vaultPath)
	if err != nil {
		return false, err
	}
	if info.ModTime().Equal(w.mod) && info.Size() == w.size {
		return false, nil
	}
	store, err := OpenVaultReadOnly(ctx, w.vaultPath)
	if err != nil {
		return false, err
	}
	defer func() { _ = store.Close() }()
	changed, err := w.rebuild(store)
	if err == nil {
		w.mod, w.size = info.ModTime(), info.Size()
	}
	return changed, err
}

// rebuild rewrites models.json from store unless its overlay digest or the built bytes match the last write.
func (w *piModelsWatch) rebuild(store *vault.Store) (bool, error) {
	digest := overlayDigest(store)
	if digest != "" && digest == w.digest {
		return false, nil
	}
	models, err := pi.BuildPoolModelsJSON(piPoolTokenEnv, buildPiPoolSpecs(w.addr, store))
	if err != nil {
		return false, err
	}
	if string(models) == w.models {
		w.digest = digest
		return false, nil
	}
	if err := w.update(models); err != nil {
		return false, err
	}
	w.digest, w.models = digest, string(models)
	return true, nil
}

// start polls check every interval until the returned stop runs; stop waits for an in-flight rewrite.
func (w *piModelsWatch) start(every time.Duration, log *logx.Logger) func() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(every)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
			if changed, err := w.check(ctx); err != nil {
				log.Warn("pi models.json not refreshed", "err", err)
			} else if changed {
				log.Info("pi models.json refreshed from vault overlays")
			}
		}
	}()
	return func() { cancel(); <-done }
}

// errNoVerdict is returned when Jev answers without the classify question, so the IPC mux fails open.
var errNoVerdict = errors.New("jev: no classify verdict")

// piIPCHandlers routes a Pi extension's classify op to Jev; hook and tool fall back to the staged hook binary.
func piIPCHandlers(jevEndpoint string) pi.IPCHandlers {
	client, err := jev.NewClient(jevEndpoint, 0)
	if err != nil {
		if client, err = jev.NewClient("", 0); err != nil {
			return pi.IPCHandlers{}
		}
	}
	return pi.IPCHandlers{Classify: func(ctx context.Context, args pi.IPCClassifyArgs) (jev.Answer, error) {
		resp, err := client.Ask(ctx, jev.Request{
			State: args.Text, Questions: map[string]jev.Question{"classify": jev.Noul(args.System, nil)},
		})
		if err != nil {
			return jev.Answer{}, err
		}
		ans, ok := resp.Answers["classify"]
		if !ok {
			return jev.Answer{}, errNoVerdict
		}
		return ans, nil
	}}
}

// PiHookBin is the installed hook binary a Pi leaf sends its tool calls through; "" when it is not installed.
func PiHookBin() string {
	path := filepath.Join(paths.ConfigDir(), "bin", ".hookd")
	if info, err := os.Stat(path); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
		return ""
	}
	return path
}

// PiInstructionFiles are what a Pi leaf gets by name: rules/worker.md, or CLAUDE.md and the core rules without it.
func PiInstructionFiles() []string {
	root := paths.ConfigDir()
	worker := filepath.Join(root, "rules", "worker.md")
	if _, err := os.Stat(worker); err == nil {
		return []string{worker}
	}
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

// piModelFacts are the catalog and list-price facts shaping Pi's request for one model; warm and cold runs share them.
func piModelFacts(cat *models.Catalog, prices *price.Table, id route.ModelID) pi.PoolModelFacts {
	meta, ok := cat.Lookup(id)
	return piFactsFromMeta(prices, id, meta, ok)
}

var (
	piTextInput             = []string{"text"}
	piBoolTrue, piBoolFalse = true, false
)

// piFactsFromMeta builds the pool facts for a model from an already looked-up catalog row.
func piFactsFromMeta(prices *price.Table, id route.ModelID, meta models.ModelMeta, ok bool) pi.PoolModelFacts {
	facts := pi.PoolModelFacts{
		Name:          string(id),
		Input:         piTextInput,
		Cost:          piModelCost(prices, id),
		Thinking:      meta.Thinking,
		MinEffort:     meta.MinEffort,
		NoStore:       meta.NoStore,
		FixedEffort:   meta.FixedEffort,
		ContextWindow: meta.ContextWindow,
		MaxTokens:     meta.MaxOutput,
	}
	if ok {
		if meta.Reasoning {
			facts.Reasoning = &piBoolTrue
		} else {
			facts.Reasoning = &piBoolFalse
		}
	}
	return facts
}

// piModelCost converts the list price from micro-USD to USD per million tokens; an unpriced model costs an explicit 0.
func piModelCost(prices *price.Table, id route.ModelID) pi.PoolModelCost {
	row, ok := prices.Lookup("", string(id), time.Now())
	if !ok {
		return pi.PoolModelCost{}
	}
	return pi.PoolModelCost{
		Input: row.InputPerMTok.Dollars(), Output: row.OutputPerMTok.Dollars(),
		CacheRead: row.CacheReadPerMTok.Dollars(), CacheWrite: row.CacheWritePerMTok.Dollars(),
	}
}

// ColdPiFacts reads the catalog and price table once, and only when a cold Pi run asks for a model's facts.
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
	prices := sync.OnceValue(UsagePriceTable)
	return func(id route.ModelID) pi.PoolModelFacts { return piModelFacts(catalog(), prices(), id) }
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
	prices := UsagePriceTable()
	everyModel := slices.Concat(allModels, dbxModels, gwModels)
	facts := make(map[string]pi.PoolModelFacts, len(everyModel))
	for _, id := range everyModel {
		if _, done := facts[id]; done {
			continue
		}
		if meta, ok := cat.LookupServed(id); ok {
			row := piFactsFromMeta(prices, meta.ID, meta, true)
			row.Name = id
			facts[id] = row
		}
	}
	warnUnsizedPiModels(everyModel, facts)
	wires := []route.Wire{route.WireAnthropic, route.WireResponses, route.WireOpenAI, route.WireGemini}
	providers := reg.AllProviders()
	out := make([]pi.PoolProviderSpec, 0, len(providers)*len(wires)*2)
	for _, spec := range providers {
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

// warnUnsizedPiModels logs, once per pool build, the models with no catalog window that Pi will size at its default.
func warnUnsizedPiModels(ids []string, facts map[string]pi.PoolModelFacts) {
	var unsized []string
	for _, id := range ids {
		if facts[id].ContextWindow == 0 && !slices.Contains(unsized, id) {
			unsized = append(unsized, id)
		}
	}
	if len(unsized) > 0 {
		logx.Default().Component("pi.pool").Warn("no catalog context window; Pi compacts these at its 128k default",
			"models", strings.Join(unsized, ","))
	}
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
	gwSet := map[string]bool{}
	for _, c := range rows.checks {
		if c.Cell.Provider != route.ProviderDatabricks || !dbxEnabled[c.Cell.Profile] {
			continue
		}
		dbxSet[string(c.Cell.Model)] = true
		if c.Cell.Group == reach.GroupGateway {
			gwSet[string(c.Cell.Model)] = true
		}
	}
	if len(dbxSet) == 0 {
		log.Warn("not verified: run claude-code gateway models --discover")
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

// DaemonPiPoolSteer returns a PoolSteerFunc backed by the running proxy daemon's warm Pi pool; nil when unreachable.
func DaemonPiPoolSteer(ctx context.Context) pi.PoolSteerFunc {
	addr, tok, ok := daemonClientAuth(ctx, route.AgentClaude)
	if !ok {
		return nil
	}
	client := daemon.NewWorkerClient(addr, tok)
	return func(ctx context.Context, dispatchID, message string) error {
		return client.Steer(ctx, dispatchID, message)
	}
}

// WarmDaemonPiPool tops cwd up to count warm Pi workers and says what was ready; the zero reply means no daemon.
func WarmDaemonPiPool(ctx context.Context, cwd string, count int) daemon.WarmReply {
	dir := strings.TrimSpace(cwd)
	if dir == "" {
		return daemon.WarmReply{}
	}
	wctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	addr, tok, ok := daemonClientAuth(wctx, route.AgentClaude)
	if !ok {
		return daemon.WarmReply{}
	}
	out, _ := daemon.NewWorkerClient(addr, tok).Warm(wctx, daemon.WarmRequest{Cwd: dir, Tools: true, Count: count})
	return out
}

// DropDaemonPi stops the daemon's idle Pi workers in dirs; without a daemon there are none.
func DropDaemonPi(ctx context.Context, dirs []string) error {
	addr, tok, ok := daemonClientAuth(ctx, route.AgentClaude)
	if !ok || len(dirs) == 0 {
		return nil
	}
	return daemon.NewWorkerClient(addr, tok).Drop(ctx, dirs)
}

// WarmDaemonPools readies the daemon's OpenCode servers and the configured number of Pi workers in cwd.
func WarmDaemonPools(ctx context.Context, cwd string) daemon.WarmReply {
	count := 1
	if topo, err := PoolTopologyFor(ctx, "", ""); err == nil && topo != nil {
		count = max(count, topo.Leaf.WarmWorkers)
	}
	return WarmDaemonPiPool(ctx, cwd, count)
}
