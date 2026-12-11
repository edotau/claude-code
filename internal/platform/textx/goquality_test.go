package textx_test

import (
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/textx"
)

func TestCheckGoQualityAndMarkdownHelpers(t *testing.T) {
	src := "package demo\n\n// " + strings.Repeat("x", 125) + "\nfunc deep(a bool) {\n" +
		"if a {\nfor range 1 {\nif a {\nswitch {\ncase a:\nif a {}\n}\n}\n}\n}\n}\n"
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, "demo.go", src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	hits := textx.CheckGoQuality("demo.go", fset, parsed, 1300, false)
	rules := map[string]bool{}
	for _, h := range hits {
		rules[h.Rule] = true
	}
	for _, want := range []string{"file_length", "nesting_depth", "comment_length"} {
		if !rules[want] {
			t.Fatalf("missing rule %q in hits: %+v", want, hits)
		}
	}
	if _, _, hasFM, unclosed := textx.InspectFrontmatter("---\nname: x\nno close"); hasFM || !unclosed {
		t.Fatalf("InspectFrontmatter(unclosed) = (has=%v, unclosed=%v)", hasFM, unclosed)
	}
	var ft textx.FenceTracker
	if !ft.Consume("~~~yaml") || !ft.Consume("```") || !ft.Consume("~~~") || ft.Consume("outside") {
		t.Fatal("FenceTracker tilde fence matching failed")
	}
}
