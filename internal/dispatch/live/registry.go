// Package live owns held handles and their authenticated local sockets, without selecting or starting drivers.
package live

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/subagents"
)

// Options keeps resource decisions and message persistence with the caller.
type Options struct {
	Cap        int
	IdleExpiry time.Duration
	OnBusy     func(ids.DispatchID, string) error
}

// HoldResult leaves ownership with the caller when Session is nil, including at capacity.
type HoldResult struct {
	Session    *Session
	CapReached bool
	Count      int
	Cap        int
}

// Registry serializes socket publication and capacity accounting.
type Registry struct {
	mu       sync.Mutex
	dir      string
	options  Options
	sessions map[ids.DispatchID]*Session
	closed   bool
	errs     []error
}

// New requires a persistence callback so a busy request always has somewhere to go.
func New(dir string, options Options) (*Registry, error) {
	if options.Cap == 0 {
		options.Cap = 4
	}
	if options.IdleExpiry == 0 {
		options.IdleExpiry = 10 * time.Minute
	}
	if dir == "" || options.Cap < 1 || options.IdleExpiry < 0 || options.OnBusy == nil {
		return nil, errors.New("live: directory, positive limits and OnBusy callback are required")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("live directory: %w", err)
	}
	return &Registry{dir: dir, options: options, sessions: make(map[ids.DispatchID]*Session)}, nil
}

// Hold transfers an idle, already-started handle only on success; capacity is a result, not an error.
func (r *Registry) Hold(trace subagents.Trace, handle subagents.SessionHandle) (HoldResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	result := HoldResult{Count: len(r.sessions), Cap: r.options.Cap}
	if r.closed {
		return result, errors.New("live: registry closed")
	}
	if !trace.Dispatch.IsValid() || handle == nil {
		return result, errors.New("live: invalid dispatch or nil handle")
	}
	if _, exists := r.sessions[trace.Dispatch]; exists {
		return result, errors.New("live: dispatch already held")
	}
	if result.Count >= result.Cap {
		result.CapReached = true
		return result, nil
	}
	path := filepath.Join(r.dir, string(trace.Dispatch)+".sock")
	session, err := newSession(r, trace, path, handle)
	if err != nil {
		return result, err
	}
	r.sessions[trace.Dispatch] = session
	result.Session, result.Count = session, result.Count+1
	go session.accept()
	go session.pump()
	session.mu.Lock()
	session.armIdle()
	session.mu.Unlock()
	return result, nil
}

// Errors returns asynchronous I/O and cleanup failures without logging request or credential contents.
func (r *Registry) Errors() []error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]error(nil), r.errs...)
}

func (r *Registry) record(err error) {
	if err == nil {
		return
	}
	r.mu.Lock()
	r.errs = append(r.errs, err)
	r.mu.Unlock()
}

func (r *Registry) remove(s *Session) {
	r.mu.Lock()
	if r.sessions[s.trace.Dispatch] == s {
		delete(r.sessions, s.trace.Dispatch)
	}
	r.mu.Unlock()
}

// Close attempts every handle even when one cleanup fails.
func (r *Registry) Close() error {
	r.mu.Lock()
	r.closed = true
	sessions := make([]*Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		sessions = append(sessions, s)
	}
	r.mu.Unlock()
	var errs []error
	for _, s := range sessions {
		errs = append(errs, s.Close())
	}
	return errors.Join(errs...)
}
