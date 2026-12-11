package extract

import (
	"context"
	"path"
	"regexp"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/core/graph"
)

type PythonExtractor struct {
	decl       *regexp.Regexp
	methodDecl *regexp.Regexp
	from       *regexp.Regexp
	callRe     *regexp.Regexp
}

var pythonPatterns = sync.OnceValue(func() PythonExtractor {
	return PythonExtractor{
		decl:       regexp.MustCompile(`^(?:async\s+)?(def|class)\s+([A-Za-z_]\w*)`),
		methodDecl: regexp.MustCompile(`^(?:async\s+)?def\s+([A-Za-z_]\w*)`),
		from:       regexp.MustCompile(`^from\s+([.\w]+)\s+import\s+(.+)$`),
		callRe:     regexp.MustCompile(`\b([A-Za-z_]\w*(?:\.[A-Za-z_]\w*)?)\s*\(`),
	}
})

func NewPythonExtractor() *PythonExtractor {
	return new(pythonPatterns())
}

func (*PythonExtractor) Lang() graph.Lang         { return graph.LangPython }
func (*PythonExtractor) Supports(rel string) bool { return strings.HasSuffix(rel, ".py") }

type pyImports struct {
	symTarget map[string]graph.NodeID
	modPkg    map[string]string
}

type pyState struct {
	topIdx       int
	className    string
	methodIndent int
	methodIdx    int
	decoLine     int
	decoIndent   int
	triple       string
	imp          pyImports
	visible      []string
	owners       []int
}

func (e *PythonExtractor) Extract(ctx context.Context, root, rel, module string, src []byte) (FileFacts, error) {
	f := newFacts(rel, src, graph.LangPython, module)
	base := path.Base(rel)
	f.File.IsTest = strings.HasPrefix(base, "test_") || strings.HasSuffix(base, "_test.py")
	f.Edges = append(f.Edges, factEdge(&f, f.Pkg.ID, f.File.ID, graph.EdgeDeclares, 1))
	rawLines := strings.Split(string(src), "\n")
	st := pyState{
		topIdx: -1, methodIdx: -1, decoIndent: -1,
		imp:     pyImports{symTarget: make(map[string]graph.NodeID), modPkg: make(map[string]string)},
		visible: make([]string, len(rawLines)),
		owners:  make([]int, len(rawLines)),
	}
	for i := range st.owners {
		st.owners[i] = -1
	}
	for i, line := range rawLines {
		if err := ctx.Err(); err != nil {
			return f, err
		}
		st.stepLine(e, &f, root, line, i)
	}
	emitPythonCalls(&f, st.visible, st.owners, st.imp, e.callRe)
	f.ExtPackages = sortedNodes(f.ExtPackages)
	f.Edges = coalescedEdges(f.Edges)
	return f, nil
}

func (st *pyState) stepLine(e *PythonExtractor, f *FileFacts, root, line string, idx int) {
	lineNo := idx + 1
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
	st.visible[idx] = text
	st.owners[idx] = st.currentOwner()
	e.importLine(f, root, text, lineNo, &st.imp)
}

