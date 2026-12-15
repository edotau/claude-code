package gateway

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/inventory"
	"github.com/edotau/claude-code/internal/provider/registry"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/provider/routing/pick"
	"github.com/edotau/claude-code/internal/provider/routing/quota"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/proxy/dialect"
	"github.com/edotau/claude-code/internal/proxy/ladder"
	"github.com/edotau/claude-code/internal/proxy/session"
	"github.com/edotau/claude-code/internal/proxy/upstream"
	"github.com/edotau/claude-code/internal/store/vault"
)

// proxyStartWait bounds how long a spawned daemon may take to answer /healthz.
const (
	proxyStartWait = 10 * time.Second
	proxyStartPoll = 100 * time.Millisecond
)

// proxyController implements ProxyController on internal/proxy/daemon.
type proxyController struct{}

func NewProxyController() ProxyController { return proxyController{} }

func (proxyController) lifecycle() *daemon.Lifecycle {
	return &daemon.Lifecycle{StateDir: paths.StateDir(), Start: startProxyDaemon}
}

// Serve runs the daemon in the foreground until ctx ends, SIGINT/SIGTERM arrives, or a successor takes over :18765.
func (proxyController) Serve(ctx context.Context, addr string) error {
	// Claim any inherited listener FD before spawning warm worker pools so children never inherit FD 3 or its env var.
	inheritedLn := daemon.AdoptInheritedListener(addr, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "proxy: "+format+"\n", args...)
	})
	defer func() {
		if inheritedLn != nil {
			_ = inheritedLn.Close()
		}
	}()
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer holdProxyBoot(ctx, paths.StateDir())() // a starter that sees the mark waits; it does not kill this daemon
	cfg, closeDeps, err := loadProxyConfig(ctx, addr)
	if err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("start interrupted by a stop signal before the proxy was ready: %w", err)
		}
		return err
	}
	defer closeDeps()
	cfg.Listener = inheritedLn
	srv, err := daemon.New(cfg)
	if err != nil {
		return err
	}
	if err := srv.Listen(ctx); err != nil {
		return err
	}
	inheritedLn = nil // srv now owns closing the listener on shutdown
	if err := refuseSecondProxy(ctx, srv.Addr(), cfg.Addr); err != nil {
		return err
	}
	return srv.Serve(ctx)
}

// holdProxyBoot marks this daemon as mid-start until release; a second daemon waits for the first to finish.
func holdProxyBoot(ctx context.Context, stateDir string) (release func()) {
	unlock, err := lockStateFile(ctx, proxyBootLock(stateDir), proxyStartWait)
	if err != nil {
		return func() {} // the mark is advisory: without it a starter may restart this daemon once
	}
	release = sync.OnceFunc(unlock)
	go func() {
		_ = awaitProxyHealthy(ctx, stateDir, os.Getpid())
		release()
	}()
	return release
}

// refuseSecondProxy ends a daemon that fell back to a free port or bound another address beside a healthy proxy.
func refuseSecondProxy(ctx context.Context, bound, want string) error {
	if st, err := (proxyController{}).lifecycle().Status(ctx); err == nil && st.Healthy && st.Health != nil &&
		st.Health.PID != os.Getpid() && st.Health.Addr != "" && st.Health.Addr != bound {
		return fmt.Errorf("a proxy daemon (pid %d) already serves %s; stop it with --stop or replace it with --restart",
			st.Health.PID, st.Health.Addr)
	}
	if bound == want {
		return nil
	}
	h, err := (&daemon.Lifecycle{}).Probe(ctx, want)
	if err != nil || !h.OK || h.PID == os.Getpid() {
		return nil // the address is held by something else, or by nothing that answers: the fallback port stands
	}
	return fmt.Errorf("a proxy daemon (pid %d) already serves %s; stop it with --stop or replace it with --restart", h.PID, want)
}

func (c proxyController) Status(ctx context.Context) (string, error) {
	st, err := c.lifecycle().Status(ctx)
	if err != nil {
		return "", err
	}
	return FormatProxyStatus(st), nil
}

