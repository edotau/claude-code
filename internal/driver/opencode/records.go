package opencode

import (
	"context"
	"fmt"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// spawn starts a server tagged tag and, when records are on, writes its coworker record and arranges its removal.
func (p *Pool) spawn(ctx context.Context, bin, dir string, env []string, tag string) (*server, error) {
	srv, err := spawnServer(ctx, bin, dir, env, servers.ProcCoworker.Instance(tag))
	if err != nil {
		return nil, err
	}
	srv.affinity = AffinityKey(bin, env)
	srv.onStop = func() { p.unrecord(srv) }
	p.record(srv, nil)
	return srv, nil
}

// record rewrites srv's coworker record with lease (nil when it serves none); a failure is noted, never returned.
func (p *Pool) record(srv *server, lease *servers.Lease) {
	p.mu.Lock()
	dir, holder := p.recDir, p.holder
	p.mu.Unlock()
	if dir == "" {
		return
	}
	srv.recMu.Lock()
	defer srv.recMu.Unlock()
	if srv.recGone {
		return
	}
	rt := servers.ServerRuntime{Schema: 1, ID: srv.id, Kind: servers.ProcCoworker, PID: srv.pid, Start: srv.start,
		Started: srv.started, SpecKey: srv.affinity, Status: servers.ServerUp, Endpoints: []servers.Endpoint{srv.endpoint()},
		Holder: &holder, Agent: "opencode", Runner: "serve", Lease: lease}
	if err := statefile.WriteCoworker(dir, rt); err != nil {
		p.note(fmt.Errorf("opencode pool: write record %s: %w", srv.id, err))
	}
}

// unrecord removes srv's coworker record and keeps later writes from bringing it back.
func (p *Pool) unrecord(srv *server) {
	p.mu.Lock()
	dir := p.recDir
	p.mu.Unlock()
	srv.recMu.Lock()
	defer srv.recMu.Unlock()
	srv.recGone = true
	if dir == "" {
		return
	}
	if err := statefile.RemoveCoworker(dir, srv.id); err != nil {
		p.note(fmt.Errorf("opencode pool: remove record %s: %w", srv.id, err))
	}
}
