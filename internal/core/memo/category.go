package memo

import (
	"slices"
	"strings"
)

// FeedbackCategory classifies standing owner feedback notes for recall boosting and target matching.
type FeedbackCategory string

// Defined feedback categories across the shared memory bank.
const (
	CategoryPermissionsSettings FeedbackCategory = "permissions-settings"
	CategoryCodeDesign          FeedbackCategory = "code-design"
	CategoryRoutingProviders    FeedbackCategory = "routing-providers"
	CategoryAgentsDispatch      FeedbackCategory = "agents-dispatch"
	CategoryWorktreesGit        FeedbackCategory = "worktrees-git"
	CategoryTestingVerification FeedbackCategory = "testing-verification"
	CategoryReviewRelease       FeedbackCategory = "review-release"
	CategoryPlansMemory         FeedbackCategory = "plans-memory"
	CategoryOwnerWorkflow       FeedbackCategory = "owner-workflow"
	CategoryProjectSpecific     FeedbackCategory = "project-specific"
)

// All returns the canonical feedback categories in deterministic order.
func (FeedbackCategory) All() []FeedbackCategory {
	return []FeedbackCategory{
		CategoryPermissionsSettings, CategoryCodeDesign, CategoryRoutingProviders, CategoryAgentsDispatch,
		CategoryWorktreesGit, CategoryTestingVerification, CategoryReviewRelease, CategoryPlansMemory,
		CategoryOwnerWorkflow, CategoryProjectSpecific,
	}
}

// IsValid reports whether c is one of the defined feedback categories.
func (c FeedbackCategory) IsValid() bool {
	return slices.Contains(c.All(), c)
}

// Parse normalizes a raw category name or legacy "group:<slug>" value into a FeedbackCategory.
func (c FeedbackCategory) Parse(raw string) (FeedbackCategory, bool) {
	norm := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(raw)), "group:")
	if norm == "" {
		return "", false
	}
	if cat := FeedbackCategory(norm); cat.IsValid() {
		return cat, true
	}
	switch norm {
	case "dispatch":
		return CategoryAgentsDispatch, true
	case "routing":
		return CategoryRoutingProviders, true
	case "review-test":
		return CategoryTestingVerification, true
	case "owner-process":
		return CategoryOwnerWorkflow, true
	case "other-projects":
		return CategoryProjectSpecific, true
	default:
		return "", false
	}
}

// HasTriggerTerm reports whether word is a configured trigger term or slug word for c.
func (c FeedbackCategory) HasTriggerTerm(word string) bool {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" || !c.IsValid() {
		return false
	}
	return slices.Contains(c.terms(), word) || slices.Contains(strings.Split(string(c), "-"), word)
}

// Infer returns up to two feedback categories triggered by query terms, active paths, or repo.
func (c FeedbackCategory) Infer(terms []string, activePaths []string, repo string) []FeedbackCategory {
	termSet := make(map[string]bool, len(terms))
	for _, t := range terms {
		for _, tok := range c.tokens(t) {
			termSet[tok] = true
		}
	}
	type scored struct {
		cat   FeedbackCategory
		score int
		order int
	}
	var ranked []scored
	for i, cat := range c.All() {
		if sc := cat.score(termSet, activePaths, repo); sc > 0 {
			ranked = append(ranked, scored{cat: cat, score: sc, order: i})
		}
	}
	slices.SortFunc(ranked, func(a, b scored) int {
		if a.score != b.score {
			return b.score - a.score
		}
		return a.order - b.order
	})
	limit := min(2, len(ranked))
	out := make([]FeedbackCategory, limit)
	for i := range limit {
		out[i] = ranked[i].cat
	}
	return out
}

// ClassifyFeedback picks a FeedbackCategory from frontmatter, legacy group:* keywords, or note text.
func (f Frontmatter) ClassifyFeedback(body string) FeedbackCategory {
	if f.Category.IsValid() {
		return f.Category
	}
	var zero FeedbackCategory
	for _, kw := range f.Keywords {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(kw)), "group:") {
			if cat, ok := zero.Parse(kw); ok {
				return cat
			}
		}
	}
	if f.Repo != "" && f.Repo != "claude-code" {
		return CategoryProjectSpecific
	}
	text := f.Name + " " + f.Description + " " + strings.Join(f.Keywords, " ") + " " + body
	if cats := zero.Infer(zero.tokens(text), nil, f.Repo); len(cats) > 0 {
		return cats[0]
	}
	return CategoryOwnerWorkflow
}

