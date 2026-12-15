package memo

import "strings"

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
	switch c {
	case CategoryPermissionsSettings, CategoryCodeDesign, CategoryRoutingProviders, CategoryAgentsDispatch,
		CategoryWorktreesGit, CategoryTestingVerification, CategoryReviewRelease, CategoryPlansMemory,
		CategoryOwnerWorkflow, CategoryProjectSpecific:
		return true
	}
	return false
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
	return c.hasSlugWord(word) || c.hasTerm(word)
}

type catList [10]FeedbackCategory

func (FeedbackCategory) catalog() catList {
	return catList{
		CategoryPermissionsSettings, CategoryCodeDesign, CategoryRoutingProviders, CategoryAgentsDispatch,
		CategoryWorktreesGit, CategoryTestingVerification, CategoryReviewRelease, CategoryPlansMemory,
		CategoryOwnerWorkflow, CategoryProjectSpecific,
	}
}

type catScorer struct {
	scores   [10]int
	seen     [32]string
	n        int
	overflow map[string]struct{}
}

func (s *catScorer) addToken(c FeedbackCategory, tok string) {
	if s.overflow != nil {
		if _, exists := s.overflow[tok]; exists {
			return
		}
		s.overflow[tok] = struct{}{}
	} else {
		for i := range s.n {
			if s.seen[i] == tok {
				return
			}
		}
		if s.n < len(s.seen) {
			s.seen[s.n] = tok
			s.n++
		} else {
			s.overflow = make(map[string]struct{}, 64)
			for _, prev := range s.seen {
				s.overflow[prev] = struct{}{}
			}
			s.overflow[tok] = struct{}{}
		}
	}
	cats := c.catalog()
	for i, cat := range cats {
		if cat.hasSlugWord(tok) {
			s.scores[i] += 2
		}
		if cat.hasTerm(tok) {
			s.scores[i]++
		}
	}
}

func (s *catScorer) addPaths(c FeedbackCategory, activePaths []string, repo string) {
	cats := c.catalog()
	for _, p := range activePaths {
		norm := strings.ToLower(strings.TrimPrefix(p, "./"))
		for i, cat := range cats {
			if cat.matchesPath(norm) {
				s.scores[i] += 2
			}
		}
	}
	if repo != "" && repo != "claude-code" {
		s.scores[9] += 2 // CategoryProjectSpecific
	}
}

func (s *catScorer) topIndices() (int, int) {
	firstIdx, secondIdx := -1, -1
	for i, sc := range s.scores {
		if sc <= 0 {
			continue
		}
		if firstIdx < 0 || sc > s.scores[firstIdx] {
			secondIdx, firstIdx = firstIdx, i
		} else if secondIdx < 0 || sc > s.scores[secondIdx] {
			secondIdx = i
		}
	}
	return firstIdx, secondIdx
}

func (s *catScorer) topTwo(c FeedbackCategory) []FeedbackCategory {
	cats := c.catalog()
	firstIdx, secondIdx := s.topIndices()
	if firstIdx < 0 {
		return []FeedbackCategory{}
	}
	if secondIdx < 0 {
		return []FeedbackCategory{cats[firstIdx]}
	}
	return []FeedbackCategory{cats[firstIdx], cats[secondIdx]}
}

func (s *catScorer) scanText(c FeedbackCategory, text string) {
	for i := range len(text) {
		if text[i] >= 0x80 {
			for _, tok := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
				return (r < 'a' || r > 'z') && (r < '0' || r > '9')
			}) {
				s.addToken(c, tok)
			}
			return
		}
	}
	var lowerBuf [64]byte
	i := 0
	for i < len(text) {
		b := text[i]
		if (b < 'a' || b > 'z') && (b < 'A' || b > 'Z') && (b < '0' || b > '9') {
			i++
			continue
		}
		start, hasUpper := i, false
		for i < len(text) {
			ch := text[i]
			if ch >= 'A' && ch <= 'Z' {
				hasUpper = true
				i++
			} else if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
				i++
			} else {
				break
			}
		}
		tok := text[start:i]
		if !hasUpper {
			s.addToken(c, tok)
		} else if len(tok) <= len(lowerBuf) {
			for k := range len(tok) {
				ch := tok[k]
				if ch >= 'A' && ch <= 'Z' {
					ch += 'a' - 'A'
				}
				lowerBuf[k] = ch
			}
			s.addToken(c, string(lowerBuf[:len(tok)]))
		} else {
			s.addToken(c, strings.ToLower(tok))
		}
	}
}

// Infer returns up to two feedback categories triggered by query terms, active paths, or repo.
func (c FeedbackCategory) Infer(terms []string, activePaths []string, repo string) []FeedbackCategory {
	var sc catScorer
	for _, t := range terms {
		sc.scanText(c, t)
	}
	sc.addPaths(c, activePaths, repo)
	return sc.topTwo(c)
}

