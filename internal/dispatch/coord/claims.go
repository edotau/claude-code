package coord

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/statefile"
)

// Claim records an advisory claim with holder PID + proc.StartTime, prunes dead holders,
// and returns any live overlapping claims without blocking or refusing (C11, R38).
func (s *Store) Claim(c subagents.Claim) (conflicts []subagents.Claim, err error) {
	c, err = normalizeClaim(c)
	if err != nil {
		return nil, err
	}
	err = s.withLock(func() error {
		active, err := s.reapAndLoadClaims()
		if err != nil {
			return err
		}
		for _, existing := range active {
			if claimsConflict(existing, c) {
				conflicts = append(conflicts, existing)
			}
		}
		if c.Released {
			active = removeMatchingClaims(active, c)
		} else {
			active = upsertClaim(active, c)
		}
		return s.writeClaims(active)
	})
	if err != nil {
		return nil, err
	}
	return conflicts, nil
}

// Release removes active claims matching id (by claim key, subject, holder, or agent_id).
func (s *Store) Release(id string) error {
	target := strings.TrimSpace(id)
	if target == "" {
		return errors.New("coord: empty claim release id")
	}
	return s.withLock(func() error {
		active, err := s.reapAndLoadClaims()
		if err != nil {
			return err
		}
		kept := make([]subagents.Claim, 0, len(active))
		for _, c := range active {
			if matchesClaimID(c, target) {
				continue
			}
			kept = append(kept, c)
		}
		return s.writeClaims(kept)
	})
}

// Active returns all live unreleased claims after reaping dead holder PIDs via proc.Alive.
func (s *Store) Active() ([]subagents.Claim, error) {
	var active []subagents.Claim
	err := s.withLock(func() error {
		var err error
		active, err = s.reapAndLoadClaims()
		return err
	})
	if err != nil {
		return nil, err
	}
	return active, nil
}

// Overlaps returns live claims whose subjects overlap any of the provided paths.
func (s *Store) Overlaps(paths []string) ([]subagents.Claim, error) {
	active, err := s.Active()
	if err != nil {
		return nil, err
	}
	cleaned := cleanPathList(paths)
	if len(cleaned) == 0 {
		return nil, nil
	}
	var out []subagents.Claim
	for _, c := range active {
		if claimOverlapsPaths(c, cleaned) {
			out = append(out, c)
		}
	}
	return out, nil
}

func normalizeClaim(c subagents.Claim) (subagents.Claim, error) {
	if c.Schema <= 0 {
		c.Schema = coordSchema
	}
	if c.Kind == "" {
		c.Kind = subagents.ClaimFile
	}
	if !c.Kind.IsValid() {
		return subagents.Claim{}, fmt.Errorf("coord: invalid claim kind %q", c.Kind)
	}
	c.Subject = normalizeSubject(c.Kind, c.Subject)
	if c.Subject == "" {
		return subagents.Claim{}, errors.New("coord: empty claim subject")
	}
	if c.At.IsZero() {
		c.At = time.Now().UTC()
	} else {
		c.At = c.At.UTC()
	}
	c.Holder, c.HolderStart = ensureHolderIdentity(c.Holder, c.HolderStart)
	return c, nil
}

func ensureHolderIdentity(holder, holderStart string) (string, string) {
	holder = strings.TrimSpace(holder)
	holderStart = strings.TrimSpace(holderStart)
	pid, hasPID := parseHolderPID(holder)
	if !hasPID {
		if pidFromStart, _, ok := splitPIDStart(holderStart); ok {
			pid, hasPID = pidFromStart, true
		}
	}
	if !hasPID {
		pid = os.Getpid()
		if holder == "" {
			holder = strconv.Itoa(pid)
			hasPID = true
		}
	}
	if holderStart == "" && pid > 0 {
		if token, err := proc.StartTime(pid); err == nil {
			if hasPID {
				holderStart = token
			} else {
				holderStart = strconv.Itoa(pid) + "@" + token
			}
		}
	}
	return holder, holderStart
}

func splitPIDStart(holderStart string) (int, string, bool) {
	prefix, rest, ok := strings.Cut(strings.TrimSpace(holderStart), "@")
	if !ok || rest == "" {
		return 0, "", false
	}
	pid, err := strconv.Atoi(prefix)
	if err != nil || pid <= 0 {
		return 0, "", false
	}
	return pid, rest, true
}

func parseHolderPID(holder string) (int, bool) {
	trimmed := strings.TrimSpace(holder)
	if trimmed == "" {
		return 0, false
	}
	for _, sep := range []string{":", "-", "/"} {
		if prefix, _, ok := strings.Cut(trimmed, sep); ok {
			if pid, err := strconv.Atoi(prefix); err == nil && pid > 0 {
				return pid, true
			}
		}
	}
	pid, err := strconv.Atoi(trimmed)
	return pid, err == nil && pid > 0
}

