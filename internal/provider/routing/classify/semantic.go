package classify

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/semroute"
)

const (
	defaultSemanticConfidentMin = 0.55
	defaultSemanticMarginMin    = 0.15
	defaultSemanticFallbackMin  = 0.42
	defaultSemanticFallbackGap  = 0.08
	defaultSemanticAdvisoryMin  = 0.65
	maxSemanticTaskRunes        = 4000
	wrapperDescPrefix           = "Thin forwarding wrapper to "
)

// tierRouteCache maps *semroute.Table to []semroute.Route; agentRouteCache maps agentRouteKey to []semroute.Route.
var (
	tierRouteCache  sync.Map
	agentRouteCache sync.Map
)

type agentRouteKey struct {
	table *semroute.Table
	dir   string
}

var tierExtraUtterances = map[string][]string{
	"fast": {
		"fix spelling mistake or comment typo in one file",
		"rename a local variable or helper symbol",
		"reformat, sort keys, or summarize briefly",
	},
	"standard": {
		"add a CLI flag, wire options, and update unit test",
		"fix a localized bug or nil check in one package",
		"implement a bounded helper following existing interfaces",
	},
	"deep": {
		"debug goroutine race condition, deadlock, or lock ordering",
		"refactor multi-package architecture or layer boundary",
		"security audit or root-cause concurrency investigation",
	},
	"frontier": {
		"design a novel algorithm with formal proof and no prior art",
		"solve an open theoretical consensus or scheduling research problem",
	},
}

var agentExtraUtterances = map[string][]string{
	"claude":   {"implement scoped feature, fix bug, and wire package code"},
	"codex":    {"cross-family code review of diff for bugs and regressions", "critique or vet implementation plan for missing edge cases"},
	"copilot":  {"mechanically rename symbols, apply repetitive edits, or fix lint warnings across files"},
	"gemini":   {"deep web search, external docs, GitHub prior art, and scientific literature research"},
	"opencode": {"author documentation and implement coding changes in a worktree lane"},
	"Explore":  {"read-only grep search for callers and symbol definitions without editing"},
	"Plan":     {"write a dated implementation plan with waves and YAML task blocks"},
}

// OpenSemanticTable loads the process-wide static embedding table under stateDir, or returns nil if unavailable.
func OpenSemanticTable(stateDir string) *semroute.Table {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	t, err := semroute.Shared(semroute.DefaultPath(stateDir))
	if err != nil {
		return nil
	}
	return t
}

func classifyTierSemantic(table *semroute.Table, task string) (semroute.Verdict, route.Tier, bool) {
	trimmed := strings.TrimSpace(task)
	if table == nil || trimmed == "" || utf8.RuneCountInString(trimmed) > maxSemanticTaskRunes {
		return semroute.Verdict{Kind: semroute.VerdictNone}, "", false
	}
	q := table.Embed(trimmed)
	if q == nil {
		return semroute.Verdict{Kind: semroute.VerdictNone}, "", false
	}
	routes := cachedTierRoutes(table)
	if len(routes) == 0 {
		return semroute.Verdict{Kind: semroute.VerdictNone}, "", false
	}
	contract, _ := loadRoutingContract()
	scored := semroute.RankDistinct(q, routes)
	gate := semroute.Gate{
		ConfidentMin: contract.Threshold("semantic_confident_min", defaultSemanticConfidentMin),
		MarginMin:    contract.Threshold("semantic_margin_min", defaultSemanticMarginMin),
	}
	v := gate.Decide(scored)
	tier := route.Tier(v.Key)
	if !tier.Valid() {
		return semroute.Verdict{Kind: semroute.VerdictNone}, "", false
	}
	fallbackMin := contract.Threshold("semantic_fallback_min", defaultSemanticFallbackMin)
	fallback := v.Score >= fallbackMin && v.Margin >= defaultSemanticFallbackGap
	return v, tier, fallback
}

// ClassifyAgentSemantic routes a prompt using static embeddings when req.Table is set and the gate is confident.
func ClassifyAgentSemantic(req AgentRequest) (AgentVerdict, bool) {
	if req.Table == nil || strings.TrimSpace(req.Prompt) == "" {
		return AgentVerdict{}, false
	}
	contract, err := loadAgentContract()
	if err != nil {
		return AgentVerdict{}, false
	}
	query := strings.TrimSpace(strings.TrimSpace(req.Role) + " " + strings.TrimSpace(req.Prompt))
	q := req.Table.Embed(query)
	if q == nil {
		return AgentVerdict{}, false
	}
	routes := cachedAgentRoutes(req.Table, contract, strings.TrimSpace(req.AgentsDir))
	if len(routes) == 0 {
		return AgentVerdict{}, false
	}
	scored := semroute.RankDistinct(q, routes)
	gate := semroute.Gate{
		ConfidentMin: contract.Threshold("semantic_confident_min", defaultSemanticConfidentMin),
		MarginMin:    contract.Threshold("semantic_margin_min", defaultSemanticMarginMin),
	}
	v := gate.Decide(scored)
	if v.Kind != semroute.VerdictConfident {
		return AgentVerdict{}, false
	}
	agentType, agent, ok := normalizeRosterType(v.Key)
	if !ok {
		return AgentVerdict{}, false
	}
	advisoryMin := contract.Threshold("semantic_advisory_min", defaultSemanticAdvisoryMin)
	return AgentVerdict{
		AgentType:       agentType,
		Agent:           agent,
		TopProb:         v.Score,
		Margin:          v.Margin,
		NeedsSpecialist: v.Score,
		Accepted:        true,
		Advisory:        v.Score >= advisoryMin,
	}, true
}