// Start leaves a healthy daemon alone and starts a stopped one; either way it returns the status line.
func (c proxyController) Start(ctx context.Context) (string, error) {
	if _, err := ensureProxy(ctx); err != nil {
		return "", err
	}
	return c.Status(ctx)
}

func (c proxyController) Stop(ctx context.Context) error {
	return c.lifecycle().Stop(ctx)
}

// Restart replaces the daemon; listener FD handoff transfers :18765 before the old process drains in the background.
func (c proxyController) Restart(ctx context.Context, ifChanged bool) (string, error) {
	life := c.lifecycle()
	st, err := life.Status(ctx)
	if !ifChanged {
		return restartProxyNow(ctx, life, st, err)
	}
	if err != nil {
		return "", err
	}
	return restartProxyIfChanged(ctx, life, st)
}

func restartProxyNow(ctx context.Context, life *daemon.Lifecycle, st daemon.Status, statusErr error) (string, error) {
	if statusErr == nil && st.Recorded && st.Alive && st.Healthy {
		if _, herr := life.Handoff(ctx, daemon.HandoffRequest{}); herr == nil {
			return restartedNote(st), nil
		} else if !errors.Is(herr, daemon.ErrHandoffUnsupported) {
			return "", herr
		}
	}
	if err := life.Stop(ctx); err != nil {
		return "", err
	}
	if err := startProxyDaemon(ctx); err != nil {
		return "", err
	}
	return restartedNote(st), nil
}

func restartProxyIfChanged(ctx context.Context, life *daemon.Lifecycle, st daemon.Status) (string, error) {
	if !st.Recorded || !st.Alive {
		return "not running", nil
	}
	hash, err := daemon.ExeHash()
	if err != nil {
		return "", err
	}
	if st.State.Exe == hash {
		return "unchanged", nil
	}
	if st.Health != nil && (st.Health.Leases > 0 || st.Health.Dispatches > 0) {
		return busyNote(st.Health), nil
	}
	if st.Healthy {
		// IfIdle makes the old daemon recount its work when it serves the request, closing the gap after st.Health.
		if _, herr := life.Handoff(ctx, daemon.HandoffRequest{IfIdle: true}); herr == nil {
			return restartedNote(st), nil
		} else if busy, ok := errors.AsType[*daemon.BusyError](herr); ok {
			b := busy.Busy
			return busyNote(&daemon.Health{Inflight: b.Inflight, Leases: b.Leases, Dispatches: b.Dispatches}), nil
		} else if !errors.Is(herr, daemon.ErrHandoffUnsupported) {
			return "", herr
		} else if note := busyNote(st.Health); note != "" {
			return note, nil
		}
	}
	acted, err := life.RestartIfChanged(ctx, hash)
	if err != nil {
		return "", err
	}
	if acted {
		return restartedNote(st), nil
	}
	return "unchanged", nil
}

// busyNote names the harness work a replacement would cut off; an install's --if-changed restart then waits for the
// next install, while an explicit --restart still replaces the daemon at once.
func busyNote(h *daemon.Health) string {
	if h == nil || h.Inflight+int64(h.Leases)+int64(h.Dispatches) == 0 {
		return ""
	}
	return fmt.Sprintf("busy: %d in flight, %d leases, %d dispatches; not replaced now", h.Inflight, h.Leases, h.Dispatches)
}

// restartedNote says what the old daemon took with it: a warm server's sessions end with their daemon.
func restartedNote(old daemon.Status) string {
	if old.Health == nil || old.Health.Leases == 0 {
		return "restarted"
	}
	return fmt.Sprintf("restarted; %d warm-server leases ended with the old daemon, their dispatches fail", old.Health.Leases)
}

