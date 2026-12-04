package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/edotau/claude-code/internal/pair/proto"
)

type broadcasts struct {
	mu      sync.Mutex
	clients map[chan proto.SessionEvent]struct{}
}

// Publish pushes display metadata after the embedding application has updated its snapshot source.
// A slow client is disconnected and obtains a fresh snapshot on reconnect; no unbounded history is retained.
func (s *Server) Publish(session proto.SessionStatus) error {
	clean, err := s.cleanSession(session)
	if err != nil {
		return err
	}
	kind := proto.Update
	if clean.Status.Terminal() {
		kind = proto.Done
	}
	event := proto.SessionEvent{Schema: proto.Schema, Type: kind, At: time.Now().UTC(), Session: &clean}
	s.events.mu.Lock()
	defer s.events.mu.Unlock()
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

func (b *broadcasts) subscribe() (<-chan proto.SessionEvent, func()) {
	client := make(chan proto.SessionEvent, 32)
	b.mu.Lock()
	b.clients[client] = struct{}{}
	b.mu.Unlock()
	return client, func() {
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
	events, unsubscribe := s.events.subscribe()
	defer unsubscribe()
	rows, err := s.snapshot(r.Context())
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "unavailable", "session status is unavailable")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("X-Accel-Buffering", "no")
	if !s.streamAuthorized(caller) || !sendEvent(w, proto.SessionEvent{
		Schema: proto.Schema, Type: proto.Snapshot, At: time.Now().UTC(), Sessions: rows,
	}) {
		return
	}
	s.follow(w, r, caller, events)
}

func (s *Server) follow(w http.ResponseWriter, r *http.Request, caller admission, events <-chan proto.SessionEvent) {
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case next, ok := <-events:
			if !ok || !s.streamAuthorized(caller) || !sendEvent(w, next) {
				return
			}
		case <-heartbeat.C:
			refreshed, err := s.admit(r, true)
			if err != nil || refreshed.device.DeviceID != caller.device.DeviceID || !sendFrame(w, ": keepalive\n\n") {
				return
			}
		}
	}
}

func (s *Server) streamAuthorized(caller admission) bool {
	_, err := s.devices.Authenticate(caller.token, caller.identity.Node, caller.identity.User)
	return err == nil
}

func sendEvent(w http.ResponseWriter, event proto.SessionEvent) bool {
	data, err := json.Marshal(event)
	if err != nil {
		return false
	}
	return sendFrame(w, fmt.Sprintf("event: %s\ndata: %s\n\n", event.Type, data))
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