func (c FeedbackCategory) score(termSet map[string]bool, activePaths []string, repo string) int {
	score := 0
	for _, part := range strings.Split(string(c), "-") {
		if termSet[part] {
			score += 2
		}
	}
	for _, term := range c.terms() {
		if termSet[term] {
			score++
		}
	}
	for _, p := range activePaths {
		norm := strings.ToLower(strings.TrimPrefix(p, "./"))
		for _, hint := range c.pathHints() {
			if strings.Contains(norm, hint) {
				score += 2
				break
			}
		}
	}
	if c == CategoryProjectSpecific && repo != "" && repo != "claude-code" {
		score += 2
	}
	return score
}

func (c FeedbackCategory) terms() []string {
	switch c {
	case CategoryPermissionsSettings:
		return []string{"permission", "permissions", "settings", "allow", "deny", "gate", "scan",
			"r40", "restriction", "vault", "install", "seed", "license", "tsnet", "lightbulb"}
	case CategoryCodeDesign:
		return []string{"layer", "layers", "package", "architecture", "refactor", "style", "schema",
			"typed", "extend", "dedup", "simplify", "cli", "verb", "flag", "fallback", "dockerfile"}
	case CategoryRoutingProviders:
		return []string{"route", "routing", "overlay", "provider", "providers", "profile", "model", "models",
			"databricks", "gemini", "codex", "copilot", "opencode", "vendor", "jev", "opus", "sonnet", "benchmark"}
	case CategoryAgentsDispatch:
		return []string{"dispatch", "subagent", "subagents", "fanout", "fan", "leaf", "leaves", "brief",
			"roster", "peer", "peers", "cooldown", "retry", "retries", "backoff", "takeover", "budget", "account", "accounts"}
	case CategoryWorktreesGit:
		return []string{"worktree", "worktrees", "lane", "lanes", "stage", "staging", "land", "landing", "branch", "commit"}
	case CategoryTestingVerification:
		return []string{"test", "tests", "testing", "verify", "verification", "race", "bench", "coverage", "doctor", "reproduce", "slow"}
	case CategoryReviewRelease:
		return []string{"review", "reviewer", "reviewers", "push", "unfixed", "collector", "golangci", "gopls", "audit", "ship"}
	case CategoryPlansMemory:
		return []string{"plan", "plans", "draft", "drafts", "memory", "bank", "recall", "remember",
			"meditate", "reindex", "handoff", "backlog", "mdsmith", "archive"}
	case CategoryOwnerWorkflow:
		return []string{"approval", "approve", "recommended", "autonomy", "freeze", "priority", "restate", "records", "tty", "studio"}
	case CategoryProjectSpecific:
		return []string{"insilico", "abrsa", "portal", "cypress", "pytest", "jenkins", "jira"}
	default:
		return nil
	}
}

func (c FeedbackCategory) pathHints() []string {
	switch c {
	case CategoryPermissionsSettings:
		return []string{".claude/settings", "internal/hooks/scan", "internal/ops/configure", "internal/ops/install", "internal/store/vault"}
	case CategoryCodeDesign:
		return []string{"internal/assets/layers.toml", "internal/cli", "internal/verb"}
	case CategoryRoutingProviders:
		return []string{"internal/gateway", "internal/core/routing", "internal/proxy"}
	case CategoryAgentsDispatch:
		return []string{"internal/agents", "internal/dispatch", "internal/core/subagents", "agents/"}
	case CategoryWorktreesGit:
		return []string{"internal/ops/worktree", "skills/using-git-worktrees"}
	case CategoryTestingVerification:
		return []string{"_test.go", "internal/ops/doctor"}
	case CategoryReviewRelease:
		return []string{"internal/ops/review", "skills/evaluate-code"}
	case CategoryPlansMemory:
		return []string{"plans/", "state/drafts/", "memory/", "internal/bank", "internal/core/memo", "internal/hooks/remember"}
	case CategoryOwnerWorkflow:
		return []string{"rules/standing-requirements.md"}
	default:
		return nil
	}
}

func (FeedbackCategory) tokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}
