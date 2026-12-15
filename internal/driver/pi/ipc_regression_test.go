//go:build regression

package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/logx"
)

type ipcClient struct {
	conn net.Conn
	sc   *bufio.Scanner
	mu   sync.Mutex
}

func dialIPC(t *testing.T, path string) *ipcClient {
	t.Helper()
	conn, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("dial %s: %v", path, err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	sc := bufio.NewScanner(conn)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	return &ipcClient{conn: conn, sc: sc}
}

func (c *ipcClient) send(t *testing.T, id int64, op string, args any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"schema": 1, "id": id, "op": op, "args": args})
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.conn.Write(append(raw, '\n')); err != nil {
		t.Errorf("write frame %d: %v", id, err)
	}
}

type rawReply struct {
	Schema int             `json:"schema"`
	ID     int64           `json:"id"`
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result"`
	Error  string          `json:"error"`
}

func (c *ipcClient) replies(t *testing.T, n int) map[int64]rawReply {
	t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	out := make(map[int64]rawReply, n)
	for len(out) < n && c.sc.Scan() {
		var r rawReply
		if err := json.Unmarshal(c.sc.Bytes(), &r); err != nil {
			t.Fatalf("reply %q: %v", c.sc.Text(), err)
		}
		out[r.ID] = r
	}
	if len(out) < n {
		t.Fatalf("got %d replies, want %d (scan err %v)", len(out), n, c.sc.Err())
	}
	return out
}

// gate blocks every handler until released and records the peak number running at once.
type gate struct {
	inflight, peak atomic.Int64
	calls          atomic.Int64
	open           chan struct{}
}

func (g *gate) enter() {
	g.calls.Add(1)
	now := g.inflight.Add(1)
	for {
		old := g.peak.Load()
		if now <= old || g.peak.CompareAndSwap(old, now) {
			break
		}
	}
	<-g.open
	g.inflight.Add(-1)
}

func gatedHandlers(g *gate) IPCHandlers {
	return IPCHandlers{
		Hook: func(_ context.Context, a IPCHookArgs) (map[string]any, error) {
			g.enter()
			return map[string]any{"event": a.Event}, nil
		},
		Tool: func(_ context.Context, a IPCToolArgs) (IPCToolResult, error) {
			g.enter()
			return IPCToolResult{Text: "ran " + a.Name, IsError: a.Name == "fail"}, nil
		},
		Classify: func(_ context.Context, a IPCClassifyArgs) (jev.Answer, error) {
			g.enter()
			switch a.Text {
			case "yes":
				return jev.Answer{Noul: 0.9}, nil
			case "no":
				return jev.Answer{Noul: 0.1}, nil
			case "boom":
				return jev.Answer{}, errors.New("jev down")
			}
			return jev.Answer{Noul: 0.5}, nil
		},
	}
}

type ipcFrame struct {
	op   string
	args any
	want string
}

func ipcFrames() []ipcFrame {
	texts := []string{"yes", "no", "maybe", "boom"}
	answers := []string{`{"text":"true","band":"yes"}`, `{"text":"false","band":"no"}`,
		`{"text":"","band":"uncertain"}`, `{"text":"","band":"uncertain"}`}
	var frames []ipcFrame
	for i := range 4 {
		event := fmt.Sprintf("PreToolUse%d", i)
		frames = append(frames,
			ipcFrame{"hook", map[string]any{"event": event, "payload": map[string]any{}, "timeout_ms": 5000}, `{"event":"` + event + `"}`},
			ipcFrame{"tool", map[string]any{"name": "glob", "input": map[string]any{"pattern": "*.go"}}, `{"text":"ran glob","is_error":false}`},
			ipcFrame{"classify", map[string]any{"system": "s", "text": texts[i]}, answers[i]},
			ipcFrame{"jev", map[string]any{"system": "s", "text": "yes"}, answers[0]},
		)
	}
	return frames
}

