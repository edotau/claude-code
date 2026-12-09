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

// CategorySpec defines recall trigger words and repo path hints for one FeedbackCategory.
type CategorySpec struct {
	Category  FeedbackCategory
	Summary   string
	Terms     []string
	PathHints []string
}

var feedbackCategorySpecs = []CategorySpec{
	{
		Category: CategoryPermissionsSettings,
		Summary:  "Gates, R40 restriction policy, settings.json, install, vault, and repo hygiene",
		Terms: []string{
			"permission", "permissions", "settings", "allow", "deny", "gate", "scan",
			"r40", "restriction", "vault", "install", "seed", "license", "tsnet", "lightbulb",
		},
		PathHints: []string{
			".claude/settings", "internal/hooks/scan", "internal/ops/configure",
			"internal/ops/install", "internal/store/vault",
		},
	},
	{
		Category: CategoryCodeDesign,
		Summary:  "Package layers, flat CLI, code style, extend-before-adding, typed schemas, and refactors",
		Terms: []string{
			"layer", "layers", "package", "architecture", "refactor", "style", "schema",
			"typed", "extend", "dedup", "simplify", "cli", "verb", "flag", "fallback", "dockerfile",
		},
		PathHints: []string{
			"internal/assets/layers.toml", "internal/cli", "internal/verb",
		},
	},
	{
		Category: CategoryRoutingProviders,
		Summary:  "Overlay routes, providers, profiles, models, vendor CLIs, Jev, and benchmark evals",
		Terms: []string{
			"route", "routing", "overlay", "provider", "providers", "profile", "model", "models",
			"databricks", "gemini", "codex", "copilot", "opencode", "vendor", "jev", "opus", "sonnet", "benchmark",
		},
		PathHints: []string{
			"internal/gateway", "internal/core/routing", "internal/proxy",
		},
	},
	{
		Category: CategoryAgentsDispatch,
		Summary:  "Subagent roster, leaf fan-out, account spreading, retry cooldowns, takeover, and peer messaging",
		Terms: []string{
			"dispatch", "subagent", "subagents", "fanout", "fan", "leaf", "leaves", "brief",
			"roster", "peer", "peers", "cooldown", "retry", "retries", "backoff", "takeover", "budget", "account", "accounts",
		},
		PathHints: []string{
			"internal/agents", "internal/dispatch", "internal/core/subagents", "agents/",
		},
	},
	{
		Category: CategoryWorktreesGit,
		Summary:  "Linked worktree lanes, partial staging, landing, and clean git branch hygiene",
		Terms: []string{
			"worktree", "worktrees", "lane", "lanes", "stage", "staging", "land", "landing", "branch", "commit",
		},
		PathHints: []string{
			"internal/ops/worktree", "skills/using-git-worktrees",
		},
	},
	{
		Category: CategoryTestingVerification,
		Summary:  "Test policy, slow test hygiene, build-when-sure verification, and test-writer ordering",
		Terms: []string{
			"test", "tests", "testing", "verify", "verification", "race", "bench", "coverage", "doctor", "reproduce", "slow",
		},
		PathHints: []string{
			"_test.go", "internal/ops/doctor",
		},
	},
	{
		Category: CategoryReviewRelease,
		Summary:  "Shared end-of-wave review, verify-and-push cadence, review-fix loops, and lint bars",
		Terms: []string{
			"review", "reviewer", "reviewers", "push", "unfixed", "collector", "golangci", "gopls", "audit", "ship",
		},
		PathHints: []string{
			"internal/ops/review", "skills/evaluate-code",
		},
	},
	{
		Category: CategoryPlansMemory,
		Summary:  "Dated plans, plan lint/tick/archive, memory bank notes, recall, and main-thread memory writes",
		Terms: []string{
			"plan", "plans", "draft", "drafts", "memory", "bank", "recall", "remember",
			"meditate", "reindex", "handoff", "backlog", "mdsmith", "archive",
		},
		PathHints: []string{
			"plans/", "state/drafts/", "memory/", "internal/bank", "internal/core/memo", "internal/hooks/remember",
		},
	},
	{
		Category: CategoryOwnerWorkflow,
		Summary:  "Owner autonomy, approval rules, reading records before acting, restating asks, and commands",
		Terms: []string{
			"approval", "approve", "recommended", "autonomy", "freeze", "priority", "restate", "records", "tty", "studio",
		},
		PathHints: []string{
			"rules/standing-requirements.md",
		},
	},
	{
		Category: CategoryProjectSpecific,
		Summary:  "Non-harness repository rulings and language-specific test/build conventions",
		Terms: []string{
			"insilico", "abrsa", "portal", "cypress", "pytest", "jenkins", "jira",
		},
	},
}

