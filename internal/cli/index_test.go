package cli

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/agent/instruction"
)

// A lane cwd once rooted verb links at the lane while doctor judged ~/.claude, so docs/INDEX.md read as stale.
func TestCommandIndexRowsFollowTheGivenRoot(t *testing.T) {
	root := filepath.Join(t.TempDir(), "elsewhere")
	rows := commandIndexRows(root)
	if len(rows) == 0 {
		t.Fatal("no verb rows")
	}
	for _, r := range rows {
		if r.File != "" && !strings.HasPrefix(r.File, root+string(filepath.Separator)) {
			t.Fatalf("verb %q file %s is not under root %s", r.Need, r.File, root)
		}
	}
	if md := instruction.Markdown(root, rows); strings.Contains(md, "(../../") {
		t.Fatalf("verb link leaves the root:\n%s", md)
	}
}
