//go:build unix

package daemon

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/proxy/ladder"
)

type handoffStubSessions struct{}

func (handoffStubSessions) Validate(string) (auth.SessionClaims, error) {
	return auth.SessionClaims{Agent: route.AgentClaude}, nil
}
func (handoffStubSessions) Count() int { return 1 }

type handoffStubPlanner struct{}

func (handoffStubPlanner) Plan(context.Context, PlanInput) (route.RoutePlan, error) {
	return route.RoutePlan{Hops: []route.Hop{{N: 1, Role: route.HopLead, Route: route.Resolved{
		Provider: route.ProviderAnthropic, Profile: "api", Model: "claude-sonnet-5-5", Wire: route.WireAnthropic,
	}}}}, nil
}

type streamingStubWalker struct {
	tag       string
	chunkGate <-chan struct{}
	entered   chan struct{}
}

func (w *streamingStubWalker) Serve(ctx context.Context, _ ladder.Call, rw http.ResponseWriter) ladder.Result {
	rw.Header().Set("Content-Type", "text/event-stream")
	rw.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprintf(rw, "%s-chunk-1\n", w.tag)
	if f, ok := rw.(http.Flusher); ok {
		f.Flush()
	}
	if w.entered != nil {
		close(w.entered)
	}
	if w.chunkGate != nil {
		select {
		case <-w.chunkGate:
		case <-ctx.Done():
			return ladder.Result{}
		}
	}
	_, _ = fmt.Fprintf(rw, "%s-chunk-2-done\n", w.tag)
	if f, ok := rw.(http.Flusher); ok {
		f.Flush()
	}
	return ladder.Result{}
}

type staticSecretSource struct{}

func (staticSecretSource) ListSecrets() ([]string, error) { return []string{"K"}, nil }
func (staticSecretSource) GetSecret(context.Context, string) (string, error) {
	return "supersecret12345", nil
}

func TestZeroDowntimeListenerHandoffHelperProcess(t *testing.T) {
	if os.Getenv("TEST_PROXY_HANDOFF_CHILD") != "1" {
		return
	}
	inherited, err := ClaimInheritedListener()
	if err != nil || inherited == nil {
		os.Exit(2)
	}
	if os.Getenv(InheritListenerFDEnv) != "" {
		os.Exit(3)
	}
	stateDir := os.Getenv("TEST_PROXY_STATE_DIR")
	addr := os.Getenv("TEST_PROXY_ADDR")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	mask, err := NewMaskServer(filepath.Join(stateDir, "m.sock"), staticSecretSource{})
	if err != nil {
		os.Exit(4)
	}
	srv, err := New(Config{
		Addr: addr, Listener: inherited, StateDir: stateDir, BuildStamp: "v2", ExeHash: "hash-v2",
		Walker: &streamingStubWalker{tag: "v2"}, Planner: handoffStubPlanner{}, Sessions: handoffStubSessions{},
		Mask: mask,
	})
	if err != nil {
		os.Exit(5)
	}
	if err := srv.Listen(ctx); err != nil {
		os.Exit(6)
	}
	_ = srv.Serve(ctx)
	os.Exit(0)
}

func TestZeroDowntimeListenerHandoffAndBackgroundDrain(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "pxfd-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	var spawns atomic.Int32
	var failNext atomic.Bool
	failNext.Store(true)

	gate, entered, srv1, srv1Done, addr := startV1HandoffDaemon(t, dir, &spawns, &failNext)
	assertFailedHandoffRecoversEndpoints(t, dir, addr)

	failNext.Store(false)
	streamResp, reader := openInflightStream(t, addr, entered)
	defer func() { _ = streamResp.Body.Close() }()

	stopHammer, hammerErrs := startZeroGapHealthHammer(addr)
	childPID := assertIdempotentConcurrentHandoff(t, srv1, &spawns)
	t.Cleanup(func() {
		if p, ferr := os.FindProcess(childPID); ferr == nil {
			_ = p.Kill()
		}
	})
	srv1.Retire()

	life := &Lifecycle{StateDir: dir}
	assertV2ServingWhileV1Drains(t, life, addr, childPID)
	close(gate)
	assertV1StreamCompletesAndMaskSurvives(t, reader, srv1Done, filepath.Join(dir, "m.sock"))
	stopHammer()
	if errs := hammerErrs.Load(); errs != 0 {
		t.Fatalf("observed %d connection or 503 errors during listener handoff, want 0", errs)
	}
}

func assertFailedHandoffRecoversEndpoints(t *testing.T, dir, addr string) {
	t.Helper()
	life := &Lifecycle{StateDir: dir}
	_, err := life.Handoff(context.Background(), HandoffRequest{})
	if err == nil || errors.Is(err, ErrHandoffUnsupported) || !strings.Contains(err.Error(), "simulated child boot failure") {
		t.Fatalf("failed handoff error = %v, want exact JSON spawn error", err)
	}
	waitHealthyBuild(t, life, addr, "v1")
	if _, statErr := os.Lstat(filepath.Join(dir, "m.sock")); statErr != nil {
		t.Fatalf("m.sock not recovered after failed handoff: %v", statErr)
	}
}

