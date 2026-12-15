package opencode

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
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
func (p *Pool) fill(key, dir string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	env, ok := p.warmed[key]
	if !ok {
		return
	}
	spec := warmSpec{key: key, env: env, dir: dir}
	if p.busy || p.asleep || p.life.Err() != nil || time.Now().Before(p.retryAt) {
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
	p.wg.Go(func() {
		if err := victim.srv.stop(); err != nil {
			p.note(fmt.Errorf("opencode pool: stop replaced idle server %s (spec %s, wanted %s): %w", victim.tag, victim.key, key, err))
		}
	})
	return true
}

// backoffLocked counts one more failed warm server and delays the next spawn: 5 s doubling to 2 min.
func (p *Pool) backoffLocked() {
	p.failed++
	p.retryAt = time.Now().Add(min(backoffBase<<min(p.failed-1, 6), backoffMax))
}

func (p *Pool) spawnSlot(spec warmSpec) {
	tag, tagErr := randHex(4)
	slotTag := "slot-" + tag
	var (
		srv *server
		err error
	)
	if tagErr == nil {
		srv, err = p.spawn(p.life, p.bin, spec.dir, withSlotBaseURL(spec.env, slotTag), slotTag)
	}
	p.mu.Lock()
	p.busy = false
	if err = errors.Join(err, tagErr); err != nil || p.life.Err() != nil {
		p.lastErr = err
		if err != nil {
			p.backoffLocked()
		}
		p.mu.Unlock()
		if srv != nil {
			p.note(srv.stop())
		}
		return
	}
	s := &slot{tag: slotTag, key: spec.key, srv: srv, status: servers.ServerUp, spec: spec}
	p.slots = append(p.slots, s)
	p.wg.Go(func() { p.watchExit(s) })
	p.mu.Unlock()
	p.fill(spec.key, spec.dir)
}

// withSlotBaseURL tags OPENCODE_CONFIG_CONTENT's proxy baseURL with /s/<slot> so warm calls map to the seated lease.
func withSlotBaseURL(env []string, slotTag string) []string {
	if slotTag == "" {
		return env
	}
	out := slices.Clone(env)
	for i, kv := range out {
		if raw, ok := strings.CutPrefix(kv, "OPENCODE_CONFIG_CONTENT="); ok {
			out[i] = "OPENCODE_CONFIG_CONTENT=" + rewriteBaseURLs(raw, slotTag)
		}
	}
	return out
}

func rewriteBaseURLs(raw, slotTag string) string {
	const needle = `"baseURL"`
	if !strings.Contains(raw, needle) || !json.Valid([]byte(raw)) {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw) + 64)
	for pos := 0; pos < len(raw); {
		rel := strings.Index(raw[pos:], needle)
		if rel < 0 {
			b.WriteString(raw[pos:])
			break
		}
		i := pos + rel + len(needle)
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == ':') {
			i++
		}
		end := -1
		if i < len(raw) && raw[i] == '"' {
			end = strings.IndexByte(raw[i+1:], '"')
		}
		if end < 0 {
			b.WriteString(raw[pos:i])
			pos = i
			continue
		}
		valStart, valEnd := i+1, i+1+end
		val := raw[valStart:valEnd]
		if !strings.Contains(val, "/s/") {
			if tagged, ok := insertSlotTag(val, slotTag); ok {
				val = tagged
			}
		}
		b.WriteString(raw[pos:valStart])
		b.WriteString(val)
		pos = valEnd
	}
	return b.String()
}

func insertSlotTag(base, slotTag string) (string, bool) {
	trimmed := strings.TrimRight(base, "/")
	for _, suffix := range []string{"/codex/v1", "/v1beta", "/v1"} {
		if prefix, ok := strings.CutSuffix(trimmed, suffix); ok {
			return prefix + "/s/" + slotTag + suffix, true
		}
	}
	return base, false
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
	if !s.healthy {
		p.backoffLocked()
	}
	p.slots = slices.DeleteFunc(p.slots, func(x *slot) bool { return x == s })
	p.mu.Unlock()
	p.unrecord(s.srv)
	p.fill(s.spec.key, s.spec.dir)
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
			p.stopIdle()
		case <-health.C:
			p.checkHealth()
		}
	}
}

// wake records a use and lets fill start servers again after an idle stop.
func (p *Pool) wake() {
	p.mu.Lock()
	p.asleep, p.lastUse = false, time.Now()
	p.mu.Unlock()
}

// Rewarm wakes a pool that stopped its idle servers, fills it in the background and returns how many were up.
func (p *Pool) Rewarm(dir string) int {
	p.wake()
	p.mu.Lock()
	up, keys := len(p.slots), slices.Collect(maps.Keys(p.warmed))
	p.mu.Unlock()
	for _, key := range keys {
		p.fill(key, dir)
	}
	return up
}

// stopIdle stops every warm server once no session has been leased for idleAfter; the next lease starts them again.
func (p *Pool) stopIdle() {
	p.mu.Lock()
	if p.busy || p.asleep || len(p.slots) == 0 || len(p.leases) > 0 || time.Since(p.lastUse) < idleAfter {
		p.mu.Unlock()
		return
	}
	stopping := p.slots
	p.slots, p.asleep = nil, true
	for _, s := range stopping {
		s.status = servers.ServerRetiring
	}
	p.mu.Unlock()
	for _, s := range stopping {
		p.note(s.srv.stop())
	}
}

func (p *Pool) reapOrphans() {
	p.mu.Lock()
	snapshot := slices.Collect(maps.Values(p.leases))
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
			s.misses, s.healthy = 0, true
			p.failed, p.retryAt = 0, time.Time{}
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
			p.note(s.srv.stop())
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
