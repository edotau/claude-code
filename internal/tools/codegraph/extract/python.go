package extract

import (
	"context"
	"path"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

type PythonExtractor struct {
	decl *regexp.Regexp
	from *regexp.Regexp
}

func NewPythonExtractor() *PythonExtractor {
	return &PythonExtractor{
		decl: regexp.MustCompile(`^(?:async\s+)?(def|class)\s+([A-Za-z_]\w*)`),
		from: regexp.MustCompile(`^from\s+([.\w]+)\s+import\s+(.+)$`),
	}
}

func (*PythonExtractor) Lang() graph.Lang         { return graph.LangPython }
func (*PythonExtractor) Supports(rel string) bool { return strings.HasSuffix(rel, ".py") }

func (e *PythonExtractor) Extract(ctx context.Context, root, rel, module string, src []byte) (FileFacts, error) {
	f := newFacts(rel, src, graph.LangPython, module)
	base := path.Base(rel)
	f.File.IsTest = strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")
	f.Edges = append(f.Edges, factEdge(&f, f.Pkg.ID, f.File.ID, graph.EdgeDeclares, 1))
	active, triple := -1, ""
	for i, line := range strings.Split(string(src), "\n") {
		if err := ctx.Err(); err != nil {
			return f, err
		}
		text, skip := pythonLine(line, &triple)
		if skip || text == "" {
			continue
		}
		if line[0] != ' ' && line[0] != '\t' {
			active = e.declaration(&f, line, i+1)
		}
		if active >= 0 {
			f.Symbols[active].EndLine = i + 1
		}
		e.importLine(&f, root, text, i+1)
	}
	f.ExtPackages = sortedNodes(f.ExtPackages)
	f.Edges = coalescedEdges(f.Edges)
	return f, nil
}

func (e *PythonExtractor) declaration(f *FileFacts, text string, line int) int {
	match := e.decl.FindStringSubmatch(text)
	if match == nil {
		return -1
	}
	kind := graph.SymFunc
	if match[1] == "class" {
		kind = graph.SymType
	}
	addSymbol(f, match[2], "", kind, line, line)
	index := len(f.Symbols) - 1
	f.Symbols[index].Exported = !strings.HasPrefix(match[2], "_")
	return index
}

func pythonLine(line string, triple *string) (string, bool) {
	if *triple != "" {
		if strings.Contains(line, *triple) {
			*triple = ""
		}
		return "", true
	}
	text := strings.TrimSpace(line)
	if strings.HasPrefix(text, "#") {
		return "", true
	}
	for _, marker := range []string{`"""`, "'''"} {
		if strings.Count(text, marker)%2 == 1 {
			*triple = marker
			return "", true
		}
	}
	return text, false
}

func (e *PythonExtractor) importLine(f *FileFacts, root, text string, line int) {
	if match := e.from.FindStringSubmatch(text); match != nil {
		imp := match[1]
		if strings.Trim(imp, ".") == "" {
			for _, name := range pythonImportNames(match[2]) {
				addPythonImport(f, root, imp+name, line)
			}
			return
		}
		addPythonImport(f, root, imp, line)
		return
	}
	if value, ok := strings.CutPrefix(text, "import "); ok {
		for _, name := range pythonImportNames(value) {
			addPythonImport(f, root, name, line)
		}
	}
}

func pythonImportNames(text string) []string {
	text, _, _ = strings.Cut(text, "#")
	var names []string
	for item := range strings.SplitSeq(strings.Trim(text, "() "), ",") {
		fields := strings.Fields(item)
		if len(fields) > 0 && fields[0] != "*" {
			names = append(names, fields[0])
		}
	}
	return names
}

func addPythonImport(f *FileFacts, root, imp string, line int) {
	to := graph.NodeID("ext:" + imp)
	name := strings.TrimLeft(imp, ".")
	rel := strings.ReplaceAll(name, ".", "/")
	relative := len(imp) - len(name)
	if relative > 0 {
		dir := path.Join(path.Dir(f.File.Path), strings.Repeat("../", relative-1))
		rel = cleanRelative(path.Join(dir, rel))
		if rel == "" {
			return
		}
	}
	switch {
	case root != "" && pathExists(root, rel+".py"):
		to = graph.NodeID("file:" + rel + ".py")
	case relative > 0 || (root != "" && pathExists(root, rel)):
		if rel == "" {
			return
		}
		to = graph.NodeID("pkg:" + rel)
	default:
		f.ExtPackages = append(f.ExtPackages, externalPackage(imp, graph.LangPython, graph.OriginExternal))
	}
	f.Edges = append(f.Edges, factEdge(f, f.File.ID, to, graph.EdgeImports, line))
}
