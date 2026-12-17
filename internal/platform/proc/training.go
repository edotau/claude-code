package proc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	trainingHoldSchema = 1
	jevOptInSchema     = 1
)

// TrainingHold records an active local GPU/MPS training process guarded by PID and start token.
type TrainingHold struct {
	Schema     int       `json:"schema"`
	PID        int       `json:"pid"`
	StartTime  string    `json:"start_time"`
	Label      string    `json:"label,omitempty"`
	AcquiredAt time.Time `json:"acquired_at"`
}

// Summary formats the live hold owner for skip reasons, doctor findings, and CLI status output.
func (h TrainingHold) Summary() string {
	label := strings.TrimSpace(h.Label)
	if label == "" {
		return fmt.Sprintf("pid %d", h.PID)
	}
	return fmt.Sprintf("pid %d: %s", h.PID, label)
}

// TrainingHoldPath returns the state file path for local training holds under stateDir.
func TrainingHoldPath(stateDir string) string {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "providers", "training.json")
}

// AcquireTrainingHold records a live PID and start token at path so harness callers bypass local MPS inference.
func AcquireTrainingHold(path string, pid int, label string) (TrainingHold, error) {
	if strings.TrimSpace(path) == "" {
		return TrainingHold{}, errors.New("proc: empty training hold path")
	}
	if pid <= 0 {
		pid = os.Getpid()
	}
	start, err := StartTime(pid)
	if err != nil {
		return TrainingHold{}, fmt.Errorf("proc: read start time for pid %d: %w", pid, err)
	}
	if !Alive(pid, start) {
		return TrainingHold{}, fmt.Errorf("proc: pid %d is not live", pid)
	}
	hold := TrainingHold{
		Schema:     trainingHoldSchema,
		PID:        pid,
		StartTime:  start,
		Label:      strings.TrimSpace(label),
		AcquiredAt: time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(hold, "", "  ")
	if err != nil {
		return TrainingHold{}, fmt.Errorf("proc: marshal training hold: %w", err)
	}
	if err := writeAtomicHold(path, append(raw, '\n')); err != nil {
		return TrainingHold{}, err
	}
	return hold, nil
}

// ReleaseTrainingHold removes path; when pid > 0 it refuses to clobber a hold owned by a different live PID.
func ReleaseTrainingHold(path string, pid int) (bool, error) {
	if strings.TrimSpace(path) == "" {
		return false, errors.New("proc: empty training hold path")
	}
	hold, ok, err := readTrainingHold(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	if ok && pid > 0 && hold.PID != pid && Alive(hold.PID, hold.StartTime) {
		return false, fmt.Errorf("proc: training hold is owned by live pid %d", hold.PID)
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("proc: remove training hold: %w", err)
	}
	return true, nil
}

// ActiveTrainingHold reports whether path holds a currently live process; it never mutates disk.
func ActiveTrainingHold(path string) (TrainingHold, bool) {
	if strings.TrimSpace(path) == "" {
		return TrainingHold{}, false
	}
	hold, ok, err := readTrainingHold(path)
	if err != nil || !ok {
		return TrainingHold{}, false
	}
	if !Alive(hold.PID, hold.StartTime) {
		return TrainingHold{}, false
	}
	return hold, true
}

func readTrainingHold(path string) (TrainingHold, bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return TrainingHold{}, false, err
	}
	var hold TrainingHold
	if err := json.Unmarshal(raw, &hold); err != nil {
		return TrainingHold{}, false, nil
	}
	if hold.Schema != trainingHoldSchema || hold.PID <= 0 || hold.StartTime == "" {
		return TrainingHold{}, false, nil
	}
	return hold, true, nil
}

func writeAtomicHold(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".training-*.tmp")
	if errors.Is(err, os.ErrNotExist) {
		if mkErr := os.MkdirAll(dir, 0o755); mkErr != nil {
			return fmt.Errorf("proc: create training hold dir: %w", mkErr)
		}
		tmp, err = os.CreateTemp(dir, ".training-*.tmp")
	}
	if err != nil {
		return fmt.Errorf("proc: create temp training hold: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("proc: write training hold: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("proc: close training hold: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("proc: rename training hold: %w", err)
	}
	return nil
}

type sessionCountEntry struct {
	modNS   int64
	checked time.Time
	count   int
}

var sessionCountCache sync.Map

// LiveSessionCount returns the number of live sessions (plus active training holds) under stateDir, minimum 1.
func LiveSessionCount(stateDir string) int {
	clean := strings.TrimSpace(stateDir)
	if clean == "" {
		return 1
	}
	claimsPath := filepath.Join(filepath.Clean(clean), "coord", "claims.jsonl")
	var modNS int64
	if info, err := os.Stat(claimsPath); err == nil {
		modNS = info.ModTime().UnixNano()
	}
	now := time.Now()
	if raw, ok := sessionCountCache.Load(clean); ok {
		ent := raw.(sessionCountEntry)
		if ent.modNS == modNS && now.Sub(ent.checked) < 2*time.Second {
			return ent.count
		}
	}
	count := max(1, countLiveSessionClaims(claimsPath))
	if _, held := ActiveTrainingHold(TrainingHoldPath(clean)); held {
		count++
	}
	sessionCountCache.Store(clean, sessionCountEntry{modNS: modNS, checked: now, count: count})
	return count
}

func countLiveSessionClaims(claimsPath string) int {
	raw, err := os.ReadFile(claimsPath)
	if err != nil {
		return 0
	}
	sessions := map[string]bool{}
	aliveByHolder := map[string]bool{}
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var row struct {
			Kind        string `json:"kind"`
			Subject     string `json:"subject"`
			Holder      string `json:"holder"`
			HolderStart string `json:"holder_start"`
			Released    bool   `json:"released"`
		}
		if json.Unmarshal([]byte(line), &row) != nil || row.Released {
			continue
		}
		key, pid, start := parseClaimHolder(row.Holder, row.HolderStart)
		if pid <= 0 {
			continue
		}
		alive, seen := aliveByHolder[key]
		if !seen {
			alive = Alive(pid, start)
			aliveByHolder[key] = alive
		}
		if !alive {
			continue
		}
		if row.Kind == "session" && row.Subject != "" {
			sessions[row.Subject] = true
		} else {
			sessions[strconv.Itoa(pid)] = true
		}
	}
	return len(sessions)
}

func parseClaimHolder(holder, holderStart string) (string, int, string) {
	if prefix, rest, ok := strings.Cut(strings.TrimSpace(holderStart), "@"); ok && rest != "" {
		if pid, err := strconv.Atoi(prefix); err == nil && pid > 0 {
			return holder + "\x00" + holderStart, pid, rest
		}
	}
	trimmed := strings.TrimSpace(holder)
	for _, sep := range []string{":", "-", "/"} {
		if prefix, _, ok := strings.Cut(trimmed, sep); ok {
			trimmed = prefix
			break
		}
	}
	pid, err := strconv.Atoi(trimmed)
	if err != nil || pid <= 0 {
		return "", 0, ""
	}
	start := strings.TrimSpace(holderStart)
	if start == "" {
		start, _ = StartTime(pid)
	}
	return holder + "\x00" + start, pid, start
}

// JevOptIn records machine-local opt-in for System One callers under state/providers/jev.json.
type JevOptIn struct {
	Schema    int       `json:"schema"`
	Enabled   bool      `json:"enabled"`
	Endpoint  string    `json:"endpoint,omitempty"`
	Modules   []string  `json:"modules,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// RecommendedJevModules returns the default opted-in System One modules (guide stays lexical-only).
func RecommendedJevModules() []string {
	return []string{"agent-routing", "remember", "review", "routing", "spawn"}
}

// ValidJevModule reports whether name is a recognized opt-in System One module.
func ValidJevModule(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "remember", "spawn", "review", "routing", "agent-routing", "guide":
		return true
	default:
		return false
	}
}

// HasModule reports whether opt-in is enabled and admits module (empty matches any enabled opt-in).
func (o JevOptIn) HasModule(module string) bool {
	if !o.Enabled {
		return false
	}
	m := strings.ToLower(strings.TrimSpace(module))
	return m == "" || slices.Contains(o.Modules, m)
}

// JevOptInPath returns the machine-local System One opt-in path under stateDir.
func JevOptInPath(stateDir string) string {
	dir := strings.TrimSpace(stateDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, "providers", "jev.json")
}

// ReadJevOptIn reads state/providers/jev.json without mutating disk.
func ReadJevOptIn(stateDir string) (JevOptIn, bool) {
	path := JevOptInPath(stateDir)
	if path == "" {
		return JevOptIn{}, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return JevOptIn{}, false
	}
	var opt JevOptIn
	if err := json.Unmarshal(raw, &opt); err != nil || opt.Schema != jevOptInSchema {
		return JevOptIn{}, false
	}
	opt.Endpoint = strings.TrimSpace(opt.Endpoint)
	opt.Modules = normalizeJevModules(opt.Modules)
	return opt, true
}

// WriteJevOptIn atomically persists machine-local System One opt-in settings under stateDir.
func WriteJevOptIn(stateDir string, enabled bool, endpoint string, modules []string) (JevOptIn, error) {
	path := JevOptInPath(stateDir)
	if path == "" {
		return JevOptIn{}, errors.New("proc: empty jev opt-in state dir")
	}
	norm, err := validateJevModules(modules)
	if err != nil {
		return JevOptIn{}, err
	}
	if enabled && len(norm) == 0 {
		norm = RecommendedJevModules()
	}
	opt := JevOptIn{
		Schema:    jevOptInSchema,
		Enabled:   enabled,
		Endpoint:  strings.TrimSpace(endpoint),
		Modules:   norm,
		UpdatedAt: time.Now().UTC(),
	}
	raw, err := json.MarshalIndent(opt, "", "  ")
	if err != nil {
		return JevOptIn{}, fmt.Errorf("proc: marshal jev opt-in: %w", err)
	}
	if err := writeAtomicHold(path, append(raw, '\n')); err != nil {
		return JevOptIn{}, err
	}
	return opt, nil
}

// JevGuard reports whether module is opted in under stateDir and not paused by an active training hold.
func JevGuard(stateDir, module string) (endpoint string, active bool, reason string) {
	opt, ok := ReadJevOptIn(stateDir)
	if !ok || !opt.Enabled {
		return "", false, "opt-in disabled"
	}
	if m := strings.ToLower(strings.TrimSpace(module)); m != "" && !opt.HasModule(m) {
		return opt.Endpoint, false, "module " + m + " not opted in"
	}
	if hold, held := ActiveTrainingHold(TrainingHoldPath(stateDir)); held {
		return opt.Endpoint, false, "paused for active training (" + hold.Summary() + ")"
	}
	return opt.Endpoint, true, ""
}

func validateJevModules(modules []string) ([]string, error) {
	var out []string
	for _, raw := range modules {
		m := strings.ToLower(strings.TrimSpace(raw))
		if m == "" {
			continue
		}
		if !ValidJevModule(m) {
			return nil, fmt.Errorf("proc: unknown jev module %q (want remember|spawn|review|routing|agent-routing|guide)", raw)
		}
		out = append(out, m)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

func normalizeJevModules(modules []string) []string {
	var out []string
	for _, raw := range modules {
		m := strings.ToLower(strings.TrimSpace(raw))
		if ValidJevModule(m) {
			out = append(out, m)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}
