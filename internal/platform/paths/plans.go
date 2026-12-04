package paths

import (
	"os"
	"path/filepath"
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
	defaultPlans := filepath.Join(repoRoot, "plans")
	defaultDrafts := filepath.Join(repoRoot, "state", "drafts")
	if repoRoot == "" {
		defaultDrafts = filepath.Join(StateDir(), "drafts")
	}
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
		value := candidate.value
		if root != "" && !filepath.IsAbs(value) {
			value = filepath.Join(root, value)
		}
		return value, candidate.source
	}
	return fallback, SourceDefault
}
