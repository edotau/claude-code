package extract

import (
	"context"
	"path"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

type PythonExtractor struct {
	decl       *regexp.Regexp
	methodDecl *regexp.Regexp
	from       *regexp.Regexp
}

func NewPythonExtractor() *PythonExtractor {
	return &PythonExtractor{
		decl:       regexp.MustCompile(`^(?:async\s+)?(def|class)\s+([A-Za-z_]\w*)`),
		methodDecl: regexp.MustCompile(`^(?:async\s+)?def\s+([A-Za-z_]\w*)`),
		from:       regexp.MustCompile(`^from\s+([.\w]+)\s+import\s+(.+)$`),
	}
}

func (*PythonExtractor) Lang() graph.Lang         { return graph.LangPython }
func (*PythonExtractor) Supports(rel string) bool { return strings.HasSuffix(rel, ".py") }

type pyState struct {
	topIdx       int
	className    string
	methodIndent int
	methodIdx    int
	decoLine     int
	decoIndent   int
	triple       string
}

func (e *PythonExtractor) Extract(ctx context.Context, root, rel, module string, src []byte) (FileFacts, error) {
	f := newFacts(rel, src, graph.LangPython, module)
	base := path.Base(rel)
	f.File.IsTest = strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")
	f.Edges = append(f.Edges, factEdge(&f, f.Pkg.ID, f.File.ID, graph.EdgeDeclares, 1))
	st := pyState{topIdx: -1, methodIdx: -1, decoIndent: -1}
	for i, line := range strings.Split(string(src), "\n") {
		if err := ctx.Err(); err != nil {
			return f, err
		}
		st.stepLine(e, &f, root, line, i+1)
	}
	f.ExtPackages = sortedNodes(f.ExtPackages)
	f.Edges = coalescedEdges(f.Edges)
	return f, nil
}

func (st *pyState) stepLine(e *PythonExtractor, f *FileFacts, root, line string, lineNo int) {
	indent := indentCols(line)
	text, skip := pythonLine(line, &st.triple)
	if skip {
		if indent > 0 && strings.TrimSpace(line) != "" {
			st.extendActive(f, lineNo)
		}
		return
	}
	if text == "" {
		return
	}
	if strings.HasPrefix(text, "@") {
		st.noteDecorator(indent, lineNo)
		return
	}
	if indent == 0 {
		st.stepTop(e, f, text, lineNo)
	} else if st.topIdx >= 0 {
		st.stepBody(e, f, text, indent, lineNo)
	}
	st.decoLine, st.decoIndent = 0, -1
	e.importLine(f, root, text, lineNo)
}

func (st *pyState) noteDecorator(indent, lineNo int) {
	if indent == 0 {
		st.topIdx, st.className, st.methodIndent, st.methodIdx = -1, "", 0, -1
	} else if st.methodIdx >= 0 && indent <= st.methodIndent {
		st.methodIdx = -1
	}
	if st.decoLine == 0 || st.decoIndent != indent {
		st.decoLine, st.decoIndent = lineNo, indent
	}
}

func (st *pyState) takeDecorator(indent, lineNo int) int {
	if st.decoLine > 0 && st.decoIndent == indent {
		return st.decoLine
	}
	return lineNo
}

func (st *pyState) stepTop(e *PythonExtractor, f *FileFacts, text string, lineNo int) {
	st.className, st.methodIndent, st.methodIdx = "", 0, -1
	start := st.takeDecorator(0, lineNo)
	st.topIdx = e.declaration(f, text, start, lineNo)
	if st.topIdx >= 0 && f.Symbols[st.topIdx].SymKind == graph.SymType {
		st.className = f.Symbols[st.topIdx].Name
	}
}

func (st *pyState) stepBody(e *PythonExtractor, f *FileFacts, text string, indent, lineNo int) {
	if st.className != "" {
		if st.methodIdx >= 0 && indent <= st.methodIndent {
			st.methodIdx = -1
		}
		if st.methodIndent == 0 || indent == st.methodIndent {
			if match := e.methodDecl.FindStringSubmatch(text); match != nil {
				st.methodIndent = indent
				start := st.takeDecorator(indent, lineNo)
				addSymbol(f, match[1], st.className, graph.SymMethod, start, lineNo)
				st.methodIdx = len(f.Symbols) - 1
				f.Symbols[st.methodIdx].Exported = !strings.HasPrefix(match[1], "_")
			}
		}
	}
	st.extendActive(f, lineNo)
}

func (st *pyState) extendActive(f *FileFacts, lineNo int) {
	if st.topIdx >= 0 {
		f.Symbols[st.topIdx].EndLine = lineNo
	}
	if st.methodIdx >= 0 {
		f.Symbols[st.methodIdx].EndLine = lineNo
	}
}

func indentCols(line string) int {
	cols := 0
	for i := 0; i < len(line); i++ {
		switch line[i] {
		case ' ':
			cols++
		case '\t':
			cols += 4
		default:
			return cols
		}
	}
	return cols
}

func (e *PythonExtractor) declaration(f *FileFacts, text string, start, line int) int {
	match := e.decl.FindStringSubmatch(text)
	if match == nil {
		return -1
	}
	kind := graph.SymFunc
	if match[1] == "class" {
		kind = graph.SymType
	}
	addSymbol(f, match[2], "", kind, start, line)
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