func FormatProxyStatus(st daemon.Status) string {
	switch {
	case !st.Recorded:
		return "proxy: not running"
	case !st.Alive:
		return fmt.Sprintf("proxy: stale record (pid %d is gone)", st.State.PID)
	case !st.Healthy:
		return fmt.Sprintf("proxy: pid %d alive, /healthz not answering", st.State.PID)
	}
	h := st.Health
	return fmt.Sprintf("proxy: up  pid=%d  addr=%s  uptime=%ds  sessions=%d  inflight=%d  leases=%d",
		h.PID, h.Addr, h.UptimeS, h.Sessions, h.Inflight, h.Leases)
}

// lazyVault opens the vault per access, so the long-lived daemon holds its file lock only to read or write.
// mu orders this process's read-write opens; acq lives for the daemon so tokens and backoffs outlast one request.
type lazyVault struct {
	mu        sync.Mutex
	acq       *auth.Acquirer
	vaultPath string
}

// NewVaultAcquirer returns one Acquirer that opens vaultPath per access (shared lock to read, serialized exclusive
// write) and keeps minted tokens and backoffs in memory, so several checks in one process mint each token once.
func NewVaultAcquirer(vaultPath string) *auth.Acquirer {
	lazy := &lazyVault{acq: auth.NewAcquirer(nil, nil), vaultPath: vaultPath}
	return lazy.acq.Opening(lazy.open)
}

// open is the daemon's auth.Opener: a read takes the shared file lock, a write the exclusive one under mu.
func (v *lazyVault) open(ctx context.Context, write bool) (*vault.Store, func(), error) {
	if !write {
		return vaultOpener(v.vaultPath)(ctx, false)
	}
	v.mu.Lock()
	store, release, err := vaultOpener(v.vaultPath)(ctx, true)
	if err != nil {
		v.mu.Unlock()
		return nil, nil, err
	}
	return store, func() { release(); v.mu.Unlock() }, nil
}

// vaultOpener opens vaultPath for one Acquirer access; a missing vault file is no vault, any other failure an error.
func vaultOpener(vaultPath string) auth.Opener {
	return func(ctx context.Context, write bool) (*vault.Store, func(), error) {
		open := OpenVaultReadOnly
		if write {
			open = OpenVaultStore
		}
		store, err := open(ctx, vaultPath)
		if errors.Is(err, vault.ErrNotInitialized) {
			return nil, func() {}, nil
		}
		if err != nil {
			return nil, nil, err
		}
		return store, func() { _ = store.Close() }, nil
	}
}

func (v *lazyVault) with(ctx context.Context, fn func(*vault.Store) error) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	store, err := OpenVaultStore(ctx, v.vaultPath)
	if err != nil {
		return fmt.Errorf("open vault: %w", err)
	}
	defer func() { _ = store.Close() }()
	return fn(store)
}

func prewarmProxyTokens(ctx context.Context, live *liveOverlay, lazy *lazyVault) {
	const (
		interval = 2 * time.Minute
		window   = 10 * time.Minute
	)
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			lazy.Prewarm(ctx, live.reg(), window)
		}
	}
}

// ListSecrets and GetSecret satisfy daemon.SecretSource for the mask socket.
func (v *lazyVault) ListSecrets() (names []string, err error) {
	err = v.with(context.Background(), func(store *vault.Store) error {
		names, err = store.ListSecrets()
		return err
	})
	return names, err
}

func (v *lazyVault) GetSecret(ctx context.Context, name string) (value string, err error) {
	err = v.with(ctx, func(store *vault.Store) error {
		value, err = store.GetSecret(ctx, name)
		return err
	})
	return value, err
}

// SnapshotSecrets skips reopening the vault when vault-v1.db is unchanged, and reads all secrets under one open.
func (v *lazyVault) SnapshotSecrets(ctx context.Context, prevStamp string) ([]string, string, bool, error) {
	info, err := os.Stat(paths.VaultPath())
	if err != nil {
		return nil, "", false, err
	}
	stamp := fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
	if prevStamp != "" && stamp == prevStamp {
		return nil, stamp, false, nil
	}
	var values []string
	err = v.with(ctx, func(store *vault.Store) error {
		names, err := store.ListSecrets()
		if err != nil {
			return err
		}
		values = make([]string, 0, len(names))
		for _, name := range names {
			val, err := store.GetSecret(ctx, name)
			if err != nil {
				return err
			}
			values = append(values, val)
		}
		return nil
	})
	if err != nil {
		return nil, "", false, err
	}
	return values, stamp, true, nil
}

