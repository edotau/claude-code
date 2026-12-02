package memory

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/edotau/claude-code/internal/platform/paths"
)

// A messy registry (blank, duplicate, trailing slash, CRLF, relative, gone) keeps only the real absolute dirs.
func TestUpdateSandboxRegistryTidiesMessyFile(t *testing.T) {
	tempConfig(t)
	a, b, c := t.TempDir(), t.TempDir(), t.TempDir()
	gone := filepath.Join(t.TempDir(), "gone")
	write(t, SandboxRegistry(), "\n"+a+"\n\n"+a+"\n"+b+"/\n.\n"+c+"\r\n"+gone+"\n")
	live, err := UpdateSandboxRegistry("")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, d := range live {
		got[filepath.Clean(d)] = true
	}
	if want := map[string]bool{a: true, b: true, c: true}; len(live) != 3 || !reflect.DeepEqual(got, want) {
		t.Fatalf("live = %q, want one entry each of %q", live, []string{a, b, c})
	}
	data, err := os.ReadFile(SandboxRegistry())
	if err != nil || string(data) != strings.Join(live, "\n")+"\n" {
		t.Errorf("registry rewritten as %q (%v), want the live entries one per line, no blanks", data, err)
	}
}

func TestSandboxCopiesTheOneBankAndWritesNoOrigins(t *testing.T) {
	tempConfig(t)
	rels := []string{"progress.md", "topic.md", "reports--r.md", "reports--bundle--sub--review.md", "waves--plan--state.json"}
	for _, rel := range rels {
		write(t, filepath.Join(paths.MemoryStoreDir(), rel), "x")
	}
	res, err := Sandbox(SandboxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(res.Dir) })
	mem := filepath.Join(res.Dir, "memory")
	for _, rel := range rels {
		if !statOK(filepath.Join(mem, rel)) {
			t.Errorf("sandbox lacks %s", rel)
		}
	}
	if len(res.Stores) != 1 || res.Stores[0].Key != stateKey() {
		t.Errorf("sandbox stores = %+v, want the one bank", res.Stores)
	}
}