// awaitPeak waits for the worker bound to fill, then a beat more so an unbounded mux would overshoot it.
func (g *gate) awaitPeak(bound int64) int64 {
	deadline := time.Now().Add(5 * time.Second)
	for g.inflight.Load() < bound && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	return g.peak.Load()
}

func TestIPCMuxRegression(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "spawned")
	hookBin := filepath.Join(dir, "hookd")
	if err := os.WriteFile(hookBin, []byte("#!/bin/sh\ntouch "+marker+"\necho '{}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := &gate{open: make(chan struct{})}
	sock := filepath.Join(dir, "s.sock")
	const workers = 4
	mux, err := NewIPCMux(sock, workers, gatedHandlers(g).withFallback(hookBin))
	if err != nil {
		t.Fatalf("NewIPCMux: %v", err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	if err := mux.Start(t.Context()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if info, err := os.Stat(sock); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %v (%v), want 0600", info.Mode().Perm(), err)
	}
	frames := ipcFrames()
	c := dialIPC(t, sock)
	var wg sync.WaitGroup
	for i, f := range frames {
		wg.Go(func() { c.send(t, int64(i+1), f.op, f.args) })
	}
	wg.Wait()
	if got := g.awaitPeak(workers); got != workers {
		t.Fatalf("peak in-flight handlers = %d, want exactly the %d-worker bound", got, workers)
	}
	close(g.open)
	got := c.replies(t, len(frames))
	for i, f := range frames {
		r := got[int64(i+1)]
		if !r.OK || r.Schema != 1 || string(r.Result) != f.want {
			t.Errorf("frame %d %s = ok=%v schema=%d result=%s err=%q, want %s", i+1, f.op, r.OK, r.Schema, r.Result, r.Error, f.want)
		}
	}
	if n := g.calls.Load(); n != int64(len(frames)) {
		t.Fatalf("handler calls = %d, want %d", n, len(frames))
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("hook binary ran with an injected Hook (stat err %v), want 0 subprocess spawns", err)
	}
}

func TestIPCMuxFailOpenRegression(t *testing.T) {
	sock := filepath.Join(t.TempDir(), "s.sock")
	mux, err := NewIPCMux(sock, 0, IPCHandlers{})
	if err != nil {
		t.Fatalf("NewIPCMux: %v", err)
	}
	t.Cleanup(func() { _ = mux.Close() })
	if err := mux.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	c := dialIPC(t, sock)
	c.send(t, 1, "hook", map[string]any{"event": "PostToolUse", "payload": map[string]any{}})
	c.send(t, 2, "tool", map[string]any{"name": "glob", "input": map[string]any{}})
	c.send(t, 3, "classify", map[string]any{"system": "", "text": "x"})
	c.send(t, 4, "ui", map[string]any{"method": "confirm", "id": "u1"})
	c.send(t, 5, "nope", nil)
	raw, _ := json.Marshal(map[string]any{"schema": 2, "id": 6, "op": "hook"})
	_, _ = c.conn.Write(append(raw, '\n'))
	got := c.replies(t, 6)
	want := map[int64]string{1: `{}`, 3: `{"text":"","band":"uncertain"}`, 4: `{"cancelled":true}`}
	for id, w := range want {
		if r := got[id]; !r.OK || string(r.Result) != w {
			t.Errorf("reply %d = %+v, want ok %s", id, r, w)
		}
	}
	var tool IPCToolResult
	if r := got[2]; !r.OK || json.Unmarshal(r.Result, &tool) != nil || !tool.IsError || !strings.Contains(string(r.Result), `"is_error":true`) {
		t.Errorf("nil Tool reply = %+v, want ok with is_error true", got[2])
	}
	for _, id := range []int64{5, 6} {
		if r := got[id]; r.OK || r.Error == "" {
			t.Errorf("reply %d = %+v, want ok=false with an error", id, r)
		}
	}
	if err := mux.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("socket left after Close: %v", err)
	}
}

const steerMockPi = `#!/usr/bin/env python3
import json, os, socket, sys
log = open(os.environ["MOCK_LOG"], "a")
def out(obj):
    print(json.dumps(obj), flush=True)
def ipc_hook():
    s = socket.socket(socket.AF_UNIX)
    s.connect(os.environ["CLAUDE_CODE_PI_IPC_SOCK"])
    s.sendall((json.dumps({"schema": 1, "id": 7, "op": "hook", "args": {"event": "PreToolUse", "payload": {}}}) + "\n").encode())
    reply = s.makefile().readline()
    s.close()
    return json.loads(reply)
for line in sys.stdin:
    line = line.strip()
    if not line:
        continue
    msg = json.loads(line)
    mid, typ = msg.get("id", ""), msg.get("type", "")
    log.write(typ + "\n"); log.flush()
    if typ == "get_state":
        out({"type": "response", "id": mid, "success": True, "data": {"sessionId": "mock"}})
    elif typ == "prompt" and mid == "turn-1":
        out({"type": "response", "id": mid, "command": "prompt", "success": True})
        out({"type": "ipc", "reply": ipc_hook()})
        out({"type": "extension_ui_request", "id": "ui-1", "method": "confirm", "title": "ok?"})
    elif typ == "extension_ui_response":
        out({"type": "ui_seen", "response": msg})
    elif typ == "steer":
        out({"type": "response", "command": "steer", "success": True})
        out({"type": "steered", "message": msg.get("message", "")})
        out({"type": "agent_settled"})
    else:
        out({"type": "response", "id": mid, "success": True})
`

func steerPool(t *testing.T, ui func(context.Context, json.RawMessage) (map[string]any, error)) (*Pool, string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "mock-pi")
	if err := os.WriteFile(bin, []byte(steerMockPi), 0o755); err != nil {
		t.Fatal(err)
	}
	agentDir, err := WritePoolAgentDir([]byte(`{"providers":{}}`), "")
	if err != nil {
		t.Fatalf("WritePoolAgentDir: %v", err)
	}
	log := filepath.Join(dir, "mock.log")
	hook := func(context.Context, IPCHookArgs) (map[string]any, error) { return map[string]any{"via": "ipc"}, nil }
	p := NewPool(bin, agentDir, "", []string{"MOCK_LOG=" + log}, 1,
		PoolOptions{Logger: logx.Discard(), IPC: IPCHandlers{Hook: hook, UI: ui}})
	t.Cleanup(func() { _ = p.Close() })
	return p, log
}

func runSteeredTurn(t *testing.T, p *Pool, dispatch string) []string {
	t.Helper()
	var mu sync.Mutex
	var lines []string
	done := make(chan error, 1)
	req := PoolRequest{Provider: "anthropic-dev", Model: "m", Prompt: "go", Dispatch: dispatch, AgentType: "claude"}
	go func() {
		_, err := p.Run(t.Context(), req, func(line []byte) error {
			mu.Lock()
			lines = append(lines, string(line))
			mu.Unlock()
			return nil
		})
		done <- err
	}()
	seen := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(strings.Join(lines, "\n"), `"ui_seen"`)
	}
	deadline := time.Now().Add(10 * time.Second)
	for (p.activeWorker(dispatch) == nil || !seen()) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	sess := &poolSession{spec: subagents.LaunchSpec{Trace: subagents.Trace{Dispatch: ids.DispatchID(dispatch)}}}
	if err := sess.Steer(t.Context(), "turn left"); err != nil {
		t.Fatalf("poolSession.Steer on active turn: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("steered turn did not settle: deadlock")
	}
	mu.Lock()
	defer mu.Unlock()
	return lines
}

func TestPoolSteerRegression(t *testing.T) {
	p, log := steerPool(t, nil)
	if err := p.Steer(t.Context(), "nobody", "x"); !errors.Is(err, errNoActiveTurn) {
		t.Fatalf("Steer with no active turn = %v, want errNoActiveTurn", err)
	}
	const dispatch = "20261214T120000.000-claude"
	lines := strings.Join(runSteeredTurn(t, p, dispatch), "\n")
	for _, want := range []string{`"steered"`, `"message": "turn left"`, `"via": "ipc"`, `"cancelled": true`} {
		if !strings.Contains(lines, want) {
			t.Fatalf("turn lines missing %s:\n%s", want, lines)
		}
	}
	if err := p.Steer(t.Context(), dispatch, "late"); !errors.Is(err, errNoActiveTurn) {
		t.Fatalf("Steer after the turn = %v, want errNoActiveTurn", err)
	}
	raw, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(raw))
	want := []string{"get_state", "set_model", "set_thinking_level", "prompt", "prompt", "extension_ui_response", "steer"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("commands seen = %v, want %v", got, want)
	}
}

