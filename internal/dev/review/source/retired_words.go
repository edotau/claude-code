package source

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"iter"
	"reflect"
	"slices"
	"strings"
	"sync"
	"unicode"

	"github.com/edotau/claude-code/internal/assets"
)

var retiredWords = sync.OnceValue(func() vocabulary {
	var v vocabulary
	if err := json.Unmarshal(assets.RetiredWords(), &v); err != nil {
		panic(fmt.Errorf("decode embedded retired words: %w", err))
	}
	return v
})

type vocabulary struct {
	Words map[string]retiredWord
}

type retiredWord struct {
	Use    string `json:"use"`
	Why    string `json:"why"`
	Source string `json:"source"`
}

type namingAdvisory struct {
	line                          int
	surface, name, word, use, why string
}

func (a namingAdvisory) message(path string) string {
	return fmt.Sprintf("%s:%d: advisory: retired word %q in %s %q (use %s): %s",
		path, a.line, a.word, a.surface, a.name, a.use, a.why)
}

func nameSegments(name string) iter.Seq[string] {
	return func(yield func(string) bool) {
		runes := []rune(name)
		start := 0
		for i, r := range runes {
			if r == '_' || r == '-' {
				if start < i && !yield(string(runes[start:i])) {
					return
				}
				start = i + 1
			} else if i > start && camelBoundary(runes, i) {
				if !yield(string(runes[start:i])) {
					return
				}
				start = i
			}
		}
		if start < len(runes) {
			yield(string(runes[start:]))
		}
	}
}

func camelBoundary(r []rune, i int) bool {
	return unicode.IsUpper(r[i]) && (unicode.IsLower(r[i-1]) || unicode.IsDigit(r[i-1]) ||
		i+1 < len(r) && unicode.IsUpper(r[i-1]) && unicode.IsLower(r[i+1]))
}

func appendNamingAdvice(out []namingAdvisory, line int, surface, name string) []namingAdvisory {
	v := retiredWords()
	start := len(out)
	for s := range nameSegments(name) {
		word := strings.ToLower(s)
		rule, ok := v.Words[word]
		if !ok {
			rule, ok = v.Words[strings.TrimSuffix(word, "s")]
		}
		if !ok {
			continue
		}
		a := namingAdvisory{line: line, surface: surface, name: name, word: word, use: rule.Use, why: rule.Why}
		if !slices.Contains(out[start:], a) {
			out = append(out, a)
		}
	}
	return out
}

func jsonTagName(tag *ast.BasicLit) string {
	s, _ := stringLit(tag)
	key, _, _ := strings.Cut(reflect.StructTag(s).Get("json"), ",")
	if key == "-" {
		return ""
	}
	return key
}

func changedLiteralLine(fset *token.FileSet, spans lineSpans, expr ast.Expr) int {
	lit, ok := ast.Unparen(expr).(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return 0
	}
	line := fset.PositionFor(lit.Pos(), false).Line
	if !spans.touches(line, line) {
		return 0
	}
	return line
}

func appendCommentAdvice(out []namingAdvisory, fset *token.FileSet, file *ast.File, spans lineSpans) []namingAdvisory {
	for _, group := range file.Comments {
		for _, comment := range group.List {
			start := fset.PositionFor(comment.Pos(), false).Line
			for i, text := range strings.Split(comment.Text, "\n") {
				line := start + i
				if !spans.touches(line, line) {
					continue
				}
				for _, word := range strings.FieldsFunc(text, func(r rune) bool {
					return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-'
				}) {
					out = appendNamingAdvice(out, line, "comment", word)
				}
			}
		}
	}
	return out
}

func retiredNames(fset *token.FileSet, file *ast.File, spans lineSpans) []namingAdvisory {
	if len(spans) == 0 {
		return nil
	}
	var out []namingAdvisory
	for node := range ast.Preorder(file) {
		switch n := node.(type) {
		case *ast.Ident:
			line := fset.PositionFor(n.Pos(), false).Line
			if spans.touches(line, line) {
				out = appendNamingAdvice(out, line, "identifier", n.Name)
			}
		case *ast.Field:
			if n.Tag != nil {
				if line := changedLiteralLine(fset, spans, n.Tag); line != 0 {
					out = appendNamingAdvice(out, line, "json tag", jsonTagName(n.Tag))
				}
			}
		}
	}
	out = appendCommentAdvice(out, fset, file, spans)
	eachFlagDecl(file, func(fc flagCall) {
		if fc.lit == nil {
			return
		}
		if line := changedLiteralLine(fset, spans, fc.lit); line != 0 {
			out = appendNamingAdvice(out, line, "flag", fc.name)
		}
	})
	slices.SortStableFunc(out, func(a, b namingAdvisory) int { return a.line - b.line })
	return out
}
