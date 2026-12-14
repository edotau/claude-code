package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// maxVaultBody bounds a /vault/seal or /auth/login request body.
const maxVaultBody = 1 << 20

// SealRequest is the POST /vault/seal body; Value is stored in the vault and never echoed back.
type SealRequest struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// LoginRequest is the POST /auth/login body naming the provider profile to log in.
type LoginRequest struct {
	Provider string `json:"provider"`
	Profile  string `json:"profile,omitempty"`
}

// LoginReply is the POST /auth/login result; it carries status only, never token text.
type LoginReply struct {
	OK       bool   `json:"ok"`
	Status   string `json:"status"`
	Provider string `json:"provider,omitempty"`
	Profile  string `json:"profile,omitempty"`
}

// VaultAuthHandler seals vault values and runs provider logins on behalf of a same-UID caller.
type VaultAuthHandler interface {
	Seal(ctx context.Context, req SealRequest) error
	Login(ctx context.Context, req LoginRequest) (LoginReply, error)
}

// SetVaultAuth registers the handler served on POST /vault/seal and POST /auth/login.
func (m *MaskServer) SetVaultAuth(h VaultAuthHandler) {
	m.mu.Lock()
	m.vaultAuth = h
	m.mu.Unlock()
}

func (m *MaskServer) serveVaultAuth(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	h := m.vaultAuth
	m.mu.Unlock()
	if h == nil {
		replyJSON(w, http.StatusNotImplemented, map[string]any{"ok": false, "error": "vault auth unsupported"})
		return
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxVaultBody+1))
	if err != nil || len(data) > maxVaultBody {
		replyJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"ok": false, "error": "request unreadable or too large"})
		return
	}
	var out any
	if r.URL.Path == "/vault/seal" {
		out, err = m.sealSecret(r.Context(), h, data)
	} else {
		out, err = m.login(r.Context(), h, data)
	}
	var bad *badRequestError
	switch {
	case errors.As(err, &bad):
		replyJSON(w, http.StatusBadRequest, map[string]any{"ok": false, "error": bad.Error()})
	case err != nil:
		replyJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": "request failed"})
	default:
		replyJSON(w, http.StatusOK, out)
	}
}

type badRequestError struct{ msg string }

func (e *badRequestError) Error() string { return e.msg }

func (m *MaskServer) sealSecret(ctx context.Context, h VaultAuthHandler, data []byte) (any, error) {
	var req SealRequest
	if json.Unmarshal(data, &req) != nil || req.Name == "" {
		return nil, &badRequestError{"expected {\"name\": string, \"value\": string}"}
	}
	if err := h.Seal(ctx, req); err != nil {
		return nil, err
	}
	if err := m.Reload(ctx); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "name": req.Name}, nil
}

func (m *MaskServer) login(ctx context.Context, h VaultAuthHandler, data []byte) (any, error) {
	var req LoginRequest
	if json.Unmarshal(data, &req) != nil || req.Provider == "" {
		return nil, &badRequestError{"expected {\"provider\": string}"}
	}
	reply, err := h.Login(ctx, req)
	if err != nil {
		return nil, err
	}
	if err := m.Reload(ctx); err != nil {
		return nil, err
	}
	return reply, nil
}

func replyJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
