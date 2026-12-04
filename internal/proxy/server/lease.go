package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strconv"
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

// serveLeaseAsk leases a warm server for the request's env, its route tokens re-minted for this daemon.
func (r *Router) serveLeaseAsk(w http.ResponseWriter, req *http.Request) {
	var in proxy.LeaseRequest
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, maxLeaseBody)).Decode(&in) != nil {
		writeError(w, http.StatusBadRequest, "proxy: want POST with a JSON body")
		return
	}
	env, keyEnv, err := r.daemonTokens(in.Env)
	if err != nil {
		writeError(w, http.StatusBadRequest, "proxy: lease: "+err.Error())
		return
	}
	rep, err := r.leases.Lease(req.Context(), opencode.LeaseInput{Bin: in.Bin, Dir: in.Dir, Env: env, KeyEnv: keyEnv,
		Holder: in.PID})
	if err != nil {
		writeError(w, http.StatusBadGateway, "proxy: lease: "+err.Error())
		return
	}
	b, _ := json.Marshal(rep)
	writeJSON(w, http.StatusOK, b)
}

// sessionTokenRe finds signed route tokens (cct_<claims>.<mac>, base64url) inside env values and inline configs.
var sessionTokenRe = regexp.MustCompile(proxy.SessionTokenPrefix + `[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`)

// daemonTokens re-mints env's live route tokens bound to this daemon; key holds their bindings (one route, one key).
func (r *Router) daemonTokens(env []string) (spawn, key []string, err error) {
	minted, bound := map[string]string{}, map[string]string{}
	for _, kv := range env {
		for _, tok := range sessionTokenRe.FindAllString(kv, -1) {
			if _, ok := minted[tok]; ok {
				continue
			}
			c, why := r.sessions.verify(tok)
			if why == "" {
				why = r.sessions.probe(c.PID, c.Start)
			}
			if why != "" {
				return nil, nil, errors.New("route token: " + why)
			}
			if minted[tok], err = r.sessions.mintFenced(c.Profiles, os.Getpid(), c.Failover, c.Fence, c.Open); err != nil {
				return nil, nil, err
			}
			bound[tok] = strings.Join([]string{"cct:" + strings.Join(c.Profiles, ","), c.Failover,
				strings.Join(c.Fence, ","), strconv.FormatBool(c.Open)}, "|")
		}
	}
	return swapTokens(env, minted), swapTokens(env, bound), nil
}

func swapTokens(env []string, to map[string]string) []string {
	out := make([]string, len(env))
	for i, kv := range env {
		out[i] = sessionTokenRe.ReplaceAllStringFunc(kv, func(tok string) string { return to[tok] })
	}
	return out
}

// leaseDispatch swaps a warm server's /d/<lease tag> for the dispatch its current lease serves, for logs and usage.
func (r *Router) leaseDispatch(req *http.Request) *http.Request {
	tag, _ := req.Context().Value(dispatchKey{}).(string)
	if r.leases == nil || !strings.HasPrefix(tag, proxy.LeaseTagPrefix) {
		return req
	}
	id := r.leases.DispatchOf(tag)
	if id == "" {
		return req
	}
	ctx := providers.WithRanIdentity(req.Context(), func(identity string) { proxy.WriteRanIdentity(id, identity) })
	return req.WithContext(context.WithValue(ctx, dispatchKey{}, id))
}
