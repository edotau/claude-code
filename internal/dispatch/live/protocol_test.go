package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/status"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// liveID is short so <TempDir>/<id>.sock stays under the 104-byte sun_path limit on macOS.
const liveID = ids.DispatchID("20260102T030405.000-a")

// clientWait bounds client I/O below requestWait, so a rejection that waits for the server deadline fails.
const clientWait = time.Second

// echoHandle answers each prompt with one text event and a done event, recording what reached the driver.
type echoHandle struct {
	events   chan subagents.StreamMsg
	mu       sync.Mutex
	steers   []string
	cancels  []status.CancelPhase
	holdTurn bool
}

func (h *echoHandle) Events() <-chan subagents.StreamMsg { return h.events }

func (h *echoHandle) Steer(_ context.Context, msg string) error {
	h.mu.Lock()
	h.steers = append(h.steers, msg)
	hold := h.holdTurn
	h.mu.Unlock()
	if hold {
		return nil
	}
	h.events <- subagents.StreamMsg{Kind: subagents.StreamText, Text: "echo:" + msg}
	h.events <- subagents.StreamMsg{Kind: subagents.StreamDone}
	return nil
}

func (h *echoHandle) Cancel(_ context.Context, phase status.CancelPhase) error {
	h.mu.Lock()
	h.cancels = append(h.cancels, phase)
	h.mu.Unlock()
	h.events <- subagents.StreamMsg{Kind: subagents.StreamDone}
	return nil
}

func (h *echoHandle) Wait(context.Context) (subagents.Completion, error) {
	return subagents.Completion{}, nil
}

func (h *echoHandle) Close() error { return nil }

func (h *echoHandle) steered() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.steers...)
}

// hold publishes one live session in a test-owned directory and closes it with the test.
func hold(t *testing.T) (*Registry, *Session, *echoHandle) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("live sockets authenticate peers via credentials only darwin and linux expose")
	}
	dir, err := os.MkdirTemp("/tmp", "live-") // macOS sun_path is 104 bytes; t.TempDir() can exceed it
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	reg, err := New(dir, Options{OnBusy: func(ids.DispatchID, string) error { return nil }})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = reg.Close() })
	h := &echoHandle{events: make(chan subagents.StreamMsg, 8)}
	res, err := reg.Hold(subagents.Trace{Dispatch: liveID}, h)
	if err != nil || res.Session == nil {
		t.Fatalf("Hold = %+v, %v", res, err)
	}
	return reg, res.Session, h
}

func dial(t *testing.T, path string) *net.UnixConn {
	t.Helper()
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(clientWait)); err != nil {
		t.Fatalf("deadline: %v", err)
	}
	return conn
}

// roundTrip sends one request line, half-closes, and decodes every reply line until the server hangs up.
func roundTrip(t *testing.T, path, request string) []event.StreamEnvelope {
	t.Helper()
	conn := dial(t, path)
	if _, err := conn.Write([]byte(request)); err != nil {
		t.Fatalf("write: %v", err)
	}
	// The server may answer a whole line and hang up before this half-close; darwin then reports ENOTCONN.
	if err := conn.CloseWrite(); err != nil && !errors.Is(err, syscall.ENOTCONN) {
		t.Fatalf("close write: %v", err)
	}
	var lines []event.StreamEnvelope
	dec := json.NewDecoder(conn)
	for {
		var line event.StreamEnvelope
		err := dec.Decode(&line)
		if errors.Is(err, io.EOF) {
			return lines
		}
		if err != nil {
			t.Fatalf("decode reply %d: %v", len(lines), err)
		}
		lines = append(lines, line)
	}
}

func TestServe(t *testing.T) {
	reg, session, h := hold(t)
	cases := []struct {
		name, request, kind, text string
	}{
		{"malformed", "{not json}\n", "error", "invalid request JSON"},
		{"schema", `{"schema":99,"prompt":"hi"}` + "\n", "error", "unsupported request schema"},
		{"prompt", `{"schema":1,"prompt":"hi"}` + "\n", subagents.StreamText, "echo:hi"},
	}
	for _, tc := range cases {
		checkReply(t, tc.name, roundTrip(t, session.Path(), tc.request), tc.kind, tc.text)
	}
	// A served turn ends with an OK result carrying the answer; rejected lines never reach the driver.
	done := roundTrip(t, session.Path(), `{"schema":1,"prompt":"again"}`+"\n")
	if len(done) != 2 || done[1].Result == nil || done[1].Result.Status != status.DispatchOK ||
		done[1].Result.Answer != "echo:again" {
		t.Fatalf("turn result = %+v", done)
	}
	if got := h.steered(); len(got) != 2 || got[0] != "hi" || got[1] != "again" {
		t.Fatalf("driver saw %q, want [hi again]", got)
	}
	if errs := reg.Errors(); len(errs) != 0 {
		t.Fatalf("clean requests recorded errors: %v", errs)
	}
}

