//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd || windows

package codemode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/workflow"
)

type lockProbe struct {
	Cwd       string
	Writes    []string
	File      string
	Exclusive bool
	Hold      bool
}

func (p lockProbe) acquire(ctx context.Context) (func(), error) {
	if p.File == "" {
		return acquireProcessLocks(ctx, p.Cwd, p.Writes)
	}
	f, err := flockCtx(ctx, p.File, p.Exclusive)
	if err != nil {
		return nil, err
	}
	return func() { _ = f.Close() }, nil
}

func TestLockProcessHelper(t *testing.T) {
	raw := os.Getenv("CODEMODE_LOCK_PROBE")
	if raw == "" {
		return
	}
	var probe lockProbe
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	release, err := probe.acquire(ctx)
	if errors.Is(err, context.DeadlineExceeded) {
		fmt.Println("blocked")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	fmt.Println("acquired")
	if probe.Hold {
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
	}
}

type lockProcess struct {
	cmd  *exec.Cmd
	in   io.WriteCloser
	once sync.Once
	err  error
}

func (p *lockProcess) stop(kill bool) error {
	p.once.Do(func() {
		_ = p.in.Close()
		if kill {
			_ = p.cmd.Process.Kill()
		}
		p.err = p.cmd.Wait()
	})
	return p.err
}

func startLockProbe(t *testing.T, probe lockProbe, want string) *lockProcess {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestLockProcessHelper$")
	raw, err := json.Marshal(probe)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(), "CODEMODE_LOCK_PROBE="+string(raw))
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &lockProcess{cmd: cmd, in: in}
	t.Cleanup(func() { _ = p.stop(true) })
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil || line != want+"\n" {
		t.Fatalf("lock helper: got %q, want %q: %v", line, want, err)
	}
	if !probe.Hold {
		if err := p.stop(false); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

func TestFileLocksAcrossProcesses(t *testing.T) {
	for _, exclusive := range []bool{false, true} {
		t.Run(fmt.Sprintf("exclusive=%t", exclusive), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "nested", "lease.lock")
			holder := startLockProbe(t, lockProbe{File: path, Exclusive: exclusive, Hold: true}, "acquired")
			shared := "acquired"
			if exclusive {
				shared = "blocked"
			}
			startLockProbe(t, lockProbe{File: path}, shared)
			startLockProbe(t, lockProbe{File: path, Exclusive: true}, "blocked")
			if err := holder.stop(false); err != nil {
				t.Fatal(err)
			}
			startLockProbe(t, lockProbe{File: path, Exclusive: true}, "acquired")
		})
	}
}

func TestProcessLocksAcrossProcesses(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cwd := t.TempDir()
	for _, tc := range []struct {
		name, held, requested, want string
	}{
		{"same-path", "a", "a", "blocked"},
		{"disjoint-paths", "a", "b", "acquired"},
		{"repo-writer", ".", "a", "blocked"},
		{"repo-reader", "a", ".", "blocked"},
		{"same-mutex", "lock:one", "lock:one", "blocked"},
		{"disjoint-mutexes", "lock:one", "lock:two", "acquired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			holder := startLockProbe(t, lockProbe{Cwd: cwd, Writes: []string{tc.held}, Hold: true}, "acquired")
			startLockProbe(t, lockProbe{Cwd: cwd, Writes: []string{tc.requested}}, tc.want)
			if err := holder.stop(false); err != nil {
				t.Fatal(err)
			}
			startLockProbe(t, lockProbe{Cwd: cwd, Writes: []string{tc.requested}}, "acquired")
		})
	}
}

func TestProcessLocksReleaseOnOwnerDeath(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	probe := lockProbe{Cwd: t.TempDir(), Writes: []string{".", workflow.ExclusiveLockPrefix + "owner"}, Hold: true}
	holder := startLockProbe(t, probe, "acquired")
	probe.Hold = false
	startLockProbe(t, probe, "blocked")
	if err := holder.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = holder.stop(false)
	startLockProbe(t, probe, "acquired")
}

func TestProcessLocksCancellationReleasesPartialAcquisition(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cwd := t.TempDir()
	holder := startLockProbe(t, lockProbe{Cwd: cwd, Writes: []string{"z"}, Hold: true}, "acquired")
	ctx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	release, err := acquireProcessLocks(ctx, cwd, []string{"a", "z"})
	if release != nil {
		release()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("contended multi-lock acquisition: %v", err)
	}
	startLockProbe(t, lockProbe{Cwd: cwd, Writes: []string{"a"}}, "acquired")
	if err := holder.stop(false); err != nil {
		t.Fatal(err)
	}
	release, err = acquireProcessLocks(t.Context(), cwd, []string{"."})
	if err != nil {
		t.Fatal(err)
	}
	release()
	release()
	startLockProbe(t, lockProbe{Cwd: cwd, Writes: []string{"."}}, "acquired")
}

func TestProcessLocksNestedAcquisition(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	cwd := t.TempDir()
	release, err := acquireProcessLocks(t.Context(), cwd, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	inner, err := acquireProcessLocks(t.Context(), cwd, []string{"b"})
	if err != nil {
		t.Fatal(err)
	}
	inner()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	inner, err = acquireProcessLocks(ctx, cwd, []string{"a"})
	if inner != nil {
		inner()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("same-lock nesting must remain exclusive: %v", err)
	}
}
