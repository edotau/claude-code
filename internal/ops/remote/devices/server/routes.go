package server

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/ops/remote/devices"
	"github.com/edotau/claude-code/internal/ops/remote/devices/page"
	"github.com/edotau/claude-code/internal/ops/remote/devices/proto"
)

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	secureHeaders(w)
	local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if local == nil || r.Host != local.String() || r.URL.IsAbs() {
		fail(w, http.StatusMisdirectedRequest, "wrong_host", "use the host's pairing link")
		return
	}
	if origin := r.Header.Get("Origin"); origin != "" && origin != "http://"+local.String() {
		fail(w, http.StatusForbidden, "wrong_origin", "cross-origin requests are not accepted")
		return
	}
	api := r.URL.Path == "/v1" || strings.HasPrefix(r.URL.Path, "/v1/")
	caller, err := s.admit(r, api)
	if err != nil {
		s.admissionFailure(w, err)
		return
	}
	switch {
	case api:
		s.api(w, r, caller)
	case r.URL.Path == "/pair" && r.Method == http.MethodPost:
		s.accept(w, r, caller.identity)
	case r.URL.Path == "/approve" && r.Method == http.MethodPost:
		s.approve(w, r, caller.identity)
	default:
		page.ServeHTTP(w, r)
	}
}

func (s *Server) api(w http.ResponseWriter, r *http.Request, caller admission) {
	if r.URL.Path == "/v1/rpc" {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			fail(w, http.StatusMethodNotAllowed, "method", "send RPC calls with POST")
			return
		}
		s.rpc(w, r, caller)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		fail(w, http.StatusMethodNotAllowed, "method", "this route is read-only")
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
			Schema: proto.Schema, StartedAt: s.started, Level: s.config.Level, Scope: caller.scope,
			Capabilities: proto.Capabilities, Device: s.registration(caller.device), Sessions: sessions,
		})
	case "/v1/device":
		writeJSON(w, http.StatusOK, s.registration(caller.device))
	case "/v1/events":
		s.stream(w, r, caller)
	default:
		fail(w, http.StatusNotFound, "not_found", "unknown API route")
	}
}

// decodeOne reads exactly one JSON value of at most limit bytes from a JSON request body.
func decodeOne(w http.ResponseWriter, r *http.Request, limit int64, into any) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mediaType != "application/json" {
		fail(w, http.StatusUnsupportedMediaType, "bad_content_type", "send application/json")
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(into); err != nil {
		fail(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return false
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		fail(w, http.StatusBadRequest, "bad_request", "expected one JSON value")
		return false
	}
	return true
}

func (s *Server) approve(w http.ResponseWriter, r *http.Request, identity Identity) {
	if s.config.Level != proto.Always {
		fail(w, http.StatusNotFound, "not_always", "this host does not use per-connection approval")
		return
	}
	var request proto.ApprovalRequest
	if !decodeOne(w, r, 4096, &request) {
		return
	}
	if err := proto.ValidateName(request.Name); err != nil || request.Schema != proto.Schema {
		fail(w, http.StatusBadRequest, "bad_request", "send schema 1 and a device name")
		return
	}
	ticket, err := s.requestApproval(request, identity)
	if errors.Is(err, devices.ErrCrowded) {
		fail(w, http.StatusTooManyRequests, "crowded", err.Error())
		return
	}
	if err != nil {
		fail(w, http.StatusServiceUnavailable, "unavailable", "could not record the approval request")
		return
	}
	writeJSON(w, http.StatusAccepted, ticket)
}

func (s *Server) accept(w http.ResponseWriter, r *http.Request, identity Identity) {
	if s.config.Level == proto.Always {
		fail(w, http.StatusNotFound, "always", "this host approves each connection; POST /approve instead")
		return
	}
	var request proto.PairAccept
	if !decodeOne(w, r, 4096, &request) {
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
	if s.config.Sessions == nil {
		return []proto.SessionStatus{}, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	rows, err := s.config.Sessions(ctx)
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

// admissionFailure names the level and the host command that would admit the caller (plan: one 401, actionable).
func (s *Server) admissionFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, devices.ErrPending):
		fail(w, http.StatusUnauthorized, "approval_pending", "waiting for the host: claude-code remote devices --approve <id>")
	case errors.Is(err, errLoopbackToken):
		fail(w, http.StatusUnauthorized, "unauthorized", "loopback: send the harness session token (cct_) as the bearer")
	case errors.Is(err, errLoopback):
		fail(w, http.StatusForbidden, "loopback", "open the pairing link on the Tailscale address")
	case errors.Is(err, devices.ErrUnauthorized):
		w.Header().Set("WWW-Authenticate", `Bearer realm="devices"`)
		fail(w, http.StatusUnauthorized, "unauthorized", s.admitHint())
	default:
		fail(w, http.StatusServiceUnavailable, "unavailable", "device registry is unavailable")
	}
}

func (s *Server) admitHint() string {
	switch s.config.Level {
	case proto.Always:
		return "level always: POST /approve, then the host runs claude-code remote devices --approve <id>"
	case proto.Cached:
		return "level cached: redeem a link from claude-code remote devices --serve on the host"
	}
	return "level tailnet: only the host's own Tailscale user is admitted without a paired device token"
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
