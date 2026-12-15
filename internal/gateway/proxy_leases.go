package gateway

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/bank"
	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/logx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/proxy/team"
	"github.com/edotau/claude-code/internal/store/vault"
	"github.com/edotau/claude-code/internal/tools/codegraph"
)

// reloadProxyTeams reads the proxy-teams overlay from a read-only vault handle at each reload.
func reloadProxyTeams(vaultPath string) func() (*team.Teams, error) {
	return func() (*team.Teams, error) {
		ro, err := OpenVaultReadOnly(context.Background(), vaultPath)
		if err != nil {
			return nil, err
		}
		defer func() { _ = ro.Close() }()
		ov, _, err := ro.GetOverlay("proxy-teams")
		if err != nil {
			return nil, err
		}
		return team.Load(nil, ov)
	}
}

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
	cfg.ReloadTeams = reloadProxyTeams(vaultPath)
	if mask, err := daemon.NewMaskServer(MaskSockPath(), lazy); err == nil {
		mask.SetVaultAuth(newGatewayVaultAuth(lazy))
		cfg.Mask = mask
	}
	if jevUp := proxyJevUpstream(store); jevUp != "" {
		cfg.JevUpstream = jevUp
	}
	sweepCoworkersAtStart(context.Background())
	var closers []func()
	if pool := startDaemonOpencodePool(cfg.Addr, store, signer); pool != nil {
		cfg.Leases = pool
		closers = append(closers, func() { _ = pool.Close() })
	}
	ipc := piIPCHandlers(cfg.JevUpstream)
	if workers, closeWorkers := startDaemonPiPool(cfg.Addr, store, signer, ipc); workers != nil {
		cfg.Workers = workers
		closers = append(closers, closeWorkers)
	}
	stateDir := cfg.StateDir
	if exe := resolvedStartExe(); exe != "" && stateDir != "" {
		cfg.Dispatches = dispatchexec.NewDetachedManager(exe, filepath.Join(stateDir, "dispatch"))
		cfg.SpawnReplacement = spawnReplacementProxy(stateDir, exe)
	}
	cfg.GraphSync = graphAndBankSync(stateDir)
	return cfg, func() {
		for _, fn := range closers {
			fn()
		}
	}
}

// proxyJevUpstream is CLAUDE_JEV_UPSTREAM from the process env, else from the vault env bucket; "" when unset.
func proxyJevUpstream(store *vault.Store) string {
	if jevUp := strings.TrimSpace(os.Getenv("CLAUDE_JEV_UPSTREAM")); jevUp != "" {
		return jevUp
	}
	if jevUp, ok, _ := store.GetEnv("CLAUDE_JEV_UPSTREAM"); ok {
		return strings.TrimSpace(jevUp)
	}
	return ""
}

// gatewayVaultAuth serves the mask socket's /vault/seal and /auth/login against the daemon's lazy vault.
type gatewayVaultAuth struct {
	lazy   *lazyVault
	forget func(context.Context, route.LoginID) error
}

func newGatewayVaultAuth(lazy *lazyVault) *gatewayVaultAuth {
	return &gatewayVaultAuth{lazy: lazy, forget: lazy.Forget}
}

