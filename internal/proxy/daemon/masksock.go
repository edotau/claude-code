package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
	"github.com/edotau/claude-code/internal/platform/redact"
	"github.com/edotau/claude-code/internal/provider/auth"
)

// maxMaskBody matches the mask client's response bound.
const maxMaskBody = 8 << 20

// SecretSource lists and reads registered secrets; *vault.Store satisfies it.
type SecretSource interface {
	ListSecrets() ([]string, error)
	GetSecret(ctx context.Context, name string) (string, error)
}

// SecretSnapshotter is an optional fast path that returns all secrets in one open when a stamp changes.
type SecretSnapshotter interface {
	SnapshotSecrets(ctx context.Context, prevStamp string) (values []string, stamp string, changed bool, err error)
}

// MaskServer serves POST /mask on a 0600 unix socket, admitting only peers with this process's uid.
type MaskServer struct {
	path      string
	secrets   SecretSource
	uid       int
	scrubber  atomic.Pointer[redact.Scrubber]
	ln        net.Listener
	http      *http.Server
	boundInfo os.FileInfo
	handoff   func(context.Context, HandoffRequest) (int, error)
	onRetire  func()
	onFail    func()
	mu        sync.Mutex
	reloadMu  sync.Mutex
	lastStamp string
	vaultAuth VaultAuthHandler
}

// NewMaskServer prepares the socket at path; secrets may be nil, leaving only the built-in patterns.
func NewMaskServer(path string, secrets SecretSource) (*MaskServer, error) {
	if path == "" {
		return nil, errors.New("daemon: mask socket needs a path")
	}
	m := &MaskServer{path: path, secrets: secrets, uid: os.Getuid()}
	m.scrubber.Store(redact.NewScrubber())
	return m, nil
}

// Path is the socket file.
func (m *MaskServer) Path() string { return m.path }

// SetHandoff registers the same-UID listener handoff callback and retirement/recovery hooks served on POST /handoff.
func (m *MaskServer) SetHandoff(fn func(context.Context, HandoffRequest) (int, error), onRetire, onFail func()) {
	m.mu.Lock()
	m.handoff, m.onRetire, m.onFail = fn, onRetire, onFail
	m.mu.Unlock()
}

// Reload adds current credential literals while retaining prior values for in-flight output across rotations.
func (m *MaskServer) Reload(ctx context.Context) error {
	if m.secrets == nil {
		return nil
	}
	if snap, ok := m.secrets.(SecretSnapshotter); ok {
		return m.reloadSnapshot(ctx, snap)
	}
	names, err := m.secrets.ListSecrets()
	if err != nil {
		return fmt.Errorf("daemon: list secrets: %w", err)
	}
	values := make([]string, 0, len(names))
	for _, name := range names {
		value, err := m.secrets.GetSecret(ctx, name)
		if err != nil {
			return fmt.Errorf("daemon: read secret %s: %w", name, err)
		}
		values = append(values, auth.CredentialLiterals(value)...)
	}
	m.mergeScrubberValues(values)
	return nil
}

func (m *MaskServer) reloadSnapshot(ctx context.Context, snap SecretSnapshotter) error {
	m.reloadMu.Lock()
	defer m.reloadMu.Unlock()
	rawValues, stamp, changed, err := snap.SnapshotSecrets(ctx, m.lastStamp)
	if err != nil {
		return fmt.Errorf("daemon: snapshot secrets: %w", err)
	}
	if !changed {
		return nil
	}
	values := make([]string, 0, len(rawValues))
	for _, value := range rawValues {
		values = append(values, auth.CredentialLiterals(value)...)
	}
	m.mergeScrubberValues(values)
	m.lastStamp = stamp
	return nil
}

func (m *MaskServer) mergeScrubberValues(values []string) {
	for {
		previous := m.scrubber.Load()
		if m.scrubber.CompareAndSwap(previous, previous.WithValues(values)) {
			return
		}
	}
}

// Listen loads the secrets, binds a 0600 socket beside the path in a 0700 directory, then renames it over the path.
func (m *MaskServer) Listen(ctx context.Context) error {
	if err := m.Reload(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return err
	}
	if err := checkSocketPath(m.path); err != nil {
		return err
	}
	ln, boundInfo, err := bindAndSwap(ctx, m.path)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.boundInfo = boundInfo
	m.ln = &peerListener{Listener: ln, uid: m.uid}
	m.http = &http.Server{Handler: http.HandlerFunc(m.serveMask), ReadHeaderTimeout: 5 * time.Second}
	m.mu.Unlock()
	return nil
}

