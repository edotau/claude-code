package copilot

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	sdk "github.com/github/copilot-sdk/go"

	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/paths"
)

// startClient retries a protocol mismatch on a cached v3 runtime or a local protocol-v4 handshake bridge.
func (d *Driver) startClient(ctx context.Context, spec subagents.LaunchSpec) (*sdk.Client, func() error, error) {
	client, err := d.newClient(spec)
	if err != nil {
		return nil, nil, err
	}
	if err = client.Start(ctx); err == nil {
		return client, nil, nil
	}
	if !strings.Contains(err.Error(), "protocol version mismatch") {
		return nil, nil, fmt.Errorf("copilot start: %w", err)
	}
	client.ForceStop()
	if version := cachedRuntime(spec.Env); version != "" {
		if client, err = d.newClient(spec, "--prefer-version", version); err != nil {
			return nil, nil, err
		}
		if err = client.Start(ctx); err != nil {
			return nil, nil, fmt.Errorf("copilot start on runtime %s: %w", version, err)
		}
		return client, nil, nil
	}
	return d.startV4Bridge(ctx, spec)
}

// startV4Bridge bridges a protocol-v4 headless copilot CLI to copilot-sdk/go over loopback JSON-RPC.
func (d *Driver) startV4Bridge(ctx context.Context, spec subagents.LaunchSpec) (*sdk.Client, func() error, error) {
	cmd, stdin, stdout, err := d.spawnHeadless(spec)
	if err != nil {
		return nil, nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		killProcessGroup(cmd)
		return nil, nil, fmt.Errorf("copilot v4 bridge listen: %w", err)
	}
	closeBridge := makeBridgeCloser(ln, cmd, stdin)
	go serveBridgeConn(ln, stdin, stdout)
	client := sdk.NewClient(&sdk.ClientOptions{
		Connection:       sdk.URIConnection{URL: ln.Addr().String()},
		WorkingDirectory: spec.Workdir,
	})
	if err := client.Start(ctx); err != nil {
		client.ForceStop()
		_ = closeBridge()
		return nil, nil, fmt.Errorf("copilot v4 bridge start: %w", err)
	}
	return client, closeBridge, nil
}

