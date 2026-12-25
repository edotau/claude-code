package rewrite

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textx"
	"github.com/edotau/claude-code/internal/provider/routing/classify"
)

const (
	agentClipMax    = 32
	jevRosterBudget = 350 * time.Millisecond
	jevRosterRest   = 5 * time.Minute
	jevRosterMark   = "jev-roster.rest"
)

type routingSnapshot struct {
	Pins  map[string]routingRow              `json:"pins"`
	Tiers map[string]map[string][]routingRow `json:"tiers"`
}

type routingRow struct {
	Agent    string `json:"agent"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

var (
	routingOnce sync.Once
	routingData routingSnapshot
)

func loadRoutingDefaults() routingSnapshot {
	routingOnce.Do(func() {
		_ = json.Unmarshal(assets.RoutingDefaults(), &routingData)
	})
	return routingData
}

// NormalizeSubagentType maps omitted or "general-purpose" Agent calls to "claude" when agents/claude.md exists.
func NormalizeSubagentType(subagent, configDir string) (string, bool) {
	raw := strings.TrimSpace(subagent)
	if raw != "" && !strings.EqualFold(raw, "general-purpose") {
		return raw, false
	}
	if strings.TrimSpace(configDir) == "" {
		return raw, false
	}
	if _, err := os.Stat(filepath.Join(configDir, "agents", "claude.md")); err != nil {
		return raw, false
	}
	return "claude", true
}

// handleAgent rewrites an Agent call; in auto mode it only advises, since an input change voids auto review.
func (h *handler) handleAgent(ctx context.Context, in event.HookInput) event.HookDecision {
	allow := event.HookDecision{Action: event.ActionAllow, Module: ModuleName}
	rawSub := strings.TrimSpace(strField(in.ToolInput, "subagent_type"))
	normSub, subChanged := NormalizeSubagentType(rawSub, h.configDir)
	effective := in
	if subChanged {
		clone := make(map[string]any, len(in.ToolInput)+1)
		maps.Copy(clone, in.ToolInput)
		clone["subagent_type"] = normSub
		effective.ToolInput = clone
	}
	rewritten, served, ok := RewriteAgentDescription(effective, h.configDir, os.Getenv)
	advisory := jevRosterAdvisory(ctx, h.stateDir, cmp.Or(normSub, rawSub), strField(in.ToolInput, "prompt"))
	if !ok && !subChanged && advisory == "" {
		return allow
	}
	if in.PermissionMode == "auto" {
		var notes []string
		if subChanged && h.claimAdvice(in, "rewrite:agent-subagent") {
			notes = append(notes, `rewrite: use subagent_type "claude" from agents/claude.md instead of general-purpose`)
		}
		if ok && h.claimAdvice(in, "rewrite:agent-description") {
			notes = append(notes, fmt.Sprintf("rewrite: prefix Agent description with served model id: %s", rewritten))
		}
		if advisory != "" {
			notes = append(notes, advisory)
		}
		if len(notes) == 0 {
			return allow
		}
		return event.HookDecision{Action: event.ActionContext, Module: ModuleName, AdditionalContext: strings.Join(notes, "\n")}
	}
	return buildAgentRewriteDecision(rewritten, served, ok, normSub, subChanged, advisory)
}

func buildAgentRewriteDecision(
	rewritten, served string, descOK bool, normSub string, subChanged bool, advisory string,
) event.HookDecision {
	if !descOK && !subChanged {
		return event.HookDecision{Action: event.ActionContext, Module: ModuleName, AdditionalContext: advisory}
	}
	updated := map[string]any{}
	var msgs []string
	if subChanged {
		updated["subagent_type"] = normSub
		msgs = append(msgs, fmt.Sprintf("rewrite: normalized Agent subagent_type to %s", normSub))
	}
	if descOK {
		updated["description"] = rewritten
		msgs = append(msgs, fmt.Sprintf("rewrite: prefixed Agent description with %s", served))
	}
	return event.HookDecision{
		Action:            event.ActionRewrite,
		Module:            ModuleName,
		UpdatedInput:      updated,
		SystemMessage:     strings.Join(msgs, "; "),
		AdditionalContext: advisory,
	}
}

func jevRosterAdvisory(ctx context.Context, stateDir, subagent, prompt string) string {
	if strings.TrimSpace(stateDir) == "" || strings.TrimSpace(prompt) == "" {
		return ""
	}
	if sub := strings.ToLower(strings.TrimSpace(subagent)); sub != "" && sub != "claude" && sub != "general-purpose" {
		return ""
	}
	ep, active, _ := proc.JevGuard(stateDir, "agent-routing")
	if !active || rosterResting(stateDir) {
		return ""
	}
	v, err := classify.ClassifyAgent(ctx, ep, jevRosterBudget, classify.AgentRequest{
		Prompt:    prompt,
		Table:     classify.OpenSemanticTable(stateDir),
		AgentsDir: filepath.Join(paths.ConfigDir(), "agents"),
	})
	if err != nil {
		_ = os.WriteFile(filepath.Join(stateDir, jevRosterMark), []byte("\n"), 0o600)
		return ""
	}
	if !v.Advisory || strings.EqualFold(v.AgentType, "claude") {
		return ""
	}
	return fmt.Sprintf("roster advisory (jev beta): task matches agents/%s.md (p=%.2f); consider subagent_type %q",
		v.AgentType, v.TopProb, v.AgentType)
}

// RewriteAgentDescription ensures an Agent tool description starts with the full served model ID.
func RewriteAgentDescription(
	in event.HookInput, configDir string, getenv func(string) string,
) (rewritten, served string, ok bool) {
	if len(in.ToolInput) == 0 {
		return "", "", false
	}
	rawDesc, _ := in.ToolInput["description"].(string)
	desc := squashWords(rawDesc)
	if desc == "" {
		desc = clipPromptTask(strField(in.ToolInput, "prompt"))
	}
	if desc == "" {
		return "", "", false
	}
	subagent := strings.TrimSpace(strField(in.ToolInput, "subagent_type"))
	served = resolveAgentServedModel(in, subagent, configDir, getenv)
	if served == "" {
		return "", "", false
	}
	return formatAgentLabel(rawDesc, desc, subagent, served)
}

func formatAgentLabel(rawDesc, desc, subagent, served string) (string, string, bool) {
	lead, tail, hasColon := splitLeadToken(desc)
	if strings.EqualFold(lead, served) {
		if strings.HasPrefix(strings.TrimSpace(rawDesc), served+":") ||
			strings.HasPrefix(strings.TrimSpace(rawDesc), served+" ") {
			return rawDesc, "", false
		}
		return joinModelLabel(served, tail), served, true
	}
	if looksLikeModelID(lead) {
		if upgraded, changed := upgradeServedLead(lead, served, isThinWrapper(subagent)); changed {
			return joinModelLabel(upgraded, tail), upgraded, true
		}
		return rawDesc, "", false
	}
	if hasColon && isRedundantPrefix(lead, subagent) && tail != "" {
		desc = tail
	}
	return joinModelLabel(served, desc), served, true
}

func upgradeServedLead(lead, served string, wrapper bool) (string, bool) {
	low := strings.ToLower(lead)
	if !strings.HasPrefix(served, "databricks-") || strings.HasPrefix(low, "databricks-") {
		return lead, false
	}
	if wrapper || strings.HasPrefix(low, "claude-fable-") {
		return lead, false
	}
	return "databricks-" + low, true
}

func joinModelLabel(model, tail string) string {
	tail = strings.TrimSpace(strings.TrimLeft(tail, ":"))
	if tail == "" {
		return model
	}
	return model + ": " + tail
}

func resolveAgentServedModel(
	in event.HookInput, subagent, configDir string, getenv func(string) string,
) string {
	if getenv == nil {
		getenv = os.Getenv
	}
	slot := func(key string) string { return strings.TrimSuffix(strings.TrimSpace(getenv(key)), "[1m]") }
	envHaiku, envSonnet, envOpus := slot("ANTHROPIC_DEFAULT_HAIKU_MODEL"), slot("ANTHROPIC_DEFAULT_SONNET_MODEL"),
		slot("ANTHROPIC_DEFAULT_OPUS_MODEL")
	hostModel := cmp.Or(strings.TrimSpace(getenv("ANTHROPIC_MODEL")), strings.TrimSpace(in.Model))
	dbx := hasPrefixAny("databricks-", hostModel, envHaiku, envSonnet, envOpus)
	if isThinWrapper(subagent) {
		return resolveWrapperModel(strings.ToLower(subagent), strField(in.ToolInput, "prompt"), dbx)
	}
	selector := strings.TrimSpace(strField(in.ToolInput, "model"))
	if selector == "" {
		selector = agentFrontmatterModel(configDir, subagent)
	}
	return resolveInContextModel(selector, hostModel, envHaiku, envSonnet, envOpus, dbx)
}

func resolveInContextModel(selector, hostModel, envHaiku, envSonnet, envOpus string, dbx bool) string {
	prefix := ""
	if dbx {
		prefix = "databricks-"
	}
	switch strings.ToLower(strings.TrimSpace(selector)) {
	case "haiku":
		return cmp.Or(envHaiku, prefix+"claude-haiku-5-5")
	case "sonnet":
		return cmp.Or(envSonnet, prefix+"claude-sonnet-5-5")
	case "opus":
		return cmp.Or(envOpus, prefix+"claude-opus-5-5")
	case "", "inherit":
		if isTierAlias(hostModel) {
			return resolveInContextModel(hostModel, "", envHaiku, envSonnet, envOpus, dbx)
		}
		if hostModel != "" {
			return applyDatabricksPrefix(hostModel, dbx)
		}
		return cmp.Or(envOpus, envSonnet, prefix+"claude-sonnet-5-5")
	default:
		return applyDatabricksPrefix(strings.TrimSpace(selector), dbx)
	}
}

func resolveWrapperModel(agent, prompt string, dbxSession bool) string {
	modelFlag := extractFlag(prompt, "--model")
	provFlag := strings.ToLower(extractFlag(prompt, "--provider"))
	poolFlag := strings.ToLower(extractFlag(prompt, "--pool"))
	tierFlag := strings.ToLower(extractFlag(prompt, "--tier"))

	prov := wrapperProvider(agent, provFlag, poolFlag, dbxSession)
	model := modelFlag
	if model == "" {
		model, prov = lookupWrapperDefault(agent, prov, poolFlag, tierFlag)
	}
	if model == "" {
		return ""
	}
	return applyDatabricksPrefix(model, prov == "databricks")
}

func wrapperProvider(agent, provFlag, poolFlag string, dbxSession bool) string {
	if provFlag != "" {
		return provFlag
	}
	if poolFlag == "native" {
		switch agent {
		case "codex":
			return "openai"
		case "copilot":
			return "github"
		case "gemini":
			return "google"
		}
	}
	if poolFlag == "databricks" || dbxSession {
		return "databricks"
	}
	return ""
}

func lookupWrapperDefault(agent, prov, poolFlag, tierFlag string) (string, string) {
	cfg := loadRoutingDefaults()
	pool := poolFlag
	if pool == "" && prov == "databricks" {
		pool = "databricks"
	}
	if tierFlag != "" && pool != "" {
		if row, ok := firstAgentRow(cfg.Tiers[tierFlag][pool], agent); ok {
			return row.Model, cmp.Or(prov, row.Provider)
		}
	}
	if prov == "databricks" {
		if row, ok := firstAgentRow(cfg.Tiers["standard"]["databricks"], agent); ok {
			return row.Model, "databricks"
		}
	}
	if pin, ok := cfg.Pins[agent]; ok && pin.Model != "" {
		return pin.Model, cmp.Or(prov, pin.Provider)
	}
	return "", prov
}

func firstAgentRow(rows []routingRow, agent string) (routingRow, bool) {
	for _, r := range rows {
		if strings.EqualFold(r.Agent, agent) && r.Model != "" {
			return r, true
		}
	}
	return routingRow{}, false
}

func agentFrontmatterModel(configDir, subagent string) string {
	if fm, ok := readRosterFrontmatter(configDir, subagent); ok {
		if m := yamlScalar(fm, "model"); m != "" {
			return m
		}
	}
	switch strings.ToLower(subagent) {
	case "explore":
		return "haiku"
	case "plan":
		return "inherit"
	default:
		return "sonnet"
	}
}

func readRosterFrontmatter(configDir, subagent string) (string, bool) {
	if configDir == "" || subagent == "" || strings.ContainsAny(subagent, `/\`) {
		return "", false
	}
	agentsDir := filepath.Join(configDir, "agents")
	want := subagent + ".md"
	raw, err := os.ReadFile(filepath.Join(agentsDir, want))
	if err != nil {
		entries, dirErr := os.ReadDir(agentsDir)
		if dirErr != nil {
			return "", false
		}
		for _, e := range entries {
			if !e.IsDir() && strings.EqualFold(e.Name(), want) {
				raw, err = os.ReadFile(filepath.Join(agentsDir, e.Name()))
				break
			}
		}
		if err != nil {
			return "", false
		}
	}
	fm, _, ok := textx.SplitFrontmatter(string(raw))
	return fm, ok
}

func yamlScalar(frontmatter, key string) string {
	prefix := strings.ToLower(key) + ":"
	for line := range strings.SplitSeq(frontmatter, "\n") {
		trimmed := strings.TrimSpace(line)
		if len(trimmed) > len(prefix) && strings.EqualFold(trimmed[:len(prefix)], prefix) {
			val := strings.TrimSpace(trimmed[len(prefix):])
			return strings.Trim(val, `"'`)
		}
	}
	return ""
}

