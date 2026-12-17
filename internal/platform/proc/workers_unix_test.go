//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package proc_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

func TestWorkerProcess(t *testing.T) {
	dir := os.Getenv("PROC_WORKER_HELPER")
	if dir == "" {
		return
	}
	count, err := strconv.Atoi(os.Getenv("PROC_WORKER_COUNT"))
	if err != nil {
		t.Fatal(err)
	}
	for range count {
		release, err := proc.AcquireWorker(context.Background(), dir)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	fmt.Println("ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

func TestNestedWorkerProcess(t *testing.T) {
	dir := os.Getenv("PROC_NESTED_HELPER")
	if dir == "" {
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	res, err := proc.RunScript(ctx, dir, proc.ScriptSpec{Interpreter: "/bin/sh", Args: []string{"-c", "echo nested-ok"}})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Print(string(res.Stdout))
}

func TestNestedScriptInheritsActiveAdmission(t *testing.T) {
	t.Setenv("CLAUDE_CODE_WORKER_SCOPE", "stale-parent-scope")
	dir := t.TempDir()
	holdWorkers(t, dir, proc.WorkerLimit()-1)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	spec := proc.ScriptSpec{Interpreter: os.Args[0], Args: []string{"-test.run=^TestNestedWorkerProcess$"},
		Env: append(os.Environ(), "PROC_NESTED_HELPER="+dir)}
	res, err := proc.RunScript(ctx, dir, spec)
	if err != nil || !strings.Contains(string(res.Stdout), "nested-ok") {
		t.Fatalf("nested script blocked behind its parent: %v stdout=%s stderr=%s", err, res.Stdout, res.Stderr)
	}
}

func TestExpiredWorkerScopeCannotBorrowReusedSlot(t *testing.T) {
	dir := t.TempDir()
	res, err := proc.RunScript(t.Context(), dir, proc.ScriptSpec{
		Interpreter: "/bin/sh", Args: []string{"-c", `printf '%s' "$CLAUDE_CODE_WORKER_SCOPE"`},
	})
	if err != nil || len(res.Stdout) == 0 {
		t.Fatalf("read admission scope: %v %s", err, res.Stderr)
	}
	holdWorkers(t, dir, proc.WorkerLimit())
	t.Setenv("CLAUDE_CODE_WORKER_SCOPE", string(res.Stdout))
	assertWorkerBlocked(t, dir)
}

func startWorkerProcess(t *testing.T, dir string, count int) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestWorkerProcess$")
	cmd.Env = append(os.Environ(), "PROC_WORKER_HELPER="+dir, "PROC_WORKER_COUNT="+strconv.Itoa(count))
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdin.Close(); _ = cmd.Process.Kill(); _ = cmd.Wait() })
	ready := make(chan string, 1)
	go func() { line, _ := bufio.NewReader(out).ReadString('\n'); ready <- line }()
	select {
	case line := <-ready:
		if line != "ready\n" {
			t.Fatalf("worker helper: %q", line)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("worker helper did not become ready")
	}
	return cmd
}

func holdWorkers(t *testing.T, dir string, n int) func() {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var releases []func()
	var once sync.Once
	releaseAll := func() {
		once.Do(func() {
			for _, release := range releases {
				release()
			}
		})
	}
	t.Cleanup(releaseAll)
	for range n {
		release, err := proc.AcquireWorker(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		releases = append(releases, release)
	}
	return releaseAll
}

func TestWorkersAcrossProcessesAndOwnerDeath(t *testing.T) {
	dir := t.TempDir()
	startWorkerProcess(t, dir, 0)
	startWorkerProcess(t, dir, 0)
	a := startWorkerProcess(t, dir, proc.WorkerLimit()/2)
	b := startWorkerProcess(t, dir, proc.WorkerLimit()-proc.WorkerLimit()/2)
	assertWorkerBlocked(t, dir)
	if err := a.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = a.Wait()
	release := holdWorkers(t, dir, proc.WorkerLimit()/2)
	assertWorkerBlocked(t, dir)
	release()
	if err := b.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = b.Wait()
	holdWorkers(t, dir, proc.WorkerLimit())()
	files, err := os.ReadDir(filepath.Join(dir, "codemode", "workers"))
	if err != nil || len(files) != proc.WorkerLimit() {
		t.Fatalf("bounded slot files: count=%d err=%v", len(files), err)
	}
	t.Logf("%d active slots shared across two owners; two idle processes did not reduce capacity", proc.WorkerLimit())
}

func assertWorkerBlocked(t *testing.T, dir string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	release, err := proc.AcquireWorker(ctx, dir)
	if release != nil {
		release()
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("saturated budget: %v", err)
	}
}

func TestWorkerCancellationAndIdempotentRelease(t *testing.T) {
	dir := t.TempDir()
	releaseAll := holdWorkers(t, dir, proc.WorkerLimit())
	assertWorkerBlocked(t, dir)
	releaseAll()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := proc.AcquireWorker(ctx, dir); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-canceled acquire: %v", err)
	}
	release, err := proc.AcquireWorker(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	for range 16 {
		group.Go(release)
	}
	group.Wait()
	holdWorkers(t, dir, proc.WorkerLimit())()
}

func TestRunScriptWaitCancellationDoesNotStart(t *testing.T) {
	dir := t.TempDir()
	holdWorkers(t, dir, proc.WorkerLimit())
	marker := filepath.Join(t.TempDir(), "started")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	res, err := proc.RunScript(ctx, dir, proc.ScriptSpec{
		Interpreter: "sh", Args: []string{"-c", `echo started > "$1"`, "sh", marker},
	})
	if !errors.Is(err, context.DeadlineExceeded) || res.ExitCode != -1 {
		t.Fatalf("waiting script: %+v, %v", res, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("script started while saturated: %v", err)
	}
}

func TestRunScriptCancellationKillsGroupAndReturnsCapacity(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "pids")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := proc.RunScript(ctx, dir, proc.ScriptSpec{Interpreter: "sh", Args: []string{
			"-c", `sleep 60 & child=$!; trap 'kill "$child"; wait "$child"; exit' TERM; printf '%s %s\n' "$$" "$child" > "$1"; wait`, "sh", marker,
		}})
		done <- err
	}()
	pids := waitScriptPIDs(t, marker)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("script cancellation did not finish")
	}
	for _, pid := range pids {
		if !proc.PIDDead(pid) {
			t.Errorf("process %d survived cancellation", pid)
		}
	}
	holdWorkers(t, dir, proc.WorkerLimit())()
}

func waitScriptPIDs(t *testing.T, path string) []int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		fields := strings.Fields(string(raw))
		if err == nil && len(fields) == 2 {
			var pids []int
			for _, field := range fields {
				pid, err := strconv.Atoi(field)
				if err != nil {
					t.Fatal(err)
				}
				pids = append(pids, pid)
			}
			return pids
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("script did not write its process IDs")
	return nil
}
