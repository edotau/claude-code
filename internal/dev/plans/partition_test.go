package plans

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// partitionTree writes one Go file per name ("a/x.go") under a fresh root.
func partitionTree(t *testing.T, files ...string) string {
	t.Helper()
	root := t.TempDir()
	for _, f := range files {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("package p\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestPartitionOneDirectoryIsDirect(t *testing.T) {
	root := partitionTree(t, "a/1.go", "a/2.go", "a/3.go", "a/4.go", "a/5.go", "a/6.go", "a/7.go")
	res, err := Partition(root, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != "direct" || res.Counts.Files != 7 || len(res.Partitions) != 1 {
		t.Errorf("seven files in one package: %+v, want direct with one partition", res)
	}
}

func TestPartitionSwarmRendersRequestedDirectories(t *testing.T) {
	root := partitionTree(t, "a/x.go", "a/y.go", "b/z.go", "c/w.go")
	res, err := Partition(root, []string{"a", "b", "c"})
	if err != nil {
		t.Fatal(err)
	}
	text, err := res.Render()
	if err != nil {
		t.Fatal(err)
	}
	if res.Mode != "swarm" || len(res.Partitions) != 3 || !strings.Contains(text, "owns: ./a\n") {
		t.Errorf("three packages: mode %q, %d partitions, rendered:\n%s\nwant swarm, 3, each owning its directory",
			res.Mode, len(res.Partitions), text)
	}
}

func TestPartitionNamedFilesNeverWidenToDirectories(t *testing.T) {
	root := partitionTree(t, "a/x.go", "a/y.go", "b/z.go", "c/w.go")
	res, err := Partition(root, []string{"a/x.go", "b/z.go", "c/w.go"})
	if err != nil {
		t.Fatal(err)
	}
	text, err := res.Render()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "owns: ./a/x.go\n") || strings.Contains(text, "owns: ./a\n") {
		t.Errorf("rendered:\n%s\nwant a/x.go owned as a file: a/y.go was not asked for", text)
	}
}

func TestPartitionCapsAtFiveDisjointPartitions(t *testing.T) {
	root := partitionTree(t, "a/1.go", "b/1.go", "c/1.go", "d/1.go", "e/1.go", "f/1.go", "g/1.go", "g/2.go")
	res, err := Partition(root, []string{"a", "b", "c", "d", "e", "f", "g"})
	if err != nil {
		t.Fatal(err)
	}
	owned := map[string]bool{}
	for _, p := range res.Partitions {
		for _, f := range p.Owns {
			if owned[f] {
				t.Errorf("%s is owned by two partitions", f)
			}
			owned[f] = true
		}
	}
	if len(res.Partitions) > 5 || len(owned) != 8 {
		t.Errorf("%d partitions owning %d files, want at most 5 owning all 8", len(res.Partitions), len(owned))
	}
}

func TestPartitionRefusesPathsOutsideTheRepo(t *testing.T) {
	root := partitionTree(t, "a/x.go")
	for _, in := range [][]string{nil, {"../x"}, {"/etc"}, {"missing"}} {
		if _, err := Partition(root, in); err == nil {
			t.Errorf("Partition(%v) was accepted", in)
		}
	}
}

func TestPartitionSkipsDotfiles(t *testing.T) {
	root := partitionTree(t, "a/x.go", "a/.DS_Store", "b/y.go")
	res, err := Partition(root, []string{"a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Counts.Files != 2 {
		t.Errorf("files = %d, want 2", res.Counts.Files)
	}
	for _, owns := range res.LeafOwns() {
		for _, o := range owns {
			if strings.Contains(o, "/.") {
				t.Errorf("dotfile in owns: %q", o)
			}
		}
	}
}
