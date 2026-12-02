package instruction

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/agent/wire"
	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/dev/mdlint"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/textutil"
	"github.com/edotau/claude-code/internal/routing/agentconfig/project"
)

// Kind says which section of the index a row belongs to.
type Kind string

const (
	KindAlways Kind = "always"
	KindRule   Kind = "rule"
	KindRef    Kind = "ref"
	KindSkill  Kind = "skill"
	KindVerb   Kind = "verb"
)

type Row struct {
	Kind  Kind     `json:"kind"`
	Need  string   `json:"need"`
	File  string   `json:"file"`
	Globs []string `json:"globs,omitempty"`
	Scope string   `json:"scope,omitempty"`
}

// VerbRows lists the command-table rows with files under root; internal/cli sets it so every caller shares one list.
var VerbRows func(root string) []Row

func Build(root string) ([]Row, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	rows, err := ruleRows(root)
	if err != nil {
		return nil, err
	}
	m, _, err := LoadManifest(root)
	if err != nil {
		return nil, err
	}
	refs, err := refRows(root, m)
	if err != nil {
		return nil, err
	}
	skills, err := skillRows(root)
	if err != nil {
		return nil, err
	}
	core, err := project.PortableCore(root)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, p := range core {
		rows = append(rows, Row{Kind: KindAlways, Need: "general guidance", File: p})
	}
	rows = append(rows, refs...)
	rows = append(rows, skills...)
	if VerbRows != nil {
		rows = append(rows, VerbRows(root)...)
	}
	return rows, nil
}

// BlockHeader opens the appended instruction-index section on dispatched briefs.
const BlockHeader = "\n\nInstruction index:\n"

// HandbackSchemaFile is the generated wire.HandbackSchema(true) the prompts embed; a change needs a rebuild.
const HandbackSchemaFile = "internal/assets/brief/handback.schema.json"

// Stale renders docs/INDEX.md and, in the checkout, the handback schema and prompts; it returns the files that differ.
func Stale(root string) ([]assets.SkillFile, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	rows, err := Build(root)
	if err != nil {
		return nil, err
	}
	stale := differing(root, assets.SkillFile{Path: "docs/INDEX.md", Body: Markdown(root, trackedOnly(root, rows))})
	if !paths.FileExists(filepath.Join(root, "internal", "assets", "agent", "relays.json")) { // fixture roots skip
		return stale, nil
	}
	var schema bytes.Buffer
	if err := json.Indent(&schema, []byte(wire.HandbackSchema(true)), "", "  "); err != nil {
		return nil, err
	}
	want := assets.SkillFile{Path: HandbackSchemaFile, Body: schema.String() + "\n"}
	if schemaStale := differing(root, want); schemaStale != nil {
		return append(stale, schemaStale...), nil // the prompts render from it after a rebuild
	}
	if string(assets.HandbackSchemaSnapshot()) != want.Body {
		return nil, fmt.Errorf("this binary embeds a different %s: rebuild claude-code, then rerun", HandbackSchemaFile)
	}
	prompts, err := assets.RenderPrompts()
	if err != nil {
		return nil, err
	}
	for _, p := range prompts {
		stale = append(stale, differing(root, assets.SkillFile{Path: p.Path, Body: wrapProse(p.Body)})...)
	}
	return stale, nil
}

// differing is f when the file on disk under root is missing or holds other bytes, else nothing.
func differing(root string, f assets.SkillFile) []assets.SkillFile {
	if have, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.Path))); err == nil && string(have) == f.Body {
		return nil
	}
	return []assets.SkillFile{f}
}

// wrapProse wraps prose lines over mdlint.Width; frontmatter, fenced code and table rows stay as rendered.
func wrapProse(body string) string {
	var out []string
	front, fence := strings.HasPrefix(body, "---\n"), false
	for i, l := range strings.Split(body, "\n") {
		switch {
		case front:
			front = i == 0 || l != "---"
			out = append(out, l)
		case strings.HasPrefix(strings.TrimSpace(l), "```"):
			fence = !fence
			out = append(out, l)
		case fence || strings.HasPrefix(l, "|"):
			out = append(out, l)
		default:
			out = append(out, mdlint.WrapItem(l)...)
		}
	}
	return strings.Join(out, "\n")
}

