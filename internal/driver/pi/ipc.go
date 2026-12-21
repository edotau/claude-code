package pi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/jev"
	"github.com/edotau/claude-code/internal/platform/proc"
)

// IPCSockEnv names the Unix socket a Pi extension dials for harness hook, tool, classify and UI calls.
const IPCSockEnv = "CLAUDE_CODE_PI_IPC_SOCK"

const (
	ipcSchema         = 1
	defaultIPCWorkers = 16
	ipcMaxLine        = 16 << 20
	ipcSockMax        = 103
)

// IPCRequest is one NDJSON request frame a Pi extension writes.
type IPCRequest struct {
	Schema int             `json:"schema"`
	ID     int64           `json:"id"`
	Op     string          `json:"op"`
	Args   json.RawMessage `json:"args,omitempty"`
}

// IPCReply is one NDJSON reply frame echoing the request id.
type IPCReply struct {
	Schema int    `json:"schema"`
	ID     int64  `json:"id"`
	OK     bool   `json:"ok"`
	Result any    `json:"result,omitempty"`
	Error  string `json:"error,omitempty"`
}

// IPCHookArgs are the arguments of op "hook" and op "hook_raw".
type IPCHookArgs struct {
	Agent     string          `json:"agent,omitempty"`
	Event     string          `json:"event"`
	Payload   json.RawMessage `json:"payload"`
	TimeoutMS int64           `json:"timeout_ms"`
	OwnerPID  int             `json:"owner_pid,omitempty"`
}

// IPCHookRawResult is the rendered hook stdout document and any non-fatal stderr warnings for op "hook_raw".
type IPCHookRawResult struct {
	Raw      string   `json:"raw,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// IPCToolArgs are the arguments of op "tool".
type IPCToolArgs struct {
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Cwd       string          `json:"cwd,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
}

// IPCToolResult is the text a harness tool printed and whether it failed; snake_case matches pi_ipc.ts toolResultOf.
type IPCToolResult struct {
	Text    string `json:"text"`
	IsError bool   `json:"is_error"`
}

// IPCClassifyArgs are the arguments of op "classify" and its alias "jev".
type IPCClassifyArgs struct {
	System string `json:"system"`
	Text   string `json:"text"`
}

// IPCClassifyResult is the classifier answer: text "true"/"false", or "" when Jev gave no verdict (R40 fail-open).
type IPCClassifyResult struct {
	Text string   `json:"text"`
	Band jev.Band `json:"band"`
}

// IPCHandlers are the injected callbacks behind each op; a nil callback fails open.
type IPCHandlers struct {
	Hook     func(ctx context.Context, args IPCHookArgs) (map[string]any, error)
	HookRaw  func(ctx context.Context, args IPCHookArgs) (IPCHookRawResult, error)
	Tool     func(ctx context.Context, args IPCToolArgs) (IPCToolResult, error)
	Classify func(ctx context.Context, args IPCClassifyArgs) (jev.Answer, error)
	UI       func(ctx context.Context, req json.RawMessage) (map[string]any, error)
}

// IPCMux serves IPC frames on a same-UID 0600 Unix socket with a bounded pool of worker goroutines.
type IPCMux struct {
	path    string
	ln      *net.UnixListener
	bound   os.FileInfo
	h       IPCHandlers
	uid     int
	workers int
	jobs    chan ipcJob
	wg      sync.WaitGroup
	mu      sync.Mutex
	conns   map[*ipcConn]struct{}
	started bool
	closed  bool
	cancel  context.CancelFunc
	build   sync.Once
	buildID string
}

type ipcJob struct {
	conn *ipcConn
	req  IPCRequest
}

type ipcConn struct {
	c        *net.UnixConn
	out      chan IPCReply
	done     chan struct{}
	doneOnce sync.Once
}

// NewIPCMux listens on sockPath (replacing a stale socket) with mode 0600; workers <= 0 uses 16.
func NewIPCMux(sockPath string, workers int, h IPCHandlers) (*IPCMux, error) {
	if sockPath == "" || len(sockPath) > ipcSockMax {
		return nil, fmt.Errorf("pi ipc: socket path %q is empty or longer than %d bytes", sockPath, ipcSockMax)
	}
	ln, bound, err := bindIPCSocket(sockPath)
	if err != nil {
		return nil, err
	}
	if workers <= 0 {
		workers = defaultIPCWorkers
	}
	return &IPCMux{path: sockPath, ln: ln, bound: bound, h: h, uid: os.Getuid(), workers: workers,
		jobs: make(chan ipcJob, workers), conns: map[*ipcConn]struct{}{}}, nil
}

