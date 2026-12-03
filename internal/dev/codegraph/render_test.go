package codegraph

import (
	"strings"
	"testing"
)

func TestRenderVizFormats(t *testing.T) {
	g := VizGraph{
		Title:   "internal/ partition",
		Summary: "intra=10 cross=2",
		Nodes: []VizNode{
			{ID: "1.1", Label: "shared/util", Group: "Wave 1 — Foundation Hubs", Subtitle: "1 pkg · 3 files", Wave: 1, IsHub: true, Details: []string{"shared/util"}},
			{ID: "2.1", Label: "svc/a", Group: "Wave 2 — Downstream", Subtitle: "2 pkgs · 4 files", Wave: 2, Details: []string{"svc/a"}},
			{ID: "2.2", Label: "svc/b", Group: "Wave 2 — Downstream", Subtitle: "2 pkgs · 5 files", Wave: 2, Details: []string{"svc/b"}},
		},
		Edges: []VizEdge{
			{From: "2.1", To: "1.1", Label: "4 imports", Weight: 4, IsHub: true},
			{From: "2.2", To: "2.1", Label: "2 imports", Weight: 2},
		},
	}

	mmd, err := RenderViz(g, "mermaid")
	if err != nil {
		t.Fatalf("mermaid: %v", err)
	}
	edge := safeID("2.2") + ` -->|"2 imports"| ` + safeID("2.1")
	hubCls := "class " + safeID("1.1") + " hub"
	for _, want := range []string{"flowchart LR", "subgraph g1", edge, hubCls} {
		if !strings.Contains(mmd, want) {
			t.Errorf("mermaid missing %q:\n%s", want, mmd)
		}
	}
	if safeID("a-b") == safeID("a_b") || safeID("end") == "end" {
		t.Errorf("safeID collision or unescaped keyword: a-b=%q a_b=%q end=%q", safeID("a-b"), safeID("a_b"), safeID("end"))
	}
	if strings.Contains(mmd, "4 imports") {
		t.Errorf("mermaid should omit hub edges when non-hub edges exist:\n%s", mmd)
	}

	dot, err := RenderViz(g, "dot")
	if err != nil {
		t.Fatalf("dot: %v", err)
	}
	if !strings.Contains(dot, "digraph") || !strings.Contains(dot, `"2.2" -> "2.1"`) || !strings.Contains(dot, "style=dashed") {
		t.Errorf("unexpected dot output:\n%s", dot)
	}

	doc, err := RenderViz(g, "html")
	if err != nil {
		t.Fatalf("html: %v", err)
	}
	if !strings.Contains(doc, "<!doctype html>") || !strings.Contains(doc, "const G = ") || !strings.Contains(doc, "Show hub edges") {
		t.Errorf("unexpected html output")
	}

	if _, err := RenderViz(g, "png"); err == nil {
		t.Fatalf("expected error for unsupported format png")
	}
}