// loadProxyConfig reads the startup facts under one vault open and releases the file before serving.
func loadProxyConfig(ctx context.Context, addr string) (cfg daemon.Config, closeDeps func(), err error) {
	leave := enterProxyDaemon()
	lazy := &lazyVault{acq: auth.NewAcquirer(nil, nil)}
	err = lazy.with(ctx, func(store *vault.Store) error {
		cfg, closeDeps, err = proxyConfig(ctx, store, lazy, addr)
		return err
	})
	if err != nil {
		leave()
		return daemon.Config{}, nil, err
	}
	inner := closeDeps
	return cfg, func() {
		if inner != nil {
			inner()
		}
		leave()
	}, nil
}

// proxyConfig builds every daemon dependency from the vault and the state dir; the closer releases them.
func proxyConfig(ctx context.Context, store *vault.Store, lazy *lazyVault, addr string) (daemon.Config, func(), error) {
	stateDir := paths.StateDir()
	provDir := filepath.Join(stateDir, "providers")
	reg, err := LoadProviderRegistry(store)
	if err != nil {
		return daemon.Config{}, nil, err
	}
	secret, err := auth.LoadRouterSecret(ctx, store)
	if err != nil {
		return daemon.Config{}, nil, fmt.Errorf("router secret: %w", err)
	}
	signer, err := auth.NewSessionSigner(secret)
	if err != nil {
		return daemon.Config{}, nil, err
	}
	sessions, err := session.NewStore(signer, proc.Alive)
	if err != nil {
		return daemon.Config{}, nil, err
	}
	live := newLiveOverlay(store, reg)
	caller, err := upstream.NewCaller(upstream.Options{
		Creds: lazy, Forget: lazy.Forget, ForgetAuth: lazy.ForgetAuth, Profiles: live,
	})
	if err != nil {
		return daemon.Config{}, nil, err
	}
	usageLedger, err := OpenUsageLedger(ctx)
	if err != nil {
		return daemon.Config{}, nil, err
	}
	prewarmCtx, stopPrewarm := context.WithCancel(context.Background())
	go prewarmProxyTokens(prewarmCtx, live, lazy)
	closeDeps := func() { stopPrewarm(); _ = usageLedger.Close() }
	walker, err := buildProxyWalker(live, caller, usageSettler(usageLedger), stateDir, provDir)
	if err != nil {
		closeDeps()
		return daemon.Config{}, nil, err
	}
	cfg := daemon.Config{
		Addr: addr, StateDir: stateDir, Walker: walker, Planner: proxyPlanner{cache: newProxyPlanCache()}, Sessions: sessions,
		Pin:        live.pin,
		BuildStamp: paths.BuildStamp,
		Logf:       func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	}
	cfg.ExeHash, _ = daemon.ExeHash()
	cfg, closeExtras := withProxyExtras(cfg, store, lazy, signer)
	return cfg, func() { closeExtras(); closeDeps() }, nil
}

// buildProxyWalker wires the registry and catalog hooks through one overlay snapshot per request, so a changed
// overlay reaches the next request and never splits one.
func buildProxyWalker(
	live *liveOverlay, caller *upstream.Caller, settler ladder.UsageSink, stateDir, provDir string,
) (*ladder.Walker, error) {
	walkerCfg := ladder.Config{
		Codecs: dialect.DefaultRegistry(), Sender: slotSender{inner: caller}, Ledger: settler,
		State: inventory.NewStateStore(filepath.Join(provDir, "login-state.json")), OnLimitHit: recordLimitHit(provDir),
	}
	if tracker, err := quota.NewTracker(filepath.Join(provDir, "quota.json")); err == nil {
		walkerCfg.Quota = tracker
	}
	walkerCfg.Subscription = subscriptionPolicy
	seeded := withSnapshot(walkerCfg, live.seed, stateDir)
	seeded.Snapshot = func(ctx context.Context) ladder.Config {
		return withSnapshot(walkerCfg, live.snapshotFor(ctx), stateDir)
	}
	return ladder.NewWalker(seeded)
}

