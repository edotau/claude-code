package proc

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("proc: chmod training hold: %w", err)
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