// Seal stores req.Value as a sealed secret, then drops the cached token of every login that reads that name.
func (g *gatewayVaultAuth) Seal(ctx context.Context, req daemon.SealRequest) error {
	var logins []route.LoginID
	err := g.lazy.with(ctx, func(store *vault.Store) error {
		if err := store.SetSecret(ctx, req.Name, req.Value); err != nil {
			return err
		}
		if reg, err := LoadProviderRegistry(store); err == nil {
			logins = loginsReadingSecret(reg, req.Name)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, login := range logins {
		err = errors.Join(err, g.forget(ctx, login))
	}
	return err
}

// Login drops the profile's cached token and mints a fresh one; the reply names the outcome, never the token.
func (g *gatewayVaultAuth) Login(ctx context.Context, req daemon.LoginRequest) (daemon.LoginReply, error) {
	reply := daemon.LoginReply{Provider: req.Provider, Profile: req.Profile}
	if reply.Profile == "" {
		reply.Profile = req.Provider
	}
	var reg *registry.Registry
	err := g.lazy.with(ctx, func(store *vault.Store) (err error) {
		reg, err = LoadProviderRegistry(store)
		return err
	})
	if err != nil {
		return reply, err
	}
	spec, prof, ok := reg.Profile(route.ProviderID(reply.Provider), route.ProfileID(reply.Profile))
	if !ok {
		reply.Status = "unknown_profile"
		return reply, nil
	}
	if err := g.forget(ctx, prof.Login()); err != nil {
		return reply, err
	}
	switch _, err := g.lazy.Acquire(ctx, spec, prof); {
	case errors.Is(err, auth.ErrNeedsLogin):
		reply.Status = "needs_login"
	case err != nil:
		reply.Status = "failed"
	default:
		reply.OK, reply.Status = true, "ok"
	}
	return reply, nil
}

// loginsReadingSecret lists the logins whose profile names secret as its key, client id or client secret.
func loginsReadingSecret(reg *registry.Registry, secret string) []route.LoginID {
	var out []route.LoginID
	for _, spec := range reg.AllProviders() {
		for _, prof := range reg.AllProfiles(spec.ID) {
			for _, ref := range []string{prof.SecretName, prof.ClientSecretName, prof.ClientIDSecret,
				prof.AuthSpec.SecretRef, prof.AuthSpec.ClientSecretRef} {
				if ref == secret {
					out = append(out, prof.Login())
					break
				}
			}
		}
	}
	return out
}

// graphAndBankSync is the daemon's debounced background job; the bank rides it, pulling at session start and
// pushing after edits and at Stop.
func graphAndBankSync(stateDir string) daemon.GraphSyncFunc {
	return func(ctx context.Context, root string) error {
		memDir, dbPath := bank.DefaultPaths()
		m, err := codegraph.RenderRepoMap(ctx, stateDir, memDir, root)
		if err == nil && m.NotePath != "" {
			_, _, err = bank.WriteRepoMap(ctx, bank.RepoMapOptions{MemoryDir: memDir, DBPath: dbPath}, m.NotePath, m.Content)
		}
		if _, shareErr := bank.ShareBank(ctx, memDir, stateDir, time.Now()); shareErr != nil {
			err = errors.Join(err, shareErr)
		}
		plansDir := filepath.Join(paths.ConfigDir(), "plans")
		var settleErr error
		if _, err := os.Stat(filepath.Join(plansDir, ".git")); err == nil {
			_, settleErr = bank.SettleRepo(ctx, plansDir)
		}
		return errors.Join(err, settleErr, shadowRepos(ctx, dbPath, stateDir, []string{memDir, plansDir}))
	}
}

// shadowRepos bundles the repos one way to the off-disk archive remotes when that archive is enabled.
func shadowRepos(ctx context.Context, dbPath, stateDir string, repos []string) error {
	cfg, err := bank.LoadArchiveConfig(bank.DefaultArchiveEnvPath(dbPath), false)
	if err != nil {
		return err
	}
	rep, err := bank.ShadowRepos(ctx, cfg, paths.VaultPath(), stateDir, repos, time.Now())
	errs := []error{err}
	for _, r := range rep.Repos {
		if r.Error != "" {
			errs = append(errs, fmt.Errorf("shadow %s: %s", r.Repo, r.Error))
		}
	}
	return errors.Join(errs...)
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
		env = append(env, launch.DispatchTokenEnv+"="+tok)
	}
	topo := activePoolTopology(store)
	pool := opencode.NewPool(resolved, topo.Middle.EffectiveMaxWorkers(2)).
		WithLogger(logx.Default().Component("opencode.pool")).WithRecords(CoworkerDir())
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
	var cat interface{ IDs() []route.ModelID } = noCatalog{}
	if loaded, err := LoadModelCatalog(store); err == nil {
		cat = loaded
	}
	ids := collectPoolModels(store, cat)
	if len(ids) == 0 {
		return ""
	}
	cfg, err := launch.OpencodePoolConfig(base+"/v1", ids)
	if err != nil {
		return ""
	}
	return cfg
}

// noCatalog stands in when the model catalog cannot be read, so the served models still reach the warm config.
type noCatalog struct{}

func (noCatalog) IDs() []route.ModelID { return nil }

func addServedModelsFor(reg *registry.Registry, into map[string]any) {
	if reg == nil {
		return
	}
	cache := dbxServedCache()
	now := time.Now().UTC()
	for _, spec := range reg.AllProviders() {
		for alias, target := range spec.ModelAliases {
			into[string(alias)] = struct{}{}
			into[string(target)] = struct{}{}
		}
		for _, prof := range reg.Accounts(spec.ID) {
			served, ok, _ := cache.Get(string(spec.ID.Login(prof.ID)), now)
			if ok {
				addServedEntries(spec, prof, served, into)
			}
			if spec.ID == route.ProviderDatabricks {
				if gw, hasGW := cachedGatewayModelsForHost(cache, prof.WorkspaceHost); hasGW {
					addGatewayModelNames(gw, into)
				}
			}
		}
	}
	if entry, ok := cache.Entry(gatewayCacheKey); ok {
		addGatewayModelNames(entry.Models, into)
	}
}

func addServedEntries(spec registry.ProviderSpec, prof registry.ProfileSpec, served []reach.ServedModel, into map[string]any) {
	for _, m := range served {
		into[string(m.ID)] = struct{}{}
		if m.Served != "" {
			into[string(m.Served)] = struct{}{}
		}
		// A dispatch names the catalog id; opencode refuses a model its config does not list.
		into[string(registry.CatalogModelFor(spec, prof, m.ID))] = struct{}{}
	}
}

func addGatewayModelNames(modelsList []reach.ServedModel, into map[string]any) {
	for _, m := range modelsList {
		plain := strings.TrimPrefix(string(m.ID), gatewayServedPrefix)
		if plain != "" {
			into[plain] = struct{}{}
		}
		if m.Served != "" {
			into[string(m.Served)] = struct{}{}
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

func openVaultClientMinter(ctx context.Context) (*vault.Store, launch.Minter, error) {
	if ro, err := OpenVaultReadOnly(ctx, ""); err == nil {
		if minter, mErr := proxyMinter(ctx, ro); mErr == nil {
			return ro, minter, nil
		}
		_ = ro.Close()
	}
	store, err := OpenVaultStore(ctx, "")
	if err != nil {
		return nil, nil, err
	}
	minter, err := proxyMinter(ctx, store)
	if err != nil {
		_ = store.Close()
		return nil, nil, err
	}
	return store, minter, nil
}

func daemonClientAuth(ctx context.Context, agent route.AgentID) (string, string, bool) {
	st, err := proxyController{}.lifecycle().Status(ctx)
	if err != nil || !st.Healthy || st.Health == nil || st.Health.Addr == "" {
		return "", "", false
	}
	store, minter, err := openVaultClientMinter(ctx)
	if err != nil {
		return "", "", false
	}
	defer func() { _ = store.Close() }()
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

// startProxyDaemon starts the daemon once: starters queue on a lock, and one that waited takes the daemon it finds.
func startProxyDaemon(ctx context.Context) error {
	stateDir := paths.StateDir()
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return err
	}
	return startProxyOnce(ctx, stateDir, spawnProxyDaemon)
}

// startProxyOnce runs spawn under the start lock unless a healthy daemon is already recorded.
func startProxyOnce(ctx context.Context, stateDir string, spawn func(context.Context, string) error) error {
	unlock, err := lockProxyStart(ctx, stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	life := &daemon.Lifecycle{StateDir: stateDir}
	if st, err := life.Status(ctx); err == nil && st.Healthy {
		return nil // another starter brought it up while this one waited; a second kickstart would kill that daemon
	}
	if proxyBooting(stateDir) && awaitProxyHealthy(ctx, stateDir, 0) == nil {
		return nil // launchd's login-time copy was mid-start; it is up now and was not killed
	}
	return spawn(ctx, stateDir)
}

// proxyBootLock is held by a daemon from process start until its record shows it healthy.
func proxyBootLock(stateDir string) string { return filepath.Join(stateDir, "proxy.boot.lock") }

// proxyBooting reports a daemon that is mid-start, whoever started it.
func proxyBooting(stateDir string) bool {
	unlock, free := fsx.TryLock(proxyBootLock(stateDir))
	unlock()
	return !free
}

// lockProxyStart waits for the start lock; its holder is spawning a daemon, which takes at most proxyStartWait.
func lockProxyStart(ctx context.Context, stateDir string) (func(), error) {
	return lockStateFile(ctx, filepath.Join(stateDir, "proxy.start.lock"), 2*proxyStartWait)
}

// lockStateFile takes an exclusive lock on a state file, creating it, and gives up after wait.
func lockStateFile(ctx context.Context, path string, wait time.Duration) (func(), error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return nil, err
	}
	_ = file.Close()
	deadline := time.Now().Add(wait)
	for {
		if unlock, ok := fsx.TryLock(path); ok {
			return unlock, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("%s has been held for %s", path, wait)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(proxyStartPoll):
		}
	}
}

// spawnProxyDaemon runs `gateway proxy --serve` through the LaunchAgent, else in its own session, until /healthz.
func spawnProxyDaemon(ctx context.Context, stateDir string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if kickstartProxyAgent(ctx) {
		if awaitProxyHealthy(ctx, stateDir, 0) == nil {
			return nil
		}
	}
	logFile, err := os.OpenFile(filepath.Join(stateDir, "proxy.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()
	cmd := exec.Command(exe, "gateway", "proxy", "--serve")
	cmd.Stdout, cmd.Stderr = logFile, logFile
	proc.PrepareDetached(cmd)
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

func resolvedStartExe() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	exe = strings.TrimSuffix(exe, " (deleted)")
	if resolved, rerr := filepath.EvalSymlinks(exe); rerr == nil && resolved != "" {
		return resolved
	}
	return exe
}

// spawnReplacementProxy launches a detached successor inheriting listenerFile on FD 3 and waits for its /healthz.
func spawnReplacementProxy(stateDir, exePath string) func(context.Context, *os.File) (int, error) {
	return func(ctx context.Context, listenerFile *os.File) (int, error) {
		addr, err := daemon.ListenerFileAddr(listenerFile)
		if err != nil {
			return 0, err
		}
		logFile, err := os.OpenFile(filepath.Join(stateDir, "proxy.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return 0, err
		}
		defer func() { _ = logFile.Close() }()
		// --addr names the inherited listener so the successor adopts it rather than binding its default address.
		cmd := exec.Command(exePath, "gateway", "proxy", "--serve", "--addr", addr)
		cmd.Stdout, cmd.Stderr = logFile, logFile
		cmd.ExtraFiles = []*os.File{listenerFile}
		cmd.Env = append(os.Environ(), daemon.InheritListenerFDEnv+"=3")
		proc.PrepareDetached(cmd)
		if err := cmd.Start(); err != nil {
			return 0, err
		}
		exited := make(chan struct{})
		waitCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() { _ = cmd.Wait(); close(exited); cancel() }() // reaps the successor whenever it exits: no zombie
		pid := cmd.Process.Pid
		if err := awaitProxyHealthy(waitCtx, stateDir, pid); err != nil {
			if ctx.Err() == nil && waitCtx.Err() != nil {
				err = fmt.Errorf("proxy successor pid %d exited before answering /healthz", pid)
			}
			if termErr := terminateFailedReplacement(cmd.Process, exited); termErr != nil {
				err = errors.Join(err, termErr)
			}
			return 0, fmt.Errorf("%w (see %s)", err, logFile.Name())
		}
		return pid, nil
	}
}

// replacementStopWait bounds each step of stopping a successor that never became healthy.
const replacementStopWait = time.Second

// terminateFailedReplacement stops a successor that never became healthy and confirms its exit, escalating to
// SIGKILL, so endpoint recovery never races a successor that is still shutting down.
func terminateFailedReplacement(p *os.Process, exited <-chan struct{}) error {
	// The successor leads its own session; a straggler left in it must not keep the shared listener FD open.
	defer func() { _ = proc.SignalGroup(p, true) }()
	if exitedWithin(exited, 0) {
		return nil
	}
	if err := proc.SignalGroup(p, false); err != nil {
		return fmt.Errorf("proxy: stop failed successor pid %d: %w", p.Pid, err)
	}
	if exitedWithin(exited, replacementStopWait) {
		return nil
	}
	if err := proc.SignalGroup(p, true); err != nil {
		return fmt.Errorf("proxy: kill failed successor pid %d: %w", p.Pid, err)
	}
	if exitedWithin(exited, replacementStopWait) {
		return nil
	}
	return fmt.Errorf("proxy: failed successor pid %d did not exit after SIGKILL", p.Pid)
}

func exitedWithin(exited <-chan struct{}, wait time.Duration) bool {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-exited:
		return true
	case <-timer.C:
		return false
	}
}
