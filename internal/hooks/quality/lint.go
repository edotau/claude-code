package quality

import (
	"cmp"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/analyze"
	"github.com/edotau/claude-code/internal/tools/codegraph/layers"
)

const (
	maxLines       = 10
	maxLayerNotes  = 6
	maxBrokenLinks = 5
)

var (
	inlineCodeSpan = regexp.MustCompile("`[^`\n]+`")
	mdLinkPattern  = regexp.MustCompile(`!?\[[^\]]*\]\(([^)\n]+)\)`)
)

// formatFindings converts shared analyzer findings into at most maxLines hook notes.
func (h *handler) formatFindings(session string, findings []analyze.Finding) []string {
	var lines []string
	for _, f := range findings {
		if f.Rule == "mdsmith-unavailable" {
			lines = append(lines, noteLines(h.missing(session, "mdsmith"))...)
			continue
		}
		lines = append(lines, analyze.FormatFindingLine(f))
		if len(lines) >= maxLines {
			break
		}
	}
	return lines
}

func noteLines(note string) []string {
	if note == "" {
		return nil
	}
	return []string{note}
}

// extraEditNotes runs fast, report-only PostToolUse checks for generated files, Go layers/names, and Markdown links.
func (h *handler) extraEditNotes(file string) []string {
	rel := repoRel(h.root, file)
	var notes []string
	if gen := generatedFileNote(file, rel); gen != "" {
		notes = append(notes, gen)
	}
	if rel == "" {
		return notes
	}
	if strings.HasSuffix(rel, ".go") {
		notes = append(notes, goFileNameNotes(file, rel)...)
		if h.hasRules {
			notes = append(notes, goLayerNotes(h.rules, file, rel)...)
		}
	}
	if strings.HasSuffix(rel, ".md") && !inMemoryBank(file) {
		if mNote := ruleManifestNote(h.root, rel); mNote != "" {
			notes = append(notes, mNote)
		}
		notes = append(notes, brokenMarkdownLinkNotes(file, rel)...)
	}
	return notes
}

func repoRel(root, file string) string {
	if root == "" || file == "" {
		return ""
	}
	rel, err := filepath.Rel(root, file)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return ""
	}
	return filepath.ToSlash(rel)
}

func inMemoryBank(file string) bool {
	memDir := filepath.Join(paths.ConfigDir(), "memory")
	ok, err := fsx.Within(memDir, file)
	return err == nil && ok
}

func generatedFileNote(file, rel string) string {
	switch rel {
	case "docs/templates/handback.md", "docs/templates/handoff.md", "docs/templates/note.md",
		"docs/templates/brief.md", "docs/templates/report.md", "docs/templates/README.md":
		return "Generated file advisory: " + rel + " is generated from internal/ops/templates; edit the Go source and run 'claude-code index templates --write' (or 'make generate')."
	case "docs/reference/scan.md":
		return "Generated file advisory: docs/reference/scan.md is generated from internal/assets/settings/deny.json and settings.json; run 'claude-code index scan --write'."
	case "docs/reference/layers.md":
		return "Generated file advisory: docs/reference/layers.md is generated from internal/assets/layers.toml; run 'make docs WHAT=structure FIX=1' (or 'claude-code graph readme --write')."
	case "internal/tools/shellwrap/table_gen.go":
		return "Generated file advisory: internal/tools/shellwrap/table_gen.go is generated from internal/tools/shellwrap/ruledata/*.yaml; run 'go generate ./internal/tools/shellwrap/...'."
	case "memory/MEMORY.md":
		return "Generated file advisory: MEMORY.md is generated from memory/ notes; run 'claude-code memory index --write'."
	}
	memIndex := filepath.Join(paths.ConfigDir(), "memory", "MEMORY.md")
	if filepath.Clean(file) == filepath.Clean(memIndex) {
		return "Generated file advisory: MEMORY.md is generated from memory/ notes; run 'claude-code memory index --write'."
	}
	return ""
}

func goFileNameNotes(file, rel string) []string {
	base := path.Base(rel)
	pkgDir := path.Dir(rel)
	pkgBase := path.Base(pkgDir)
	if strings.HasSuffix(base, "_test.go") {
		stem := strings.TrimSuffix(base, "_regression_test.go")
		stem = strings.TrimSuffix(stem, "_benchmark_test.go")
		stem = strings.TrimSuffix(stem, "_test.go")
		srcName := stem + ".go"
		if _, err := os.Stat(filepath.Join(filepath.Dir(file), srcName)); os.IsNotExist(err) {
			return []string{fmt.Sprintf("%s:1 [test-name] (LOW): test file has no matching %s in %s (docs/reference/testing.md)", rel, srcName, pkgDir)}
		}
		return nil
	}
	stem := strings.TrimSuffix(base, ".go")
	var notes []string
	if pkgBase != "" && pkgBase != "." && strings.HasPrefix(stem, pkgBase+"_") {
		notes = append(notes, fmt.Sprintf("%s:1 [file-name] (MEDIUM): file name repeats package prefix %q (standing-requirements.md 10)", rel, pkgBase+"_"))
	}
	if n := strings.Count(stem, "_"); n >= 2 {
		notes = append(notes, fmt.Sprintf("%s:1 [file-name] (MEDIUM): file name has %d underscores; use one word or a_b.go (standing-requirements.md 10)", rel, n))
	}
	return notes
}