var legacyCategoryAliases = map[string]FeedbackCategory{
	"dispatch":       CategoryAgentsDispatch,
	"routing":        CategoryRoutingProviders,
	"review-test":    CategoryTestingVerification,
	"owner-process":  CategoryOwnerWorkflow,
	"other-projects": CategoryProjectSpecific,
}

// FeedbackCategories returns the canonical feedback categories in deterministic order.
func FeedbackCategories() []FeedbackCategory {
	out := make([]FeedbackCategory, len(feedbackCategorySpecs))
	for i, s := range feedbackCategorySpecs {
		out[i] = s.Category
	}
	return out
}

// IsValid reports whether c is one of the defined feedback categories.
func (c FeedbackCategory) IsValid() bool {
	for _, s := range feedbackCategorySpecs {
		if s.Category == c {
			return true
		}
	}
	return false
}

// ParseFeedbackCategory normalizes a raw category name or legacy "group:<slug>" value into a FeedbackCategory.
func ParseFeedbackCategory(raw string) (FeedbackCategory, bool) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	norm = strings.TrimPrefix(norm, "group:")
	if norm == "" {
		return "", false
	}
	cat := FeedbackCategory(norm)
	if cat.IsValid() {
		return cat, true
	}
	if mapped, ok := legacyCategoryAliases[norm]; ok {
		return mapped, true
	}
	return "", false
}

// HasTriggerTerm reports whether word is a configured trigger term or slug word for c.
func (c FeedbackCategory) HasTriggerTerm(word string) bool {
	word = strings.ToLower(strings.TrimSpace(word))
	if word == "" {
		return false
	}
	for _, s := range feedbackCategorySpecs {
		if s.Category != c {
			continue
		}
		if slices.Contains(s.Terms, word) {
			return true
		}
		return slices.Contains(strings.Split(string(c), "-"), word)
	}
	return false
}

// InferFeedbackCategories returns up to two feedback categories triggered by query terms, active paths, or repo.
func InferFeedbackCategories(terms []string, activePaths []string, repo string) []FeedbackCategory {
	termSet := make(map[string]bool, len(terms))
	for _, t := range terms {
		for _, tok := range categoryTokens(t) {
			termSet[tok] = true
		}
	}
	type scored struct {
		cat   FeedbackCategory
		score int
		order int
	}
	var ranked []scored
	for i, spec := range feedbackCategorySpecs {
		if sc := scoreCategory(spec, termSet, activePaths, repo); sc > 0 {
			ranked = append(ranked, scored{cat: spec.Category, score: sc, order: i})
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

// ClassifyFeedbackCategory picks a FeedbackCategory from frontmatter, legacy group:* keywords, or note text.
func ClassifyFeedbackCategory(f Frontmatter, body string) FeedbackCategory {
	if f.Category.IsValid() {
		return f.Category
	}
	for _, kw := range f.Keywords {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(kw)), "group:") {
			if cat, ok := ParseFeedbackCategory(kw); ok {
				return cat
			}
		}
	}
	if f.Repo != "" && f.Repo != "claude-code" {
		return CategoryProjectSpecific
	}
	text := f.Name + " " + f.Description + " " + strings.Join(f.Keywords, " ") + " " + body
	if cats := InferFeedbackCategories(categoryTokens(text), nil, f.Repo); len(cats) > 0 {
		return cats[0]
	}
	return CategoryOwnerWorkflow
}

func scoreCategory(spec CategorySpec, termSet map[string]bool, activePaths []string, repo string) int {
	score := 0
	for _, part := range strings.Split(string(spec.Category), "-") {
		if termSet[part] {
			score += 2
		}
	}
	for _, term := range spec.Terms {
		if termSet[term] {
			score++
		}
	}
	for _, p := range activePaths {
		norm := strings.ToLower(strings.TrimPrefix(p, "./"))
		for _, hint := range spec.PathHints {
			if strings.Contains(norm, hint) {
				score += 2
				break
			}
		}
	}
	if spec.Category == CategoryProjectSpecific && repo != "" && repo != "claude-code" {
		score += 2
	}
	return score
}

func categoryTokens(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < '0' || r > '9')
	})
}
