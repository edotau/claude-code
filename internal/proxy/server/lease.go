package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/driver/opencode"
	"github.com/edotau/claude-code/internal/proxy"
	"github.com/edotau/claude-code/internal/routing/providers"
)

// maxLeaseBody bounds a lease request: a full child env with an inline opencode config.
const maxLeaseBody = 4 << 20

// serveSecretRoute answers the routes only a client-secret holder may call: session mints and warm-serve leases.
func (r *Router) serveSecretRoute(w http.ResponseWriter, req *http.Request) {
	switch {
	case !r.secretOK(req): // a session token never mints another or leases a server
		r.refuse(w, req, http.StatusUnauthorized, "proxy: missing or wrong client secret")
	case req.URL.Path == proxy.SessionPath:
		r.serveSession(w, req)
	default:
		r.serveLease(w, req)
	}
}

// secretRoute reports a path serveSecretRoute answers.
func secretRoute(path string) bool {
	return path == proxy.SessionPath || path == proxy.LeasePath || path == proxy.ReleasePath
}

// serveLease answers LeasePath and ReleasePath; a router with no pool (scoped, tests) answers 404: callers go cold.
func (r *Router) serveLease(w http.ResponseWriter, req *http.Request) {
	switch {
	case r.leases == nil:
		r.refuse(w, req, http.StatusNotFound, "proxy: no warm opencode pool here")
	case req.Method != http.MethodPost:
		r.refuse(w, req, http.StatusMethodNotAllowed, "proxy: POST only")
	case req.URL.Path == proxy.ReleasePath:
		var in proxy.ReleaseRequest
		if json.NewDecoder(http.MaxBytesReader(w, req.Body, 16<<10)).Decode(&in) != nil {
			writeError(w, http.StatusBadRequest, "proxy: want POST with a JSON body")
			return
		}
		r.leases.Release(in.ID, in.Drop)
		w.WriteHeader(http.StatusNoContent)
	default:
		r.serveLeaseAsk(w, req)
	}
}

// serveLeaseAsk leases a warm pair session for the request, fenced to the caller's route tokens.
func (r *Router) serveLeaseAsk(w http.ResponseWriter, req *http.Request) {
	var in proxy.LeaseRequest
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, maxLeaseBody)).Decode(&in) != nil {
		writeError(w, http.StatusBadRequest, "proxy: want POST with a JSON body")
		return
	}
	allows, err := r.tokenFence(in.Env)
	if err != nil {
		writeError(w, http.StatusBadRequest, "proxy: lease: "+err.Error())
		return
	}
	rep, err := r.leases.Lease(req.Context(), opencode.LeaseInput{Bin: in.Bin, Dir: in.Dir, Env: in.Env, Holder: in.PID,
		Allows: allows})
	if err != nil {
		writeError(w, http.StatusBadGateway, "proxy: lease: "+err.Error())
		return
	}
	if req.Context().Err() != nil {
		r.leases.Release(rep.ID, false)
		return
	}
	b, _ := json.Marshal(rep)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(b); err != nil || req.Context().Err() != nil {
		r.leases.Release(rep.ID, false)
	}
}

// sessionTokenRe finds signed route tokens (cct_<claims>.<mac>, base64url) inside env values and inline configs.
var sessionTokenRe = regexp.MustCompile(proxy.SessionTokenPrefix + `[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)

// tokenFence verifies env's live route tokens; allows holds a profile every one of them serves within its fence.
func (r *Router) tokenFence(env []string) (allows func(string) bool, err error) {
	var claims []proxy.SessionClaims
	seen := map[string]bool{}
	for _, kv := range env {
		for _, tok := range sessionTokenRe.FindAllString(kv, -1) {
			if seen[tok] {
				continue
			}
			seen[tok] = true
			c, why := r.sessions.verify(tok)
			if why == "" {
				why = r.sessions.probe(c.PID, c.Start)
			}
			if why != "" {
				return nil, errors.New("route token: " + why)
			}
			claims = append(claims, c)
		}
	}
	if len(claims) == 0 {
		return nil, errors.New("no route token: only a routed dispatch leases a warm session")
	}
	return func(profile string) bool {
		return !slices.ContainsFunc(claims, func(c proxy.SessionClaims) bool {
			return !slices.Contains(c.Profiles, profile) || !c.FenceAllows(profile)
		})
	}, nil
}

// opencodeSessionHeader is the session id opencode sends on every provider request.
const opencodeSessionHeader = "X-Opencode-Session"

// leaseDispatch swaps a pair server's /d/<tag> for the dispatch its requesting session serves, for logs and usage.
func (r *Router) leaseDispatch(req *http.Request) *http.Request {
	tag, _ := req.Context().Value(dispatchKey{}).(string)
	if r.leases == nil || !strings.HasPrefix(tag, proxy.LeaseTagPrefix) {
		return req
	}
	id := r.leases.DispatchOf(tag, req.Header.Get(opencodeSessionHeader))
	if id == "" {
		return req
	}
	ctx := providers.WithRanIdentity(req.Context(), func(identity string) { proxy.WriteRanIdentity(id, identity) })
	return req.WithContext(context.WithValue(ctx, dispatchKey{}, id))
}
