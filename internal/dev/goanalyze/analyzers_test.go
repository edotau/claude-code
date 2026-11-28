package goanalyze

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The analyzer table and the editor's .golangci.yml must enable the same linters, or the two tools disagree.
func TestConfigDriftAgainstRepoConfig(t *testing.T) {
	missing, extra, err := ConfigDrift(filepath.Join("..", "..", "..", ".golangci.yml"))
	if err != nil || len(missing) != 0 || len(extra) != 0 {
		t.Fatalf("drift with .golangci.yml: missing %v, extra %v, err %v", missing, extra, err)
	}
	cfg := filepath.Join(t.TempDir(), "c.yml")
	body := "linters:\n  default: none\n  enable:\n    - errcheck\n    - gosec\n  settings:\n    x:\n      - notalinter\n"
	if err := os.WriteFile(cfg, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	missing, extra, err = ConfigDrift(cfg)
	if err != nil || !slices.Equal(missing, []string{"gosec"}) || slices.Contains(extra, "errcheck") || len(extra) != len(Linters)-1 {
		t.Fatalf("drift with a changed config: missing %v, extra %v, err %v", missing, extra, err)
	}
}
