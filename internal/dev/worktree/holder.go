// One holder-liveness question for every surface that meets another agent's work: is the holder live?

package worktree

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/edotau/claude-code/internal/agent"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// Live reports that the entry's process runs and is the one that registered it (alive probes the pid).
func (s SessionEntry) Live(alive func(int) bool) bool {
	return s.PID > 0 && alive(s.PID) && !startChanged(s.PID, s.ProcStart)
}

// LiveSessions is the live registered sessions of claudeDir by session id.
func LiveSessions(claudeDir string, alive func(int) bool) map[string]SessionEntry {
	out := map[string]SessionEntry{}
	for _, e := range ReadSessions(claudeDir) {
		if e.SessionID != "" && e.Live(alive) {
			out[e.SessionID] = e
		}
	}
	return out
}

// Holder is whoever holds a path: a session (with its agent id) or a dispatch record, live or gone.
type Holder struct {
	Name string
	PID  int
	Live bool
}

// Note is the one-line report of the hold: a live holder is coordinated with, a gone one's work is inherited.
func (h Holder) Note() string {
	if h.Live {
		return "held by " + h.Name + " (live: coordinate over agents msg)"
	}
	return "inherited from " + h.Name
}

// holderSet collects the holder of each wanted repo-relative path under top; a live holder wins.
type holderSet struct {
	top   string
	want  map[string]bool
	out   map[string]Holder
	alive func(int) bool
}

func (hs holderSet) put(abs string, h Holder) {
	rel, inside := relTo(hs.top, abs)
	if !inside || hs.want != nil && !hs.want[rel] { // a nil want takes every path
		return
	}
	if prev, ok := hs.out[rel]; !ok || h.Live && !prev.Live {
		hs.out[rel] = h
	}
}

// PathHolders maps each of rels (relative to top) that a claim or a running dispatch holds to its holder; live wins.
func PathHolders(top string, rels []string) map[string]Holder {
	hs := holderSet{top: top, want: map[string]bool{}, out: map[string]Holder{}, alive: proc.Alive}
	for _, r := range rels {
		hs.want[r] = true
	}
	hs.claims(LiveSessions(paths.ConfigDir(), proc.Alive))
	running, _ := agent.RunningRecent(agent.AllRecords)
	for _, r := range running {
		for _, f := range derefList(r.Wrote) {
			hs.put(f, Holder{Name: "dispatch " + r.ID, PID: r.PID, Live: r.Alive()})
		}
	}
	return hs.out
}

// ClaimHolders is PathHolders from the claims ledger alone, without reading dispatch records (a hook's cheap form).
func ClaimHolders(top string, rels []string, alive func(int) bool) map[string]Holder {
	hs := holderSet{top: top, want: map[string]bool{}, out: map[string]Holder{}, alive: alive}
	for _, r := range rels {
		hs.want[r] = true
	}
	hs.claims(nil)
	return hs.out
}

// GoneHolders maps each path under top that a gone owner's claims file names to that holder.
func GoneHolders(top string, alive func(int) bool) map[string]Holder {
	if !anyGoneOwner(alive) {
		return map[string]Holder{} // the usual case: no file is decoded
	}
	hs := holderSet{top: top, out: map[string]Holder{}, alive: alive}
	hs.claims(nil)
	for rel, h := range hs.out {
		if h.Live {
			delete(hs.out, rel)
		}
	}
	return hs.out
}

// anyGoneOwner reports that some claims file has a dead owner pid or a reused one (ownerHolds decodes one line).
func anyGoneOwner(alive func(int) bool) bool {
	entries, _ := os.ReadDir(ClaimsDir())
	return slices.ContainsFunc(entries, func(e os.DirEntry) bool {
		pid, _, ok := claimsOwner(e.Name())
		return ok && !ownerHolds(filepath.Join(ClaimsDir(), e.Name()), pid, alive)
	})
}

func derefList(p *[]string) []string {
	if p == nil {
		return nil
	}
	return *p
}

// claims adds the holders the claims ledger names; a file whose owner pid is gone or reused is a gone holder.
func (hs holderSet) claims(sessions map[string]SessionEntry) {
	entries, _ := os.ReadDir(ClaimsDir())
	for _, e := range entries {
		pid, slug, ok := claimsOwner(e.Name())
		if !ok {
			continue
		}
		file := filepath.Join(ClaimsDir(), e.Name())
		var claims []Claim
		_ = scanFile(file, func(c Claim) { claims = append(claims, c) })
		live := hs.alive(pid) && !claimsReused(pid, claims)
		for _, c := range claims {
			name := slug
			if live {
				name = sessionNameOf(sessions, slug, slug)
			}
			if c.Agent != "" {
				name += "/" + c.Agent
			}
			hs.put(c.Path, Holder{Name: name, PID: pid, Live: live})
		}
	}
}

// claimsReused reports that the newest owner token among claims names a process other than the one now at pid.
func claimsReused(pid int, claims []Claim) bool {
	for _, c := range slices.Backward(claims) {
		if c.OwnerStart != "" {
			return reused(pid, c.OwnerStart)
		}
	}
	return false
}

// sessionNameOf is the registered name of the live session whose slug is slug, else fallback.
func sessionNameOf(live map[string]SessionEntry, slug, fallback string) string {
	for _, e := range live {
		if SessionSlug(e.SessionID) == slug && e.memberName() != "" {
			return e.memberName()
		}
	}
	return fallback
}

// laneHolder is the live dispatch job or foreign process whose cwd is in lane; self's ancestry never counts.
func laneHolder(lane string, self map[int]bool) (Holder, bool, error) {
	rec, ok, err := agent.LiveJobIn(lane, self)
	if err != nil || ok {
		return Holder{Name: "job " + rec.ID, PID: rec.PID, Live: ok}, ok, err
	}
	in := liveLister()
	if in == nil {
		return Holder{}, false, nil
	}
	p, err := foreignProc(in, paths.CanonDeep(lane), self)
	if err != nil || p == nil {
		return Holder{}, false, err
	}
	return Holder{Name: "pid " + strconv.Itoa(p.PID) + " (" + p.Comm + ")", PID: p.PID, Live: true}, true, nil
}
