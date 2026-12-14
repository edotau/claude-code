package paths_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// isolate points the config root at a temp dir and clears the plan overrides, so no test reads the real home.
func isolate(t *testing.T) {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("PLANS_DIR", "")
	t.Setenv("PLAN_DRAFTS_DIR", "")
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newCheckout creates <parent>/<folder>/.git/config with the given body and returns the checkout root.
func newCheckout(t *testing.T, folder, gitConfig string) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), folder)
	writeFile(t, filepath.Join(root, ".git", "config"), gitConfig)
	return root
}

func TestResolvePlansPrecedence(t *testing.T) {
	isolate(t)
	root := newCheckout(t, "service", "[core]\n\tbare = false\n")
	absDrafts := filepath.Join(t.TempDir(), "drafts-abs")
	vaultEnv := map[string]string{"PLANS_DIR": "vault-plans", "PLAN_DRAFTS_DIR": "vault-drafts"}

	// Vault env applies when neither flag nor process env is set; relative values anchor at the repo root.
	got := paths.ResolvePlans(root, "", "", vaultEnv)
	if got.Plans != filepath.Join(root, "vault-plans") || got.PlansSource != paths.SourceVaultEnv {
		t.Fatalf("vault env: got %q (%s)", got.Plans, got.PlansSource)
	}

	// Process env beats vault env; an absolute value is kept as is.
	t.Setenv("PLANS_DIR", "env-plans")
	t.Setenv("PLAN_DRAFTS_DIR", absDrafts)
	got = paths.ResolvePlans(root, "", "", vaultEnv)
	if got.Plans != filepath.Join(root, "env-plans") || got.PlansSource != paths.SourceEnv {
		t.Fatalf("env plans: got %q (%s)", got.Plans, got.PlansSource)
	}
	if got.Drafts != absDrafts || got.DraftsSource != paths.SourceEnv {
		t.Fatalf("env drafts: got %q (%s); want absolute path unchanged", got.Drafts, got.DraftsSource)
	}

	// A flag beats everything.
	got = paths.ResolvePlans(root, "flag-plans", "", vaultEnv)
	if got.Plans != filepath.Join(root, "flag-plans") || got.PlansSource != paths.SourceFlag {
		t.Fatalf("flag: got %q (%s)", got.Plans, got.PlansSource)
	}
}

func TestResolvePlansDefaultsFileUnderRepoName(t *testing.T) {
	isolate(t)
	root := newCheckout(t, "local-folder", "[remote \"origin\"]\n\turl = git@devhost:team/widget.git\n")

	got := paths.ResolvePlans(root, "", "", nil)
	if want := filepath.Join(paths.ConfigDir(), "plans", "widget"); got.Plans != want || got.PlansSource != paths.SourceDefault {
		t.Fatalf("Plans = %q (%s); want %q (default)", got.Plans, got.PlansSource, want)
	}
	if want := filepath.Join(paths.ConfigDir(), "plans", "widget", "drafts"); got.Drafts != want {
		t.Fatalf("Drafts = %q; want %q", got.Drafts, want)
	}
	if want := filepath.Join(paths.ConfigDir(), "plans", "widget", "handoffs"); got.Handoffs != want {
		t.Fatalf("Handoffs = %q; want %q", got.Handoffs, want)
	}
}

func TestRepoNameSources(t *testing.T) {
	tests := []struct {
		name, folder, config, want string
	}{
		{"scp-style origin", "clone", "[remote \"origin\"]\n\turl = git@devhost:team/widget.git\n", "widget"},
		{"https origin with slash", "clone", "[remote \"origin\"]\n\turl = https://devhost/team/gadget/\n", "gadget"},
		{"only a non-origin remote", "my-checkout", "[remote \"upstream\"]\n\turl = https://devhost/team/other.git\n", "my-checkout"},
		{"no remotes", "plain-checkout", "[core]\n\tbare = false\n", "plain-checkout"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := paths.RepoName(newCheckout(t, tc.folder, tc.config)); got != tc.want {
				t.Fatalf("RepoName = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestRepoNameLinkedWorktreeSharesMainCheckout(t *testing.T) {
	main := newCheckout(t, "main-repo", "[core]\n\tbare = false\n")
	lanes := t.TempDir()
	lane := filepath.Join(lanes, "lane-7")
	laneGit := filepath.Join(main, ".git", "worktrees", "lane-7")
	writeFile(t, filepath.Join(laneGit, "commondir"), "../..\n")
	writeFile(t, filepath.Join(lane, ".git"), "gitdir: "+laneGit+"\n")

	if got := paths.RepoName(lane); got != "main-repo" {
		t.Fatalf("RepoName(worktree) = %q; want the main checkout's name %q", got, "main-repo")
	}
}

func TestRepoNameOutsideRepository(t *testing.T) {
	isolate(t)
	if got := paths.RepoName(""); got != "home" {
		t.Fatalf("RepoName(\"\") = %q; want %q", got, "home")
	}
	// A directory without .git still files under its own folder name.
	if got := paths.RepoName(filepath.Join(t.TempDir(), "scratch")); got != "scratch" {
		t.Fatalf("RepoName(non-repo dir) = %q; want %q", got, "scratch")
	}
	got := paths.ResolvePlans("", "", "", nil)
	if want := filepath.Join(paths.ConfigDir(), "plans", "home"); got.Plans != want {
		t.Fatalf("Plans = %q; want %q", got.Plans, want)
	}
}
