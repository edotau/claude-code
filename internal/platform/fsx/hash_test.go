package fsx_test

import (
	"path/filepath"
	"testing"

	"github.com/edotau/claude-code/internal/platform/fsx"
)

func TestSHA256BytesMatchesFileDigest(t *testing.T) {
	data := []byte("abc")
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" // FIPS 180-2 vector

	if got := fsx.SHA256Bytes(data); got != want {
		t.Fatalf("SHA256Bytes = %s; want %s", got, want)
	}
	path := filepath.Join(t.TempDir(), "blob")
	if err := fsx.WriteAtomic(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := fsx.SHA256File(path)
	if err != nil || got != want {
		t.Fatalf("SHA256File = %s, %v; want %s", got, err, want)
	}
	if fsx.SHA256Bytes([]byte("abd")) == want {
		t.Fatal("different input hashed to the same digest")
	}
	if _, err := fsx.SHA256File(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("SHA256File on a missing file succeeded; want an error")
	}
}