func bindIPCSocket(sockPath string) (*net.UnixListener, os.FileInfo, error) {
	bindPath := fmt.Sprintf("%s.tmp.%d", sockPath, os.Getpid())
	atomic := len(bindPath) <= ipcSockMax
	if !atomic {
		bindPath = sockPath
	}
	if info, err := os.Lstat(bindPath); err == nil && info.Mode()&os.ModeSocket != 0 {
		_ = os.Remove(bindPath)
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: bindPath, Net: "unix"})
	if err != nil {
		return nil, nil, fmt.Errorf("pi ipc: listen: %w", err)
	}
	ln.SetUnlinkOnClose(false)
	if err := os.Chmod(bindPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.Remove(bindPath)
		return nil, nil, fmt.Errorf("pi ipc: chmod: %w", err)
	}
	if atomic {
		if err := os.Rename(bindPath, sockPath); err != nil {
			_ = ln.Close()
			_ = os.Remove(bindPath)
			return nil, nil, fmt.Errorf("pi ipc: rename: %w", err)
		}
	}
	bound, _ := os.Lstat(sockPath)
	return ln, bound, nil
}

// Path is the socket path a worker receives in CLAUDE_CODE_PI_IPC_SOCK.
func (m *IPCMux) Path() string { return m.path }

// Env is the CLAUDE_CODE_PI_IPC_SOCK assignment for a child environment.
func (m *IPCMux) Env() string { return IPCSockEnv + "=" + m.path }

// Start runs the accept loop and worker goroutines until ctx ends or Close is called.
func (m *IPCMux) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return errors.New("pi ipc: closed")
	}
	if m.started {
		return errors.New("pi ipc: already started")
	}
	m.started = true
	ctx, m.cancel = context.WithCancel(ctx)
	m.wg.Add(m.workers + 1)
	for range m.workers {
		go m.work(ctx)
	}
	go m.accept(ctx)
	go func() { <-ctx.Done(); _ = m.Close() }()
	return nil
}

// Close stops accepting, drops every connection, waits for the goroutines and removes the socket.
func (m *IPCMux) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	conns := make([]*ipcConn, 0, len(m.conns))
	for c := range m.conns {
		conns = append(conns, c)
	}
	cancel := m.cancel
	m.mu.Unlock()
	err := m.ln.Close()
	if cancel != nil {
		cancel()
	}
	for _, c := range conns {
		c.close()
	}
	m.wg.Wait()
	if cur, statErr := os.Lstat(m.path); statErr == nil && (m.bound == nil || os.SameFile(m.bound, cur)) {
		_ = os.Remove(m.path)
	}
	return err
}

func (m *IPCMux) accept(ctx context.Context) {
	defer m.wg.Done()
	for {
		c, err := m.ln.AcceptUnix()
		if err != nil {
			return
		}
		if uid, err := proc.PeerUID(c); err != nil || uid != m.uid {
			_ = c.Close()
			continue
		}
		conn := &ipcConn{c: c, out: make(chan IPCReply, m.workers), done: make(chan struct{})}
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			_ = c.Close()
			return
		}
		m.conns[conn] = struct{}{}
		m.wg.Add(2)
		m.mu.Unlock()
		go m.read(ctx, conn)
		go m.write(conn)
	}
}

func (c *ipcConn) close() {
	c.doneOnce.Do(func() {
		close(c.done)
		_ = c.c.Close()
	})
}

// read decodes request lines and queues them; a full queue holds the reader, which bounds in-flight work.
func (m *IPCMux) read(ctx context.Context, conn *ipcConn) {
	defer m.wg.Done()
	defer m.drop(conn)
	sc := bufio.NewScanner(conn.c)
	sc.Buffer(make([]byte, 0, 64<<10), ipcMaxLine)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var req IPCRequest
		if err := json.Unmarshal(line, &req); err != nil {
			conn.reply(IPCReply{Schema: ipcSchema, Error: "pi ipc: bad frame: " + err.Error()})
			continue
		}
		select {
		case m.jobs <- ipcJob{conn: conn, req: req}:
		case <-conn.done:
			return
		case <-ctx.Done():
			return
		}
	}
}

func (m *IPCMux) drop(conn *ipcConn) {
	conn.close()
	m.mu.Lock()
	delete(m.conns, conn)
	m.mu.Unlock()
}

// write is the connection's one reply writer, so concurrent workers never interleave frames.
func (m *IPCMux) write(conn *ipcConn) {
	defer m.wg.Done()
	enc := json.NewEncoder(conn.c)
	for {
		select {
		case r := <-conn.out:
			if enc.Encode(r) != nil {
				conn.close()
				return
			}
		case <-conn.done:
			return
		}
	}
}