func cachedTierRoutes(table *semroute.Table) []semroute.Route {
	if v, ok := tierRouteCache.Load(table); ok {
		return v.([]semroute.Route)
	}
	utts := map[string][]string{}
	if contract, err := loadRoutingContract(); err == nil {
		if q, ok := contract.Questions["tier"]; ok {
			mergeUtterances(utts, criteriaUtterances(q.Criteria))
		}
	}
	mergeUtterances(utts, tierExtraUtterances)
	routes := embedUtteranceMap(table, utts)
	actual, _ := tierRouteCache.LoadOrStore(table, routes)
	return actual.([]semroute.Route)
}

func cachedAgentRoutes(table *semroute.Table, contract jev.Contract, dir string) []semroute.Route {
	key := agentRouteKey{table: table, dir: dir}
	if v, ok := agentRouteCache.Load(key); ok {
		return v.([]semroute.Route)
	}
	utts := map[string][]string{}
	if q, ok := contract.Questions["agent_type"]; ok {
		mergeUtterances(utts, criteriaUtterances(q.Criteria))
	}
	mergeUtterances(utts, readAgentDescriptions(dir))
	mergeUtterances(utts, agentExtraUtterances)
	routes := embedUtteranceMap(table, utts)
	actual, _ := agentRouteCache.LoadOrStore(key, routes)
	return actual.([]semroute.Route)
}

func criteriaUtterances(raw any) map[string][]string {
	m, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string][]string, len(m))
	for key, val := range m {
		obj, ok := val.(map[string]any)
		if !ok {
			continue
		}
		if what, ok := obj["what"].(string); ok && strings.TrimSpace(what) != "" {
			out[key] = append(out[key], strings.TrimSpace(what))
		}
		if exs, ok := obj["examples"].([]any); ok {
			for _, ex := range exs {
				if s, ok := ex.(string); ok && strings.TrimSpace(s) != "" {
					out[key] = append(out[key], strings.TrimSpace(s))
				}
			}
		}
	}
	return out
}

func mergeUtterances(dst, src map[string][]string) {
	for k, vals := range src {
		dst[k] = append(dst[k], vals...)
	}
}

func embedUtteranceMap(table *semroute.Table, utts map[string][]string) []semroute.Route {
	var routes []semroute.Route
	for _, key := range slices.Sorted(maps.Keys(utts)) {
		for _, text := range utts[key] {
			if vec := table.Embed(text); vec != nil {
				routes = append(routes, semroute.Route{Key: key, Vec: vec})
			}
		}
	}
	return routes
}

func readAgentDescriptions(dir string) map[string][]string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := map[string][]string{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		name, desc := parseAgentFrontmatter(string(raw))
		if name != "" && desc != "" {
			out[name] = append(out[name], stripWrapperPrefix(desc))
		}
	}
	return out
}

func parseAgentFrontmatter(raw string) (name, desc string) {
	if !strings.HasPrefix(raw, "---\n") {
		return "", ""
	}
	head, _, ok := strings.Cut(raw[4:], "\n---")
	if !ok {
		return "", ""
	}
	var descLines []string
	inDesc := false
	for line := range strings.SplitSeq(head, "\n") {
		if inDesc {
			if strings.HasPrefix(line, "  ") {
				descLines = append(descLines, strings.TrimSpace(line))
				continue
			}
			inDesc = false
		}
		if v, ok := strings.CutPrefix(line, "name:"); ok {
			name = strings.TrimSpace(v)
		} else if v, ok := strings.CutPrefix(line, "description:"); ok {
			v = strings.TrimSpace(v)
			if v == ">-" || v == ">" || v == "|" || v == "|-" {
				inDesc = true
			} else {
				descLines = []string{strings.Trim(v, `"'`)}
			}
		}
	}
	return name, strings.Join(descLines, " ")
}

func stripWrapperPrefix(desc string) string {
	if !strings.HasPrefix(desc, wrapperDescPrefix) {
		return desc
	}
	if _, rest, ok := strings.Cut(desc, ". "); ok && strings.TrimSpace(rest) != "" {
		return strings.TrimSpace(rest)
	}
	return desc
}
