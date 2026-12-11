package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/dispatch/plan"
	"github.com/edotau/claude-code/internal/verb"
)

func TestPlanReadyOwnershipOverlapAndRunDryRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "2026-12-11-demo.md")
	src := "---\nid: 2026-12-11-demo\ntitle: Demo\n---\n" +
		"- [ ] 1.1 First\n```yaml\nowns: [internal/a/]\n```\n" +
		"- [ ] 1.2 Second\n```yaml\nowns: [internal/a/foo.go]\n```\n" +
		"- [ ] 1.3 Parallel\n```yaml\nowns: [internal/b/]\n```\n"
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := plan.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	ready := plan.Ready(doc)
	if len(ready) != 2 || ready[0].ID != "1.1" || ready[1].ID != "1.3" {
		t.Fatalf("plan.Ready (with overlap) = %+v, want [1.1 1.3]", ready)
	}
	var out, errBuf bytes.Buffer
	code := runPlanRun(t.Context(), []string{"--dry-run", "--format", "json", path}, verb.IO{Out: &out, Err: &errBuf})
	if code != verb.ExitOK {
		t.Fatalf("plan run --dry-run = %d, err=%s", code, errBuf.String())
	}
	var prev planRunPreview
	if err := json.Unmarshal(out.Bytes(), &prev); err != nil {
		t.Fatalf("decode preview: %v (%s)", err, out.String())
	}
	if prev.Orders != 3 || len(prev.Waves) != 2 || len(prev.Ready) != 2 {
		t.Fatalf("preview = %+v, want 3 orders, 2 waves, 2 ready", prev)
	}
}