// trackedOnly drops rule, reference and skill rows git does not track: the generated index is a tracked file.
func trackedOnly(root string, rows []Row) []Row {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := proc.RunGit(ctx, root, "ls-files", "-z", "--", "rules", "skills", "docs/reference") // GIT_* scrubbed
	if err != nil {
		return rows // not a checkout: every row stays
	}
	tracked := map[string]bool{}
	for f := range strings.SplitSeq(out, "\x00") {
		tracked[filepath.Join(root, filepath.FromSlash(f))] = true
	}
	return slices.DeleteFunc(slices.Clone(rows), func(r Row) bool {
		return (r.Kind == KindSkill || r.Kind == KindRule || r.Kind == KindRef) && !tracked[r.File]
	})
}

func ruleRows(root string) ([]Row, error) {
	var rows []Row
	err := filepath.WalkDir(filepath.Join(root, "rules"), func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !d.Type().IsRegular() || filepath.Ext(p) != ".md" {
			return nil
		}
		fm, err := readFrontmatter(p)
		if err != nil {
			return err
		}
		globs, _ := fm["paths"].([]string)
		if len(globs) == 0 {
			return nil
		}
		rows = append(rows, Row{Kind: KindRule, Need: cleanText(fm["when"]), File: p, Globs: globs, Scope: ruleScope(root, p, fm)})
		return nil
	})
	if os.IsNotExist(err) {
		err = nil
	}
	return rows, err
}

func ruleScope(root, p string, fm map[string]any) string {
	if s := cleanText(fm["scope"]); s != "" {
		return s
	}
	if rel, err := filepath.Rel(root, p); err == nil && strings.HasPrefix(filepath.ToSlash(rel), "rules/harness/") {
		return "harness"
	}
	return ""
}

// refGlobs is a reference's frontmatter paths, else the union of its manifest section globs.
func refGlobs(root, p string, fm map[string]any, m Manifest) []string {
	if globs := parseGlobList(fm["paths"]); len(globs) > 0 {
		return globs
	}
	rel, err := filepath.Rel(root, p)
	if err != nil {
		return nil
	}
	return m.sectionGlobs(filepath.ToSlash(rel))
}

func refRows(root string, m Manifest) ([]Row, error) {
	var rows []Row
	err := filepath.WalkDir(filepath.Join(root, "docs", "reference"), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() || filepath.Ext(p) != ".md" {
			return err
		}
		fm, err := readFrontmatter(p)
		if err != nil {
			return err
		}
		globs := refGlobs(root, p, fm, m)
		need := cleanText(fm["when"])
		if len(globs) == 0 && need == "" {
			return nil
		}
		rows = append(rows, Row{Kind: KindRef, Need: need, File: p, Globs: globs, Scope: cmp.Or(cleanText(fm["scope"]), "harness")})
		return nil
	})
	if os.IsNotExist(err) {
		err = nil
	}
	return rows, err
}

