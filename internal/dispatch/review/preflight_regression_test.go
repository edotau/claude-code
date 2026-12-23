//go:build regression

package review

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPreflightCacheKeyTracksContentRegression(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo := filepath.Join(root, "repo")
	initReviewGitRepo(t, repo)
	key := func(file, body string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		k, sha := PreflightCacheKey(t.Context(), repo, "main", "")
		if k == "" || sha == "" {
			t.Fatalf("key %q, sha %q", k, sha)
		}
		return k
	}
	for _, file := range []string{"a.txt", "untracked.go"} {
		first, edited, restored := key(file, "one\n"), key(file, "two\n"), key(file, "one\n")
		if first == edited {
			t.Errorf("%s: an edit kept the cache key", file)
		}
		if first != restored {
			t.Errorf("%s: the same content changed the cache key", file)
		}
	}
	if err := os.Symlink(filepath.Join(repo, "missing"), filepath.Join(repo, "link")); err != nil {
		t.Fatal(err)
	}
	if k := key("a.txt", "one\n"); k == "" {
		t.Error("a dangling link disabled the cache")
	}
	if err := os.Chmod(filepath.Join(repo, "untracked.go"), 0); err != nil {
		t.Fatal(err)
	}
	if k, sha := PreflightCacheKey(t.Context(), repo, "main", ""); k != "" || sha == "" {
		t.Errorf("unreadable tree gave key %q, sha %q; want no key and a sha", k, sha)
	}
}