func (c *ipcConn) reply(r IPCReply) {
	select {
	case c.out <- r:
	case <-c.done:
	}
}

func (m *IPCMux) work(ctx context.Context) {
	defer m.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-m.jobs:
			result, err := m.dispatch(ctx, job.req)
			r := IPCReply{Schema: ipcSchema, ID: job.req.ID, OK: err == nil, Result: result}
			if err != nil {
				r.Result, r.Error = nil, err.Error()
			}
			job.conn.reply(r)
		}
	}
}

// IPCHello is the answer to op hello: the mux schema, the ops it serves and a short build id.
type IPCHello struct {
	Schema   int      `json:"schema"`
	Features []string `json:"features"`
	Build    string   `json:"build,omitempty"`
}

// hello reports the schema and the ops whose handler is wired, so a client can tell a broken hook path at start.
func (m *IPCMux) hello() IPCHello {
	out := IPCHello{Schema: ipcSchema, Features: []string{}}
	for _, f := range []struct {
		name string
		set  bool
	}{{"hook", m.h.Hook != nil}, {"hook_raw", m.h.HookRaw != nil}, {"tool", m.h.Tool != nil}, {"classify", m.h.Classify != nil}, {"ui", m.h.UI != nil}} {
		if f.set {
			out.Features = append(out.Features, f.name)
		}
	}
	out.Build = m.buildID12()
	return out
}

// buildID12 is the first 12 hex digits of this executable's SHA-256, hashed once per mux.
func (m *IPCMux) buildID12() string {
	m.build.Do(func() {
		if exe, err := os.Executable(); err == nil {
			if sum, err := fsx.SHA256File(exe); err == nil && len(sum) >= 12 {
				m.buildID = sum[:12]
			}
		}
	})
	return m.buildID
}

// dispatch runs one op; every nil handler or handler fault answers in the fail-open shape the extension expects.
func (m *IPCMux) dispatch(ctx context.Context, req IPCRequest) (any, error) {
	if req.Op == "hello" {
		return m.hello(), nil
	}
	if req.Schema != ipcSchema {
		return nil, fmt.Errorf("pi ipc: unsupported schema %d", req.Schema)
	}
	switch req.Op {
	case "hook":
		return m.hook(ctx, req.Args)
	case "hook_raw":
		return m.hookRaw(ctx, req.Args)
	case "tool":
		return m.tool(ctx, req.Args)
	case "classify", "jev":
		return m.classify(ctx, req.Args)
	case "ui":
		return answerUI(ctx, m.h.UI, req.Args), nil
	}
	return nil, fmt.Errorf("pi ipc: unknown op %q", req.Op)
}

func (m *IPCMux) hook(ctx context.Context, raw json.RawMessage) (map[string]any, error) {
	var args IPCHookArgs
	if err := json.Unmarshal(raw, &args); err != nil || args.Event == "" {
		return nil, fmt.Errorf("pi ipc: hook needs an event: %v", err)
	}
	if m.h.Hook == nil {
		return map[string]any{}, nil
	}
	if args.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(args.TimeoutMS)*time.Millisecond)
		defer cancel()
	}
	out, err := m.h.Hook(ctx, args)
	if err != nil || out == nil {
		return map[string]any{}, nil
	}
	return out, nil
}

func (m *IPCMux) hookRaw(ctx context.Context, raw json.RawMessage) (IPCHookRawResult, error) {
	var args IPCHookArgs
	if err := json.Unmarshal(raw, &args); err != nil || args.Event == "" {
		return IPCHookRawResult{}, fmt.Errorf("pi ipc: hook_raw needs an event: %v", err)
	}
	if m.h.HookRaw == nil {
		return IPCHookRawResult{}, errors.New("pi ipc: hook_raw not wired")
	}
	if args.TimeoutMS > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, time.Duration(args.TimeoutMS)*time.Millisecond)
		defer cancel()
	}
	return m.h.HookRaw(ctx, args)
}

func (m *IPCMux) tool(ctx context.Context, raw json.RawMessage) (IPCToolResult, error) {
	var args IPCToolArgs
	if err := json.Unmarshal(raw, &args); err != nil || args.Name == "" {
		return IPCToolResult{}, fmt.Errorf("pi ipc: tool needs a name: %v", err)
	}
	if m.h.Tool == nil {
		return IPCToolResult{Text: args.Name + ": no harness tool runner is wired", IsError: true}, nil
	}
	res, err := m.h.Tool(ctx, args)
	if err != nil {
		return IPCToolResult{Text: args.Name + ": " + err.Error(), IsError: true}, nil
	}
	return res, nil
}