func skillRows(root string) ([]Row, error) {
	var rows []Row
	skills, err := os.ReadDir(filepath.Join(root, "skills"))
	if os.IsNotExist(err) {
		return rows, nil
	}
	if err != nil {
		return nil, err
	}
	for _, d := range skills {
		if !d.IsDir() || d.Name() == "synced" {
			continue
		}
		p := filepath.Join(root, "skills", d.Name(), "SKILL.md")
		fm, err := readFrontmatter(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if desc := cleanText(fm["description"]); desc != "" {
			rows = append(rows, Row{Kind: KindSkill, Need: desc, File: p, Globs: skillGlobs(fm), Scope: skillScope(fm)})
		}
	}
	return rows, nil
}

func skillScope(fm map[string]any) string {
	if meta, ok := fm["metadata"].(map[string]any); ok {
		return cleanText(meta["scope"])
	}
	return ""
}

func skillGlobs(fm map[string]any) []string {
	if meta, ok := fm["metadata"].(map[string]any); ok {
		if globs := parseGlobList(meta["paths"]); len(globs) > 0 {
			return globs
		}
	}
	return parseGlobList(fm["paths"])
}

func parseGlobList(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case string:
		var out []string
		for part := range strings.SplitSeq(x, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	return nil
}

func cleanText(v any) string {
	s, _ := v.(string)
	return strings.Join(strings.Fields(s), " ")
}

func readFrontmatter(p string) (map[string]any, error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	fm, _ := textutil.ParseFrontmatter(string(b))
	return fm, nil
}

func Matching(rows []Row, owned []string, workdir string) []Row {
	var rules, refs, skills []Row
	seen := map[string]bool{}
	for _, row := range rows {
		if seen[row.File] {
			continue
		}
		g := matchedGlob(row.Globs, owned, workdir)
		if g == "" {
			continue
		}
		row.Need = matchNeed(row.Need, g)
		seen[row.File] = true
		switch row.Kind {
		case KindSkill:
			skills = append(skills, row)
		case KindRef:
			refs = append(refs, row)
		default:
			rules = append(rules, row)
		}
	}
	out := append(rules[:min(len(rules), 12)], refs[:min(len(refs), 4)]...)
	return append(out, skills[:min(len(skills), 4)]...)
}

func matchNeed(need, glob string) string {
	if need == "" {
		return glob
	}
	if strings.Contains(need, glob) {
		return need
	}
	return glob + " (" + need + ")"
}

func matchedGlob(globs, owned []string, dir string) string {
	for _, p := range owned {
		if filepath.IsAbs(p) && dir != "" {
			if rel, err := filepath.Rel(dir, p); err == nil {
				p = rel
			}
		}
		p = filepath.ToSlash(filepath.Clean(p))
		for _, g := range globs {
			if paths.GlobMatch(paths.CleanGlob(g), p) {
				return g
			}
		}
	}
	return ""
}

func Line(row Row) string {
	const prefix = "If you need "
	const lineWidth = 118
	need := cmp.Or(row.Need, strings.Join(row.Globs, ", "))
	if row.File == "" {
		return prefix + textutil.TruncateCells(need, lineWidth-len(prefix), "…")
	}
	suffix, fallback := ", read "+row.File, "Read "+row.File
	if row.Kind == KindSkill {
		name := filepath.Base(filepath.Dir(row.File))
		suffix = ", use skill " + name + " (" + row.File + ")"
		fallback = "Use skill " + name + " (" + row.File + ")"
	}
	room := lineWidth - len(prefix) - len(suffix)
	if room < 1 {
		return fallback
	}
	return prefix + textutil.TruncateCells(need, room, "…") + suffix
}

func Owned(prompt string) []string {
	for line := range strings.SplitSeq(prompt, "\n") {
		value, ok := strings.CutPrefix(line, "Owns:")
		if !ok {
			value, ok = strings.CutPrefix(line, "Owned:")
		}
		if !ok {
			continue
		}
		value = strings.TrimSpace(value)
		if strings.HasPrefix(value, "[") {
			var owned []string
			if json.Unmarshal([]byte(value), &owned) == nil {
				return owned
			}
			return nil
		}
		return strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' })
	}
	return nil
}

func isHarnessDir(root, workdir string) bool {
	absWork, err := filepath.Abs(workdir)
	if workdir == "" || err != nil {
		return false
	}
	if absRoot, err := filepath.Abs(root); err == nil && absWork == absRoot {
		return true
	}
	_, ok := HarnessRoot(absWork)
	return ok
}

// HarnessRoot walks up from dir to the nearest checkout holding the harness relays.json, stopping at a .git entry.
func HarnessRoot(dir string) (string, bool) {
	if dir == "" {
		return "", false
	}
	for cur := dir; ; {
		if paths.FileExists(filepath.Join(cur, "internal", "assets", "agent", "relays.json")) {
			return cur, true
		}
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return "", false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false
		}
		cur = parent
	}
}

func filterHarnessRows(root, workdir string, rows []Row) []Row {
	if isHarnessDir(root, workdir) {
		return rows
	}
	return slices.DeleteFunc(slices.Clone(rows), func(r Row) bool {
		return r.Scope == "harness"
	})
}

func Block(root, workdir, prompt string) (string, error) {
	owned := Owned(prompt)
	if len(owned) == 0 {
		return "", nil
	}
	if workdir == "" {
		var err error
		workdir, err = os.Getwd()
		if err != nil {
			return "", err
		}
	}
	owned, err := expandOwned(owned, workdir)
	if err != nil {
		return "", err
	}
	rows, err := Build(root)
	if err != nil {
		return "", err
	}
	rows = filterHarnessRows(root, workdir, rows)
	var lines []string
	for _, row := range Matching(rows, owned, workdir) {
		if line := Line(row); line != "" {
			lines = append(lines, "- "+line)
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	block := BlockHeader + strings.Join(lines, "\n") + "\n"
	if strings.Contains(prompt, block) {
		return "", nil
	}
	return block, nil
}

func expandOwned(owned []string, workdir string) ([]string, error) {
	out := slices.Clone(owned)
	for _, p := range owned {
		if !filepath.IsAbs(p) {
			p = filepath.Join(workdir, p)
		}
		info, err := os.Stat(p)
		if os.IsNotExist(err) || err == nil && !info.IsDir() {
			continue
		}
		if err != nil {
			return nil, err
		}
		err = filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type().IsRegular() {
				out = append(out, path)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Markdown renders rows as the generated docs index with repo-relative links, so the tracked file names no home.
func Markdown(root string, rows []Row) string {
	var always, rules, refs, skills, verbs []string
	for _, r := range rows {
		link := mdLink(root, r.File)
		switch r.Kind {
		case KindRule:
			rules = append(rules, fmt.Sprintf("| %s | %s | %s |", cell(cmp.Or(r.Need, strings.Join(r.Globs, ", "))), codeList(r.Globs), link))
		case KindRef:
			refs = append(refs, fmt.Sprintf("| %s | %s | %s |", cell(cmp.Or(r.Need, strings.Join(r.Globs, ", "))), codeList(r.Globs), link))
		case KindAlways:
			always = append(always, "- "+link)
		case KindSkill:
			skills = append(skills, fmt.Sprintf("| %s | %s | %s |", link, codeList(r.Globs), cell(r.Need)))
		case KindVerb:
			name, help, _ := strings.Cut(r.Need, ": ")
			verbs = append(verbs, fmt.Sprintf("| `claude-code %s` | %s | %s |", name, cell(help), link))
		}
	}
	refBlock := ""
	if len(refs) > 0 {
		refBlock = "\n\n## Reference docs\n\n| When | Paths | Read |\n| --- | --- | --- |\n" + strings.Join(refs, "\n")
	}
	return "# Index\n\nGenerated by `claude-code index --write`; edit the sources, never this file.\n\n" +
		"## Always loaded\n\n" + strings.Join(always, "\n") +
		"\n\n## Rules by code area\n\n| When | Paths | Read |\n| --- | --- | --- |\n" + strings.Join(rules, "\n") +
		refBlock +
		"\n\n## Skills\n\n| Skill | Paths | Use for |\n| --- | --- | --- |\n" + strings.Join(skills, "\n") +
		"\n\n## Verbs\n\n| Verb | Does | Entry point |\n| --- | --- | --- |\n" + strings.Join(verbs, "\n") + "\n"
}

func mdLink(root, file string) string {
	if file == "" {
		return ""
	}
	rel := filepath.ToSlash(file)
	if r, err := filepath.Rel(root, file); err == nil {
		rel = filepath.ToSlash(r)
	}
	return fmt.Sprintf("[%s](../%s)", rel, rel)
}

func codeList(items []string) string {
	if len(items) == 0 {
		return "—"
	}
	return "`" + strings.Join(items, "`, `") + "`"
}

// cell keeps free text from breaking a Markdown table row.
func cell(s string) string {
	return strings.ReplaceAll(strings.Join(strings.Fields(s), " "), "|", `\|`)
}
