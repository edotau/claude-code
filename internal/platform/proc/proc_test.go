package proc_test

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestScrubEnv(t *testing.T) {
	env := []string{
		"PATH=/usr/bin",
		"SECRET_TOKEN=one",
		"KEEP_ME=1",
		"SECRET_KEEP=2",
		"DROP_ME=x",
		"KEEP_ME=3",
	}
	got := proc.ScrubEnv(env, proc.EnvRules{
		DropNames:    []string{"DROP_ME", "KEEP_ME"},
		DropPrefixes: []string{"SECRET_"},
		KeepNames:    []string{"KEEP_ME", "SECRET_KEEP"},
	})
	want := []string{
		"PATH=/usr/bin",
		"KEEP_ME=1",
		"SECRET_KEEP=2",
		"KEEP_ME=3",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ScrubEnv = %v, want %v", got, want)
	}
}

func TestRunAndLivenessGuards(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()

	res, err := proc.Run(canceled, proc.Spec{Name: "nonexistent"})
	if !errors.Is(err, context.Canceled) || res.ExitCode != -1 {
		t.Fatalf("Run(canceled) = (%+v, %v), want ExitCode -1 and context.Canceled", res, err)
	}
	res, err = proc.Run(context.Background(), proc.Spec{Name: filepath.Join(t.TempDir(), "missing-bin")})
	if err == nil || res.ExitCode != -1 {
		t.Fatalf("Run(missing) = (%+v, %v), want ExitCode -1 and error", res, err)
	}
	// Self-exec with -test.run=^$ exercises Run stdout and exit handling without external CLI tools.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	res, err = proc.Run(context.Background(), proc.Spec{
		Name: exe,
		Args: []string{"-test.run=^$"},
		Dir:  t.TempDir(),
	})
	if err != nil || res.ExitCode != 0 || !bytes.Contains(res.Stdout, []byte("PASS")) {
		t.Fatalf("Run(self) = (exit=%d, out=%q, err=%v)", res.ExitCode, res.Stdout, err)
	}
	if _, err := proc.Git(canceled, t.TempDir(), "status"); !errors.Is(err, context.Canceled) {
		t.Fatalf("Git(canceled) = %v, want context.Canceled", err)
	}
	if _, err := proc.GitNUL(canceled, t.TempDir(), "status", "-z"); !errors.Is(err, context.Canceled) {
		t.Fatalf("GitNUL(canceled) = %v, want context.Canceled", err)
	}
	if _, err := proc.StartTimeContext(context.Background(), 0); err == nil {
		t.Fatal("StartTimeContext(0) succeeded, want error")
	}
	if _, err := proc.StartTimeContext(canceled, os.Getpid()); err == nil {
		t.Fatal("StartTimeContext(canceled) succeeded, want error")
	}
	if proc.AliveContext(context.Background(), 0, "tok") || proc.AliveContext(context.Background(), os.Getpid(), "") ||
		proc.AliveContext(canceled, os.Getpid(), "tok") {
		t.Fatal("AliveContext reported alive on invalid or canceled inputs")
	}
}

func TestPeerUID(t *testing.T) {
	if uid, err := proc.PeerUID(nil); err == nil || uid != -1 {
		t.Fatalf("PeerUID(nil) = (%d, %v), want (-1, error)", uid, err)
	}
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return
	}
	sockPath := filepath.Join(t.TempDir(), "s")
	if len(sockPath) > 95 {
		t.Skipf("temp socket path too long for sun_path: %d bytes", len(sockPath))
	}
	addr := &net.UnixAddr{Name: sockPath, Net: "unix"}
	ln, err := net.ListenUnix("unix", addr)
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer func() { _ = ln.Close() }()
	client, err := net.DialUnix("unix", nil, addr)
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer func() { _ = client.Close() }()
	server, err := ln.AcceptUnix()
	if err != nil {
		t.Fatalf("AcceptUnix: %v", err)
	}
	defer func() { _ = server.Close() }()
	uid, err := proc.PeerUID(server)
	if err != nil || uid != os.Getuid() {
		t.Fatalf("PeerUID = (%d, %v), want (%d, nil)", uid, err, os.Getuid())
	}
}
