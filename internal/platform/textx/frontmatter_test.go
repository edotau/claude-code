package textx_test

import (
	"testing"

	"github.com/edotau/claude-code/internal/platform/textx"
)

func TestSplitFrontmatterAndWrap(t *testing.T) {
	fm, body, ok := textx.SplitFrontmatter("\ufeff---\r\nname: demo\r\n---\r\nbody\n")
	if !ok || fm != "name: demo" || body != "body\n" {
		t.Fatalf("SplitFrontmatter(BOM+CRLF) = (%q, %q, %v)", fm, body, ok)
	}
	for _, raw := range []string{"plain text", "---\nunclosed: true\n"} {
		fm, body, ok := textx.SplitFrontmatter(raw)
		if ok || fm != "" || body != raw {
			t.Fatalf("SplitFrontmatter(%q) = (%q, %q, %v), want no frontmatter", raw, fm, body, ok)
		}
	}

	got := textx.WrapIndent("alpha beta gamma\r\n\r\ndelta", 12, 2)
	want := "  alpha beta\n  gamma\n\n  delta"
	if got != want {
		t.Fatalf("WrapIndent = %q, want %q", got, want)
	}
	if got := textx.Wrap("one two three", 7); got != "one two\nthree" {
		t.Fatalf("Wrap = %q, want %q", got, "one two\nthree")
	}
}
