package worktree

import (
	"slices"
	"testing"
)

func TestGitEnvTakesNoOptionalLocks(t *testing.T) {
	if !slices.Contains(gitEnv(), "GIT_OPTIONAL_LOCKS=0") {
		t.Fatal("gitEnv() leaves git free to take index.lock on a read")
	}
}
