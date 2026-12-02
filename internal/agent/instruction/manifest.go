package instruction

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/shell"
)

const (
	// ManifestRelPath is the single user-editable entry point controlling guidance indexing and migrations.
	ManifestRelPath = "rules/manifest.json"
	manifestVersion = 1
)

// Manifest configures guidance indexing, budgets, role boosts, overrides and declarative migrations.
type Manifest struct {
	Version    int                 `json:"version"`
	Enabled    *bool               `json:"enabled,omitempty"`
	Budgets    Budgets             `json:"budgets"`
	Sources    []SourceSpec        `json:"sources"`
	RoleTopics map[string][]string `json:"role_topics,omitempty"`
	Overrides  map[string]Override `json:"overrides,omitempty"`
	Triggers   []Trigger           `json:"triggers,omitempty"`
	Migrations []Migration         `json:"migrations,omitempty"`
}

// Trigger loads Sections ("file#heading" keys) when a shell command starts with one of Commands.
type Trigger struct {
	Commands []string `json:"commands"`
	Sections []string `json:"sections"`
}

// triggered is the section keys of every trigger a shell command line fires, in manifest order, each once.
func (m Manifest) triggered(command string) []string {
	if len(m.Triggers) == 0 {
		return nil
	}
	calls := commandCalls(command)
	var out []string
	for _, t := range m.Triggers {
		fires := slices.ContainsFunc(t.Commands, func(c string) bool {
			want := strings.Fields(c)
			return slices.ContainsFunc(calls, func(call []string) bool { // word by word: a quoted "commit --help" is one word
				return len(call) >= len(want) && slices.Equal(call[:len(want)], want)
			})
		})
		for _, key := range t.Sections {
			if fires && !slices.Contains(out, key) {
				out = append(out, key)
			}
		}
	}
	return out
}

// commandCalls is each command of a shell line as its words, quote-aware, without env assignments, rtk or -C <dir>.
func commandCalls(command string) [][]string {
	var out [][]string
	for _, seg := range shell.Segments(command) {
		f, _ := shell.Unwrap(shell.Tokens(seg), "")
		f = slices.Clone(shell.DropRtk(f))
		for i := 1; i+1 < len(f); i++ {
			if f[i] == "-C" { // git -C <dir> commit and make -C <dir> name the same command
				f = slices.Delete(f, i, i+2)
				i--
			}
		}
		if len(f) > 0 {
			out = append(out, f)
		}
	}
	return out
}

// Budgets caps how many dense guidance characters and sections are injected per surface.
type Budgets struct {
	MainChars   int `json:"main_chars"`
	BriefChars  int `json:"brief_chars"`
	PathChars   int `json:"path_chars"`
	MaxSections int `json:"max_sections"`
}

// Tier says how a section reaches context.
type Tier string

const (
	TierCore     Tier = "core"      // always loaded
	TierPath     Tier = "path"      // matched by edited-file globs and by prompt words
	TierPathOnly Tier = "path-only" // matched by edited-file globs only, never by prompt words
	TierRecall   Tier = "recall"    // matched by prompt words
)

// SourceSpec selects one group of markdown files and assigns default tier, scope and priority.
type SourceSpec struct {
	Glob     string   `json:"glob"`
	Tier     Tier     `json:"tier"`
	Scope    string   `json:"scope,omitempty"`
	Priority int      `json:"priority,omitempty"`
	Exclude  []string `json:"exclude,omitempty"`
	Native   bool     `json:"native,omitempty"` // Claude Code loads these files itself; the path hook skips them for Claude
	Domain   []string `json:"domain,omitempty"` // prompt terms that put a prompt in this source's domain (see offDomain)
}

