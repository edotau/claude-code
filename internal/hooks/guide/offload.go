package guide

import (
	"os"
	"strings"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// offloadHint sends a first-party session's medium and high prompts to the Databricks arm; the session is the fallback.
const offloadHint = "This session bills a first-party plan: hand the edits, sweeps, research and review to the Databricks " +
	"arm with claude-code agents dispatch -- <brief> (several --brief files run together), not the in-context Agent " +
	"tool, and keep planning, verification and landing here. When dispatch reports no route, do the work in this session.\n"

// relayBlock has an in-context worker on a first-party session run its brief on the Databricks arm, or take it over.
const relayBlock = `<relay pool="databricks">` + "\n" +
	"This session bills a first-party plan, so run this task on the Databricks arm and hand back its result:\n" +
	"1. claude-code agents dispatch --background --agent claude --pool databricks --timeout 30m -- - <<'BRIEF'\n" +
	"   (your brief, unchanged, then BRIEF on its own line; a route flag the brief names replaces --pool databricks)\n" +
	"2. In one Bash call (timeout 600000): claude-code agents wait --timeout 9m30s <id>; claude-code agents result <id>\n" +
	"   Repeat that call while the result still shows the dispatch running.\n" +
	"3. Hand back that result; the first line names the dispatch id and its served model.\n" +
	"Fallback: when step 1 reports no route or prints no id, or the dispatch ends failed or timed out, do the task " +
	"yourself in this session from the files as they stand, and say so in the first line.\n" +
	"</relay>"

// relayAgents are the in-context worker types whose whole task can run as one dispatch.
var relayAgents = map[string]bool{string(route.AgentClaude): true, "general-purpose": true}

// firstParty reports a Claude host session on its own sign-in that is not itself a dispatched leaf.
func (h *handler) firstParty() bool {
	return h.host == route.AgentClaude && os.Getenv("ANTHROPIC_BASE_URL") == "" && os.Getenv(subagents.DispatchIDEnv) == ""
}

// staysInContext reports a brief that asks for the session's own tools or context, which a dispatch does not carry.
func staysInContext(prompt string) bool {
	p := strings.ToLower(prompt)
	return strings.Contains(p, "in-context") || strings.Contains(p, "in context")
}

// relayGuidance is the relay block for an in-context worker of a first-party session whose worker pools are up.
func (h *handler) relayGuidance(in event.HookInput) string {
	if in.Event != event.SubagentStart || !relayAgents[strings.TrimSpace(in.AgentName)] || !h.firstParty() ||
		staysInContext(in.Prompt) {
		return ""
	}
	if kept, up := h.pools(); !kept || !up {
		return ""
	}
	return relayBlock
}
