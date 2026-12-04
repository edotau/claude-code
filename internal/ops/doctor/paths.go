package doctor

import (
	"context"
	"fmt"
	"os"

	"github.com/edotau/claude-code/internal/platform/paths"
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