func (d *Driver) spawnHeadless(spec subagents.LaunchSpec) (*exec.Cmd, io.WriteCloser, io.ReadCloser, error) {
	if d.cliPath == "" {
		return nil, nil, nil, errors.New("copilot client: empty cli path")
	}
	cmd := exec.Command(d.cliPath, "--headless", "--no-auto-update", "--stdio")
	cmd.Dir = spec.Workdir
	cmd.Env = append([]string{}, spec.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("copilot bridge stdin: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("copilot bridge stdout: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, nil, fmt.Errorf("copilot bridge start: %w", err)
	}
	return cmd, stdin, stdout, nil
}

func makeBridgeCloser(ln net.Listener, cmd *exec.Cmd, stdin io.Closer) func() error {
	var once sync.Once
	return func() error {
		once.Do(func() {
			_ = ln.Close()
			_ = stdin.Close()
			killProcessGroup(cmd)
		})
		return nil
	}
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Wait()
}

func serveBridgeConn(ln net.Listener, stdin io.WriteCloser, stdout io.ReadCloser) {
	conn, err := ln.Accept()
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	go func() {
		pumpRPCFrames(conn, stdin, translateV4SessionRequest)
		_ = stdin.Close()
	}()
	pumpRPCFrames(stdout, conn, clampHandshakeVersion)
}

func pumpRPCFrames(r io.Reader, w io.Writer, transform func([]byte) []byte) {
	br := bufio.NewReader(r)
	for {
		payload, err := readRPCFrame(br)
		if err != nil {
			return
		}
		if transform != nil {
			payload = transform(payload)
		}
		if _, err := fmt.Fprintf(w, "Content-Length: %d\r\n\r\n", len(payload)); err != nil {
			return
		}
		if _, err := w.Write(payload); err != nil {
			return
		}
	}
}

func readRPCFrame(br *bufio.Reader) ([]byte, error) {
	contentLen := -1
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		if k, v, ok := strings.Cut(trimmed, ":"); ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			n, convErr := strconv.Atoi(strings.TrimSpace(v))
			if convErr == nil && n >= 0 {
				contentLen = n
			}
		}
	}
	if contentLen < 0 {
		return nil, errors.New("missing Content-Length header")
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

// clampHandshakeVersion rewrites server protocolVersion > SDKProtocolVersion on connect/ping results only.
func clampHandshakeVersion(payload []byte) []byte {
	if !bytes.Contains(payload, []byte(`"protocolVersion"`)) {
		return payload
	}
	var msg map[string]any
	if err := json.Unmarshal(payload, &msg); err != nil {
		return payload
	}
	if _, isReq := msg["method"]; isReq {
		return payload
	}
	res, ok := msg["result"].(map[string]any)
	if !ok {
		return payload
	}
	ver, ok := res["protocolVersion"].(float64)
	if !ok || int(ver) <= sdk.SDKProtocolVersion {
		return payload
	}
	res["protocolVersion"] = sdk.SDKProtocolVersion
	rewritten, err := json.Marshal(msg)
	if err != nil {
		return payload
	}
	return rewritten
}

// translateV4SessionRequest upgrades v3 session.create/resume params (provider, reasoningEffort) to protocol 4.
func translateV4SessionRequest(payload []byte) []byte {
	if !bytes.Contains(payload, []byte(`"session.create"`)) && !bytes.Contains(payload, []byte(`"session.resume"`)) {
		return payload
	}
	var msg map[string]any
	if err := json.Unmarshal(payload, &msg); err != nil {
		return payload
	}
	method, _ := msg["method"].(string)
	if method != "session.create" && method != "session.resume" {
		return payload
	}
	params, ok := msg["params"].(map[string]any)
	if !ok {
		return payload
	}
	if !rewriteV4SessionParams(params) {
		return payload
	}
	rewritten, err := json.Marshal(msg)
	if err != nil {
		return payload
	}
	return rewritten
}

func rewriteV4SessionParams(params map[string]any) bool {
	changed := false
	inf, _ := params["inference"].(map[string]any)
	ensureInf := func() map[string]any {
		if inf == nil {
			inf = map[string]any{}
			params["inference"] = inf
		}
		return inf
	}
	if prov, ok := params["provider"].(map[string]any); ok {
		delete(params, "provider")
		prov["name"] = "proxy"
		dst := ensureInf()
		dst["providers"] = []any{prov}
		if model, _ := params["model"].(string); model != "" && !strings.Contains(model, "/") {
			dst["models"] = []any{map[string]any{"id": model, "provider": "proxy", "wireModel": model}}
			params["model"] = "proxy/" + model
		}
		changed = true
	}
	if effort, ok := params["reasoningEffort"]; ok {
		delete(params, "reasoningEffort")
		ensureInf()["reasoningEffort"] = effort
		changed = true
	}
	return changed
}

// cachedRuntime is the newest runtime in the CLI's package cache that speaks the SDK's protocol, or "".
func cachedRuntime(env []string) string {
	want := fmt.Sprintf("SDK_PROTOCOL_VERSION = %d;", sdk.SDKProtocolVersion)
	best := ""
	for _, root := range cacheRoots(env) {
		files, _ := filepath.Glob(filepath.Join(root, "pkg", "*", "*", "copilot-sdk", "sdkProtocolVersion.d.ts"))
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil || !strings.Contains(string(data), want) {
				continue
			}
			if v := filepath.Base(filepath.Dir(filepath.Dir(f))); newer(v, best) {
				best = v
			}
		}
	}
	return best
}

// cacheRoots lists where the CLI keeps downloaded runtimes: its cache override, the user cache, then its home.
func cacheRoots(env []string) []string {
	var roots []string
	for _, kv := range env {
		if dir, ok := strings.CutPrefix(kv, "COPILOT_CACHE_HOME="); ok && filepath.IsAbs(dir) {
			roots = append(roots, dir)
		}
	}
	if cache, err := os.UserCacheDir(); err == nil {
		roots = append(roots, filepath.Join(cache, "copilot"))
	}
	if dir := envValue(env, "COPILOT_HOME"); filepath.IsAbs(dir) {
		return append(roots, dir)
	}
	return append(roots, paths.CopilotHome())
}

// newer reports whether dotted version a is higher than b; an unreadable part counts as zero.
func newer(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		if x != y {
			return x > y
		}
	}
	return false
}
