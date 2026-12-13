package doctor

import (
	"context"
	"encoding/json"
	"os/exec"
	"regexp"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/dispatch/launch"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/store/vault"
)

// agentRecordsOverlay is the vault overlay with one pin per agent under its "agents" key.
const agentRecordsOverlay = "agent-records"

// versionCleanup is the slice of the check deadline reserved for child cleanup after --version.
const versionCleanup = 250 * time.Millisecond

var agentNames = []route.AgentID{
	route.AgentClaude, route.AgentCodex, route.AgentCopilot, route.AgentGemini, route.AgentOpencode,
}

// Only the numeric version crosses the output boundary; vendor banners can contain config and credential errors.
var agentVersion = regexp.MustCompile(`\bv?([0-9]+\.[0-9]+\.[0-9]+)\b`)

// Agents gives each --version its own timeout; no driver, server, login or session is started.
func Agents(vaultPath string) []Check {
	checks := []Check{NewCheck("records", "agent", func(ctx context.Context) []Finding {
		return agentRecords(ctx, vaultPath)
	})}
	for _, id := range agentNames {
		name := string(id)
		checks = append(checks, NewCheck(name, "agent", func(ctx context.Context) []Finding {
			return []Finding{agentBinary(ctx, launch.VendorBin(id))}
		}))
	}
	return checks
}

func agentBinary(ctx context.Context, name string) Finding {
	bin, err := exec.LookPath(name)
	if err != nil {
		return finding(StatusWarn, name+": not on PATH", "", "")
	}
	// Finish child cleanup before Run's outer timeout can stop waiting for this check.
	budget := 2 * time.Second
	if deadline, ok := ctx.Deadline(); ok {
		budget = min(budget, time.Until(deadline)-versionCleanup)
	}
	if budget <= 0 {
		return finding(StatusSkip, name+": version budget exhausted", "", "")
	}
	child, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	result, err := proc.Run(child, proc.Spec{Name: bin, Args: []string{"--version"}, Grace: 50 * time.Millisecond})
	if err != nil {
		return finding(StatusWarn, name+": on PATH; version unavailable", "--version failed or timed out", "")
	}
	version := agentVersion.FindSubmatch(result.Stdout)
	if len(version) == 0 {
		return finding(StatusWarn, name+": on PATH; version unrecognized", "", "")
	}
	return finding(StatusOK, name+": on PATH; version "+string(version[1]), "", "")
}

// agentRecords names the agents pinned in the vault overlay; an agent without a record uses the routing table.
func agentRecords(ctx context.Context, path string) (out []Finding) {
	store, err := vault.OpenReadOnly(ctx, vault.Options{Path: path, Timeout: vaultWait})
	if err != nil {
		return []Finding{finding(StatusSkip, "agent records not read: vault did not open read-only", err.Error(), "")}
	}
	defer func() {
		if err := store.Close(); err != nil {
			out = append(out, finding(StatusWarn, "agent record vault did not close", err.Error(), ""))
		}
	}()
	raw, present, err := store.GetOverlay(agentRecordsOverlay)
	var doc struct {
		Agents map[string]json.RawMessage `json:"agents"`
	}
	switch {
	case err != nil:
		return []Finding{finding(StatusWarn, agentRecordsOverlay+" overlay not read", err.Error(), "")}
	case present && json.Unmarshal(raw, &doc) != nil:
		return []Finding{finding(StatusWarn, agentRecordsOverlay+" overlay is not a JSON document", "", "")}
	}
	for _, id := range agentNames {
		summary := string(id) + ": no agent record; the routing table pin applies"
		if _, ok := doc.Agents[string(id)]; ok {
			summary = string(id) + ": agent record present"
		}
		out = append(out, finding(StatusOK, summary, "", ""))
	}
	return out
}
