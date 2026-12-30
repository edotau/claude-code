package memo

import (
	"math/bits"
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

func (s *catScorer) addTokenBytes(buf []byte) {
	packed := s.tokenScore(string(buf))
	if packed == 0 {
		return
	}
	s.recordScored(string(buf), packed)
}

func (s *catScorer) addToken(tok string) {
	packed := s.tokenScore(tok)
	if packed == 0 {
		return
	}
	s.recordScored(tok, packed)
}

func (s *catScorer) recordScored(tok string, packed uint64) {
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
	for packed != 0 {
		idx := bits.TrailingZeros64(packed) >> 2
		shift := uint(idx) << 2
		s.scores[idx] += int((packed >> shift) & 0xf)
		packed &^= uint64(0xf) << shift
	}
}

func (s *catScorer) addPaths(activePaths []string, repo string) {
	var lowerBuf [128]byte
	for _, p := range activePaths {
		norm := s.normalizeASCIIPath(strings.TrimPrefix(p, "./"), &lowerBuf)
		s.scorePath(norm)
	}
	if repo != "" && repo != "claude-code" {
		s.scores[9] += 2
	}
}

func (*catScorer) normalizeASCIIPath(p string, buf *[128]byte) string {
	hasUpper := false
	for i := range len(p) {
		c := p[i]
		if c >= 0x80 {
			return strings.ToLower(p)
		}
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		}
	}
	if !hasUpper {
		return p
	}
	if len(p) <= len(buf) {
		for i := range len(p) {
			c := p[i]
			if c >= 'A' && c <= 'Z' {
				c += 'a' - 'A'
			}
			buf[i] = c
		}
		return string(buf[:len(p)])
	}
	return strings.ToLower(p)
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

func (s *catScorer) scanText(text string) {
	for i := range len(text) {
		if text[i] >= 0x80 {
			for _, tok := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
				return (r < 'a' || r > 'z') && (r < '0' || r > '9')
			}) {
				s.addToken(tok)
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
			s.addToken(tok)
		} else if len(tok) <= len(lowerBuf) {
			for k := range len(tok) {
				ch := tok[k]
				if ch >= 'A' && ch <= 'Z' {
					ch += 'a' - 'A'
				}
				lowerBuf[k] = ch
			}
			s.addTokenBytes(lowerBuf[:len(tok)])
		} else {
			s.addToken(strings.ToLower(tok))
		}
	}
}

// Infer returns up to two feedback categories triggered by query terms, active paths, or repo.
func (c FeedbackCategory) Infer(terms []string, activePaths []string, repo string) []FeedbackCategory {
	var sc catScorer
	for _, t := range terms {
		sc.scanText(t)
	}
	sc.addPaths(activePaths, repo)
	return sc.topTwo(c)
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
	sc.scanText(f.Name)
	sc.scanText(f.Description)
	for _, kw := range f.Keywords {
		sc.scanText(kw)
	}
	sc.scanText(body)
	sc.addPaths(nil, f.Repo)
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

func (s *catScorer) scorePath(norm string) {
	if strings.Contains(norm, ".claude/settings") || strings.Contains(norm, "internal/hooks/scan") ||
		strings.Contains(norm, "internal/ops/configure") || strings.Contains(norm, "internal/ops/install") ||
		strings.Contains(norm, "internal/store/vault") {
		s.scores[0] += 2
	}
	if strings.Contains(norm, "internal/assets/layers.toml") || strings.Contains(norm, "internal/cli") ||
		strings.Contains(norm, "internal/verb") {
		s.scores[1] += 2
	}
	if strings.Contains(norm, "internal/gateway") || strings.Contains(norm, "internal/core/routing") ||
		strings.Contains(norm, "internal/proxy") {
		s.scores[2] += 2
	}
	if strings.Contains(norm, "internal/agents") || strings.Contains(norm, "internal/dispatch") ||
		strings.Contains(norm, "internal/core/subagents") || strings.Contains(norm, "agents/") {
		s.scores[3] += 2
	}
	if strings.Contains(norm, "internal/ops/worktree") || strings.Contains(norm, "skills/subagent-workflows/references/worktrees") {
		s.scores[4] += 2
	}
	if strings.Contains(norm, "_test.go") || strings.Contains(norm, "internal/ops/doctor") {
		s.scores[5] += 2
	}
	if strings.Contains(norm, "internal/dispatch/review") || strings.Contains(norm, "docs/reference/review.md") {
		s.scores[6] += 2
	}
	if strings.Contains(norm, "plans/") || strings.Contains(norm, "memory/") || strings.Contains(norm, "internal/bank") ||
		strings.Contains(norm, "internal/core/memo") || strings.Contains(norm, "internal/hooks/remember") {
		s.scores[7] += 2
	}
	if strings.Contains(norm, "rules/standing-requirements.md") {
		s.scores[8] += 2
	}
}

func (s *catScorer) tokenScore(tok string) uint64 {
	if v := s.coreTokenScore(tok); v != 0 {
		return v
	}
	return s.workflowTokenScore(tok)
}

func (*catScorer) coreTokenScore(tok string) uint64 {
	switch tok {
	case "permissions", "settings":
		return 3 << 0
	case "permission", "allow", "deny", "gate", "scan", "r40", "restriction", "vault", "install", "seed", "license", "tsnet", "lightbulb":
		return 1 << 0
	case "code", "design":
		return 2 << 4
	case "layer", "layers", "package", "architecture", "refactor", "style", "schema",
		"typed", "extend", "dedup", "simplify", "cli", "verb", "flag", "fallback", "dockerfile":
		return 1 << 4
	case "routing", "providers":
		return 3 << 8
	case "route", "overlay", "provider", "profile", "model", "models",
		"databricks", "gemini", "codex", "copilot", "opencode", "vendor", "jev", "opus", "sonnet", "benchmark":
		return 1 << 8
	case "agents":
		return 2 << 12
	case "dispatch":
		return 3 << 12
	case "subagent", "subagents", "fanout", "fan", "leaf", "leaves", "brief",
		"roster", "peer", "peers", "cooldown", "retry", "retries", "backoff", "takeover", "budget", "account", "accounts":
		return 1 << 12
	case "worktrees":
		return 3 << 16
	case "git":
		return 2 << 16
	case "worktree", "lane", "lanes", "stage", "staging", "land", "landing", "branch", "commit":
		return 1 << 16
	}
	return 0
}

func (*catScorer) workflowTokenScore(tok string) uint64 {
	switch tok {
	case "testing", "verification":
		return 3 << 20
	case "test", "tests", "verify", "race", "bench", "coverage", "doctor", "reproduce", "slow":
		return 1 << 20
	case "review":
		return 3 << 24
	case "release":
		return 2 << 24
	case "reviewer", "reviewers", "push", "unfixed", "collector", "golangci", "gopls", "audit", "ship":
		return 1 << 24
	case "plans", "memory":
		return 3 << 28
	case "plan", "draft", "drafts", "bank", "recall", "remember", "meditate", "reindex", "handoff", "backlog", "mdsmith", "archive":
		return 1 << 28
	case "owner", "workflow":
		return 2 << 32
	case "approval", "approve", "recommended", "autonomy", "freeze", "priority", "restate", "records", "tty", "studio":
		return 1 << 32
	case "project", "specific":
		return 2 << 36
	case "insilico", "abrsa", "portal", "cypress", "pytest", "jenkins", "jira":
		return 1 << 36
	}
	return 0
}
