package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
)

// history is how many published events a client can resume across with Last-Event-ID.
const history = 256

type broadcasts struct {
	mu      sync.Mutex
	clients map[chan proto.SessionEvent]struct{}
	seq     uint64
	ring    []proto.SessionEvent
}

// newBroadcasts starts ids at the start time in ms, so an id from an earlier serve run never resumes this one.
func newBroadcasts() broadcasts {
	return broadcasts{clients: make(map[chan proto.SessionEvent]struct{}), seq: uint64(time.Now().UnixMilli())}
}

// Publish pushes display metadata after the snapshot source changed; Serve's watch calls it on every change.
// A slow client is disconnected and resumes from its last event id, or resnapshots once it has fallen out of history.
func (s *Server) Publish(session proto.SessionStatus) error {
	clean, err := s.cleanSession(session)
	if err != nil {
		return err
	}
	kind := proto.Update
	if clean.Status.Terminal() {
		kind = proto.Done
	}
	s.events.mu.Lock()
	defer s.events.mu.Unlock()
	s.events.seq++
	event := proto.SessionEvent{Schema: proto.Schema, Seq: s.events.seq, Type: kind, At: time.Now().UTC(), Session: &clean}
	s.events.ring = append(s.events.ring, event)
	if len(s.events.ring) > history {
		s.events.ring = s.events.ring[1:]
	}
	for client := range s.events.clients {
		select {
		case client <- event:
		default:
			delete(s.events.clients, client)
			close(client)
		}
	}
	return nil
}

func (s *Server) cleanSession(session proto.SessionStatus) (proto.SessionStatus, error) {
	if !session.Status.IsValid() || !validSessionID(session.ID) {
		return proto.SessionStatus{}, errors.New("invalid session id or status")
	}
	if err := proto.ValidateName(session.Name); err != nil {
		return proto.SessionStatus{}, err
	}
	session.ID = s.scrubber.String(session.ID)
	session.Name = s.scrubber.String(session.Name)
	if session.UpdatedAt.IsZero() {
		session.UpdatedAt = time.Now()
	}
	session.UpdatedAt = session.UpdatedAt.UTC()
	return session, nil
}

func validSessionID(id string) bool {
	if len(id) == 0 || len(id) > 128 || !utf8.ValidString(id) || strings.TrimSpace(id) != id {
		return false
	}
	for _, r := range id {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// subscribe returns the live channel, the events after `after` still in history, the current seq, and whether
// `after` could be served from history.
func (b *broadcasts) subscribe(after uint64) (<-chan proto.SessionEvent, []proto.SessionEvent, uint64, bool, func()) {
	client := make(chan proto.SessionEvent, 32)
	b.mu.Lock()
	b.clients[client] = struct{}{}
	var missed []proto.SessionEvent
	for _, event := range b.ring {
		if event.Seq > after {
			missed = append(missed, event)
		}
	}
	resumable := after > 0 && after <= b.seq && (len(b.ring) == 0 || b.ring[0].Seq <= after+1)
	seq := b.seq
	b.mu.Unlock()
	return client, missed, seq, resumable, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		if _, present := b.clients[client]; present {
			delete(b.clients, client)
			close(client)
		}
	}
}

func (s *Server) stream(w http.ResponseWriter, r *http.Request, caller admission) {
	if _, ok := w.(http.Flusher); !ok {
		fail(w, http.StatusInternalServerError, "unavailable", "streaming is unavailable")
		return
	}
	after, _ := strconv.ParseUint(r.Header.Get("Last-Event-ID"), 10, 64)
	events, missed, seq, resumable, unsubscribe := s.events.subscribe(after)
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	if resumable {
		for _, event := range missed {
			if !s.still(caller) || !sendEvent(w, event) {
				return
			}
		}
	} else if !s.sendSnapshot(w, r, caller, after > 0, seq) {
		return
	}
	s.follow(w, r, caller, events, seq)
}

// sendSnapshot starts or restarts a stream; a failed resume sends reset first so the client drops its state.
func (s *Server) sendSnapshot(w http.ResponseWriter, r *http.Request, caller admission, reset bool, seq uint64) bool {
	rows, err := s.snapshot(r.Context())
	if err != nil || !s.still(caller) {
		return false
	}
	now := time.Now().UTC()
	if reset && !sendEvent(w, proto.SessionEvent{Schema: proto.Schema, Seq: seq, Type: proto.Reset, At: now}) {
		return false
	}
	return sendEvent(w, proto.SessionEvent{Schema: proto.Schema, Seq: seq, Type: proto.Snapshot, At: now, Sessions: rows})
}

func (s *Server) follow(w http.ResponseWriter, r *http.Request, caller admission, events <-chan proto.SessionEvent,
	sent uint64) {
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case next, ok := <-events:
			if !ok || !s.still(caller) {
				return
			}
			if next.Seq <= sent {
				continue // already replayed from history
			}
			if sent = next.Seq; !sendEvent(w, next) {
				return
			}
		case <-heartbeat.C:
			refreshed, err := s.admit(r, true)
			if err != nil || refreshed.key != caller.key || !sendFrame(w, ": keepalive\n\n") {
				return
			}
		}
	}
}

// still rechecks a stored grant before each write, so a revoke ends a stream at its next event; identity is
// rechecked by WhoIs at every heartbeat.
func (s *Server) still(caller admission) bool {
	var err error
	switch {
	case caller.device.DeviceID != "":
		_, err = s.devices.Authenticate(caller.token, caller.identity.Node, caller.identity.User)
	case strings.HasPrefix(caller.key, "approval:"):
		_, err = s.devices.AuthenticateApproval(caller.token, caller.identity.Node, caller.identity.User, s.serveID)
	}
	return err == nil
}

func sendEvent(w http.ResponseWriter, event proto.SessionEvent) bool {
	data, err := json.Marshal(event)
	if err != nil {
		return false
	}
	return sendFrame(w, fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", event.Seq, event.Type, data))
}

func sendFrame(w http.ResponseWriter, frame string) bool {
	controller := http.NewResponseController(w)
	if err := controller.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return false
	}
	if _, err := fmt.Fprint(w, frame); err != nil {
		return false
	}
	return controller.Flush() == nil
}

// watch polls the snapshot source and publishes each change, so live events need no hook in the producers.
func (s *Server) watch(ctx context.Context) {
	if s.config.Sessions == nil {
		return
	}
	every := s.config.Poll
	if every <= 0 {
		every = 2 * time.Second
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	seen := map[string]proto.SessionStatus{}
	first := true
	for {
		if rows, err := s.snapshot(ctx); err == nil {
			for _, row := range rows {
				if old, ok := seen[row.ID]; !first && (!ok || old.Status != row.Status || !old.UpdatedAt.Equal(row.UpdatedAt)) {
					_ = s.Publish(row)
				}
				seen[row.ID] = row
			}
			first = false
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
