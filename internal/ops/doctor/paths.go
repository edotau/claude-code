package doctor

import (
	"context"
	"fmt"
	"os"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/vault"
)

// Paths reports the config, state and repo roots and the plan directories with where each value came from.
func Paths(configDir, stateDir, repoRoot string, vaultEnv map[string]string) Check {
	return NewCheck("paths", "environment", func(context.Context) []Finding {
		plans := paths.ResolvePlans(repoRoot, "", "", vaultEnv)
		rows := []struct{ label, dir, source string }{
			{"config dir", configDir, ""},
			{"state dir", stateDir, ""},
			{"repo root", repoRoot, ""},
			{"PLANS_DIR", plans.Plans, string(plans.PlansSource)},
			{"PLAN_DRAFTS_DIR", plans.Drafts, string(plans.DraftsSource)},
		}
		out := make([]Finding, 0, len(rows))
		for _, r := range rows {
			out = append(out, pathFinding(r.label, r.dir, r.source))
		}
		return out
	})
}

func pathFinding(label, dir, source string) Finding {
	summary := fmt.Sprintf("%s %s", label, dir)
	if source != "" {
		summary += " (source " + source + ")"
	}
	if dir == "" {
		return finding(StatusSkip, label+" not set", "", "")
	}
	info, err := os.Stat(dir)
	switch {
	case err != nil:
		return finding(StatusWarn, summary, err.Error(), "")
	case !info.IsDir():
		return finding(StatusFail, summary, "not a directory", "")
	}
	return finding(StatusOK, summary, "", "")
}

// Vault plan settings are loaded only when paths runs, never while selecting another area.
func configuredPaths(o Options) Check {
	return NewCheck("paths", "environment", func(ctx context.Context) []Finding {
		env, problems := o.VaultEnv, []Finding(nil)
		if env == nil {
			env, problems = planEnvironment(ctx, o.VaultPath)
		}
		return append(Paths(o.ConfigDir, o.StateDir, o.RepoRoot, env).Run(ctx), problems...)
	})
}

func planEnvironment(ctx context.Context, path string) (env map[string]string, out []Finding) {
	env = map[string]string{}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return env, nil
	}
	store, err := vault.OpenReadOnly(ctx, vault.Options{Path: path, Timeout: vaultWait})
	if err != nil {
		return env, []Finding{finding(StatusWarn, "vault plan settings unavailable", "", "")}
	}
	defer func() {
		if err := store.Close(); err != nil {
			out = append(out, finding(StatusWarn, "plan settings vault did not close", "", ""))
		}
	}()
	for _, key := range []string{"PLANS_DIR", "PLAN_DRAFTS_DIR"} {
		value, present, err := store.GetEnv(key)
		if err != nil {
			out = append(out, finding(StatusWarn, key+": vault setting unreadable", "", ""))
		} else if present {
			env[key] = value
		}
	}
	return env, out
}