// InferredFor reports whether c ranks in the top two categories for terms without allocating a result slice.
func (c FeedbackCategory) InferredFor(terms []string) bool {
	if !c.IsValid() {
		return false
	}
	var sc catScorer
	for _, t := range terms {
		sc.scanText(c, t)
	}
	firstIdx, secondIdx := sc.topIndices()
	cats := c.catalog()
	return (firstIdx >= 0 && cats[firstIdx] == c) || (secondIdx >= 0 && cats[secondIdx] == c)
}

// ClassifyFeedback picks a FeedbackCategory from frontmatter, legacy group:* keywords, or note text.
func (f Frontmatter) ClassifyFeedback(body string) FeedbackCategory {
	if f.Category.IsValid() {
		return f.Category
	}
	var zero FeedbackCategory
	for _, kw := range f.Keywords {
		trimmed := strings.TrimSpace(kw)
		if len(trimmed) > 6 && strings.EqualFold(trimmed[:6], "group:") {
			if cat, ok := zero.Parse(trimmed); ok {
				return cat
			}
		}
	}
	if f.Repo != "" && f.Repo != "claude-code" {
		return CategoryProjectSpecific
	}
	var sc catScorer
	sc.scanText(zero, f.Name)
	sc.scanText(zero, f.Description)
	for _, kw := range f.Keywords {
		sc.scanText(zero, kw)
	}
	sc.scanText(zero, body)
	sc.addPaths(zero, nil, f.Repo)
	firstIdx, _ := sc.topIndices()
	if firstIdx >= 0 {
		return zero.catalog()[firstIdx]
	}
	return CategoryOwnerWorkflow
}

func (c FeedbackCategory) hasSlugWord(word string) bool {
	i := strings.IndexByte(string(c), '-')
	return i >= 0 && (word == string(c[:i]) || word == string(c[i+1:]))
}

func (c FeedbackCategory) hasTerm(tok string) bool {
	switch c {
	case CategoryPermissionsSettings, CategoryCodeDesign, CategoryRoutingProviders,
		CategoryAgentsDispatch, CategoryWorktreesGit:
		return c.hasCoreTerm(tok)
	default:
		return c.hasWorkflowTerm(tok)
	}
}

func (c FeedbackCategory) hasCoreTerm(tok string) bool {
	switch c {
	case CategoryPermissionsSettings:
		switch tok {
		case "permission", "permissions", "settings", "allow", "deny", "gate", "scan",
			"r40", "restriction", "vault", "install", "seed", "license", "tsnet", "lightbulb":
			return true
		}
	case CategoryCodeDesign:
		switch tok {
		case "layer", "layers", "package", "architecture", "refactor", "style", "schema",
			"typed", "extend", "dedup", "simplify", "cli", "verb", "flag", "fallback", "dockerfile":
			return true
		}
	case CategoryRoutingProviders:
		switch tok {
		case "route", "routing", "overlay", "provider", "providers", "profile", "model", "models",
			"databricks", "gemini", "codex", "copilot", "opencode", "vendor", "jev", "opus", "sonnet", "benchmark":
			return true
		}
	case CategoryAgentsDispatch:
		switch tok {
		case "dispatch", "subagent", "subagents", "fanout", "fan", "leaf", "leaves", "brief",
			"roster", "peer", "peers", "cooldown", "retry", "retries", "backoff", "takeover", "budget", "account", "accounts":
			return true
		}
	case CategoryWorktreesGit:
		switch tok {
		case "worktree", "worktrees", "lane", "lanes", "stage", "staging", "land", "landing", "branch", "commit":
			return true
		}
	}
	return false
}

func (c FeedbackCategory) hasWorkflowTerm(tok string) bool {
	switch c {
	case CategoryTestingVerification:
		switch tok {
		case "test", "tests", "testing", "verify", "verification", "race", "bench", "coverage", "doctor", "reproduce", "slow":
			return true
		}
	case CategoryReviewRelease:
		switch tok {
		case "review", "reviewer", "reviewers", "push", "unfixed", "collector", "golangci", "gopls", "audit", "ship":
			return true
		}
	case CategoryPlansMemory:
		switch tok {
		case "plan", "plans", "draft", "drafts", "memory", "bank", "recall", "remember",
			"meditate", "reindex", "handoff", "backlog", "mdsmith", "archive":
			return true
		}
	case CategoryOwnerWorkflow:
		switch tok {
		case "approval", "approve", "recommended", "autonomy", "freeze", "priority", "restate", "records", "tty", "studio":
			return true
		}
	case CategoryProjectSpecific:
		switch tok {
		case "insilico", "abrsa", "portal", "cypress", "pytest", "jenkins", "jira":
			return true
		}
	}
	return false
}

func (c FeedbackCategory) matchesPath(norm string) bool {
	for _, hint := range c.pathHints() {
		if strings.Contains(norm, hint) {
			return true
		}
	}
	return false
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
		return []string{"internal/ops/worktree", "skills/subagent-workflows/references/worktrees"}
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
