package gateway

import (
	"context"
	"path/filepath"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/dispatch/coord"
	dispatchexec "github.com/edotau/claude-code/internal/dispatch/exec"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/store/vault"
)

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

// daemonClientAuth returns the healthy daemon's address and a token source that mints again before a token runs out.
func daemonClientAuth(ctx context.Context, agent route.AgentID) (string, daemon.TokenSource, bool) {
	st, err := proxyController{}.lifecycle().Status(ctx)
	if err != nil || !st.Healthy || st.Health == nil || st.Health.Addr == "" {
		return "", nil, false
	}
	tok, err := mintClientToken(ctx, agent)
	if err != nil {
		return "", nil, false
	}
	var mu sync.Mutex
	minted := time.Now()
	return st.Health.Addr, func() string {
		mu.Lock()
		defer mu.Unlock()
		if time.Since(minted) < clientTokenTTL/2 {
			return tok
		}
		if next, err := mintClientToken(context.WithoutCancel(ctx), agent); err == nil {
			tok, minted = next, time.Now()
		}
		return tok
	}, true
}

func mintClientToken(ctx context.Context, agent route.AgentID) (string, error) {
	store, minter, err := openVaultClientMinter(ctx)
	if err != nil {
		return "", err
	}
	defer func() { _ = store.Close() }()
	profiles, err := clientTokenProfiles(store, "")
	if err != nil {
		return "", err
	}
	return minter.Mint(auth.SessionClaims{
		Profiles:  profiles,
		ExpiresAt: time.Now().Add(clientTokenTTL).Unix(),
		Agent:     agent,
	})
}

// newDetachedRuns supervises background dispatches and leaves a notice for the session that started each one.
func newDetachedRuns(exe, stateDir string) *dispatchexec.DetachedManager {
	store := coord.NewStore(stateDir)
	return dispatchexec.NewDetachedManager(exe, filepath.Join(stateDir, "dispatch")).OnEnd(
		func(owner string, run daemon.DetachedInfo) {
			_ = store.PostFinished(owner, coord.FinishedRun{ID: run.ID, Agent: string(run.Agent), Model: string(run.Model),
				Status: run.Status, Error: run.Error, At: run.DoneAt})
		})
}