func TestPoolUIDispatchRegression(t *testing.T) {
	var seen atomic.Int64
	ui := func(_ context.Context, req json.RawMessage) (map[string]any, error) {
		seen.Add(1)
		if !strings.Contains(string(req), `"ui-1"`) {
			return nil, fmt.Errorf("unexpected request %s", req)
		}
		return map[string]any{"confirmed": true}, nil
	}
	p, _ := steerPool(t, ui)
	lines := strings.Join(runSteeredTurn(t, p, "20261214T120001.000-claude"), "\n")
	if !strings.Contains(lines, `"confirmed": true`) || strings.Contains(lines, `"cancelled"`) || seen.Load() != 1 {
		t.Fatalf("wired UI: seen=%d lines:\n%s", seen.Load(), lines)
	}
	pr, pw := io.Pipe()
	w := &worker{stdin: pw, cmdCh: make(chan workerCmd), quit: make(chan struct{}), life: t.Context()}
	go w.writeLoop()
	t.Cleanup(func() { close(w.quit); _ = pw.Close() })
	if w.cancelDialog("extension_ui_request", "notify", "n1", []byte(`{}`)) {
		t.Fatal("nil UI consumed a non-dialog request")
	}
	go func() { _ = w.cancelDialog("extension_ui_request", "select", "s1", []byte(`{}`)) }()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil || !strings.Contains(line, `"cancelled":true`) || !strings.Contains(line, `"s1"`) {
		t.Fatalf("nil UI dialog answer = %q (%v), want auto-cancel", line, err)
	}
}

