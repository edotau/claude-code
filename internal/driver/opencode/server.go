package opencode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	passwordEnv = "OPENCODE_SERVER_PASSWORD" // serve requires it and every client call sends it as Basic auth
	listenWait  = 30 * time.Second           // how long a fresh serve may take to print its listening line
	tailBytes   = 4096                       // stderr kept per child for failure reasons
	errBodyMax  = 300                        // reply bytes quoted in an HTTP error
	replyMax    = 32 << 20                   // largest reply body read from the server
)

// errTeardown marks a session whose deletion was not confirmed, so its server may still be running it.
var errTeardown = errors.New("opencode: session teardown not confirmed")

// loopback never consults a proxy from the environment, which must never see a server password.
var loopback = httpx.NewLoopbackClient(0)

// server is one running `opencode serve` owned by this process.
type server struct {
	base     string
	password string
	pid      int
	start    string // process start token
	started  time.Time
	cmd      *exec.Cmd
	exited   chan struct{}
	stderr   *tail
	stopOnce sync.Once
	id       servers.ServerID // coworker id carried in the child env; empty when the server is not recorded
	onStop   func()           // runs once after the process group is gone
	recMu    sync.Mutex       // orders record writes against the removal
	recGone  bool             // the record was removed; later writes are skipped
}

// tail keeps the last bytes a child wrote so a failure can say why without keeping the whole log.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - tailBytes; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

func randHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("opencode: random: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// spawnServer starts `opencode serve` on a loopback port in its own process group and waits for its URL.
// A non-empty id is passed to the child as servers.ServerIDEnv.
func spawnServer(ctx context.Context, bin, dir string, env []string, id servers.ServerID) (*server, error) {
	password, err := randHex(16)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, "serve", "--hostname", "127.0.0.1", "--port", "0", "--print-logs", "--log-level", "warn")
	cmd.Dir, cmd.Env = dir, append(withoutNames(env, passwordEnv, servers.ServerIDEnv), passwordEnv+"="+password)
	if id != "" {
		cmd.Env = append(cmd.Env, servers.ServerIDEnv+"="+string(id))
	}
	proc.PrepareGroup(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("opencode serve: %w", err)
	}
	srv := &server{password: password, cmd: cmd, exited: make(chan struct{}), stderr: &tail{}, started: time.Now(), id: id}
	cmd.Stderr = srv.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("opencode serve: start: %w", err)
	}
	srv.pid = cmd.Process.Pid
	urls := make(chan string, 1)
	go scanListening(stdout, urls)
	go func() { _ = cmd.Wait(); close(srv.exited) }() // the exit itself is the signal; its error carries nothing more
	if err := srv.awaitURL(ctx, urls); err != nil {
		return nil, errors.Join(err, srv.stop())
	}
	if token, err := proc.StartTime(srv.pid); err == nil {
		srv.start = token
	}
	return srv, nil
}

func (s *server) awaitURL(ctx context.Context, urls <-chan string) error {
	timer := time.NewTimer(listenWait)
	defer timer.Stop()
	select {
	case u := <-urls:
		s.base = strings.TrimRight(u, "/")
		return nil
	case <-s.exited:
		return fmt.Errorf("opencode serve exited before listening: %s", s.stderr.String())
	case <-timer.C:
		return fmt.Errorf("opencode serve printed no listening line within %s", listenWait)
	case <-ctx.Done():
		return ctx.Err()
	}
}

// scanListening sends the URL of the first "server listening on <url>" line, then drains stdout.
func scanListening(r io.Reader, out chan<- string) {
	sc := bufio.NewScanner(r)
	sent := false
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(strings.ToLower(line), "listening on "); i >= 0 && !sent {
			out <- strings.TrimSpace(line[i+len("listening on "):])
			sent = true
		}
	}
	_ = sc.Err() // stdout is only drained here; the caller's own wait reports a server that never listened
}

// stop ends the server's whole process group: TERM, then KILL after a short grace.
func (s *server) stop() error {
	var err error
	s.stopOnce.Do(func() {
		err = proc.SignalGroup(s.cmd.Process, false)
		select {
		case <-s.exited:
		case <-time.After(3 * time.Second):
		}
		// the leader may exit before its children, so the group is killed either way
		err = errors.Join(err, proc.SignalGroup(s.cmd.Process, true))
		<-s.exited
		if s.onStop != nil {
			s.onStop()
		}
	})
	return err
}

