//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows

package fsx

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLockFileClosedHandle(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "closed.lock"))
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := LockFile(ctx, file, true); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("closed handle should fail without polling: %v", err)
	}
}

func TestLockFileReadOnlyHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "read.lock")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := LockFile(ctx, file, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled read lock: %v", err)
	}
	if err := LockFile(t.Context(), file, false); err != nil {
		t.Fatal(err)
	}
}
