package daemon

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/edotau/claude-code/internal/platform/proc"
)

const (
	jevSystemOnePath   = "/v1/systemone"
	jevHealthPath      = "/health"
	jevDialTimeout     = 200 * time.Millisecond
	jevRequestTimeout  = 1500 * time.Millisecond
	jevBreakerHold     = 15 * time.Second
	jevMaxPayloadBytes = 4 << 20
)

// jevForwarder proxies loopback /v1/systemone and /health to an upstream Open-Jev server with a circuit-breaker.
type jevForwarder struct {
	baseURL     string
	stateDir    string
	client      *http.Client
	holdUntilNs atomic.Int64
	logf        func(string, ...any)
}

func newJevForwarder(baseURL, stateDir string, logf func(string, ...any)) *jevForwarder {
	base := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if base == "" {
		return nil
	}
	tr := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: jevDialTimeout, KeepAlive: 30 * time.Second}).DialContext,
		MaxIdleConns:        4,
		IdleConnTimeout:     60 * time.Second,
		TLSHandshakeTimeout: jevDialTimeout,
	}
	return &jevForwarder{
		baseURL:  base,
		stateDir: strings.TrimSpace(stateDir),
		client:   &http.Client{Transport: tr, Timeout: jevRequestTimeout},
		logf:     logf,
	}
}

func (f *jevForwarder) serve(w http.ResponseWriter, r *http.Request) {
	if hold, ok := proc.ActiveTrainingHold(proc.TrainingHoldPath(f.stateDir)); ok {
		http.Error(w, "jev paused for active training ("+hold.Summary()+")", http.StatusServiceUnavailable)
		return
	}
	if time.Now().UnixNano() < f.holdUntilNs.Load() {
		http.Error(w, "jev upstream cooling down", http.StatusServiceUnavailable)
		return
	}
	var body io.Reader
	if r.Body != nil && r.Method == http.MethodPost {
		raw, err := io.ReadAll(io.LimitReader(r.Body, jevMaxPayloadBytes))
		if err != nil {
			http.Error(w, "read request body failed", http.StatusBadRequest)
			return
		}
		body = bytes.NewReader(raw)
	}
	ctx, cancel := context.WithTimeout(r.Context(), jevRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, r.Method, f.baseURL+r.URL.Path, body)
	if err != nil {
		http.Error(w, "invalid jev upstream", http.StatusBadGateway)
		return
	}
	if ct := r.Header.Get("Content-Type"); ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		f.holdUntilNs.Store(time.Now().Add(jevBreakerHold).UnixNano())
		if f.logf != nil {
			f.logf("proxy: jev upstream unreachable (%v); circuit open for %s", err, jevBreakerHold)
		}
		http.Error(w, "jev upstream unreachable", http.StatusServiceUnavailable)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, io.LimitReader(resp.Body, jevMaxPayloadBytes))
}
