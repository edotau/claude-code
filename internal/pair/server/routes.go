package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/pair/devices"
	"github.com/edotau/claude-code/internal/pair/proto"
	"github.com/edotau/claude-code/internal/pair/web"
)

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	secureHeaders(w)
	if r.Host != s.Address() || r.URL.IsAbs() {
		fail(w, http.StatusMisdirectedRequest, "wrong_host", "use the host's pairing link")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+s.Address() {
		fail(w, http.StatusForbidden, "wrong_origin", "cross-origin pairing requests are not accepted")
		return
	}
	api := r.URL.Path == "/v1" || strings.HasPrefix(r.URL.Path, "/v1/")
	caller, err := s.admit(r, api)
	if err != nil {
		admissionFailure(w, err)
		return
	}
	if api {
		s.api(w, r, caller)
		return
	}
	if r.URL.Path == "/pair" && r.Method == http.MethodPost {
		s.accept(w, r, caller.identity)
		return
	}
	web.ServeHTTP(w, r)
}

func (s *Server) api(w http.ResponseWriter, r *http.Request, caller admission) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(w, http.StatusMethodNotAllowed, "read_only", "the paired API is read-only")
		return
	}
	switch r.URL.Path {
	case "/v1/status":
		sessions, err := s.snapshot(r.Context())
		if err != nil {
			fail(w, http.StatusServiceUnavailable, "unavailable", "session status is unavailable")
			return
		}
		writeJSON(w, http.StatusOK, proto.Status{
			Schema: proto.Schema, StartedAt: s.started, Device: s.registration(caller.device), Sessions: sessions,
		})
	case "/v1/device":
		writeJSON(w, http.StatusOK, s.registration(caller.device))
	case "/v1/events":
		s.stream(w, r, caller)
	default:
		fail(w, http.StatusNotFound, "not_found", "unknown pairing API route")
	}
}

func (s *Server) accept(w http.ResponseWriter, r *http.Request, identity Identity) {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "bad_content_type", "send application/json")
		return
	}
	var request proto.PairAccept
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&request); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", "invalid pairing request")
		return
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		fail(w, http.StatusBadRequest, "bad_request", "expected one pairing request")
		return
	}
	if err := request.Validate(); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	result, err := s.redeem(request, identity)
	if errors.Is(err, ErrChallenge) {
		fail(w, http.StatusUnauthorized, "invalid_challenge", "mint a fresh pairing link on the host")
		return
	}
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "unavailable", "could not register this device")
		return
	}
	writeJSON(w, http.StatusCreated, result)
}

func (s *Server) snapshot(ctx context.Context) ([]proto.SessionStatus, error) {
	if s.sessions == nil {
		return []proto.SessionStatus{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := s.sessions(ctx)
	if err != nil {
		return nil, err
	}
	if len(rows) > 1024 {
		return nil, errors.New("session snapshot exceeds 1024 rows")
	}
	result := make([]proto.SessionStatus, 0, len(rows))
	for _, row := range rows {
		clean, err := s.cleanSession(row)
		if err != nil {
			return nil, err
		}
		result = append(result, clean)
	}
	return result, nil
}

func (s *Server) registration(device devices.Device) proto.DeviceRegistration {
	result := device.Registration()
	result.Name = s.scrubber.String(result.Name)
	return result
}

func secureHeaders(w http.ResponseWriter) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; "+
		"connect-src 'self'; base-uri 'none'; frame-ancestors 'none'; form-action 'none'")
}

func admissionFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, devices.ErrUnauthorized) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="pair"`)
		fail(w, http.StatusUnauthorized, "unauthorized", "Tailscale identity and paired bearer token required")
		return
	}
	fail(w, http.StatusServiceUnavailable, "unavailable", "paired-device registry is unavailable")
}

func fail(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, proto.Error{Schema: proto.Schema, Code: code, Message: message})
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		http.Error(w, "could not encode pairing response", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(append(data, '\n'))
}