// classify translates a Jev noul answer to the classifier's bool text; nil, error or the uncertain band give "".
func (m *IPCMux) classify(ctx context.Context, raw json.RawMessage) (IPCClassifyResult, error) {
	var args IPCClassifyArgs
	if err := json.Unmarshal(raw, &args); err != nil {
		return IPCClassifyResult{}, fmt.Errorf("pi ipc: classify args: %w", err)
	}
	open := IPCClassifyResult{Band: jev.BandUncertain}
	if m.h.Classify == nil {
		return open, nil
	}
	ans, err := m.h.Classify(ctx, args)
	if err != nil {
		return open, nil
	}
	switch band := ans.NoulBand(0, 0); band {
	case jev.BandYes:
		return IPCClassifyResult{Text: "true", Band: band}, nil
	case jev.BandNo:
		return IPCClassifyResult{Text: "false", Band: band}, nil
	}
	return open, nil
}

// answerUI forwards a dialog to ui, or cancels it when ui is nil or fails.
func answerUI(ctx context.Context, ui func(context.Context, json.RawMessage) (map[string]any, error),
	raw json.RawMessage) map[string]any {
	if ui == nil {
		return map[string]any{"cancelled": true}
	}
	out, err := ui(ctx, raw)
	if err != nil || out == nil {
		return map[string]any{"cancelled": true}
	}
	return out
}

// ipcStage is the staged fallback config a worker's mux reads next to the extension.
type ipcStage struct {
	HookBin string `json:"hook_bin,omitempty"`
}

// ipcStageFile is the fallback config written beside the staged extension.
const ipcStageFile = "ipc.json"

// DefaultToolFunc returns the fallback harness CLI tool runner for tools not handled in-process.
func DefaultToolFunc(hookBin string) func(context.Context, IPCToolArgs) (IPCToolResult, error) {
	return execTool(harnessBin(hookBin))
}

// withFallback fills a nil Hook or Tool with the HookBin child runs, so an unwired driver keeps hooks and tools.
func (h IPCHandlers) withFallback(hookBin string) IPCHandlers {
	if h.Hook == nil && hookBin != "" {
		h.Hook = execHook(hookBin)
	}
	if h.Tool == nil {
		h.Tool = execTool(harnessBin(hookBin))
	}
	return h
}

// execHook runs the hook binary for one event with the payload on stdin; any fault fails open to an empty reply.
func execHook(hookBin string) func(context.Context, IPCHookArgs) (map[string]any, error) {
	return func(ctx context.Context, args IPCHookArgs) (map[string]any, error) {
		payload := args.Payload
		if len(payload) == 0 {
			payload = json.RawMessage("{}")
		}
		res, _ := proc.Run(ctx, proc.Spec{Name: hookBin, Args: []string{args.Event},
			Env: append(os.Environ(), "CLAUDE_CODE_HOOK_AGENT=pi"), Stdin: bytes.NewReader(payload)})
		out := map[string]any{}
		if len(bytes.TrimSpace(res.Stdout)) > 0 && json.Unmarshal(res.Stdout, &out) != nil {
			return map[string]any{}, nil
		}
		return out, nil
	}
}

// readIPCStage reads dir's staged fallback config; ok is false when no extension was staged there.
func readIPCStage(dir string) (ipcStage, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, ipcStageFile))
	if err != nil {
		return ipcStage{}, false
	}
	var st ipcStage
	_ = json.Unmarshal(raw, &st)
	return st, true
}

// startStagedMux serves IPC for an extension staged in dir; scratch is a short socket dir used when dir is too long.
func startStagedMux(dir string, h IPCHandlers) (mux *IPCMux, scratch string, err error) {
	st, ok := readIPCStage(dir)
	if !ok {
		return nil, "", nil
	}
	sock := filepath.Join(dir, "ipc.sock")
	if len(sock) > ipcSockMax {
		if scratch, err = os.MkdirTemp("", "pi-ipc-"); err != nil {
			return nil, "", fmt.Errorf("pi ipc: socket dir: %w", err)
		}
		sock = filepath.Join(scratch, "ipc.sock")
	}
	if mux, err = NewIPCMux(sock, 0, h.withFallback(st.HookBin)); err == nil {
		err = mux.Start(context.Background())
	}
	if err != nil {
		if mux != nil {
			_ = mux.Close()
		}
		if scratch != "" {
			_ = os.RemoveAll(scratch)
		}
		return nil, "", err
	}
	return mux, scratch, nil
}