func applyDatabricksPrefix(model string, dbx bool) string {
	low := strings.ToLower(strings.TrimSpace(model))
	if !dbx || low == "" || strings.HasPrefix(low, "databricks-") || strings.HasPrefix(low, "claude-fable-") {
		return strings.TrimSpace(model)
	}
	return "databricks-" + strings.TrimSpace(model)
}

func isThinWrapper(subagent string) bool {
	switch strings.ToLower(strings.TrimSpace(subagent)) {
	case "codex", "copilot", "gemini", "opencode":
		return true
	default:
		return false
	}
}

func isTierAlias(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "haiku", "sonnet", "opus":
		return true
	default:
		return false
	}
}

func isRedundantPrefix(lead, subagent string) bool {
	low := strings.ToLower(strings.TrimSpace(lead))
	if subagent != "" && strings.EqualFold(low, subagent) {
		return true
	}
	switch low {
	case "claude", "codex", "copilot", "gemini", "opencode", "explore", "plan",
		"general-purpose", "haiku", "sonnet", "opus", "inherit":
		return true
	default:
		return false
	}
}

func looksLikeModelID(tok string) bool {
	low := strings.ToLower(strings.TrimSpace(tok))
	if strings.HasPrefix(low, "databricks-") || strings.HasPrefix(low, "hf:") {
		return true
	}
	hasDash, hasDigit := false, false
	for _, r := range low {
		if r == '-' {
			hasDash = true
		} else if r >= '0' && r <= '9' {
			hasDigit = true
		}
	}
	return hasDash && hasDigit
}