func (s *server) endpoint() servers.Endpoint {
	return servers.Endpoint{Link: servers.LinkLoopback, Addr: strings.TrimPrefix(s.base, "http://")}
}

func (s *server) alive() bool {
	select {
	case <-s.exited:
		return false
	default:
		return true
	}
}

// request builds one authenticated request; body is JSON-encoded when present.
func (s *server) request(ctx context.Context, method, path string, body any) (*http.Request, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, fmt.Errorf("opencode %s %s: encode: %w", method, path, err)
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, rd)
	if err != nil {
		return nil, fmt.Errorf("opencode %s %s: %w", method, path, err)
	}
	req.SetBasicAuth("opencode", s.password)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// call sends one JSON request to the server; out may be nil when the reply body is not needed.
func (s *server) call(ctx context.Context, method, path string, body, out any) error {
	req, err := s.request(ctx, method, path, body)
	if err != nil {
		return err
	}
	resp, err := loopback.Do(req)
	if err != nil {
		return fmt.Errorf("opencode %s %s: %w", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, replyMax))
	if err != nil {
		return fmt.Errorf("opencode %s %s: read: %w", method, path, err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("opencode %s %s: HTTP %d: %s", method, path, resp.StatusCode, truncate(string(data), errBodyMax))
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("opencode %s %s: decode: %w", method, path, err)
	}
	return nil
}

// serverInfo is the part of GET /api/info the pool reads.
type serverInfo struct {
	Version string `json:"version"`
	PID     int    `json:"pid"`
}

func (s *server) info(ctx context.Context) (serverInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var info serverInfo
	err := s.call(ctx, http.MethodGet, "/api/info", nil, &info)
	return info, err
}

// sessionOpts are the per-run settings a leased session is created with.
type sessionOpts struct {
	ID          string
	Title       string
	Model       *modelRef
	Permissions []permissionRule
	Cold        bool // an explicit session id or the caller's choice keeps the run off the warm servers
}

type modelRef struct {
	ProviderID string `json:"providerID"`
	ID         string `json:"id"`
	Variant    string `json:"variant,omitempty"`
}

type permissionRule struct {
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Effect   string `json:"effect"`
}

// createSession makes a session at dir and overwrites its environment with the caller's own values.
func (s *server) createSession(ctx context.Context, dir string, env []string, opts sessionOpts) (string, error) {
	body := map[string]any{"location": map[string]string{"directory": dir}}
	if opts.ID != "" {
		body["id"] = opts.ID
	}
	if opts.Title != "" {
		body["title"] = opts.Title
	}
	if opts.Model != nil {
		body["model"] = opts.Model
	}
	if opts.Permissions != nil {
		body["permissions"] = opts.Permissions
	}
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := s.call(ctx, http.MethodPost, "/api/session", body, &created); err != nil {
		return "", err
	}
	if !strings.HasPrefix(created.Data.ID, "ses_") {
		return "", fmt.Errorf("opencode: unexpected session id %q", created.Data.ID)
	}
	vars := map[string]any{"variables": sessionVars(env)}
	path := "/api/session/" + url.PathEscape(created.Data.ID) + "/environment"
	if err := s.call(ctx, http.MethodPut, path, vars, nil); err != nil {
		if delErr := s.deleteSession(created.Data.ID); delErr != nil {
			return "", errors.Join(err, fmt.Errorf("%w: %w", errTeardown, delErr))
		}
		return "", err
	}
	return created.Data.ID, nil
}

// sessionVars is the caller's environment with the server's own password and config blanked.
func sessionVars(env []string) map[string]string {
	vars := map[string]string{passwordEnv: "", "OPENCODE_CONFIG": ""}
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k != passwordEnv && k != "OPENCODE_CONFIG" {
			vars[k] = v
		}
	}
	return vars
}

// deleteSession removes a session within a short bound of its own; the caller's context may already be done.
func (s *server) deleteSession(id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	path := "/api/session/" + url.PathEscape(id)
	req, err := s.request(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	resp, err := loopback.Do(req)
	if err != nil {
		return fmt.Errorf("opencode DELETE %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	// a 404 confirms the session is already gone, so the server need not be retired
	if resp.StatusCode/100 == 2 || resp.StatusCode == http.StatusNotFound {
		return nil
	}
	return fmt.Errorf("opencode DELETE %s: HTTP %d", path, resp.StatusCode)
}

// withoutNames drops every entry named in names, keeping order.
func withoutNames(env []string, names ...string) []string {
	return proc.ScrubEnv(env, proc.EnvRules{DropNames: names})
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
