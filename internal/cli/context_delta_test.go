package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/verb"
)

func TestCLIDeltaSearchRecoversFullText(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	root := t.TempDir()
	path := filepath.Join(root, "facts.txt")
	if err := os.WriteFile(path, []byte(strings.Repeat("needle context line\n", 40)), 0600); err != nil {
		t.Fatal(err)
	}
	base := []string{"--db", filepath.Join(t.TempDir(), "context.db"), "--workdir", root,
		"--session", "cli-delta", "--path", path, "--format", "json"}
	var first string
	for i, delta := range []bool{true, true, false} {
		args := append([]string{}, base...)
		if delta {
			args = append(args, "--delta")
		}
		var out, stderr bytes.Buffer
		code := runCtxSearch(t.Context(), append(args, "needle"), verb.IO{Out: &out, Err: &stderr})
		var res memo.CtxSearchResult
		if code != verb.ExitOK || json.Unmarshal(out.Bytes(), &res) != nil || len(res.Hits) != 1 {
			t.Fatalf("search %d code=%d stdout=%s stderr=%s", i, code, out.String(), stderr.String())
		}
		if i == 0 {
			first = res.Hits[0].Snippet
		} else if i == 1 && !strings.HasPrefix(res.Hits[0].Snippet, "[unchanged ") {
			t.Fatalf("missing delta reference: %s", res.Hits[0].Snippet)
		} else if i == 2 && res.Hits[0].Snippet != first {
			t.Fatal("full text was not recovered")
		}
	}
}