func assertIdempotentConcurrentHandoff(t *testing.T, srv *Server, spawns *atomic.Int32) int {
	t.Helper()
	before := spawns.Load()
	var wg sync.WaitGroup
	pids := make([]int, 2)
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			pids[idx], errs[idx] = srv.Handoff(context.Background())
		}(i)
	}
	wg.Wait()
	if errs[0] != nil || errs[1] != nil || pids[0] <= 0 || pids[0] != pids[1] {
		t.Fatalf("concurrent Handoff = (%v, %v), want identical positive pid", pids, errs)
	}
	if got := spawns.Load() - before; got != 1 {
		t.Fatalf("SpawnReplacement ran %d times across 2 concurrent Handoff calls, want 1", got)
	}
	return pids[0]
}

func startV1HandoffDaemon(
	t *testing.T, dir string, spawns *atomic.Int32, failNext *atomic.Bool,
) (chan struct{}, chan struct{}, *Server, chan error, string) {
	t.Helper()
	gate := make(chan struct{})
	entered := make(chan struct{})
	sockPath := filepath.Join(dir, "m.sock")
	mask, err := NewMaskServer(sockPath, staticSecretSource{})
	if err != nil {
		t.Fatal(err)
	}
	var srv *Server
	srv, err = New(Config{
		Addr: "127.0.0.1:0", StateDir: dir, BuildStamp: "v1", ExeHash: "hash-v1",
		Walker:  &streamingStubWalker{tag: "v1", chunkGate: gate, entered: entered},
		Planner: handoffStubPlanner{}, Sessions: handoffStubSessions{}, Mask: mask,
		SpawnReplacement: func(ctx context.Context, lf *os.File) (int, error) {
			spawns.Add(1)
			if failNext.Load() {
				_ = os.Remove(sockPath)
				_ = os.Remove(StatePath(dir))
				return 0, errors.New("simulated child boot failure")
			}
			return spawnHelperChild(ctx, dir, srv.Addr(), lf)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := srv.Listen(ctx); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- srv.Serve(ctx) }()
	waitHealthyBuild(t, &Lifecycle{StateDir: dir}, srv.Addr(), "v1")
	return gate, entered, srv, done, srv.Addr()
}

func spawnHelperChild(ctx context.Context, dir, addr string, lf *os.File) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 0, err
	}
	cmd := exec.Command(exe, "-test.run=^TestZeroDowntimeListenerHandoffHelperProcess$")
	cmd.ExtraFiles = []*os.File{lf}
	cmd.Env = append(os.Environ(),
		"TEST_PROXY_HANDOFF_CHILD=1",
		"TEST_PROXY_STATE_DIR="+dir,
		"TEST_PROXY_ADDR="+addr,
		InheritListenerFDEnv+"=3",
	)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	go func() { _ = cmd.Wait() }()
	life := &Lifecycle{StateDir: dir}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st, serr := life.Status(ctx); serr == nil && st.Healthy && st.State.PID == pid {
			return pid, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return 0, errors.New("child daemon did not become healthy")
}

func openInflightStream(t *testing.T, addr string, entered <-chan struct{}) (*http.Response, *bufio.Reader) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/messages", bytes.NewBufferString(`{"model":"claude-sonnet-5-5","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-api-key", "tok")
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	<-entered
	r := bufio.NewReader(resp.Body)
	line1, err := r.ReadString('\n')
	if err != nil || strings.TrimSpace(line1) != "v1-chunk-1" {
		t.Fatalf("stream chunk 1 = (%q, %v), want v1-chunk-1", line1, err)
	}
	return resp, r
}

func startZeroGapHealthHammer(addr string) (func(), *atomic.Int64) {
	stop := make(chan struct{})
	done := make(chan struct{})
	errs := &atomic.Int64{}
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			resp, err := client.Get("http://" + addr + "/healthz")
			if err != nil {
				errs.Add(1)
				continue
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs.Add(1)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return func() { close(stop); <-done }, errs
}

func assertV2ServingWhileV1Drains(t *testing.T, life *Lifecycle, addr string, childPID int) {
	t.Helper()
	waitHealthyBuild(t, life, addr, "v2")
	st, err := life.Status(context.Background())
	if err != nil || !st.Healthy || st.State.PID != childPID {
		t.Fatalf("status after handoff = (%+v, %v), want healthy child pid %d", st, err, childPID)
	}
}

func assertV1StreamCompletesAndMaskSurvives(t *testing.T, r *bufio.Reader, srv1Done <-chan error, sockPath string) {
	t.Helper()
	rest, err := io.ReadAll(r)
	if err != nil || strings.TrimSpace(string(rest)) != "v1-chunk-2-done" {
		t.Fatalf("drained stream tail = (%q, %v), want v1-chunk-2-done", string(rest), err)
	}
	select {
	case serr := <-srv1Done:
		if serr != nil {
			t.Fatalf("v1 Serve returned error after drain: %v", serr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("v1 daemon did not exit promptly once inflight reached 0")
	}
	if _, err := os.Lstat(sockPath); err != nil {
		t.Fatalf("v2 mask.sock disappeared after v1 drained: %v", err)
	}
}

func waitHealthyBuild(t *testing.T, life *Lifecycle, addr, wantBuild string) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if st, err := life.Status(context.Background()); err == nil && st.Healthy && st.Health != nil && st.Health.BuildStamp == wantBuild {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("daemon on %s did not reach build %q", addr, wantBuild)
}
