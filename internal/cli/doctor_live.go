package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/ops/doctor"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	// liveTask is a live cell's whole prompt: one word back proves the route end to end.
	liveTask = "Reply with the single word ok."
	// liveWorkers keeps the fan-out under the rate limit a workspace applies to parallel small requests.
	liveWorkers = 3
	// liveTimeout is the per-check limit doctor uses for the live matrix when --timeout is not given.
	liveTimeout = 4 * time.Minute
)

var liveAgents = []route.AgentID{
	route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode,
}

// liveCell is one pair to prove; runner is empty for the route's own runner.
type liveCell struct {
	agent    route.AgentID
	provider route.ProviderID
	runner   route.Runner
}

// checkLive dispatches one tiny task through every agent and provider pair that resolves to a route.
func checkLive(ctx context.Context) []doctor.Finding {
	self, err := os.Executable()
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "own binary path unknown", Detail: err.Error()}}
	}
	store, err := openVaultStore(ctx, "")
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "vault unreadable", Detail: err.Error()}}
	}
	reg, err := loadProviderRegistry(store)
	_ = store.Close() // the registry is a copy; a close error cannot change the cells
	if err != nil {
		return []doctor.Finding{{Status: doctor.StatusFail, Summary: "provider registry unreadable", Detail: err.Error()}}
	}
	var cells []liveCell
	for _, agent := range liveAgents {
		for _, provider := range reg.AllProviders() {
			if provider.Disabled {
				continue
			}
			cells = append(cells, liveCell{agent: agent, provider: provider.ID})
			// The Pi runner is the other way a pooled provider is reached, and it breaks apart from the vendor CLIs.
			if provider.ID == route.ProviderDatabricks {
				cells = append(cells, liveCell{agent: agent, provider: provider.ID, runner: route.RunnerPi})
			}
		}
	}
	out, _ := parallel.Map(ctx, liveWorkers, cells, func(ctx context.Context, c liveCell) (doctor.Finding, error) {
		return liveFinding(ctx, self, c), nil
	})
	return out
}

// liveFinding runs the task on one cell; a pair the planner has no route for is a skip, not a fault.
func liveFinding(ctx context.Context, self string, c liveCell) doctor.Finding {
	label := string(c.agent) + "@" + string(c.provider)
	args := []string{"agents", "dispatch", "--agent", string(c.agent), "--provider", string(c.provider)}
	if c.runner != "" {
		label += "/" + string(c.runner)
		args = append(args, "--runner", string(c.runner))
	}
	var res struct {
		Record subagents.Dispatch `json:"record"`
	}
	start := time.Now()
	err := selfJSON(ctx, self, &res, append(args, "--timeout", "90s", "--format", "json", "--", liveTask)...)
	took := time.Since(start).Round(100 * time.Millisecond)
	model := res.Record.Route.DisplayModel()
	switch {
	case err != nil && strings.Contains(err.Error(), "no route"):
		return doctor.Finding{Status: doctor.StatusSkip, Summary: label + ": no route"}
	case err != nil:
		return doctor.Finding{Status: doctor.StatusWarn, Summary: label + ": dispatch gave no record", Detail: err.Error()}
	case res.Record.Status != status.DispatchOK:
		summary := fmt.Sprintf("%s: %s on %s", label, res.Record.Status, model)
		return doctor.Finding{Status: doctor.StatusWarn, Summary: summary, Detail: res.Record.Error}
	}
	return doctor.Finding{Status: doctor.StatusOK, Summary: fmt.Sprintf("%s: ok on %s in %s", label, model, took)}
}

// selfJSON runs this binary and decodes its stdout; the exit code is ignored because a failed dispatch still reports.
func selfJSON(ctx context.Context, self string, into any, args ...string) error {
	res, runErr := proc.Run(ctx, proc.Spec{Name: self, Args: args})
	if err := json.Unmarshal(res.Stdout, into); err != nil {
		line, _, _ := strings.Cut(strings.TrimSpace(string(res.Stderr)), "\n")
		return fmt.Errorf("%s %s printed no JSON: %s: %w", args[0], args[1], line, errors.Join(runErr, err))
	}
	return nil
}