// SectionOverride refines indexing metadata for one file, or for one of its ## sections.
type SectionOverride struct {
	Tier     Tier     `json:"tier,omitempty"`
	Scope    string   `json:"scope,omitempty"`
	Priority int      `json:"priority,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Paths    []string `json:"paths,omitempty"`
	Skip     bool     `json:"skip,omitempty"`
	Domain   []string `json:"domain,omitempty"` // file override: replaces the source's domain terms (see offDomain)
}

// Override refines one repo-relative markdown file; Sections, keyed by ## heading, scope single sections.
type Override struct {
	SectionOverride
	Sections map[string]SectionOverride `json:"sections,omitempty"`
}

// Migration declares a file move or path rewrite applied by `claude-code index --migrate`.
type Migration struct {
	From string `json:"from"`
	To   string `json:"to"`
	Note string `json:"note,omitempty"`
}

// MigrationAction describes one planned or executed file move or reference rewrite.
type MigrationAction struct {
	Kind   string `json:"kind"` // "move", "rewrite", or "conflict"
	File   string `json:"file"`
	From   string `json:"from"`
	To     string `json:"to"`
	Count  int    `json:"count,omitempty"`
	Note   string `json:"note,omitempty"`
	DryRun bool   `json:"dry_run,omitempty"`
}

// IsEnabled reports whether dense guidance indexing and hook injection are enabled.
func (m Manifest) IsEnabled() bool { return m.Enabled == nil || *m.Enabled }

// ManifestPath returns the absolute path to rules/manifest.json under root.
func ManifestPath(root string) string {
	return filepath.Join(root, filepath.FromSlash(ManifestRelPath))
}

// DefaultManifest returns built-in defaults used when rules/manifest.json is absent.
func DefaultManifest() Manifest {
	on := true
	return Manifest{
		Version: manifestVersion,
		Enabled: &on,
		Budgets: Budgets{MainChars: 3000, BriefChars: 4000, PathChars: 2500, MaxSections: 4},
		Sources: []SourceSpec{
			{Glob: "docs/reference/languages.md", Tier: TierPathOnly, Scope: "global", Priority: 90},
			{Glob: "rules/*.md", Tier: TierPath, Scope: "global", Priority: 80, Native: true},
			{Glob: "skills/*/SKILL.md", Tier: TierRecall, Scope: "global", Priority: 70, Exclude: []string{"skills/synced/**"}},
			{Glob: "skills/*/references/*.md", Tier: TierRecall, Scope: "global", Priority: 60,
				Exclude: []string{"skills/synced/**", "skills/golang/references/**"}},
		},
		Overrides: map[string]Override{
			"rules/principles.md":            {SectionOverride: SectionOverride{Tier: TierCore, Priority: 100}},
			"rules/quality.md":               {SectionOverride: SectionOverride{Tier: TierCore, Priority: 100}},
			"rules/rtk.md":                   {SectionOverride: SectionOverride{Tier: TierCore, Priority: 100}},
			"rules/standing-requirements.md": {SectionOverride: SectionOverride{Tier: TierCore, Priority: 100}},
		},
	}
}

// LoadManifest reads rules/manifest.json under root, falling back to defaults when missing.
func LoadManifest(root string) (Manifest, string, error) {
	raw, err := os.ReadFile(ManifestPath(root))
	if errors.Is(err, os.ErrNotExist) {
		m := DefaultManifest()
		b, _ := json.Marshal(m)
		return m, hashBytes(b), nil
	}
	if err != nil {
		return Manifest{}, "", fmt.Errorf("read %s: %w", ManifestRelPath, err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, "", fmt.Errorf("parse %s: %w", ManifestRelPath, err)
	}
	if err := normalizeManifest(&m); err != nil {
		return Manifest{}, "", fmt.Errorf("validate %s: %w", ManifestRelPath, err)
	}
	return m, hashBytes(raw), nil
}

func normalizeManifest(m *Manifest) error {
	if m.Version == 0 {
		m.Version = manifestVersion
	}
	if m.Version != manifestVersion {
		return fmt.Errorf("unsupported version %d (want %d)", m.Version, manifestVersion)
	}
	def := DefaultManifest()
	applyBudgetDefaults(&m.Budgets, def.Budgets)
	if len(m.Sources) == 0 {
		m.Sources = def.Sources
	}
	return validateManifestEntries(m)
}

func applyBudgetDefaults(b *Budgets, def Budgets) {
	if b.MainChars <= 0 {
		b.MainChars = def.MainChars
	}
	if b.BriefChars <= 0 {
		b.BriefChars = def.BriefChars
	}
	if b.PathChars <= 0 {
		b.PathChars = def.PathChars
	}
	if b.MaxSections <= 0 {
		b.MaxSections = def.MaxSections
	}
}

// Native reports whether rel belongs to a source Claude Code loads natively (rules/ with paths: frontmatter).
func (m Manifest) Native(rel string) bool {
	src, ok := m.source(rel)
	return ok && src.Native
}

// source is the first source whose glob picks rel, as resolveManifestFiles assigns it.
func (m Manifest) source(rel string) (SourceSpec, bool) {
	for _, s := range m.Sources {
		if paths.GlobMatch(paths.CleanGlob(s.Glob), rel) && !matchesAny(s.Exclude, rel) {
			return s, true
		}
	}
	return SourceSpec{}, false
}

// offDomain reports whether a prompt names none of rel's source domain terms (whole words, case-insensitive).
func (m Manifest) offDomain(rel, prompt string) bool {
	domain := m.Overrides[rel].Domain
	if src, ok := m.source(rel); ok && len(domain) == 0 {
		domain = src.Domain
	}
	if len(domain) == 0 {
		return false
	}
	words := " " + tokenizeWords(prompt) + " "
	return !slices.ContainsFunc(domain, func(term string) bool {
		t := tokenizeWords(term)
		return t != "" && strings.Contains(words, " "+t+" ")
	})
}

// tokenizeWords lowercases s and joins its letter/digit runs with single spaces; prompts and domain terms share it.
func tokenizeWords(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

// sectionGlobs unions the paths of rel's section overrides, sorted.
func (m Manifest) sectionGlobs(rel string) []string {
	var out []string
	for _, so := range m.Overrides[rel].Sections {
		if so.Skip {
			continue
		}
		out = append(out, so.Paths...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// roots are the dirs source globs start in ("." for a wildcard-led glob), minus roots a parent root covers.
func (m Manifest) roots() []string {
	var all []string
	for _, s := range m.Sources {
		dir := s.Glob
		if i := strings.IndexAny(dir, "*?[{"); i >= 0 {
			dir = dir[:i]
		}
		dir = strings.TrimSuffix(path.Dir(dir+"x"), "/")
		if !slices.Contains(all, dir) {
			all = append(all, dir)
		}
	}
	var out []string
	for _, d := range all {
		covered := false
		for _, o := range all {
			if o != d && (o == "." || strings.HasPrefix(d, o+"/")) {
				covered = true
				break
			}
		}
		if !covered {
			out = append(out, d)
		}
	}
	return out
}

var tiers = []Tier{TierCore, TierPath, TierPathOnly, TierRecall}

// validateOverrideTiers rejects a set but unknown tier on a file override or any of its sections.
func validateOverrideTiers(file string, ov Override) error {
	if ov.Tier != "" && !slices.Contains(tiers, ov.Tier) {
		return fmt.Errorf("overrides[%q]: invalid tier %q", file, ov.Tier)
	}
	for heading, so := range ov.Sections {
		if so.Tier != "" && !slices.Contains(tiers, so.Tier) {
			return fmt.Errorf("overrides[%q].sections[%q]: invalid tier %q", file, heading, so.Tier)
		}
	}
	return nil
}

func validateManifestEntries(m *Manifest) error {
	for i, s := range m.Sources {
		if strings.TrimSpace(s.Glob) == "" {
			return fmt.Errorf("sources[%d]: empty glob", i)
		}
		if !slices.Contains(tiers, s.Tier) {
			return fmt.Errorf("sources[%d]: invalid tier %q", i, s.Tier)
		}
	}
	for file, ov := range m.Overrides {
		if err := validateOverrideTiers(file, ov); err != nil {
			return err
		}
	}
	for i, t := range m.Triggers {
		if len(t.Commands) == 0 || slices.ContainsFunc(t.Commands, func(c string) bool { return strings.TrimSpace(c) == "" }) {
			return fmt.Errorf("triggers[%d]: needs non-empty commands", i)
		}
		if len(t.Sections) == 0 || slices.ContainsFunc(t.Sections, func(k string) bool { return !strings.Contains(k, ".md#") }) {
			return fmt.Errorf("triggers[%d]: sections must be file.md#heading keys", i)
		}
	}
	for i, mig := range m.Migrations {
		if strings.TrimSpace(mig.From) == "" || strings.TrimSpace(mig.To) == "" || mig.From == mig.To {
			return fmt.Errorf("migrations[%d]: invalid from/to (%q -> %q)", i, mig.From, mig.To)
		}
	}
	return nil
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Migrate applies (or previews when dryRun is true) declared manifest migrations across root.
func Migrate(root string, dryRun bool) ([]MigrationAction, error) {
	m, _, err := LoadManifest(root)
	if err != nil {
		return nil, err
	}
	if len(m.Migrations) == 0 {
		return nil, nil
	}
	var actions []MigrationAction
	for _, mig := range m.Migrations {
		status, moveAct, err := migrateFile(root, mig, dryRun)
		if err != nil {
			return actions, err
		}
		if moveAct != nil {
			actions = append(actions, *moveAct)
		}
		if status != "moved" && status != "already_done" {
			continue
		}
		rewrites, err := rewriteMigrationRefs(root, mig, dryRun)
		if err != nil {
			return actions, err
		}
		actions = append(actions, rewrites...)
	}
	return actions, nil
}

func migrateFile(root string, mig Migration, dryRun bool) (string, *MigrationAction, error) {
	src := filepath.Join(root, filepath.FromSlash(mig.From))
	dst := filepath.Join(root, filepath.FromSlash(mig.To))
	srcExists, dstExists := paths.IsFile(src), paths.FileExists(dst)
	if srcExists && dstExists {
		return "conflict", &MigrationAction{
			Kind: "conflict", File: mig.To, From: mig.From, To: mig.To,
			Note: "destination already exists; skipped move and rewrites", DryRun: dryRun,
		}, nil
	}
	if !srcExists {
		if dstExists {
			return "already_done", nil, nil
		}
		return "missing", nil, nil
	}
	act := &MigrationAction{Kind: "move", File: mig.To, From: mig.From, To: mig.To, Note: mig.Note, DryRun: dryRun}
	if dryRun {
		return "moved", act, nil
	}
	body, err := os.ReadFile(src)
	if err != nil {
		return "", nil, fmt.Errorf("migrate read %s: %w", mig.From, err)
	}
	if err := paths.AtomicWrite(dst, body, 0o644); err != nil {
		return "", nil, fmt.Errorf("migrate write %s: %w", mig.To, err)
	}
	if err := os.Remove(src); err != nil {
		return "", nil, fmt.Errorf("migrate remove %s: %w", mig.From, err)
	}
	return "moved", act, nil
}

func rewriteMigrationRefs(root string, mig Migration, dryRun bool) ([]MigrationAction, error) {
	targets, err := migrationRefTargets(root)
	if err != nil {
		return nil, err
	}
	var actions []MigrationAction
	for _, rel := range targets {
		if rel == ManifestRelPath {
			continue
		}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		raw, err := os.ReadFile(abs)
		if err != nil {
			return actions, err
		}
		updated, n := replaceMigrationRefs(string(raw), mig)
		if n == 0 {
			continue
		}
		actions = append(actions, MigrationAction{
			Kind: "rewrite", File: rel, From: mig.From, To: mig.To, Count: n, Note: mig.Note, DryRun: dryRun,
		})
		if !dryRun {
			if err := paths.AtomicWrite(abs, []byte(updated), 0o644); err != nil {
				return actions, err
			}
		}
	}
	return actions, nil
}

func replaceMigrationRefs(text string, mig Migration) (string, int) {
	if !strings.Contains(mig.To, mig.From) { // only a To holding From needs masking; masking a To inside From hides every From
		return strings.ReplaceAll(text, mig.From, mig.To), strings.Count(text, mig.From)
	}
	sentinel := "\x00"
	for r := rune(1); strings.Contains(text, sentinel) || strings.Contains(mig.From, sentinel) || strings.Contains(mig.To, sentinel); r++ {
		sentinel = string(r)
	}
	protected := strings.ReplaceAll(text, mig.To, sentinel)
	n := strings.Count(protected, mig.From)
	updated := strings.ReplaceAll(protected, mig.From, mig.To)
	return strings.ReplaceAll(updated, sentinel, mig.To), n
}

func migrationRefTargets(root string) ([]string, error) {
	var out []string
	if paths.IsFile(filepath.Join(root, "CLAUDE.md")) {
		out = append(out, "CLAUDE.md")
	}
	for _, dir := range []string{"rules", "skills", "agents", "commands", "internal/assets"} {
		more, err := walkMigrationDir(root, dir)
		if err != nil {
			return nil, err
		}
		out = append(out, more...)
	}
	slices.Sort(out)
	return out, nil
}

func walkMigrationDir(root, dir string) ([]string, error) {
	base := filepath.Join(root, filepath.FromSlash(dir))
	if !paths.IsDir(base) {
		return nil, nil
	}
	var out []string
	err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel == "skills/synced" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() && isMigrationTextExt(filepath.Ext(p)) {
			out = append(out, rel)
		}
		return nil
	})
	return out, err
}

func isMigrationTextExt(ext string) bool {
	return ext == ".md" || ext == ".tmpl" || ext == ".json" || ext == ".txt"
}