func (st *pyState) currentOwner() int {
	if st.methodIdx >= 0 {
		return st.methodIdx
	}
	return st.topIdx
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

type pyImportItem struct {
	orig  string
	alias string
}

func (e *PythonExtractor) importLine(f *FileFacts, root, text string, line int, imp *pyImports) {
	if match := e.from.FindStringSubmatch(text); match != nil {
		mod := match[1]
		items := pythonImportItems(match[2])
		if strings.Trim(mod, ".") == "" {
			for _, it := range items {
				addPythonImport(f, root, mod+it.orig, line)
				bindPythonMod(imp, root, f.File.Path, mod+it.orig, it.alias)
			}
			return
		}
		addPythonImport(f, root, mod, line)
		bindPythonFrom(imp, root, f.File.Path, mod, items)
		return
	}
	if value, ok := strings.CutPrefix(text, "import "); ok {
		for _, it := range pythonImportItems(value) {
			addPythonImport(f, root, it.orig, line)
			bindPythonMod(imp, root, f.File.Path, it.orig, it.alias)
		}
	}
}

func pythonImportItems(text string) []pyImportItem {
	text, _, _ = strings.Cut(text, "#")
	var items []pyImportItem
	for item := range strings.SplitSeq(strings.Trim(text, "() "), ",") {
		fields := strings.Fields(item)
		if len(fields) == 0 || fields[0] == "*" {
			continue
		}
		alias := fields[0]
		if len(fields) >= 3 && fields[1] == "as" {
			alias = fields[2]
		} else if dot := strings.LastIndexByte(alias, '.'); dot >= 0 {
			alias = alias[dot+1:]
		}
		items = append(items, pyImportItem{orig: fields[0], alias: alias})
	}
	return items
}

func resolvePythonRel(filePath, imp string) (string, bool) {
	name := strings.TrimLeft(imp, ".")
	rel := strings.ReplaceAll(name, ".", "/")
	relative := len(imp) - len(name)
	if relative > 0 {
		dir := path.Join(path.Dir(filePath), strings.Repeat("../", relative-1))
		rel = cleanRelative(path.Join(dir, rel))
		if rel == "" {
			return "", false
		}
	}
	return rel, true
}

func bindPythonMod(imp *pyImports, root, filePath, mod, alias string) {
	if root == "" || alias == "" {
		return
	}
	rel, ok := resolvePythonRel(filePath, mod)
	if !ok {
		return
	}
	if pathExists(root, rel+".py") {
		imp.modPkg[alias] = path.Dir(rel + ".py")
	} else if pathExists(root, rel) {
		imp.modPkg[alias] = rel
	}
}

func bindPythonFrom(imp *pyImports, root, filePath, mod string, items []pyImportItem) {
	if root == "" {
		return
	}
	rel, ok := resolvePythonRel(filePath, mod)
	if !ok {
		return
	}
	for _, it := range items {
		switch {
		case pathExists(root, rel+"/"+it.orig+".py"):
			imp.modPkg[it.alias] = path.Dir(rel + "/" + it.orig + ".py")
		case pathExists(root, rel+".py"):
			imp.symTarget[it.alias] = graph.NodeID("sym:" + path.Dir(rel+".py") + "." + it.orig)
		case pathExists(root, rel):
			imp.symTarget[it.alias] = graph.NodeID("sym:" + rel + "." + it.orig)
		}
	}
}

func emitPythonCalls(f *FileFacts, visible []string, owners []int, imp pyImports, callRe *regexp.Regexp) {
	if len(f.Symbols) == 0 {
		return
	}
	localMap := buildLocalSymMap(f.Symbols)
	for i, text := range visible {
		ownerIdx := owners[i]
		if ownerIdx < 0 || text == "" {
			continue
		}
		caller := f.Symbols[ownerIdx]
		lineNo := i + 1
		isHeader := strings.HasPrefix(text, "def ") || strings.HasPrefix(text, "async def ") || strings.HasPrefix(text, "class ")
		for _, m := range callRe.FindAllStringSubmatch(text, -1) {
			if isHeader && m[1] == caller.Name {
				continue
			}
			callee := resolvePythonCall(f.Pkg.Path, caller, m[1], localMap, imp)
			if callee != "" && callee != caller.ID {
				f.Edges = append(f.Edges, factEdge(f, caller.ID, callee, graph.EdgeCalls, lineNo))
			}
		}
	}
}

func resolvePythonCall(pkgPath string, caller graph.Node, token string, local map[string]graph.NodeID, imp pyImports) graph.NodeID {
	if recv, fn, ok := strings.Cut(token, "."); ok {
		if (recv == "self" || recv == "cls") && caller.Recv != "" {
			return graph.NodeID("sym:" + pkgPath + "." + caller.Recv + "." + fn)
		}
		if id, found := local[recv+"."+fn]; found {
			return id
		}
		if modDir, found := imp.modPkg[recv]; found {
			return graph.NodeID("sym:" + modDir + "." + fn)
		}
		return ""
	}
	if isPyBuiltin(token) {
		return ""
	}
	if id, found := imp.symTarget[token]; found {
		return id
	}
	if id, found := local[token]; found {
		return id
	}
	return graph.NodeID("sym:" + pkgPath + "." + token)
}

func buildLocalSymMap(syms []graph.Node) map[string]graph.NodeID {
	m := make(map[string]graph.NodeID, len(syms))
	for _, s := range syms {
		if s.Recv != "" {
			m[s.Recv+"."+s.Name] = s.ID
		} else {
			m[s.Name] = s.ID
		}
	}
	return m
}

func isPyBuiltin(name string) bool {
	switch name {
	case "if", "elif", "for", "while", "with", "return", "yield", "raise", "assert", "except", "not", "and", "or",
		"print", "len", "range", "min", "max", "sum", "int", "str", "float", "bool", "list", "dict", "set", "tuple",
		"bytes", "object", "type", "isinstance", "issubclass", "getattr", "setattr", "hasattr", "delattr", "super",
		"open", "enumerate", "zip", "sorted", "reversed", "any", "all", "map", "filter", "abs", "round", "next", "iter",
		"repr", "id", "hash", "dir", "vars", "callable", "format", "chr", "ord", "hex", "bin", "oct", "pow", "divmod":
		return true
	}
	return false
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