func splitLeadToken(s string) (lead, tail string, hasColon bool) {
	first, rest, _ := strings.Cut(s, " ")
	if trimmed, ok := strings.CutSuffix(first, ":"); ok {
		return trimmed, strings.TrimSpace(rest), true
	}
	if left, right, ok := strings.Cut(first, ":"); ok && left != "" && !strings.EqualFold(left, "hf") {
		return left, strings.TrimSpace(right + " " + rest), true
	}
	return first, strings.TrimSpace(rest), false
}

func extractFlag(prompt, flagName string) string {
	words := strings.Fields(prompt)
	eq := flagName + "="
	for i, w := range words {
		if v, ok := strings.CutPrefix(w, eq); ok {
			return strings.Trim(v, `"'.,;`)
		}
		if w == flagName && i+1 < len(words) {
			return strings.Trim(words[i+1], `"'.,;`)
		}
	}
	return ""
}

func clipPromptTask(prompt string) string {
	for line := range strings.SplitSeq(prompt, "\n") {
		s := squashWords(line)
		if s == "" {
			continue
		}
		if len(s) > agentClipMax {
			return s[:agentClipMax-1] + "…"
		}
		return s
	}
	return ""
}

func squashWords(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func strField(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func hasPrefixAny(prefix string, vals ...string) bool {
	for _, v := range vals {
		if strings.HasPrefix(strings.ToLower(v), prefix) {
			return true
		}
	}
	return false
}

// rosterResting reports a roster question that failed or ran out of time less than jevRosterRest ago.
func rosterResting(stateDir string) bool {
	info, err := os.Stat(filepath.Join(stateDir, jevRosterMark))
	return err == nil && time.Since(info.ModTime()).Abs() < jevRosterRest
}
