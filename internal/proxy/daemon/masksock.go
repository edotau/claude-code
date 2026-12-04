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
	mu        sync.Mutex
	reloadMu  sync.Mutex
	lastStamp string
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

// Listen loads the secrets and binds the socket with mode 0600 inside a 0700 directory.
func (m *MaskServer) Listen(ctx context.Context) error {
	if err := m.Reload(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.path), 0o700); err != nil {
		return err
	}
	if err := removeStaleSocket(m.path); err != nil {
		return err
	}
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", m.path)
	if err != nil {
		return err
	}
	if err := os.Chmod(m.path, 0o600); err != nil {
		_ = ln.Close()
		return err
	}
	m.mu.Lock()
	m.ln = &peerListener{Listener: ln, uid: m.uid}
	m.http = &http.Server{Handler: http.HandlerFunc(m.serveMask), ReadHeaderTimeout: 5 * time.Second}
	m.mu.Unlock()
	return nil
}

// removeStaleSocket deletes a leftover socket file but refuses to delete anything that is not a socket.
func removeStaleSocket(path string) error {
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
	return os.Remove(path)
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

// Close stops the listener and removes the socket file.
func (m *MaskServer) Close() error {
	m.mu.Lock()
	srv := m.http
	m.mu.Unlock()
	var err error
	if srv != nil {
		err = srv.Close()
	}
	if rmErr := os.Remove(m.path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) && err == nil {
		err = rmErr
	}
	return err
}

func (m *MaskServer) serveMask(w http.ResponseWriter, r *http.Request) {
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
