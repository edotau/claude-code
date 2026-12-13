package instruction

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/paths"
)

func DefaultManifest() Manifest {
	return Manifest{Schema: 2, Enabled: true, Budgets: map[SelectFor]Budget{
		ForPrompt: {Bytes: 4000}, ForBrief: {Bytes: 4000},
		ForPath: {Bytes: 9000}, ForCommand: {Bytes: 9000}, ForSearch: {Bytes: 9000},
	}}
}

type cachedManifest struct {
	modNS    int64
	size     int64
	manifest Manifest
}

var (
	manifestCacheMu sync.RWMutex
	manifestCache   = map[string]cachedManifest{}
)

// Explicit loading keeps legacy manifests and filesystem reads off the prompt path.
func LoadManifest(filename string) (Manifest, error) {
	clean := filepath.Clean(filename)
	info, err := os.Stat(clean)
	if err != nil {
		return Manifest{}, err
	}
	modNS, size := info.ModTime().UnixNano(), info.Size()
	manifestCacheMu.RLock()
	cached, ok := manifestCache[clean]
	manifestCacheMu.RUnlock()
	if ok && cached.modNS == modNS && cached.size == size {
		return cloneManifest(cached.manifest), nil
	}
	raw, err := os.ReadFile(clean)
	if err != nil {
		return Manifest{}, err
	}
	m := DefaultManifest()
	m.Schema = 0
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("instruction manifest: %w", err)
	}
	if err := validateManifest(m); err != nil {
		return m, err
	}
	manifestCacheMu.Lock()
	if len(manifestCache) >= 64 {
		clear(manifestCache)
	}
	manifestCache[clean] = cachedManifest{modNS: modNS, size: size, manifest: cloneManifest(m)}
	manifestCacheMu.Unlock()
	return m, nil
}

func validateManifest(m Manifest) error {
	if m.Schema != 2 {
		return fmt.Errorf("instruction: manifest schema %d, want 2", m.Schema)
	}
	for key, b := range m.Budgets {
		if b.Bytes < 0 {
			return fmt.Errorf("instruction: negative budget for %s", key)
		}
	}
	for _, s := range m.Sources {
		if err := validatePolicy(s.Tier, s.Scope, append([]string{s.Glob}, s.Exclude...)); err != nil {
			return err
		}
	}
	for _, o := range m.Overrides {
		if err := validatePolicy(o.Tier, o.Scope, o.Paths); err != nil {
			return err
		}
	}
	for _, t := range m.Triggers {
		for _, command := range t.Commands {
			if _, err := commandWords(command); err != nil {
				return fmt.Errorf("instruction trigger: %w", err)
			}
		}
	}
	return nil
}

func validatePolicy(tier Tier, scope string, globs []string) error {
	switch tier {
	case "", TierCore, TierPath, TierPathOnly, TierRecall:
	default:
		return fmt.Errorf("instruction: unknown tier %q", tier)
	}
	if scope != "" && scope != "global" && scope != "harness" {
		return fmt.Errorf("instruction: unknown scope %q", scope)
	}
	for _, g := range globs {
		if err := validateGlob(g); err != nil {
			return err
		}
	}
	return nil
}

// Selection-time policy changes never force unchanged Markdown to be read again.
func (idx *Index) policy(s Section) (Section, bool) {
	s.Tier, s.Priority = TierRecall, 100
	if len(s.Paths) > 0 {
		s.Tier = TierPath
	}
	if s.Source == "CLAUDE.md" || (strings.HasPrefix(string(s.Source), "rules/") && len(s.Paths) == 0) {
		s.Tier = TierCore
	}
	for _, spec := range idx.manifest.Sources {
		if !globMatch(spec.Glob, string(s.Source)) {
			continue
		}
		if anyGlob(spec.Exclude, string(s.Source)) {
			return s, false
		}
		s = applyOverride(s, Override{Tier: spec.Tier, Scope: spec.Scope, Priority: spec.Priority})
		break
	}
	o := idx.manifest.Overrides[s.Source]
	return applyOverride(s, o), !o.Skip
}

func applyOverride(s Section, o Override) Section {
	if o.Tier != "" {
		s.Tier = o.Tier
	}
	if o.Scope != "" {
		s.Scope = o.Scope
	}
	if o.Priority != nil {
		s.Priority = *o.Priority
	}
	if o.Paths != nil {
		s.Paths = o.Paths
	}
	return s
}

func (idx *Index) budget(req Request) (Budget, error) {
	b, ok := idx.manifest.Budgets[req.For]
	if !ok {
		b = DefaultManifest().Budgets[ForPrompt]
	}
	if req.Budget != nil {
		b = *req.Budget
	}
	if b.Bytes < 0 {
		return b, fmt.Errorf("instruction: negative byte budget")
	}
	return b, nil
}

// ResolveDefaults fills empty index flags: the checkout or config dir as root, the state database, the root's manifest.
func ResolveDefaults(rootFlag, dbFlag, manifestFlag string) (root, dbPath string, manifest Manifest, err error) {
	root = paths.RepoRootOrDir(rootFlag)
	if rootFlag == "" {
		if _, statErr := os.Stat(filepath.Join(root, "CLAUDE.md")); statErr != nil {
			if cfg := paths.ConfigDir(); cfg != "" {
				if _, cfgErr := os.Stat(filepath.Join(cfg, "CLAUDE.md")); cfgErr == nil {
					root = cfg
				}
			}
		}
	}
	if dbPath = dbFlag; dbPath == "" {
		dbPath = filepath.Join(paths.StateDir(), "instruction", "guidance.db")
	}
	if manifestFlag != "" {
		manifest, err = LoadManifest(manifestFlag)
		return root, dbPath, manifest, err
	}
	// A root without a readable rules/manifest.json is indexed under the default manifest.
	manifest, _ = ManifestOrDefault(filepath.Join(root, "rules", "manifest.json"))
	return root, dbPath, manifest, nil
}

// ManifestOrDefault is the first candidate that loads, else the default manifest; err is the first failure other
// than a missing file, for the caller that reports a manifest it could not read.
func ManifestOrDefault(candidates ...string) (Manifest, error) {
	var firstErr error
	for _, candidate := range candidates {
		m, err := LoadManifest(candidate)
		if err == nil {
			return m, nil
		}
		if firstErr == nil && !errors.Is(err, os.ErrNotExist) {
			firstErr = err
		}
	}
	return DefaultManifest(), firstErr
}