// bindAndSwap binds at a temporary name and renames it over path, so a live predecessor's path never goes missing.
func bindAndSwap(ctx context.Context, path string) (net.Listener, os.FileInfo, error) {
	tmp := filepath.Join(filepath.Dir(path), fmt.Sprintf(".mask.%d.sock", os.Getpid())) // short: sun_path is ~104 bytes
	if err := removeStaleSocket(tmp); err != nil {
		return nil, nil, err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", tmp)
	if err != nil {
		return nil, nil, err
	}
	if uln, ok := ln.(*net.UnixListener); ok {
		uln.SetUnlinkOnClose(false) // Close() unlinks only when the path's inode still matches boundInfo
	}
	fail := func(err error) (net.Listener, os.FileInfo, error) {
		_ = ln.Close()
		_ = os.Remove(tmp)
		return nil, nil, err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return fail(err)
	}
	boundInfo, err := os.Lstat(tmp)
	if err != nil {
		return fail(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fail(err)
	}
	return ln, boundInfo, nil
}

// checkSocketPath refuses to replace anything at path that is not a socket.
func checkSocketPath(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("daemon: %s exists and is not a socket", path)
	}
	return nil
}

// removeStaleSocket deletes a leftover socket file but refuses to delete anything that is not a socket.
func removeStaleSocket(path string) error {
	if err := checkSocketPath(path); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Serve blocks until Close; Listen must have succeeded.
func (m *MaskServer) Serve() error {
	m.mu.Lock()
	srv, ln := m.http, m.ln
	m.mu.Unlock()
	if srv == nil {
		return errors.New("daemon: mask socket is not listening")
	}
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// EnsureBound re-binds and serves the unix socket if an aborted replacement unlinked or replaced this server's file.
func (m *MaskServer) EnsureBound(ctx context.Context) error {
	m.mu.Lock()
	bound, oldSrv := m.boundInfo, m.http
	m.mu.Unlock()
	if cur, err := os.Lstat(m.path); err == nil && bound != nil && os.SameFile(bound, cur) {
		return nil
	}
	if err := m.Listen(ctx); err != nil {
		return err
	}
	go func() { _ = m.Serve() }()
	if oldSrv != nil {
		go func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			_ = oldSrv.Shutdown(shutCtx)
			cancel()
		}()
	}
	return nil
}

// Close gracefully drains active socket calls and removes the socket file only when it still names this server's inode.
func (m *MaskServer) Close() error {
	m.mu.Lock()
	srv, bound := m.http, m.boundInfo
	m.mu.Unlock()
	var err error
	if srv != nil {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = srv.Shutdown(shutCtx)
		cancel()
	}
	if cur, statErr := os.Lstat(m.path); statErr == nil && (bound == nil || os.SameFile(bound, cur)) {
		if rmErr := os.Remove(m.path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && err == nil {
			err = rmErr
		}
	}
	return err
}

func (m *MaskServer) serveMask(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/handoff" && r.Method == http.MethodPost {
		m.serveHandoff(w, r)
		return
	}
	if (r.URL.Path == "/vault/seal" || r.URL.Path == "/vault/key" || r.URL.Path == "/auth/login") &&
		r.Method == http.MethodPost {
		m.serveVaultAuth(w, r)
		return
	}
	if r.URL.Path != "/mask" || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxMaskBody+1))
	if err != nil || len(data) > maxMaskBody {
		http.Error(w, "request unreadable or too large", http.StatusRequestEntityTooLarge)
		return
	}
	var in struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(data, &in) != nil || in.Text == nil {
		http.Error(w, "expected {\"text\": string}", http.StatusBadRequest)
		return
	}
	text, masked := m.mask(r.Context(), *in.Text)
	out := struct {
		Text   string `json:"text"`
		Masked int    `json:"masked"`
	}{Text: text, Masked: masked}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

func (m *MaskServer) mask(ctx context.Context, text string) (string, int) {
	// Demand refresh avoids polling gaps; an unreadable vault must not return unmasked opaque tokens.
	if err := m.Reload(ctx); err != nil {
		return "[REDACTED]", 1
	}
	return m.scrubber.Load().Scrub(text)
}

func (m *MaskServer) serveHandoff(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	fn, onRetire, onFail := m.handoff, m.onRetire, m.onFail
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if fn == nil {
		w.WriteHeader(http.StatusNotImplemented)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": ErrHandoffUnsupported.Error()})
		return
	}
	var req HandoffRequest // an empty body is a plain handoff, as sent by callers that predate the field
	data, rerr := io.ReadAll(io.LimitReader(r.Body, maxMaskBody))
	if rerr != nil || (len(data) > 0 && json.Unmarshal(data, &req) != nil) {
		// A cut-off {"if_idle":true must not turn into an unconditional handoff of a busy daemon.
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": "handoff request unreadable"})
		return
	}
	pid, err := fn(r.Context(), req)
	if busy, ok := errors.AsType[*BusyError](err); ok {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(handoffReply{Error: busy.Error(), Busy: &busy.Busy})
		return // nothing was spawned or clobbered, so the endpoints need no recovery
	}
	if err != nil {
		code := http.StatusServiceUnavailable
		if errors.Is(err, ErrHandoffUnsupported) {
			code = http.StatusNotImplemented
		}
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": err.Error()})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if onFail != nil {
			onFail()
		}
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": pid})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	if onRetire != nil {
		go onRetire()
	}
}

// peerListener drops every connection whose peer uid differs from the daemon's.
type peerListener struct {
	net.Listener
	uid int
}

func (l *peerListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		uc, ok := conn.(*net.UnixConn)
		if !ok {
			_ = conn.Close()
			continue
		}
		if uid, err := proc.PeerUID(uc); err != nil || uid != l.uid {
			_ = conn.Close()
			continue
		}
		return conn, nil
	}
}
