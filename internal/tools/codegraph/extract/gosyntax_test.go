package extract_test

import (
	"context"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/tools/codegraph/extract"
)

func TestExtractors(t *testing.T) {
	ctx := context.Background()
	if got := len(extract.DefaultExtractors()); got != 4 {
		t.Fatalf("DefaultExtractors count = %d, want 4", got)
	}
	goSrc := "package pkg\nimport (\n\t\"fmt\"\n\t\"example.com/demo/sub\"\n)\n// " +
		strings.Repeat("x", 125) + "\ntype S struct{}\nfunc (s *S) Run() { fmt.Println(); sub.Do() }\n"
	facts, err := extract.NewGoExtractor().Extract(ctx, "", "pkg/a.go", "example.com/demo", []byte(goSrc))
	if err != nil || facts.Unparsed || facts.Pkg.ImportPath != "example.com/demo/pkg" {
		t.Fatalf("Go Extract = (unparsed=%v, pkg=%+v, err=%v)", facts.Unparsed, facts.Pkg, err)
	}
	if len(facts.Symbols) < 2 || len(facts.Quality) == 0 {
		t.Fatalf("Go symbols=%d quality=%d, want >=2 symbols and comment finding", len(facts.Symbols), len(facts.Quality))
	}
	if bad, err := extract.NewGoExtractor().Extract(ctx, "", "pkg/bad.go", "", []byte("package pkg\nfunc (")); err == nil || !bad.Unparsed {
		t.Errorf("invalid Go syntax = (unparsed=%v, err=%v), want unparsed error", bad.Unparsed, err)
	}
	md := "# Intro\nSee [app](internal/app.go).\n```md\n# Fenced\n```\n"
	mdFacts, err := extract.NewMarkdownExtractor().Extract(ctx, "", "docs/g.md", "", []byte(md))
	if err != nil || len(mdFacts.Symbols) != 1 || mdFacts.Symbols[0].Name != "Intro" {
		t.Fatalf("Markdown Extract = (syms=%+v, err=%v)", mdFacts.Symbols, err)
	}
	tsFacts, err := extract.NewTypeScriptExtractor().Extract(ctx, "", "web/a.ts", "", []byte("import 'pkg'\nexport function run() {}\n"))
	if err != nil || len(tsFacts.Symbols) != 1 || !tsFacts.Symbols[0].Exported {
		t.Fatalf("TypeScript Extract = (syms=%+v, err=%v)", tsFacts.Symbols, err)
	}
	pyFacts, err := extract.NewPythonExtractor().Extract(ctx, "", "py/a.py", "", []byte("import os\ndef run():\n    return 1\n"))
	if err != nil || len(pyFacts.Symbols) != 1 || !pyFacts.Symbols[0].Exported {
		t.Fatalf("Python Extract = (syms=%+v, err=%v)", pyFacts.Symbols, err)
	}
}