// withSnapshot binds every registry and catalog hook of cfg to snap; a nil catalog relays model facts as sent.
func withSnapshot(cfg ladder.Config, snap *overlaySnapshot, stateDir string) ladder.Config {
	reg, cat := snap.reg, snap.cat
	cfg.Snapshot, cfg.Profiles, cfg.Billing = nil, reg, profileBilling(reg)
	cfg.Served, cfg.Surface = servedModel(reg), upstreamSurface(reg)
	cfg.OnUnserved = markCellUnserved(stateDir, reg)
	if cat == nil {
		return cfg
	}
	cfg.Thinking = func(t route.Resolved) route.ThinkingMode {
		meta, _ := cat.Lookup(t.Model)
		return meta.Thinking
	}
	cfg.MaxOutput = func(t route.Resolved) int { return cat.MaxOutput(t.Model) }
	cfg.SchemaDrop = func(t route.Resolved) []string { return cat.SchemaDrop(t.Model) }
	cfg.ContentParts = func(t route.Resolved) bool { return cat.ContentParts(t.Model) }
	cfg.TextCalls = func(t route.Resolved) bool { return cat.TextCalls(t.Model) }
	return cfg
}

func MaskSockPath() string { return filepath.Join(paths.StateDir(), "mask.sock") }

// servedModel maps a hop's catalog model to the id its provider serves, through the one registry mapping.
func servedModel(reg *registry.Registry) func(route.Resolved) route.ModelID {
	return func(t route.Resolved) route.ModelID {
		if t.ModelNaming != nil && t.ModelNaming.Prefix() == gatewayServedPrefix {
			return t.ModelNaming.FormatServed(t.Model)
		}
		if t.Surface == route.SurfaceGateway { // a gateway hop on a serving profile: stampGateway set the system.ai. id
			return t.Served
		}
		prov, prof, _ := reg.Profile(t.Provider, t.Profile)
		return registry.ServedInProfile(prov, prof, t.Model, listedModels(string(t.Provider.Login(t.Profile))))
	}
}

func upstreamSurface(reg *registry.Registry) func(route.Resolved) route.Surface {
	return func(t route.Resolved) route.Surface {
		if t.Surface == route.SurfaceGateway {
			return route.SurfaceGateway
		}
		if prov, prof, ok := reg.Profile(t.Provider, t.Profile); ok {
			return prov.EffectiveSurface(prof)
		}
		return t.Surface
	}
}

// slotSender tracks live Databricks proxy calls in the shared slot pool so concurrent calls spread across dev/qa/prod.
type slotSender struct{ inner ladder.Sender }

func (s slotSender) Do(ctx context.Context, req upstream.Request) (*upstream.Response, error) {
	if req.Target.Provider.IsDatabricksWorkspace() && req.Target.Login.Valid() {
		release := HoldLoginSlot(req.Target.Login)
		defer release()
	}
	return s.inner.Do(ctx, req)
}

func (s slotSender) Remint(ctx context.Context, login route.LoginID) bool {
	return s.inner.Remint(ctx, login)
}

func (s slotSender) RemintTarget(ctx context.Context, target route.Resolved) bool {
	if tr, ok := s.inner.(interface {
		RemintTarget(context.Context, route.Resolved) bool
	}); ok {
		return tr.RemintTarget(ctx, target)
	}
	return s.inner.Remint(ctx, target.Login)
}

// proxyPlanner turns one proxied call into its try ladder through the same pick.Plan the CLI previews use.
type proxyPlanner struct {
	cache *proxyPlanCache
}

