package statusline

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadStateAndRunIsolated(t *testing.T) {
	t.Setenv("COLUMNS", "120")
	t.Setenv("NO_COLOR", "1")
	dir := t.TempDir()
	st := Read(context.Background(), dir)
	if st.HasLedger || st.Proxy.Present || st.Proxy.Status != "off" {
		t.Fatalf("Read empty dir = %+v", st)
	}
	if err := os.WriteFile(filepath.Join(dir, "proxy.json"), []byte("{bad json"), 0o600); err != nil {
		t.Fatal(err)
	}
	st = Read(context.Background(), dir)
	if !st.Proxy.Present || st.Proxy.Alive || st.Proxy.Status != "down" {
		t.Fatalf("Read corrupt proxy.json = %+v", st)
	}

	var out bytes.Buffer
	err := Run(context.Background(), strings.NewReader(`{"model":{"id":"test-model"}}`), &out, dir)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "test-model") || !strings.Contains(out.String(), "proxy:down") {
		t.Fatalf("Run output = %q", out.String())
	}
}
