package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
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

func newProxyController() ProxyController { return proxyController{} }

func (proxyController) lifecycle() *daemon.Lifecycle {
	return &daemon.Lifecycle{StateDir: paths.StateDir(), Start: startProxyDaemon}
}

// Serve runs the daemon in the foreground until ctx ends or SIGINT/SIGTERM arrives.
func (proxyController) Serve(ctx context.Context, addr string) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, closeDeps, err := loadProxyConfig(ctx, addr)
	if err != nil {
		return err
	}
	defer closeDeps()
	srv, err := daemon.New(cfg)
	if err != nil {
		return err
	}
	return srv.Serve(ctx)
}

func (c proxyController) Status(ctx context.Context) (string, error) {
	st, err := c.lifecycle().Status(ctx)
	if err != nil {
		return "", err
	}
	return formatProxyStatus(st), nil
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

// Restart replaces the daemon; with ifChanged it acts only when a live daemon's executable hash differs.
func (c proxyController) Restart(ctx context.Context, ifChanged bool) (string, error) {
	life := c.lifecycle()
	st, err := life.Status(ctx)
	if !ifChanged {
		if err := life.Stop(ctx); err != nil {
			return "", err
		}
		if err := startProxyDaemon(ctx); err != nil {
			return "", err
		}
		return restartedNote(st), nil
	}
	if err != nil {
		return "", err
	}
	if !st.Recorded || !st.Alive {
		return "not running", nil
	}
	hash, err := daemon.ExeHash()
	if err != nil {
		return "", err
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

// restartedNote says what the old daemon took with it: a warm server's sessions end with their daemon.
func restartedNote(old daemon.Status) string {
	if old.Health == nil || old.Health.Leases == 0 {
		return "restarted"
	}
	return fmt.Sprintf("restarted; %d warm-server leases ended with the old daemon, their dispatches fail", old.Health.Leases)
}

func formatProxyStatus(st daemon.Status) string {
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
		if st, err := life.Status(ctx); err == nil && st.Healthy && st.State.PID == pid {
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

// lazyVault opens the vault per use, one at a time, so the long-lived daemon never holds its exclusive file lock.
// acq lives for the daemon's lifetime so a minted token, and a failed source's backoff, outlast one request.
type lazyVault struct {
	mu  sync.Mutex
	acq *auth.Acquirer
}

func (v *lazyVault) with(ctx context.Context, fn func(*vault.Store) error) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return fmt.Errorf("open vault: %w", err)
	}
	defer func() { _ = store.Close() }()
	return fn(store)
}

// Acquire satisfies upstream.Credentials; minted tokens persist in the vault cache between calls.
func (v *lazyVault) Acquire(
	ctx context.Context, provider registry.ProviderSpec, profile registry.ProfileSpec,
) (token auth.Token, err error) {
	err = v.with(ctx, func(store *vault.Store) error {
		token, err = v.acq.On(store).Acquire(ctx, provider, profile)
		return err
	})
	return token, err
}

// Forget satisfies upstream.Forgetter: after a 401/403 the login's token and backoff drop so the replay mints once.
func (v *lazyVault) Forget(ctx context.Context, login route.LoginID) error {
	return v.with(ctx, func(store *vault.Store) error {
		return v.acq.On(store).Cache().ForgetLogin(ctx, login)
	})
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
	lazy := &lazyVault{acq: auth.NewAcquirer(nil, nil)}
	err = lazy.with(ctx, func(store *vault.Store) error {
		cfg, closeDeps, err = proxyConfig(ctx, store, lazy, addr)
		return err
	})
	return cfg, closeDeps, err
}

// proxyConfig builds every daemon dependency from the vault and the state dir; the closer releases them.
func proxyConfig(ctx context.Context, store *vault.Store, lazy *lazyVault, addr string) (daemon.Config, func(), error) {
	stateDir := paths.StateDir()
	provDir := filepath.Join(stateDir, "providers")
	reg, err := loadProviderRegistry(store)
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
	caller, err := upstream.NewCaller(upstream.Options{Creds: lazy, Forget: lazy.Forget, Profiles: reg})
	if err != nil {
		return daemon.Config{}, nil, err
	}
	usageLedger, err := openUsageLedger(ctx)
	if err != nil {
		return daemon.Config{}, nil, err
	}
	closeDeps := func() { _ = usageLedger.Close() }
	walkerCfg := ladder.Config{
		Codecs: dialect.DefaultRegistry(), Sender: caller, Billing: profileBilling(reg), Ledger: usageSettler(usageLedger),
		State:  inventory.NewStateStore(filepath.Join(provDir, "login-state.json")),
		Served: servedModel(reg), Thinking: thinkingMode(store),
	}
	if tracker, err := quota.NewTracker(filepath.Join(provDir, "quota.json")); err == nil {
		walkerCfg.Quota = tracker
	}
	walker, err := ladder.NewWalker(withModelFacts(walkerCfg, store))
	if err != nil {
		closeDeps()
		return daemon.Config{}, nil, err
	}
	cfg := daemon.Config{
		Addr: addr, StateDir: stateDir, Walker: walker, Planner: proxyPlanner{vault: lazy}, Sessions: sessions,
		BuildStamp: paths.BuildStamp,
		Logf:       func(format string, args ...any) { fmt.Fprintf(os.Stderr, format+"\n", args...) },
	}
	cfg.ExeHash, _ = daemon.ExeHash()
	cfg, closeExtras := withProxyExtras(cfg, store, lazy, signer)
	return cfg, func() { closeExtras(); closeDeps() }, nil
}

func maskSockPath() string { return filepath.Join(paths.StateDir(), "mask.sock") }

// servedModel maps a hop's catalog model to the id its provider serves, through the one registry mapping.
// withModelFacts wires the catalog's output cap and schema keywords; an unreadable catalog relays requests as sent.
func withModelFacts(cfg ladder.Config, store *vault.Store) ladder.Config {
	cat, err := loadModelCatalog(store)
	if err != nil {
		return cfg
	}
	cfg.MaxOutput = func(t route.Resolved) int { return cat.MaxOutput(t.Model) }
	cfg.SchemaDrop = func(t route.Resolved) []string { return cat.SchemaDrop(t.Model) }
	return cfg
}

func servedModel(reg *registry.Registry) func(route.Resolved) route.ModelID {
	return func(t route.Resolved) route.ModelID {
		prov, _, _ := reg.Profile(t.Provider, t.Profile)
		mapped := registry.ServedModel(prov, t.Model)
		// Only a prefix can collide with a workspace's own endpoint name; a listing under catalog ids says nothing here.
		if prefix, _ := prov.Options["model_prefix"].(string); prefix != "" && mapped != t.Model &&
			servedAsIs(string(t.Provider.Login(t.Profile)), t.Model, mapped) {
			return t.Model
		}
		return mapped
	}
}

// proxyPlanner turns one proxied call into its try ladder through the same pick.Plan the CLI previews use.
type proxyPlanner struct{ vault *lazyVault }

func (p proxyPlanner) Plan(ctx context.Context, in daemon.PlanInput) (route.RoutePlan, error) {
	agent := in.Claims.Agent
	if agent == "" {
		agent = agentForWire(in.Wire)
	}
	rf := resolveFlags{model: string(in.Model), profile: string(in.Profile)}
	if rf.profile == "" && len(in.Claims.Profiles) > 0 {
		rf.profile = string(in.Claims.Profiles[0])
	}
	p.vault.mu.Lock() // loadPickInput opens the vault itself; the lock keeps it off a concurrent Acquire's open
	if rf.profile != "" {
		if prov, ok := findProfileProvider(ctx, route.ProfileID(rf.profile)); ok {
			rf.provider = string(prov)
		}
	}
	plan, err := planOrWiden(ctx, agent, rf)
	p.vault.mu.Unlock()
	if err != nil {
		return plan, err
	}
	if len(plan.Hops) == 0 {
		return plan, errors.New(firstNonEmpty(plan.Reason, "no admitted hop"))
	}
	return plan, nil
}

// planOrWiden widens a model unserved on the pinned provider (e.g. fable on Databricks) to native or any provider.
func planOrWiden(ctx context.Context, agent route.AgentID, rf resolveFlags) (route.RoutePlan, error) {
	plan, err := planCall(ctx, agent, rf)
	if len(plan.Hops) > 0 || rf.model == "" || rf.fallback != "" {
		return plan, err
	}
	if !errors.Is(err, models.ErrUnserved) && rf.provider != "" {
		return plan, err
	}
	if native := nativeProviderFor(agent); native != "" {
		nRF := rf
		nRF.provider, nRF.profile = string(native), ""
		if wider, werr := planCall(ctx, agent, nRF); werr == nil && len(wider.Hops) > 0 {
			return wider, nil
		}
	}
	// The agent pin may name the launch provider too, so only the all-providers fallback reaches the model's own.
	rf.provider, rf.profile, rf.fallback = "", "", string(route.FallbackAll)
	if wider, werr := planCall(ctx, agent, rf); werr == nil && len(wider.Hops) > 0 {
		return wider, nil
	}
	return plan, err
}

func nativeProviderFor(agent route.AgentID) route.ProviderID {
	switch agent {
	case route.AgentClaude:
		return route.ProviderAnthropic
	case route.AgentCodex:
		return route.ProviderOpenAI
	case route.AgentGemini:
		return route.ProviderGoogle
	default:
		return ""
	}
}

func planCall(ctx context.Context, agent route.AgentID, rf resolveFlags) (route.RoutePlan, error) {
	input, err := loadPickInput(ctx, string(agent), rf)
	if err != nil {
		return route.RoutePlan{}, err
	}
	return pick.Plan(input)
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

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