func (p proxyPlanner) Plan(ctx context.Context, in daemon.PlanInput) (route.RoutePlan, error) {
	if isUltraProxyCall(in) {
		return planUltraProxyRoute(ctx, in)
	}
	agent := cmp.Or(in.Agent, in.Claims.Agent)
	if agent == "" {
		agent = agentForWire(in.Wire)
	}
	rf := ResolveFlags{Model: string(in.Model), Profile: string(in.Profile), Surface: in.Surface,
		Session: cmp.Or(string(in.Dispatch), in.Claims.Dispatch, in.Claims.Nonce),
		Batch:   in.Dispatch != "" || in.Claims.Dispatch != ""}
	gwEnv := in.TargetProfile
	multiProfile := rf.Profile == "" && len(in.Claims.Profiles) > 1
	if rf.Profile == "" && len(in.Claims.Profiles) == 1 {
		rf.Profile = string(in.Claims.Profiles[0])
	}
	failover, admitted := claimFailover(in.Claims.Profiles, in.Claims.Failover, multiProfile)
	key := buildProxyPlanKey(agent, rf, in, multiProfile, gwEnv)
	key.failover = string(failover)
	var snap proxyPlanSnapshot
	if p.cache != nil {
		snap = p.cache.snapshot(ctx, paths.StateDir(), paths.VaultPath())
		if cached, ok := p.cache.get(snap, key); ok {
			return admitClaimed(cached, admitted)
		}
	}
	// No vault mutex: the plan path opens read-only, and an Acquire holds the write lock only to record a mint.
	rf = resolveProxyProvider(ctx, rf, in.Claims.Profiles, multiProfile)
	plan, err := planProxyRoute(ctx, agent, rf, in.Claims.Dispatch == "", gwEnv)
	if failover != "" {
		plan, err = withFailover(ctx, agent, rf, in.Claims.Profiles, failover, plan, err)
	}
	if err != nil {
		return plan, err
	}
	if len(plan.Hops) == 0 {
		return plan, errors.New(cmp.Or(plan.Reason, "no admitted hop"))
	}
	if p.cache != nil {
		p.cache.put(snap, key, planScope(route.ProviderID(rf.Provider), plan), plan)
	}
	return admitClaimed(plan, admitted)
}

func resolveProxyProvider(
	ctx context.Context, rf ResolveFlags, claimProfiles []route.ProfileID, multiProfile bool,
) ResolveFlags {
	if rf.Profile != "" {
		if prov, ok := findProfileProvider(ctx, route.ProfileID(rf.Profile)); ok {
			rf.Provider = string(prov)
		}
		return rf
	}
	if multiProfile && len(claimProfiles) > 0 {
		if prov, ok := singleProfilesProvider(ctx, claimProfiles); ok {
			rf.Provider = string(prov)
		}
	}
	return rf
}

// singleProfilesProvider returns the shared provider when every claimed profile belongs to it; mixed tokens do not.
func singleProfilesProvider(ctx context.Context, profiles []route.ProfileID) (route.ProviderID, bool) {
	reg, err := launchRegistry(ctx, "")
	if err != nil {
		return "", false
	}
	var shared route.ProviderID
	for _, id := range profiles {
		prov, ok := findProfileProviderIn(reg, id)
		if !ok {
			continue
		}
		if shared == "" {
			shared = prov
			continue
		}
		if prov != shared {
			return "", false
		}
	}
	return shared, shared != ""
}

