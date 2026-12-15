package extract

import (
	"context"
	"path"
	"regexp"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/core/graph"
)

type TypeScriptExtractor struct {
	imports *regexp.Regexp
	decl    *regexp.Regexp
	method  *regexp.Regexp
	callRe  *regexp.Regexp
}

var typeScriptPatterns = sync.OnceValue(func() TypeScriptExtractor {
	return TypeScriptExtractor{
		imports: regexp.MustCompile(`^\s*(?:import|export)\s+(?:.*?\s+from\s+)?['"]([^'"]+)['"]`),
		decl:    regexp.MustCompile(`^\s*(export\s+)?(?:default\s+)?(?:declare\s+)?(?:async\s+)?(?:abstract\s+)?(function|class|interface|type|const|let|var)\s+([A-Za-z_$][\w$]*)`),
		method:  regexp.MustCompile(`^\s*(?:(?:public|private|protected|readonly|static|override|abstract|async|get|set)\s+)*([A-Za-z_$][\w$]*)\s*(?:<[^>]*>)?\s*\([^;]*\{`),
		callRe:  regexp.MustCompile(`\b([A-Za-z_$][\w$]*(?:\.[A-Za-z_$][\w$]*)?)\s*(?:<[^>()]*>)?\s*\(`),
	}
})

func NewTypeScriptExtractor() *TypeScriptExtractor {
	return new(typeScriptPatterns())
}

func (*TypeScriptExtractor) Lang() graph.Lang { return graph.LangTypeScript }
func (*TypeScriptExtractor) Supports(rel string) bool {
	switch path.Ext(rel) {
	case ".ts", ".tsx", ".mts", ".js", ".mjs":
		return true
	}
	return false
}

type tsImports struct {
	symTarget map[string]graph.NodeID
	modPkg    map[string]string
}

type tsTrack struct {
	active     int
	classIdx   int
	className  string
	methodIdx  int
	parenDepth int
	cont       bool
}

func (e *TypeScriptExtractor) Extract(ctx context.Context, root, rel, module string, src []byte) (FileFacts, error) {
	f := newFacts(rel, src, graph.LangTypeScript, module)
	f.Edges = append(f.Edges, factEdge(&f, f.Pkg.ID, f.File.ID, graph.EdgeDeclares, 1))
	rawLines := strings.Split(string(src), "\n")
	state := scriptState{}
	pending := ""
	tr := tsTrack{active: -1, classIdx: -1, methodIdx: -1}
	imp := tsImports{symTarget: make(map[string]graph.NodeID), modPkg: make(map[string]string)}
	visibleLines := make([]string, len(rawLines))
	owners := make([]int, len(rawLines))
	for i := range owners {
		owners[i] = -1
	}
	for i, line := range rawLines {
		if err := ctx.Err(); err != nil {
			return f, err
		}
		visible := state.visible(line)
		if state.depth == 0 || pending != "" {
			e.importStatement(&f, root, visible, i+1, &pending, &imp)
		}
		tr.stepLine(e, &f, &state, line, visible, i+1)
		visibleLines[i] = visible
		owners[i] = tr.currentOwner()
	}
	emitScriptCalls(&f, visibleLines, owners, imp, e.callRe)
	f.ExtPackages = sortedNodes(f.ExtPackages)
	f.Edges = coalescedEdges(f.Edges)
	return f, nil
}

func (tr *tsTrack) currentOwner() int {
	if tr.methodIdx >= 0 {
		return tr.methodIdx
	}
	return tr.active
}

func (tr *tsTrack) stepLine(e *TypeScriptExtractor, f *FileFacts, state *scriptState, line, visible string, lineNo int) {
	trimmed := strings.TrimSpace(visible)
	if tr.cont && trimmed != "" && !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
		tr.active, tr.cont = -1, false
	}
	startedHere := false
	if state.depth == 0 && tr.parenDepth == 0 {
		if match := e.decl.FindStringSubmatch(visible); match != nil {
			addScriptSymbol(f, match, lineNo)
			tr.active, tr.cont, startedHere = len(f.Symbols)-1, false, true
			tr.setClass(match[2], match[3], tr.active)
		}
	} else if tr.classIdx >= 0 && state.depth == 1 && tr.parenDepth == 0 && tr.methodIdx < 0 {
		tr.tryMethod(e, f, visible, lineNo)
	}
	bd, pd := bracketDeltas(visible)
	state.depth = max(0, state.depth+bd)
	tr.parenDepth = max(0, tr.parenDepth+pd)
	tr.updateSpans(f, state.depth, trimmed, lineNo, startedHere)
}

func (tr *tsTrack) setClass(kind, name string, idx int) {
	if kind == "class" {
		tr.classIdx, tr.className, tr.methodIdx = idx, name, -1
		return
	}
	tr.classIdx, tr.className, tr.methodIdx = -1, "", -1
}

