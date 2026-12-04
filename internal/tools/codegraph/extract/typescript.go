package extract

import (
	"context"
	"path"
	"regexp"
	"strings"

	"github.com/edotau/claude-code/internal/core/graph"
)

type TypeScriptExtractor struct {
	imports *regexp.Regexp
	decl    *regexp.Regexp
}

func NewTypeScriptExtractor() *TypeScriptExtractor {
	return &TypeScriptExtractor{
		imports: regexp.MustCompile(`^\s*(?:import|export)\s+(?:.*?\s+from\s+)?['"]([^'"]+)['"]`),
		decl:    regexp.MustCompile(`^\s*(export\s+)?(?:default\s+)?(?:declare\s+)?(?:async\s+)?(?:abstract\s+)?(function|class|interface|type|const|let|var)\s+([A-Za-z_$][\w$]*)`),
	}
}

func (*TypeScriptExtractor) Lang() graph.Lang { return graph.LangTypeScript }
func (*TypeScriptExtractor) Supports(rel string) bool {
	switch path.Ext(rel) {
	case ".ts", ".tsx", ".mts", ".js", ".mjs":
		return true
	}
	return false
}

func (e *TypeScriptExtractor) Extract(ctx context.Context, root, rel, module string, src []byte) (FileFacts, error) {
	f := newFacts(rel, src, graph.LangTypeScript, module)
	f.Edges = append(f.Edges, factEdge(&f, f.Pkg.ID, f.File.ID, graph.EdgeDeclares, 1))
	state := scriptState{}
	pending := ""
	active := -1
	for i, line := range strings.Split(string(src), "\n") {
		if err := ctx.Err(); err != nil {
			return f, err
		}
		visible := state.visible(line)
		if state.depth == 0 || pending != "" {
			e.importStatement(&f, root, visible, i+1, &pending)
		}
		if state.depth == 0 {
			if match := e.decl.FindStringSubmatch(visible); match != nil {
				addScriptSymbol(&f, match, i+1)
				active = len(f.Symbols) - 1
			}
		}
		state.depth = max(0, state.depth+braceDelta(visible))
		if active >= 0 {
			f.Symbols[active].EndLine = i + 1
			if state.depth == 0 {
				active = -1
			}
		}
	}
	f.ExtPackages = sortedNodes(f.ExtPackages)
	f.Edges = coalescedEdges(f.Edges)
	return f, nil
}

func (e *TypeScriptExtractor) importStatement(f *FileFacts, root, text string, line int, pending *string) {
	text = strings.TrimSpace(text)
	if *pending == "" && !scriptImportStart(text) {
		return
	}
	*pending += " " + text
	if match := e.imports.FindStringSubmatch(*pending); match != nil {
		addScriptImport(f, root, match[1], line)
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

func addScriptImport(f *FileFacts, root, imp string, line int) {
	to := graph.NodeID("ext:" + imp)
	if strings.HasPrefix(imp, "./") || strings.HasPrefix(imp, "../") {
		rel := cleanRelative(path.Join(path.Dir(f.File.Path), imp))
		if rel == "" {
			return
		}
		to = scriptTarget(root, rel)
	} else {
		f.ExtPackages = append(f.ExtPackages, externalPackage(imp, f.File.Lang, graph.OriginExternal))
	}
	f.Edges = append(f.Edges, factEdge(f, f.File.ID, to, graph.EdgeImports, line))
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

func braceDelta(line string) int {
	depth, quote := 0, byte(0)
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
			depth++
		case '}':
			depth--
		}
	}
	return depth
}
