package textx_test

import (
	"bytes"
	"path/filepath"
	"slices"
	"strings"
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

func TestFormatAndTokenize(t *testing.T) {
	if got := textx.Truncate("héllo world", 5); got != "héll…" {
		t.Fatalf("Truncate = %q, want %q", got, "héll…")
	}
	if got := textx.Truncate("hi", 5); got != "hi" {
		t.Fatalf("Truncate(short) = %q, want %q", got, "hi")
	}
	if got := textx.Truncate("hi", 0); got != "" {
		t.Fatalf("Truncate(0) = %q, want empty", got)
	}

	home := filepath.Join("home", "al")
	if got := textx.ShortHome(home, home); got != "~" {
		t.Fatalf("ShortHome(exact) = %q, want ~", got)
	}
	if got := textx.ShortHome(filepath.Join(home, "doc"), home); got != filepath.Join("~", "doc") {
		t.Fatalf("ShortHome(child) = %q", got)
	}
	sibling := filepath.Join("home", "alice")
	if got := textx.ShortHome(sibling, home); got != sibling {
		t.Fatalf("ShortHome(sibling) = %q, want %q", got, sibling)
	}

	for _, valid := range []string{"a", "foo-bar-1", "123"} {
		if !textx.ValidSlug(valid) {
			t.Errorf("ValidSlug(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "-a", "a-", "a--b", "Upper", "a_b"} {
		if textx.ValidSlug(invalid) {
			t.Errorf("ValidSlug(%q) = true, want false", invalid)
		}
	}

	full := textx.ShortHash([]byte("abc"), 0)
	short := textx.ShortHash([]byte("abc"), 8)
	if len(full) != 64 || len(short) != 8 || !strings.HasPrefix(full, short) {
		t.Fatalf("ShortHash = (%q, %q)", short, full)
	}
	if got := textx.FormatByteCount(1); got != "1 byte" {
		t.Fatalf("FormatByteCount(1) = %q", got)
	}
	if got := textx.FormatByteCount(1536); got != "1.5 KiB" {
		t.Fatalf("FormatByteCount(1536) = %q", got)
	}
	if got := textx.Tokenize("Hello, Go-1.24!"); !slices.Equal(got, []string{"hello", "go", "1", "24"}) {
		t.Fatalf("Tokenize = %v", got)
	}
}

func TestPrintSecretsRedactsNonTTY(t *testing.T) {
	var buf bytes.Buffer
	secret := "s3cr3tval"
	if err := textx.PrintSecrets(&buf, "token", secret); err != nil {
		t.Fatalf("PrintSecrets: %v", err)
	}
	if got := buf.String(); got != "token: [redacted: 9 bytes]\n" || strings.Contains(got, secret) {
		t.Fatalf("PrintSecrets(labeled) = %q", got)
	}
	buf.Reset()
	if err := textx.PrintSecrets(&buf, "", "x"); err != nil {
		t.Fatalf("PrintSecrets(unlabeled): %v", err)
	}
	if got := buf.String(); got != "[redacted: 1 byte]\n" {
		t.Fatalf("PrintSecrets(unlabeled) = %q", got)
	}
}