func goLayerNotes(rules graph.Rules, file, rel string) []string {
	if layers.IsIgnored(rules, rel) {
		return nil
	}
	fset := token.NewFileSet()
	af, err := parser.ParseFile(fset, file, nil, parser.ImportsOnly)
	if err != nil {
		return nil
	}
	in := buildSingleFileCheckInput(rules, rel, fset, af)
	rep := layers.Check(rules, in)
	var notes []string
	for _, v := range rep.Violations {
		if v.Kind == graph.ViolStaleWaiver {
			continue
		}
		notes = append(notes, fmt.Sprintf("%s:%d [layer:%s] (HIGH): %s (%s) -> %s (%s): %s",
			cmp.Or(v.File, rel), max(v.Line, 1), v.Kind, v.From, v.FromLayer, v.To, v.ToLayer, v.Reason))
		if len(notes) >= maxLayerNotes {
			break
		}
	}
	return notes
}

func buildSingleFileCheckInput(rules graph.Rules, rel string, fset *token.FileSet, af *ast.File) layers.CheckInput {
	fromPkg := path.Dir(rel)
	fromID := graph.NodeID("pkg:" + fromPkg)
	isTest := strings.HasSuffix(rel, "_test.go")
	pkgs := []graph.Node{{ID: fromID, Kind: graph.NodePackage, Name: af.Name.Name, File: rel, Pkg: fromID}}
	seenPkg := map[graph.NodeID]bool{fromID: true}
	var imports []graph.Edge
	var blanks []layers.BlankImport
	modPrefix := strings.TrimSuffix(rules.Module, "/") + "/"
	for _, spec := range af.Imports {
		impPath, err := strconv.Unquote(spec.Path.Value)
		if err != nil || impPath == "" {
			continue
		}
		line := fset.Position(spec.Pos()).Line
		toID := graph.NodeID("ext:" + impPath)
		if rules.Module != "" && strings.HasPrefix(impPath, modPrefix) {
			toID = graph.NodeID("pkg:" + strings.TrimPrefix(impPath, modPrefix))
			if !seenPkg[toID] {
				seenPkg[toID] = true
				pkgs = append(pkgs, graph.Node{ID: toID, Kind: graph.NodePackage, Name: path.Base(impPath), Pkg: toID})
			}
		}
		imports = append(imports, graph.Edge{From: fromID, To: toID, Kind: graph.EdgeImports, File: rel, Line: line, IsTest: isTest})
		if spec.Name != nil && spec.Name.Name == "_" {
			blanks = append(blanks, layers.BlankImport{FromPkg: fromPkg, ToPkg: impPath, File: rel, Line: line, IsTest: isTest})
		}
	}
	return layers.CheckInput{
		Module: rules.Module, Packages: pkgs, Imports: imports, BlankImports: blanks,
		IncludeTests: rules.Tests == graph.TestsSame,
	}
}

func ruleManifestNote(root, rel string) string {
	if path.Dir(rel) != "rules" {
		return ""
	}
	raw, err := os.ReadFile(filepath.Join(root, "rules", "manifest.json"))
	if err != nil {
		return ""
	}
	var doc struct {
		Overrides map[string]json.RawMessage `json:"overrides"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	if _, ok := doc.Overrides[rel]; ok {
		return ""
	}
	return fmt.Sprintf("%s:1 [rule-manifest] (MEDIUM): %s is missing from rules/manifest.json overrides; add an entry and run 'claude-code index build'", rel, rel)
}

func brokenMarkdownLinkNotes(file, rel string) []string {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	dir := filepath.Dir(file)
	var notes []string
	fence := ""
	lineNo := 0
	for line := range strings.SplitSeq(string(raw), "\n") {
		lineNo++
		if toggled, ok := updateFence(fence, line); ok {
			fence = toggled
			continue
		}
		if fence != "" {
			continue
		}
		cleaned := inlineCodeSpan.ReplaceAllString(line, "")
		for _, m := range mdLinkPattern.FindAllStringSubmatch(cleaned, -1) {
			if len(m) < 2 {
				continue
			}
			target, ok := relativeLinkTarget(m[1])
			if !ok {
				continue
			}
			if _, serr := os.Stat(filepath.Join(dir, filepath.FromSlash(target))); os.IsNotExist(serr) {
				notes = append(notes, fmt.Sprintf("%s:%d [md-link] (LOW): relative link %q does not exist", rel, lineNo, m[1]))
				if len(notes) >= maxBrokenLinks {
					return notes
				}
			}
		}
	}
	return notes
}

func updateFence(cur, line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	for _, mark := range []string{"```", "~~~"} {
		if strings.HasPrefix(trimmed, mark) {
			if cur == "" {
				return mark, true
			}
			if cur == mark {
				return "", true
			}
		}
	}
	return cur, false
}

func relativeLinkTarget(raw string) (string, bool) {
	target := strings.TrimSpace(raw)
	if target == "" {
		return "", false
	}
	if strings.HasPrefix(target, "<") && strings.HasSuffix(target, ">") {
		target = strings.TrimSpace(target[1 : len(target)-1])
	}
	if cut, _, ok := strings.Cut(target, " "); ok {
		target = cut
	}
	if strings.HasPrefix(target, "#") || strings.Contains(target, "://") ||
		strings.HasPrefix(target, "mailto:") || strings.HasPrefix(target, "tel:") {
		return "", false
	}
	target, _, _ = strings.Cut(target, "#")
	target, _, _ = strings.Cut(target, "?")
	if target == "" || strings.HasPrefix(target, "/") || strings.ContainsAny(target, "<>{}*$") {
		return "", false
	}
	return target, true
}
