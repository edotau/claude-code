package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncWriteCloser struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	closed bool
}

func (w *syncWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, errors.New("closed")
	}
	return w.buf.Write(p)
}

func (w *syncWriteCloser) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return nil
}

func (w *syncWriteCloser) lines() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	raw := strings.TrimSpace(w.buf.String())
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

func TestControllerFIFOQueueingAndInterrupt(t *testing.T) {
	w := &syncWriteCloser{}
	ctrl := newController(w)
	if !ctrl.Steerable() {
		t.Fatal("Steerable() = false, want true")
	}
	if err := ctrl.SendMessage(context.Background(), "turn-1"); err != nil {
		t.Fatalf("SendMessage turn-1: %v", err)
	}

	err2 := make(chan error, 1)
	err3 := make(chan error, 1)
	go func() { err2 <- ctrl.SendMessage(context.Background(), "turn-2") }()
	waitQueueLen(t, ctrl, 1)
	go func() { err3 <- ctrl.SendMessage(context.Background(), "turn-3") }()
	waitQueueLen(t, ctrl, 2)

	// Completing turn-1 dispatches turn-2 only, preserving FIFO order for turn-3.
	ctrl.NotifyEvent("result", "")
	if err := <-err2; err != nil {
		t.Fatalf("turn-2 err: %v", err)
	}
	ctrl.NotifyEvent("result", "")
	if err := <-err3; err != nil {
		t.Fatalf("turn-3 err: %v", err)
	}

	intDone := make(chan error, 1)
	go func() { intDone <- ctrl.Interrupt(context.Background()) }()
	waitLineCount(t, w, 4)
	ctrl.NotifyEvent("result", "")
	if err := <-intDone; err != nil {
		t.Fatalf("Interrupt err: %v", err)
	}
	assertControllerWire(t, w.lines())
}

func assertControllerWire(t *testing.T, lines []string) {
	t.Helper()
	if len(lines) != 4 {
		t.Fatalf("wrote %d lines, want 4: %v", len(lines), lines)
	}
	for i, want := range []string{"turn-1", "turn-2", "turn-3"} {
		var msg streamJSONUserMessage
		if err := json.Unmarshal([]byte(lines[i]), &msg); err != nil || msg.Type != "user" || msg.Message.Content != want {
			t.Fatalf("line %d = %s, want user %q", i, lines[i], want)
		}
	}
	var req streamJSONControlRequest
	if err := json.Unmarshal([]byte(lines[3]), &req); err != nil || req.Type != "control_request" ||
		req.Request.Subtype != "interrupt" || req.RequestID == "" {
		t.Fatalf("interrupt line = %s", lines[3])
	}
}

func TestControllerCloseWakesBlockedCallersAndTimeout(t *testing.T) {
	orig := InterruptTimeout
	InterruptTimeout = 40 * time.Millisecond
	t.Cleanup(func() { InterruptTimeout = orig })

	w := &syncWriteCloser{}
	ctrl := newController(w)
	ctrl.NotifyEvent("system", "init")
	if err := ctrl.Interrupt(context.Background()); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("Interrupt timeout err = %v, want timeout", err)
	}

	blocked := make(chan error, 1)
	go func() { blocked <- ctrl.SendMessage(context.Background(), "after-close") }()
	waitQueueLen(t, ctrl, 1)
	_ = ctrl.Close(errors.New("eof"))
	if err := <-blocked; err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("blocked err = %v, want closed error", err)
	}
}

func waitQueueLen(t *testing.T, ctrl *controller, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		ctrl.mu.Lock()
		n := len(ctrl.queue)
		ctrl.mu.Unlock()
		if n >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("queue length did not reach %d", want)
}

func waitLineCount(t *testing.T, w *syncWriteCloser, want int) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(w.lines()) >= want {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("line count did not reach %d", want)
}