// planProxyRoute spreads concurrent interactive Databricks calls across dev/qa/prod and adds sibling failover hops.
func planProxyRoute(
	ctx context.Context, agent route.AgentID, rf ResolveFlags, interactive bool, _ route.ProfileID,
) (route.RoutePlan, error) {
	provID := route.ProviderID(rf.Provider)
	rf.widen = true // the provider is the session's route, not a caller's ask
	if !provID.IsDatabricksWorkspace() || (rf.Profile != "" && isManualProfile(ctx, provID, route.ProfileID(rf.Profile))) {
		return PlanOrWiden(ctx, agent, rf)
	}
	leadRF := rf
	if rf.Profile == "" && interactive {
		leadRF.Session = ""
	}
	baseRF := leadRF
	baseRF.noSub = baseRF.Batch && baseRF.Profile == "" && provID != nativeProviderFor(agent)
	baseRF.keepProviderProfiles = true
	in, err := LoadPickInput(ctx, string(agent), baseRF)
	if err != nil {
		return route.RoutePlan{}, err
	}
	plan, err := pick.Plan(in)
	if len(plan.Hops) == 0 && rf.Profile == "" {
		return PlanOrWiden(ctx, agent, leadRF)
	}
	sibIn := in
	sibIn.Overlay.Profile, sibIn.Session, sibIn.Overlay.Fallback = "", "", route.FallbackAgents
	wide, werr := pick.Plan(sibIn)
	sibs := sameProviderHops(wide.Hops, agent, provID)
	wideOK := werr == nil && len(sibs) > 0
	if len(plan.Hops) == 0 && !wideOK {
		return PlanOrWiden(ctx, agent, leadRF)
	}
	out, outErr := mergeWorkspaceHops(rf, provID, interactive, plan, err, wide, sibs, wideOK)
	if len(out.Hops) > 0 {
		if reg, rerr := launchRegistry(ctx, rf.VaultPath); rerr == nil {
			StampRoutePlan(reg, &out)
		}
	}
	return out, outErr
}

func mergeWorkspaceHops(
	rf ResolveFlags, provID route.ProviderID, interactive bool,
	plan route.RoutePlan, err error, wide route.RoutePlan, sibs []route.Hop, wideOK bool,
) (route.RoutePlan, error) {
	if rf.Profile == "" {
		if len(plan.Hops) > 0 && wideOK {
			plan.Hops = appendSiblingHops(plan.Hops, sibs)
		}
		return plan, err
	}
	pinnedLogin := provID.Login(route.ProfileID(rf.Profile))
	switch {
	case len(plan.Hops) == 0 && wideOK:
		wide.Hops = sibs
		return wide, nil
	case len(plan.Hops) == 0:
		return plan, err
	case wideOK && interactive && loginInFlight(pinnedLogin) > 0:
		// A busy pinned login goes last, not away: admitClaimed may leave it the only hop the credential admits.
		wide.Hops = appendSiblingHops(sibs, plan.Hops)
		return wide, nil
	case wideOK:
		plan.Hops = appendSiblingHops(plan.Hops, sibs)
	}
	return plan, err
}

func sameProviderHops(hops []route.Hop, agent route.AgentID, prov route.ProviderID) []route.Hop {
	var out []route.Hop
	for _, h := range hops {
		if h.Route.Agent == agent && h.Route.Provider == prov {
			out = append(out, h)
		}
	}
	if len(out) > 0 {
		out[0].N, out[0].Role = 1, route.HopLead
	}
	return out
}

type hopKey struct {
	login   route.LoginID
	auth    string
	surface route.Surface
}

func appendSiblingHops(base, extra []route.Hop) []route.Hop {
	seen := make(map[hopKey]bool, len(base))
	for _, h := range base {
		seen[hopKey{login: h.Route.Login, auth: h.Route.PrincipalAuth(), surface: h.Route.Surface}] = true
	}
	out := append([]route.Hop(nil), base...)
	for _, h := range extra {
		k := hopKey{login: h.Route.Login, auth: h.Route.PrincipalAuth(), surface: h.Route.Surface}
		if seen[k] {
			continue
		}
		seen[k] = true
		h.N = len(out) + 1
		h.Role = route.HopSibling
		out = append(out, h)
	}
	return out
}

