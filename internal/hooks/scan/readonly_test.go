package scan

import "testing"

func TestShellWriteFileRedirectWithAmpersand(t *testing.T) {
	if what := shellWrite("printf x >& /repo/file", "/repo"); what == "" {
		t.Fatal("expected >& /repo/file to be denied as a write")
	}
	if what := shellWrite("printf x >&/repo/file", "/repo"); what == "" {
		t.Fatal("expected >&/repo/file to be denied as a write")
	}
	if what := shellWrite("printf x 2>&1", "/repo"); what != "" {
		t.Fatalf("expected 2>&1 to be allowed, got %q", what)
	}
	if what := shellWrite("printf x >&2", "/repo"); what != "" {
		t.Fatalf("expected >&2 to be allowed, got %q", what)
	}
	if what := shellWrite("printf x >&-", "/repo"); what != "" {
		t.Fatalf("expected >&- to be allowed, got %q", what)
	}
	if what := shellWrite("printf x 2>&1-", "/repo"); what != "" {
		t.Fatalf("expected 2>&1- to be allowed, got %q", what)
	}
	if what := shellWrite("printf x >& /tmp/out.txt", "/repo"); what != "" {
		t.Fatalf("expected >& /tmp/out.txt to be allowed, got %q", what)
	}
}