// checkReply asserts a reply is one kind/text line then a done line, every line stamped with schema and dispatch.
func checkReply(t *testing.T, name string, lines []event.StreamEnvelope, kind, text string) {
	t.Helper()
	if len(lines) != 2 {
		t.Fatalf("%s: got %d reply lines, want 2: %+v", name, len(lines), lines)
	}
	if lines[0].Kind != kind || lines[0].Text != text {
		t.Errorf("%s: first line = %q %q, want %q %q", name, lines[0].Kind, lines[0].Text, kind, text)
	}
	if lines[1].Kind != subagents.StreamDone {
		t.Errorf("%s: last line kind = %q, want %q", name, lines[1].Kind, subagents.StreamDone)
	}
	for _, line := range lines {
		if line.Schema != event.StreamSchema || line.Trace.Dispatch != liveID {
			t.Errorf("%s: line schema %d dispatch %q, want %d %q",
				name, line.Schema, line.Trace.Dispatch, event.StreamSchema, liveID)
		}
	}
}

func TestReject(t *testing.T) {
	reg, session, h := hold(t)
	const marker = "quiet-marker-5150"

	// Unterminated: the peer hangs up before the NDJSON boundary.
	conn := dial(t, session.Path())
	if _, err := conn.Write([]byte(`{"schema":1,"prompt":"` + marker + `"}`)); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := conn.CloseWrite(); err != nil {
		t.Fatalf("close write: %v", err)
	}
	expectHangup(t, "unterminated", conn)

	// Oversized: one line past the cap, never terminated and never half-closed, so only the cap can end the read.
	conn = dial(t, session.Path())
	wrote := make(chan struct{})
	go func() {
		_, _ = conn.Write(bytes.Repeat([]byte("x"), requestBytes+1))
		close(wrote)
	}()
	expectHangup(t, "oversized", conn)
	<-wrote // the write ends with the server's close, whether or not every byte landed

	if n := requestLineErrors(t, reg, marker); n != 2 {
		t.Fatalf("recorded %d request-line errors, want 2: %v", n, reg.Errors())
	}

	// Neither rejection pinned or closed the session: the next well-formed request is served.
	lines := roundTrip(t, session.Path(), `{"schema":1,"prompt":"after"}`+"\n")
	if len(lines) != 2 || lines[1].Result == nil || lines[1].Result.Answer != "echo:after" {
		t.Fatalf("follow-up turn = %+v", lines)
	}
	if got := h.steered(); len(got) != 1 || got[0] != "after" {
		t.Fatalf("driver saw %q, want only [after]", got)
	}
}

// expectHangup asserts the server closes conn without writing a reply, before clientWait expires.
func expectHangup(t *testing.T, name string, conn *net.UnixConn) {
	t.Helper()
	got, err := io.ReadAll(conn)
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("%s: server held the connection past %v instead of rejecting it", name, clientWait)
	}
	// A reset is a clean hang-up too: the server discards unread bytes when it closes.
	if len(got) != 0 {
		t.Fatalf("%s: server replied %q to a rejected request", name, got)
	}
}

// requestLineErrors counts recorded request-line failures and fails the test if any echoes the request's marker.
func requestLineErrors(t *testing.T, reg *Registry, marker string) int {
	t.Helper()
	n := 0
	for _, err := range reg.Errors() {
		if strings.Contains(err.Error(), marker) {
			t.Errorf("recorded error leaks request contents: %v", err)
		}
		if strings.Contains(err.Error(), "live request line") {
			n++
		}
	}
	return n
}

func TestLiveInterrupt(t *testing.T) {
	_, session, h := hold(t)
	h.mu.Lock()
	h.holdTurn = true
	h.mu.Unlock()

	// Idle interrupt reports idle without signaling Cancel.
	idleReply := roundTrip(t, session.Path(), `{"schema":1,"interrupt":true}`+"\n")
	checkReply(t, "idle interrupt", idleReply, "idle", "no active turn to interrupt")

	turnDone := make(chan []event.StreamEnvelope, 1)
	go func() { turnDone <- roundTrip(t, session.Path(), `{"schema":1,"prompt":"long"}`+"\n") }()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && len(h.steered()) == 0 {
		time.Sleep(2 * time.Millisecond)
	}
	intReply := roundTrip(t, session.Path(), `{"schema":1,"interrupt":true}`+"\n")
	checkReply(t, "active interrupt", intReply, "interrupted", "")
	<-turnDone
	h.mu.Lock()
	gotCancels := append([]status.CancelPhase(nil), h.cancels...)
	h.mu.Unlock()
	if len(gotCancels) != 1 || gotCancels[0] != status.CancelCanceling {
		t.Fatalf("cancels = %v, want [canceling]", gotCancels)
	}
}
