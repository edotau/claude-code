package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time" // tests refuse real DNS: mock API calls

	_ "github.com/edotau/claude-code/internal/platform/nonet"
)

func TestDoReturnsStatusBodyHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen", r.Header.Get("X-In")+r.Method)
		w.WriteHeader(http.StatusTeapot)
		w.Write([]byte("short"))
	}))
	defer srv.Close()
	st, body, hdr, err := Do(context.Background(), Call{URL: srv.URL, Header: http.Header{"X-In": {"a"}}, Limit: 10})
	if err != nil || st != http.StatusTeapot || string(body) != "short" || hdr.Get("X-Seen") != "aGET" {
		t.Fatalf("got %d %q %v %v", st, body, hdr, err)
	}
}

func TestDoBodyOverLimitIsErrTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(strings.Repeat("x", 11)))
	}))
	defer srv.Close()
	st, body, _, err := Do(context.Background(), Call{URL: srv.URL, Limit: 10})
	if !errors.Is(err, ErrTooLarge) || st != 200 || len(body) != 10 {
		t.Fatalf("got %d len=%d %v", st, len(body), err)
	}
	if _, body, _, err = Do(context.Background(), Call{URL: srv.URL, Limit: 11}); err != nil || len(body) != 11 {
		t.Fatalf("exact limit: len=%d %v", len(body), err)
	}
}

func TestDoAuthorizeErrorSendsNothing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	want := errors.New("no credential")
	st, _, _, err := Do(context.Background(), Call{URL: srv.URL, Limit: 10, Authorize: func(http.Header) error { return want }})
	if err != want || st != 0 || hits.Load() != 0 {
		t.Fatalf("err=%v status=%d hits=%d", err, st, hits.Load())
	}
}

func TestDoAuthorizeRunsAfterHeader(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.Header.Get("X-A")))
	}))
	defer srv.Close()
	h := http.Header{"X-A": {"old"}}
	_, body, _, err := Do(context.Background(), Call{URL: srv.URL, Header: h, Limit: 10,
		Authorize: func(h http.Header) error { h.Set("X-A", h.Get("X-A")+"+auth"); return nil }})
	if err != nil || string(body) != "old+auth" || h.Get("X-A") != "old" {
		t.Fatalf("body=%q err=%v caller header=%v", body, err, h)
	}
}

func TestDoNoRedirectReturnsThe3xx(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/next" {
			w.Write([]byte("followed"))
			return
		}
		http.Redirect(w, r, "/next", http.StatusFound)
	}))
	defer srv.Close()
	st, _, hdr, err := Do(context.Background(), Call{URL: srv.URL, Limit: 1000, NoRedirect: true})
	if err != nil || st != http.StatusFound || hdr.Get("Location") != "/next" {
		t.Fatalf("got %d %v %v", st, hdr, err)
	}
	if st, body, _, _ := Do(context.Background(), Call{URL: srv.URL, Limit: 10}); st != 200 || string(body) != "followed" {
		t.Fatalf("default follows: %d %q", st, body)
	}
}

func TestDoContextCancel(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if st, _, _, err := Do(ctx, Call{URL: srv.URL, Limit: 10}); err == nil || st != 0 {
		t.Fatalf("status=%d err=%v", st, err)
	}
}

func TestDoNilClientGetsTheDefaultTimeout(t *testing.T) {
	if Client.Timeout != 30*time.Second {
		t.Fatalf("default timeout %v", Client.Timeout)
	}
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	orig := Client.Timeout
	Client.Timeout = 50 * time.Millisecond
	t.Cleanup(func() { Client.Timeout = orig })
	start := time.Now()
	if _, _, _, err := Do(context.Background(), Call{URL: srv.URL, Limit: 10}); err == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("nil client did not time out: %v", err)
	}
}

func TestSameOriginRedirectRefusesCrossHostWithoutLeakingKey(t *testing.T) {
	var gotKey string
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { gotKey = r.Header.Get("X-Api-Key") }))
	defer other.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/x?token=fake-query-value", http.StatusFound)
	}))
	defer origin.Close()
	c := &http.Client{CheckRedirect: SameOriginRedirect}
	req, _ := http.NewRequest(http.MethodGet, origin.URL, nil)
	req.Header.Set("X-Api-Key", "fake-key-for-test")
	_, err := c.Do(req)
	var ue *url.Error // net/http itself prints the target URL in its wrapper; our own message must be clean
	if !errors.As(err, &ue) || strings.Contains(ue.Err.Error(), "fake-query-value") || !strings.Contains(ue.Err.Error(), "refused redirect") {
		t.Fatalf("err = %v, want a sanitized refusal", err)
	}
	if gotKey != "" {
		t.Fatalf("redirect target saw X-Api-Key %q", gotKey)
	}
}

func TestDefaultTransportPoolingAndTLS(t *testing.T) {
	if DefaultTransport == nil {
		t.Fatal("DefaultTransport is nil")
	}
	if DefaultTransport.MaxIdleConns != 128 || DefaultTransport.MaxIdleConnsPerHost != 32 {
		t.Fatalf("idle conns = %d / %d, want 128 / 32", DefaultTransport.MaxIdleConns, DefaultTransport.MaxIdleConnsPerHost)
	}
	if DefaultTransport.IdleConnTimeout != 90*time.Second || !DefaultTransport.ForceAttemptHTTP2 {
		t.Fatalf("IdleConnTimeout=%v ForceAttemptHTTP2=%v", DefaultTransport.IdleConnTimeout, DefaultTransport.ForceAttemptHTTP2)
	}
	if DefaultTransport.TLSClientConfig == nil || DefaultTransport.TLSClientConfig.ClientSessionCache == nil {
		t.Fatalf("TLSClientConfig=%+v, want non-nil ClientSessionCache", DefaultTransport.TLSClientConfig)
	}
	if Client.Transport != DefaultTransport || NewClient(time.Second, nil, nil).Transport != DefaultTransport {
		t.Fatal("Client and NewClient(nil transport) must use DefaultTransport")
	}
}

func TestDefaultTransportHTTP2PingAndHeaderTimeout(t *testing.T) {
	if DefaultTransport.HTTP2 == nil || DefaultTransport.HTTP2.SendPingTimeout <= 0 {
		t.Fatalf("HTTP2=%+v, want SendPingTimeout > 0", DefaultTransport.HTTP2)
	}
	if DefaultTransport.ResponseHeaderTimeout <= 0 {
		t.Fatalf("ResponseHeaderTimeout=%v, want > 0", DefaultTransport.ResponseHeaderTimeout)
	}
}
