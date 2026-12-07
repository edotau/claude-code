package paths

import (
	"os"
	"path/filepath"
	"strings"
)

type PathSource string

const (
	SourceFlag     PathSource = "flag"
	SourceEnv      PathSource = "env"
	SourceVaultEnv PathSource = "vault_env"
	SourceDefault  PathSource = "default"
)

type PlansPaths struct {
	Plans        string     `json:"plans"`
	Drafts       string     `json:"drafts"`
	PlansSource  PathSource `json:"plans_source"`
	DraftsSource PathSource `json:"drafts_source"`
}

// ResolvePlans snapshots configuration once; callers retain the result for the session's lifetime.
func ResolvePlans(repoRoot, flagPlans, flagDrafts string, vaultEnv map[string]string) PlansPaths {
	// Plans and drafts are filed per repository under the config directory, so one harness serves many repos.
	name := RepoName(repoRoot)
	defaultPlans := filepath.Join(ConfigDir(), "plans", name)
	defaultDrafts := filepath.Join(StateDir(), "drafts", name)
	plans, plansSource := resolvePlanPath(repoRoot, flagPlans, "PLANS_DIR", vaultEnv, defaultPlans)
	drafts, draftsSource := resolvePlanPath(repoRoot, flagDrafts, "PLAN_DRAFTS_DIR", vaultEnv, defaultDrafts)
	return PlansPaths{
		Plans: plans, Drafts: drafts,
		PlansSource: plansSource, DraftsSource: draftsSource,
	}
}

func resolvePlanPath(root, flag, envName string, vaultEnv map[string]string, fallback string) (string, PathSource) {
	candidates := []struct {
		value  string
		source PathSource
	}{
		{flag, SourceFlag},
		{os.Getenv(envName), SourceEnv},
		{vaultEnv[envName], SourceVaultEnv},
	}
	for _, candidate := range candidates {
		if candidate.value == "" {
			continue
		}
		value := expandHome(candidate.value)
		if root != "" && !filepath.IsAbs(value) {
			value = filepath.Join(root, value)
		}
		return value, candidate.source
	}
	return fallback, SourceDefault
}

func expandHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") && !strings.HasPrefix(path, `~\`) {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return path
	}
	if path == "~" {
		return home
	}
	return filepath.Join(home, path[2:])
}

// PlanRepos lists the repo folders under <configDir>/plans, the names plans and memory scopes file by; a missing
// plans directory lists none.
func PlanRepos(configDir string) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(configDir, "plans"))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() && e.Name() != "archive" {
			out = append(out, e.Name())
		}
	}
	return out, nil
}
