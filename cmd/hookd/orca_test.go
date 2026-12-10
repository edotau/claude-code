package main

import (
	"bufio"
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func startOrcaCaptureServer(t *testing.T) (string, <-chan string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("split host port: %v", err)
	}
	ch := make(chan string, 1)
	go func() {
		defer close(ch)
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		ch <- readRawHTTPRequest(conn)
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
	}()
	return port, ch
}

func readRawHTTPRequest(conn net.Conn) string {
	r := bufio.NewReader(conn)
	var buf bytes.Buffer
	contentLen := 0
	for {
		line, err := r.ReadString('\n')
		buf.WriteString(line)
		if err != nil || line == "\r\n" || line == "\n" {
			break
		}
		if k, v, ok := strings.Cut(line, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			if n, convErr := strconv.Atoi(strings.TrimSpace(v)); convErr == nil && n > 0 {
				contentLen = n
			}
		}
	}
	if contentLen > 0 {
		body := make([]byte, contentLen)
		n, _ := io.ReadFull(r, body)
		buf.Write(body[:n])
	}
	return buf.String()
}

func TestOrcaRelayNoOpWithoutEnv(t *testing.T) {
	t.Setenv("ORCA_PANE_KEY", "")
	t.Setenv("ORCA_AGENT_HOOK_ENDPOINT", "")
	t.Setenv("ORCA_AGENT_HOOK_PORT", "")
	t.Setenv("ORCA_AGENT_HOOK_TOKEN", "")
	wait := startOrcaRelay("gemini", "PreInvocation", []byte(`{"prompt":"hi"}`))
	wait()
}

func TestOrcaRelayForwardsOverLoopback(t *testing.T) {
	port, ch := startOrcaCaptureServer(t)
	t.Setenv("ORCA_PANE_KEY", "pane-1")
	t.Setenv("ORCA_AGENT_HOOK_PORT", port)
	t.Setenv("ORCA_AGENT_HOOK_TOKEN", "tok-1")
	t.Setenv("ORCA_AGENT_HOOK_ENDPOINT", "")
	t.Setenv("ORCA_AGENT_HOOK_TRANSPORT", "")

	wait := startOrcaRelay("gemini", "PreInvocation", []byte(`{"prompt":"hi"}`))
	wait()

	req := <-ch
	for _, want := range []string{"POST /hook/antigravity HTTP/1.1", "X-Orca-Agent-Hook-Token: tok-1", "paneKey=pane-1"} {
		if !strings.Contains(req, want) {
			t.Fatalf("captured request missing %q:\n%s", want, req)
		}
	}
}

func TestOrcaRelayEndpointFileRawJSON(t *testing.T) {
	port, ch := startOrcaCaptureServer(t)
	ep := filepath.Join(t.TempDir(), "endpoint.env")
	content := "export ORCA_AGENT_HOOK_PORT='" + port + "'\n" +
		"export ORCA_AGENT_HOOK_TOKEN=\"tok-2\"\n" +
		"ORCA_AGENT_HOOK_TRANSPORT=raw-json-v1\n"
	if err := os.WriteFile(ep, []byte(content), 0o600); err != nil {
		t.Fatalf("write endpoint: %v", err)
	}
	t.Setenv("ORCA_PANE_KEY", "pane-2")
	t.Setenv("ORCA_AGENT_HOOK_ENDPOINT", ep)
	t.Setenv("ORCA_AGENT_HOOK_PORT", "")
	t.Setenv("ORCA_AGENT_HOOK_TOKEN", "")
	t.Setenv("ORCA_AGENT_HOOK_TRANSPORT", "")

	wait := startOrcaRelay("claude", "PreToolUse", []byte(`{"tool":"Read"}`))
	wait()

	req := <-ch
	for _, want := range []string{"POST /hook/claude HTTP/1.1", "X-Orca-Agent-Hook-Token: tok-2", "X-Orca-Agent-Hook-Meta:"} {
		if !strings.Contains(req, want) {
			t.Fatalf("captured request missing %q:\n%s", want, req)
		}
	}
}