func (tr *tsTrack) tryMethod(e *TypeScriptExtractor, f *FileFacts, visible string, lineNo int) {
	match := e.method.FindStringSubmatch(visible)
	if match == nil || isJSControlWord(match[1]) {
		return
	}
	addSymbol(f, match[1], tr.className, graph.SymMethod, lineNo, lineNo)
	tr.methodIdx = len(f.Symbols) - 1
	f.Symbols[tr.methodIdx].Exported = !strings.HasPrefix(match[1], "_")
}

func (tr *tsTrack) updateSpans(f *FileFacts, braceDepth int, trimmed string, lineNo int, startedHere bool) {
	if tr.methodIdx >= 0 {
		f.Symbols[tr.methodIdx].EndLine = lineNo
		if braceDepth <= 1 && tr.parenDepth == 0 {
			tr.methodIdx = -1
		}
	}
	if tr.active < 0 {
		return
	}
	if trimmed != "" || braceDepth > 0 || tr.parenDepth > 0 {
		f.Symbols[tr.active].EndLine = lineNo
	}
	if braceDepth == 0 && tr.parenDepth == 0 {
		if startedHere && endsContinuation(trimmed) {
			tr.cont = true
			return
		}
		if !tr.cont {
			tr.active, tr.classIdx, tr.className, tr.methodIdx = -1, -1, "", -1
		}
	}
}

func endsContinuation(trimmed string) bool {
	return strings.HasSuffix(trimmed, "=>") || strings.HasSuffix(trimmed, "=")
}

func isJSControlWord(name string) bool {
	switch name {
	case "if", "for", "while", "switch", "catch", "return", "function", "else", "try":
		return true
	}
	return false
}

func (e *TypeScriptExtractor) importStatement(f *FileFacts, root, text string, line int, pending *string, imp *tsImports) {
	text = strings.TrimSpace(text)
	if *pending == "" && !scriptImportStart(text) {
		return
	}
	*pending += " " + text
	if match := e.imports.FindStringSubmatch(*pending); match != nil {
		to := addScriptImport(f, root, match[1], line)
		bindScriptImports(imp, *pending, to)
		*pending = ""
	} else if strings.Contains(text, ";") {
		*pending = ""
	}
}

func scriptImportStart(text string) bool {
	for _, prefix := range []string{"import ", "import\t", "export {", "export *", "export type {"} {
		if strings.HasPrefix(text, prefix) {
			return true
		}
	}
	return false
}

func addScriptSymbol(f *FileFacts, match []string, line int) {
	kind := graph.SymVar
	switch match[2] {
	case "function":
		kind = graph.SymFunc
	case "class", "type":
		kind = graph.SymType
	case "interface":
		kind = graph.SymInterface
	case "const":
		kind = graph.SymConst
	}
	addSymbol(f, match[3], "", kind, line, line)
	f.Symbols[len(f.Symbols)-1].Exported = match[1] != ""
}

func addScriptImport(f *FileFacts, root, imp string, line int) graph.NodeID {
	to := graph.NodeID("ext:" + imp)
	if strings.HasPrefix(imp, "./") || strings.HasPrefix(imp, "../") {
		rel := cleanRelative(path.Join(path.Dir(f.File.Path), imp))
		if rel == "" {
			return ""
		}
		to = scriptTarget(root, rel)
	} else {
		f.ExtPackages = append(f.ExtPackages, externalPackage(imp, f.File.Lang, graph.OriginExternal))
	}
	f.Edges = append(f.Edges, factEdge(f, f.File.ID, to, graph.EdgeImports, line))
	return to
}

func bindScriptImports(imp *tsImports, stmt string, to graph.NodeID) {
	var pkgDir string
	switch to.Prefix() {
	case "file":
		pkgDir = path.Dir(to.Value())
	case "pkg":
		pkgDir = to.Value()
	default:
		return
	}
	head, _, ok := strings.Cut(stmt, " from ")
	if !ok {
		return
	}
	clause := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(head), "import"))
	if strings.HasPrefix(clause, "type ") {
		return
	}
	bindScriptClause(imp, clause, pkgDir)
}

func bindScriptClause(imp *tsImports, clause, pkgDir string) {
	if ns, ok := strings.CutPrefix(clause, "* as "); ok {
		if fields := strings.Fields(ns); len(fields) > 0 {
			imp.modPkg[fields[0]] = pkgDir
		}
		return
	}
	if start := strings.IndexByte(clause, '{'); start >= 0 {
		if end := strings.IndexByte(clause[start:], '}'); end > 0 {
			bindScriptBraces(imp, clause[start+1:start+end], pkgDir)
		}
		if def := strings.TrimSpace(strings.TrimSuffix(clause[:start], ",")); def != "" {
			imp.symTarget[def] = graph.NodeID("sym:" + pkgDir + "." + def)
		}
		return
	}
	if fields := strings.Fields(clause); len(fields) == 1 && fields[0] != "" {
		imp.symTarget[fields[0]] = graph.NodeID("sym:" + pkgDir + "." + fields[0])
	}
}

