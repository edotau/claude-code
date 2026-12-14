package bank

import (
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// plansPrefix starts the rel key of a file indexed from <config>/plans instead of the memory directory.
const plansPrefix = "plans/"

// abs resolves a rel key to its file: keys under plans/ live beside the memory directory in the config directory.
func (s *Store) abs(rel string) string {
	return resolveRel(s.dir, rel)
}

// resolveRel resolves rel against bankDir, or against the config directory (bankDir's parent) for plans/ keys.
func resolveRel(bankDir, rel string) string {
	if strings.HasPrefix(rel, plansPrefix) {
		return filepath.Join(filepath.Dir(bankDir), filepath.FromSlash(rel))
	}
	return filepath.Join(bankDir, filepath.FromSlash(rel))
}

// planHandoffs lists the rel keys plans/<repo>/handoffs/<file>.md of every repo under the config directory.
func planHandoffs(bankDir string) []string {
	if bankDir == "" {
		return nil
	}
	configDir := filepath.Dir(bankDir)
	repos, err := paths.PlanRepos(configDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, repo := range repos {
		entries, err := os.ReadDir(filepath.Join(configDir, "plans", repo, "handoffs"))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() || e.Type()&os.ModeSymlink != 0 || !strings.HasSuffix(strings.ToLower(e.Name()), ".md") {
				continue
			}
			out = append(out, path.Join("plans", repo, "handoffs", e.Name()))
		}
	}
	return out
}
