package claims

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// sessionTwin claims the session once per process and, when the claims file changed, names each other live holder once.
func (h *handler) sessionTwin(in event.HookInput) string {
	session := strings.TrimSpace(in.SessionID)
	if in.AgentID != "" || session == "" || h.store == nil {
		return ""
	}
	start, err := h.ensureOwner()
	if err != nil {
		return ""
	}
	self := fmt.Sprintf("%d:%s", h.ownerPID, session)
	claimsPath := h.store.ClaimsPath()
	if h.sessionUnchanged(self, claimsPath) {
		return ""
	}
	dir := filepath.Join(h.stateDir, "claims")
	mark := filepath.Join(dir, "session-"+holderKey(self, start))
	var active []subagents.Claim
	if last, statErr := os.Stat(mark); statErr == nil {
		claimsInfo, cerr := os.Stat(claimsPath)
		if cerr != nil || !claimsInfo.ModTime().After(last.ModTime()) {
			if cerr == nil {
				h.recordSessionMod(self, claimsInfo.ModTime().UnixNano())
			}
			return ""
		}
		active, err = h.store.Active()
		if err == nil {
			now := maxTime(time.Now(), claimsInfo.ModTime())
			_ = os.Chtimes(mark, now, now)
		}
	} else {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return ""
		}
		active, err = h.store.Claim(subagents.Claim{
			Kind: subagents.ClaimSession, Subject: session, Holder: self, HolderStart: start,
		})
		if err == nil {
			markOnce(mark)
		}
	}
	if err != nil {
		return ""
	}
	if claimsInfo, cerr := os.Stat(claimsPath); cerr == nil {
		h.recordSessionMod(self, claimsInfo.ModTime().UnixNano())
	}
	return collectTwinNotes(dir, session, self, start, active)
}

func (h *handler) sessionUnchanged(self, claimsPath string) bool {
	h.mu.Lock()
	want, ok := h.sessionModNS[self]
	h.mu.Unlock()
	if !ok || want == 0 {
		return false
	}
	info, err := os.Stat(claimsPath)
	return err == nil && info.ModTime().UnixNano() == want
}

func (h *handler) recordSessionMod(self string, modNS int64) {
	h.mu.Lock()
	if h.sessionModNS == nil {
		h.sessionModNS = make(map[string]int64, 2)
	}
	h.sessionModNS[self] = modNS
	h.mu.Unlock()
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

func collectTwinNotes(dir, session, self, start string, active []subagents.Claim) string {
	var notes []string
	for _, c := range active {
		if c.Kind != subagents.ClaimSession || c.Subject != session || c.Holder == self {
			continue
		}
		if markOnce(filepath.Join(dir, "twin-"+holderKey(self+"|"+c.Holder, start+c.HolderStart))) {
			notes = append(notes, twinNote(session, c))
		}
	}
	return strings.Join(notes, "\n")
}

// holderKey names a marker by holder and process start, so a reused PID never inherits an old process's markers.
func holderKey(holder, start string) string {
	sum := sha256.Sum256([]byte(holder + "\x00" + start))
	return hex.EncodeToString(sum[:8])
}

// twinNote tells the session that another live process is attached to it, without stopping either.
func twinNote(session string, c subagents.Claim) string {
	pid, _, _ := strings.Cut(c.Holder, ":")
	since := ""
	if c.HolderStart != "" {
		since = ", started " + c.HolderStart
	}
	return fmt.Sprintf("Session advisory: this conversation (session %s) is also open in another live process "+
		"(pid %s%s). Each copy runs its own turns and tools, so work can happen twice; keep one copy open. "+
		"Nothing is blocked.", session, pid, since)
}