func bindScriptBraces(imp *tsImports, inside, pkgDir string) {
	for item := range strings.SplitSeq(inside, ",") {
		fields := strings.Fields(item)
		if len(fields) == 0 || fields[0] == "type" {
			continue
		}
		orig, alias := fields[0], fields[0]
		if len(fields) >= 3 && fields[1] == "as" {
			alias = fields[2]
		}
		imp.symTarget[alias] = graph.NodeID("sym:" + pkgDir + "." + orig)
	}
}

func emitScriptCalls(f *FileFacts, visible []string, owners []int, imp tsImports, callRe *regexp.Regexp) {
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
		for _, m := range callRe.FindAllStringSubmatch(text, -1) {
			if lineNo == caller.Line && m[1] == caller.Name {
				continue
			}
			callee := resolveScriptCall(f.Pkg.Path, caller, m[1], localMap, imp)
			if callee != "" && callee != caller.ID {
				f.Edges = append(f.Edges, factEdge(f, caller.ID, callee, graph.EdgeCalls, lineNo))
			}
		}
	}
}

func resolveScriptCall(pkgPath string, caller graph.Node, token string, local map[string]graph.NodeID, imp tsImports) graph.NodeID {
	if recv, fn, ok := strings.Cut(token, "."); ok {
		if recv == "this" && caller.Recv != "" {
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
	if isTSBuiltin(token) {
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

func isTSBuiltin(name string) bool {
	if isJSControlWord(name) {
		return true
	}
	switch name {
	case "Array", "Object", "String", "Number", "Boolean", "Promise", "Map", "Set", "WeakMap", "WeakSet",
		"Error", "TypeError", "RangeError", "JSON", "Math", "Date", "RegExp", "Symbol", "BigInt", "URL",
		"Buffer", "Uint8Array", "console", "parseInt", "parseFloat", "isNaN", "isFinite", "setTimeout",
		"clearTimeout", "setInterval", "clearInterval", "require", "typeof", "await", "void", "super":
		return true
	}
	return false
}

func scriptTarget(root, rel string) graph.NodeID {
	if root != "" && pathExists(root, rel) {
		return pathTarget(root, rel)
	}
	for _, suffix := range []string{".ts", ".tsx", ".mts", ".js", ".mjs"} {
		if root != "" && pathExists(root, rel+suffix) {
			return graph.NodeID("file:" + rel + suffix)
		}
	}
	return pathTarget(root, rel)
}

type scriptState struct {
	depth int
	block bool
	quote byte
}

func (s *scriptState) visible(line string) string {
	var b strings.Builder
	if s.quote != 0 {
		b.WriteByte(s.quote)
	}
	for i := 0; i < len(line); {
		advance, stop := s.scanByte(line[i:], &b)
		if stop {
			break
		}
		i += advance
	}
	return b.String()
}

func (s *scriptState) scanByte(tail string, out *strings.Builder) (int, bool) {
	if s.block {
		if strings.HasPrefix(tail, "*/") {
			s.block = false
			return 2, false
		}
		return 1, false
	}
	if s.quote != 0 {
		return s.quotedByte(tail, out), false
	}
	if strings.HasPrefix(tail, "//") {
		return 0, true
	}
	if strings.HasPrefix(tail, "/*") {
		s.block = true
		out.WriteByte(' ')
		return 2, false
	}
	switch tail[0] {
	case '\'', '"', '`':
		s.quote = tail[0]
	}
	out.WriteByte(tail[0])
	return 1, false
}

func (s *scriptState) quotedByte(tail string, out *strings.Builder) int {
	out.WriteByte(tail[0])
	if tail[0] == '\\' && len(tail) > 1 {
		out.WriteByte(tail[1])
		return 2
	}
	if tail[0] == s.quote {
		s.quote = 0
	}
	return 1
}

func bracketDeltas(line string) (int, int) {
	braces, parens, quote := 0, 0, byte(0)
	for i := 0; i < len(line); i++ {
		c := line[i]
		if quote != 0 {
			switch c {
			case '\\':
				i++
			case quote:
				quote = 0
			}
			continue
		}
		switch c {
		case '\'', '"', '`':
			quote = c
		case '{':
			braces++
		case '}':
			braces--
		case '(':
			parens++
		case ')':
			parens--
		}
	}
	return braces, parens
}
