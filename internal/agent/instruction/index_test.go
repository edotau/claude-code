package instruction

import (
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/dev/mdlint"
)

// A wrapped indented line keeps its indent on every row and a bullet's continuation aligns under its text.
func TestWrapProseKeepsIndent(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("word ", 40))
	for _, prefix := range []string{"   ", "- "} {
		lines := strings.Split(wrapProse(prefix+long), "\n")
		if len(lines) < 2 {
			t.Fatalf("%q: not wrapped: %q", prefix, lines)
		}
		for i, l := range lines {
			if len([]rune(l)) > mdlint.Width || !strings.HasPrefix(l, strings.Repeat(" ", len(prefix))) && (i > 0 || l[:2] != prefix) {
				t.Errorf("%q line %d lost its indent or overran: %q", prefix, i, l)
			}
		}
	}
}

// Frontmatter, fenced code and table rows pass through unwrapped.
func TestWrapProseLeavesVerbatim(t *testing.T) {
	long := strings.TrimSpace(strings.Repeat("word ", 40))
	body := "---\nname: " + long + "\n---\n```\n   " + long + "\n```\n| " + long + " |"
	if got := wrapProse(body); got != body {
		t.Errorf("wrapProse rewrapped verbatim lines:\n%s", got)
	}
}