func TestStageExtensionRegression(t *testing.T) {
	dir := t.TempDir()
	spec := subagents.LaunchSpec{Tools: true, OutputSchema: json.RawMessage(`{"type":"object"}`), MaxTurns: 3}
	entry, err := writeHandbackExt(dir, spec, "/opt/bin/.hookd")
	if err != nil || entry != filepath.Join(dir, extEntryFile) {
		t.Fatalf("writeHandbackExt = (%q, %v)", entry, err)
	}
	src, err := sharedModsDir()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range extUnits {
		got, err1 := os.ReadFile(filepath.Join(dir, name))
		want, err2 := os.ReadFile(filepath.Join(src, name))
		if err1 != nil || err2 != nil || string(got) != string(want) {
			t.Fatalf("staged %s differs from %s (%v, %v)", name, src, err1, err2)
		}
	}
	if st, ok := readIPCStage(dir); !ok || st.HookBin != "/opt/bin/.hookd" {
		t.Fatalf("ipc stage = (%+v, %v)", st, ok)
	}
	setup, err := coldSetupPrompt(spec)
	if err != nil || !strings.HasPrefix(setup, "/turn-setup ") || !strings.Contains(setup, `"handback"`) || !strings.Contains(setup, `"max_turns":3`) {
		t.Fatalf("coldSetupPrompt = (%q, %v)", setup, err)
	}
	if got, err := writeHandbackExt(t.TempDir(), subagents.LaunchSpec{}, "/opt/bin/.hookd"); got != "" || err != nil {
		t.Fatalf("writeHandbackExt(no tools, no schema) = (%q, %v), want none", got, err)
	}
	if h := (IPCHandlers{}).withFallback(""); h.Hook != nil || h.Tool == nil {
		t.Fatal("withFallback without hookBin should leave Hook nil and wire the tool fallback")
	}
}