func claimHolderAlive(c subagents.Claim) bool {
	if pid, start, ok := splitPIDStart(c.HolderStart); ok {
		return proc.Alive(pid, start)
	}
	pid, ok := parseHolderPID(c.Holder)
	if !ok {
		pid, ok = parseHolderPID(c.AgentID)
	}
	if !ok {
		return true
	}
	start := strings.TrimSpace(c.HolderStart)
	if start == "" {
		start, _ = proc.StartTime(pid)
	}
	return proc.Alive(pid, start)
}

func (s *Store) reapAndLoadClaims() ([]subagents.Claim, error) {
	file := s.path(claimsFile)
	var rows []subagents.Claim
	err := statefile.ScanJSONL(file, func(c subagents.Claim) error {
		rows = append(rows, c)
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("coord: scan claims: %w", err)
	}
	var active []subagents.Claim
	reaped := false
	for _, row := range rows {
		if row.Released {
			active = removeMatchingClaims(active, row)
			reaped = true
			continue
		}
		if !claimHolderAlive(row) {
			reaped = true
			continue
		}
		active = upsertClaim(active, row)
	}
	if reaped || len(active) != len(rows) {
		if err := s.writeClaims(active); err != nil {
			return nil, err
		}
	}
	return active, nil
}

func (s *Store) writeClaims(claims []subagents.Claim) error {
	var buf bytes.Buffer
	for _, c := range claims {
		if c.Schema <= 0 {
			c.Schema = coordSchema
		}
		line, err := json.Marshal(c)
		if err != nil {
			return fmt.Errorf("coord: encode claim: %w", err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return writeJSONAtomic(s.path(claimsFile), buf.Bytes())
}

func upsertClaim(list []subagents.Claim, c subagents.Claim) []subagents.Claim {
	for i := range list {
		if sameClaimKey(list[i], c) {
			list[i] = c
			return list
		}
	}
	return append(list, c)
}

func removeMatchingClaims(list []subagents.Claim, rel subagents.Claim) []subagents.Claim {
	out := make([]subagents.Claim, 0, len(list))
	for _, item := range list {
		if sameClaimKey(item, rel) {
			continue
		}
		out = append(out, item)
	}
	return out
}

func sameClaimKey(a, b subagents.Claim) bool {
	return a.Kind == b.Kind && a.Subject == b.Subject && sameHolder(a, b)
}

func sameHolder(a, b subagents.Claim) bool {
	if a.Holder == b.Holder {
		return a.AgentID == "" || b.AgentID == "" || a.AgentID == b.AgentID
	}
	_, aHasPID := parseHolderPID(a.Holder)
	_, bHasPID := parseHolderPID(b.Holder)
	if aHasPID != bHasPID && stripHolderPID(a.Holder) == stripHolderPID(b.Holder) {
		return true
	}
	return false
}

func stripHolderPID(holder string) string {
	if _, rest, ok := strings.Cut(holder, ":"); ok && rest != "" {
		return rest
	}
	return holder
}

func claimsConflict(existing, incoming subagents.Claim) bool {
	if sameHolder(existing, incoming) {
		return false
	}
	if existing.Kind != incoming.Kind {
		return false
	}
	if existing.Kind == subagents.ClaimFile {
		return pathsOverlap(existing.Subject, incoming.Subject)
	}
	return existing.Subject == incoming.Subject
}

func matchesClaimID(c subagents.Claim, id string) bool {
	if c.Subject == id || c.Holder == id || stripHolderPID(c.Holder) == id || c.AgentID == id {
		return true
	}
	if c.Trace != nil && string(c.Trace.Dispatch) == id {
		return true
	}
	composite := string(c.Kind) + ":" + c.Subject
	if composite == id || composite+":"+c.Holder == id || composite+":"+stripHolderPID(c.Holder) == id {
		return true
	}
	return normalizeSubject(c.Kind, id) == c.Subject
}

func claimOverlapsPaths(c subagents.Claim, paths []string) bool {
	for _, p := range paths {
		if c.Kind == subagents.ClaimFile && pathsOverlap(c.Subject, p) {
			return true
		}
		if c.Kind != subagents.ClaimFile && c.Subject == p {
			return true
		}
	}
	return false
}

func normalizeSubject(kind subagents.ClaimKind, subject string) string {
	trimmed := strings.TrimSpace(subject)
	if trimmed == "" {
		return ""
	}
	if kind != subagents.ClaimFile {
		return trimmed
	}
	cleaned := path.Clean(filepath.ToSlash(trimmed))
	return strings.TrimPrefix(cleaned, "./")
}

func cleanPathList(paths []string) []string {
	out := make([]string, 0, len(paths))
	for _, p := range paths {
		if norm := normalizeSubject(subagents.ClaimFile, p); norm != "" {
			out = append(out, norm)
		}
	}
	return out
}

func pathsOverlap(a, b string) bool {
	a = normalizeSubject(subagents.ClaimFile, a)
	b = normalizeSubject(subagents.ClaimFile, b)
	if a == "" || b == "" {
		return false
	}
	if a == "." || b == "." || a == b {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}