// PlanOrWiden widens a model unserved on the agent pin (e.g. fable on Databricks) to native or any provider; a
// provider the caller named is returned as planned, and only a launch or proxied call (rf.widen) may leave its own.
func PlanOrWiden(ctx context.Context, agent route.AgentID, rf ResolveFlags) (route.RoutePlan, error) {
	// A batch call that names no profile and not the native provider stays off subscription profiles, even on --pool auto.
	native := nativeProviderFor(agent)
	rf.noSub = rf.Batch && rf.Profile == "" && route.ProviderID(rf.Provider) != native
	plan, err := planCall(ctx, agent, rf)
	if len(plan.Hops) == 0 && shouldRerouteTraining(rf, plan.Skipped) {
		if wider, werr := rerouteTrainingPlan(ctx, agent, rf, plan.Skipped); werr == nil && len(wider.Hops) > 0 {
			return wider, nil
		}
	}
	// An explicit --profile never widens (E12); a caller-given provider is replaced only when rf.widen allows it.
	kept := rf.Provider != "" && (!rf.widen || !errors.Is(err, models.ErrUnserved))
	if len(plan.Hops) > 0 || rf.Model == "" || rf.Fallback != "" || rf.Profile != "" || kept {
		return plan, err
	}
	bestPlan, bestErr := plan, err
	if native != "" {
		nRF := rf
		nRF.Provider, nRF.Profile = string(native), ""
		if nRF.Pool == "" {
			nRF.Pool = string(route.PoolAuto)
		}
		wider, werr := planCall(ctx, agent, nRF)
		if werr == nil && len(wider.Hops) > 0 {
			return wider, nil
		}
		if errors.Is(bestErr, models.ErrUnserved) && werr != nil && !errors.Is(werr, models.ErrUnserved) {
			bestPlan, bestErr = wider, werr
		}
	}
	// The agent pin may name the launch provider too, so only the all-providers fallback reaches the model's own.
	rf.Provider, rf.Profile, rf.Fallback = "", "", string(route.FallbackAll)
	if rf.Pool == "" {
		rf.Pool = string(route.PoolAuto)
	}
	wider, werr := planCall(ctx, agent, rf)
	if rf.noSub {
		wider = batchHops(wider, agent)
	}
	if werr == nil && len(wider.Hops) > 0 {
		return wider, nil
	}
	if rf.noSub {
		bestPlan.Reason = fmt.Sprintf("model %s has no route; batch calls do not widen onto subscription profiles", rf.Model)
		bestErr = errors.Join(errors.New(bestPlan.Reason), bestErr)
	}
	return bestPlan, bestErr
}

// batchHops keeps a batch call on the agent it asked for: the all-providers fallback may not hand it to another agent.
func batchHops(plan route.RoutePlan, agent route.AgentID) route.RoutePlan {
	var kept []route.Hop
	for _, h := range plan.Hops {
		if h.Route.Agent == agent {
			h.N = len(kept) + 1
			kept = append(kept, h)
		}
	}
	plan.Hops = kept
	return plan
}

func nativeProviderFor(agent route.AgentID) route.ProviderID {
	switch agent {
	case route.AgentClaude:
		return route.ProviderAnthropic
	case route.AgentCodex:
		return route.ProviderOpenAI
	case route.AgentCopilot:
		return route.ProviderGitHub
	case route.AgentGemini:
		return route.ProviderGoogle
	default:
		return ""
	}
}

func planCall(ctx context.Context, agent route.AgentID, rf ResolveFlags) (route.RoutePlan, error) {
	input, err := LoadPickInput(ctx, string(agent), rf)
	if err != nil {
		return route.RoutePlan{}, err
	}
	plan, err := pick.Plan(input)
	if len(plan.Hops) > 0 {
		if reg, rerr := launchRegistry(ctx, rf.VaultPath); rerr == nil {
			StampRoutePlan(reg, &plan)
		}
	}
	return plan, err
}

// agentForWire names the agent whose native wire an unattributed call arrived on.
func agentForWire(w route.Wire) route.AgentID {
	switch w {
	case route.WireAnthropic:
		return route.AgentClaude
	case route.WireResponses:
		return route.AgentCodex
	case route.WireGemini:
		return route.AgentGemini
	}
	return route.AgentOpencode
}
