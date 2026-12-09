package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/ops/codegraph"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/proxy/team"
	"github.com/edotau/claude-code/internal/store/vault"
)

// withProxyExtras adds the optional team table, mask socket and warm opencode pool.
func withProxyExtras(
	cfg daemon.Config, store *vault.Store, lazy *lazyVault, signer *auth.SessionSigner,
) (daemon.Config, func()) {
	overlay, _, _ := store.GetOverlay("proxy-teams")
	if teams, err := team.Load(nil, overlay); err == nil {
		cfg.Teams = teams
	}
	vaultPath := paths.VaultPath()
	cfg.ReloadWatchPath = vaultPath
	cfg.ReloadTeams = func() (*team.Teams, error) {
		ov, _, err := store.GetOverlay("proxy-teams")
		if err != nil {
			return nil, err
		}
		return team.Load(nil, ov)
	}
	if mask, err := daemon.NewMaskServer(MaskSockPath(), lazy); err == nil {
		cfg.Mask = mask
	}
	var closers []func()
	if pool := startDaemonOpencodePool(cfg.Addr, store, signer); pool != nil {
		cfg.Leases = pool
		closers = append(closers, func() { _ = pool.Close() })
	}
	if workers, closeWorkers := startDaemonPiPool(cfg.Addr, store, signer); workers != nil {
		cfg.Workers = workers
		closers = append(closers, closeWorkers)
	}
	stateDir := cfg.StateDir
	if exe, err := os.Executable(); err == nil && stateDir != "" {
		cfg.Dispatches = dispatchexec.NewDetachedManager(exe, filepath.Join(stateDir, "dispatch"))
	}
	if jevUp := strings.TrimSpace(os.Getenv("CLAUDE_JEV_UPSTREAM")); jevUp != "" {
		cfg.JevUpstream = jevUp
	} else if jevUp, ok, _ := store.GetEnv("CLAUDE_JEV_UPSTREAM"); ok && strings.TrimSpace(jevUp) != "" {
		cfg.JevUpstream = strings.TrimSpace(jevUp)
	}
	cfg.GraphSync = graphAndBankSync(stateDir)
	return cfg, func() {
		for _, fn := range closers {
			fn()
		}
	}
}

// graphAndBankSync is the daemon's debounced background job; the bank rides it, pulling at session start and
// pushing after edits and at Stop.
func graphAndBankSync(stateDir string) daemon.GraphSyncFunc {
	return func(ctx context.Context, root string) error {
		_, err := codegraph.Sync(ctx, codegraph.Options{StateDir: stateDir}, root)
		memDir, _ := bank.DefaultPaths()
		if _, shareErr := bank.ShareBank(ctx, memDir, stateDir, time.Now()); shareErr != nil {
			err = errors.Join(err, shareErr)
		}
		return err
	}
}

func startDaemonOpencodePool(addr string, store *vault.Store, signer *auth.SessionSigner) *opencode.Pool {
	bin := VendorBin("opencode")
	resolved, err := exec.LookPath(bin)
	if err != nil {
		return nil
	}
	env := os.Environ()
	if cfgJSON := warmOpencodeConfig(addr, store); cfgJSON != "" {
		env = append(env, "OPENCODE_CONFIG_CONTENT="+cfgJSON)
	}
	if tok := mintDaemonPoolToken(store, signer, route.AgentOpencode); tok != "" {
		env = append(env, "OPENCODE_API_KEY="+tok)
	}
	topo := activePoolTopology(store)
	pool := opencode.NewPool(resolved, topo.Middle.EffectiveMaxWorkers(2)).
		WithLogger(logx.Default().Component("opencode.pool"))
	pool.Warm(env, paths.ConfigDir())
	return pool
}

func mintDaemonPoolToken(store *vault.Store, signer *auth.SessionSigner, agent route.AgentID) string {
	if signer == nil {
		return ""
	}
	profiles, err := clientTokenProfiles(store, "")
	if err != nil {
		return ""
	}
	pid := os.Getpid()
	start, err := proc.StartTime(pid)
	if err != nil {
		return ""
	}
	tok, err := signer.Mint(auth.SessionClaims{
		Profiles: profiles,
		PID:      pid,
		Start:    start,
		Agent:    agent,
	})
	if err != nil {
		return ""
	}
	return tok
}

