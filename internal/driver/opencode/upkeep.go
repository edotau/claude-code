package opencode

import (
	"errors"
	"slices"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
)

// warmSpec is what a refill needs to start another server like the one it replaces.
type warmSpec struct {
	key string
	env []string
	dir string
}

// fill starts one more warm server for spec when the pool has room; an idle server of another spec makes room.
func (p *Pool) fill(key string, env []string, dir string) {
	spec := warmSpec{key: key, env: env, dir: dir}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.busy || p.life.Err() != nil {
		return
	}
	same := 0
	for _, s := range p.slots {
		if s.key == key {
			same++
		}
	}
	if same >= p.size {
		return
	}
	if len(p.slots) >= p.size && !p.retireIdleLocked(key) {
		return
	}
	p.busy = true
	p.wg.Go(func() { p.spawnSlot(spec) })
}

// retireIdleLocked stops one unseated server serving another spec; false when every other one is seated.
func (p *Pool) retireIdleLocked(key string) bool {
	i := slices.IndexFunc(p.slots, func(s *slot) bool { return s.key != key && !s.seated })
	if i < 0 {
		return false
	}
	victim := p.slots[i]
	victim.status = servers.ServerRetiring
	p.slots = slices.Delete(p.slots, i, i+1)
	p.wg.Go(func() { p.note(victim.srv.stop()) })
	return true
}

func (p *Pool) spawnSlot(spec warmSpec) {
	srv, err := spawnServer(p.life, p.bin, spec.dir, spec.env)
	tag, tagErr := randHex(4)
	p.mu.Lock()
	p.busy = false
	if err = errors.Join(err, tagErr); err != nil || p.life.Err() != nil {
		p.lastErr = err
		p.mu.Unlock()
		if srv != nil {
			p.note(srv.stop())
		}
		return
	}
	s := &slot{tag: "slot-" + tag, key: spec.key, srv: srv, status: servers.ServerUp, spec: spec}
	p.slots = append(p.slots, s)
	p.wg.Go(func() { p.watchExit(s) })
	p.mu.Unlock()
	p.fill(spec.key, spec.env, spec.dir)
}

// watchExit removes a warm server the moment its process ends and starts its replacement.
func (p *Pool) watchExit(s *slot) {
	select {
	case <-p.life.Done():
		return
	case <-s.srv.exited:
	}
	p.mu.Lock()
	s.status = servers.ServerDown
	p.slots = slices.DeleteFunc(p.slots, func(x *slot) bool { return x == s })
	p.mu.Unlock()
	p.fill(s.spec.key, s.spec.env, s.spec.dir)
}

// supervise frees seats of dead holders and replaces servers that miss two health calls in a row.
func (p *Pool) supervise() {
	holders := time.NewTicker(holderEvery)
	defer holders.Stop()
	health := time.NewTicker(healthEvery)
	defer health.Stop()
	for {
		select {
		case <-p.life.Done():
			return
		case <-holders.C:
			p.reapOrphans()
		case <-health.C:
			p.checkHealth()
		}
	}
}

func (p *Pool) reapOrphans() {
	p.mu.Lock()
	snapshot := make([]*held, 0, len(p.leases))
	for _, h := range p.leases {
		snapshot = append(snapshot, h)
	}
	p.mu.Unlock()
	for _, h := range snapshot {
		if holderAlive(h.rec.Holder) {
			continue
		}
		p.mu.Lock()
		_, still := p.leases[h.rec.Lease]
		delete(p.leases, h.rec.Lease)
		p.mu.Unlock()
		if still {
			h.rec.Status = servers.LeaseOrphaned
			p.note(p.drop(h))
		}
	}
}

func (p *Pool) checkHealth() {
	p.mu.Lock()
	up := slices.Clone(p.slots)
	p.mu.Unlock()
	for _, s := range up {
		_, err := s.srv.info(p.life)
		p.mu.Lock()
		if err == nil {
			s.misses = 0
			p.mu.Unlock()
			continue
		}
		s.misses++
		strike := s.misses >= healthStrikes
		if strike {
			s.status = servers.ServerDown
			p.lastErr = err
		}
		p.mu.Unlock()
		if strike {
			p.note(s.srv.stop()) // watchExit removes the slot and refills
		}
	}
}

// note keeps the latest background error; LastError reports it because no caller waits on that work.
func (p *Pool) note(err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	p.lastErr = err
	p.mu.Unlock()
}

// LastError is the latest error from background spawning, health checks or orphan cleanup; nil when none.
func (p *Pool) LastError() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastErr
}