func warmOpencodeConfig(addr string, store *vault.Store) string {
	if addr == "" {
		addr = DefaultProxyAddr
	}
	base := strings.TrimRight(addr, "/")
	if !strings.Contains(base, "://") {
		base = "http://" + base
	}
	modelsMap := map[string]any{}
	if cat, err := LoadModelCatalog(store); err == nil {
		for _, id := range cat.IDs() {
			modelsMap[string(id)] = map[string]any{}
		}
	}
	addServedModels(store, modelsMap)
	if len(modelsMap) == 0 {
		return ""
	}
	doc := map[string]any{
		"$schema": "https://opencode.ai/config.json",
		"provider": map[string]any{launch.ProxyProvider: map[string]any{
			"npm":     "@ai-sdk/openai-compatible",
			"name":    launch.ProxyProvider,
			"options": map[string]any{"baseURL": base + "/v1", "apiKey": "{env:OPENCODE_API_KEY}"},
			"models":  modelsMap,
		}},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	return string(raw)
}

func addServedModels(store *vault.Store, into map[string]any) {
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return
	}
	cache := dbxServedCache()
	now := time.Now().UTC()
	for _, spec := range reg.AllProviders() {
		for _, prof := range reg.Accounts(spec.ID) {
			served, ok, _ := cache.Get(string(spec.ID.Login(prof.ID)), now)
			if !ok {
				continue
			}
			for _, m := range served {
				into[string(m.ID)] = map[string]any{}
				// A dispatch names the catalog id; opencode refuses a model its config does not list.
				into[string(registry.CatalogModel(spec, m.ID))] = map[string]any{}
			}
		}
	}
}

// DaemonLeaseClient connects to the running proxy daemon's warm server pool; nil falls back to local.
func DaemonLeaseClient(ctx context.Context) servers.LeaseManager {
	addr, tok, ok := daemonClientAuth(ctx, route.AgentOpencode)
	if !ok {
		return nil
	}
	return daemon.NewLeaseClient(addr, tok)
}

// DaemonDispatchClient connects to the running proxy daemon's detached dispatch manager; nil falls back to local.
func DaemonDispatchClient(ctx context.Context) *daemon.DispatchClient {
	addr, tok, ok := daemonClientAuth(ctx, "")
	if !ok {
		return nil
	}
	return daemon.NewDispatchClient(addr, tok)
}

func daemonClientAuth(ctx context.Context, agent route.AgentID) (string, string, bool) {
	st, err := proxyController{}.lifecycle().Status(ctx)
	if err != nil || !st.Healthy || st.Health == nil || st.Health.Addr == "" {
		return "", "", false
	}
	store, err := OpenVaultStore(ctx, "")
	if err != nil {
		return "", "", false
	}
	defer func() { _ = store.Close() }()
	minter, err := proxyMinter(ctx, store)
	if err != nil {
		return "", "", false
	}
	profiles, err := clientTokenProfiles(store, "")
	if err != nil {
		return "", "", false
	}
	tok, err := minter.Mint(auth.SessionClaims{
		Profiles:  profiles,
		ExpiresAt: time.Now().Add(clientTokenTTL).Unix(),
		Agent:     agent,
	})
	if err != nil {
		return "", "", false
	}
	return st.Health.Addr, tok, true
}

// startProxyDaemon spawns `gateway proxy --serve` in its own session and waits for a healthy /healthz.
func startProxyDaemon(ctx context.Context) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	stateDir := paths.StateDir()
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	if kickstartProxyAgent(ctx) {
		return awaitProxyHealthy(ctx, stateDir, 0)
	}
	logFile, err := os.OpenFile(filepath.Join(stateDir, "proxy.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()
	cmd := exec.Command(exe, "gateway", "proxy", "--serve")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	if err := awaitProxyHealthy(ctx, stateDir, pid); err != nil {
		return fmt.Errorf("%w (see %s)", err, logFile.Name())
	}
	return nil
}

func awaitProxyHealthy(ctx context.Context, stateDir string, pid int) error {
	life := &daemon.Lifecycle{StateDir: stateDir}
	deadline := time.Now().Add(proxyStartWait)
	for time.Now().Before(deadline) {
		// pid 0 is a LaunchAgent start, whose pid launchd picks; any healthy daemon then counts.
		if st, err := life.Status(ctx); err == nil && st.Healthy && (pid == 0 || st.State.PID == pid) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(proxyStartPoll):
		}
	}
	return fmt.Errorf("proxy pid %d did not answer /healthz within %s", pid, proxyStartWait)
}
