package httpx

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Options struct {
	Timeout               time.Duration
	DialTimeout           time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	TLSConfig             *tls.Config
	MaxIdleConns          int
	// HTTP1 keeps the client on HTTP/1.1, for hosts whose HTTP/2 flow control paces large request bodies.
	HTTP1 bool
}

// Timeout is not defaulted: streaming callers can bound each request with its context instead.
func NewClient(opts Options) *http.Client {
	dialer := &net.Dialer{Timeout: positiveDuration(opts.DialTimeout, 10*time.Second), KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     !opts.HTTP1,
		TLSHandshakeTimeout:   positiveDuration(opts.TLSHandshakeTimeout, 10*time.Second),
		ResponseHeaderTimeout: positiveDuration(opts.ResponseHeaderTimeout, 30*time.Second),
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          opts.MaxIdleConns,
		MaxIdleConnsPerHost:   32,
	}
	if transport.MaxIdleConns <= 0 {
		transport.MaxIdleConns = 100
	}
	if opts.TLSConfig != nil {
		transport.TLSClientConfig = opts.TLSConfig.Clone()
	}
	return &http.Client{Timeout: opts.Timeout, Transport: transport, CheckRedirect: sameOriginRedirect}
}

// WithSameOriginRedirects copies the client so credential isolation never mutates a caller's shared client.
func WithSameOriginRedirects(client *http.Client) *http.Client {
	if client == nil {
		return NewClient(Options{})
	}
	copy := *client
	previous := client.CheckRedirect
	copy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := sameOriginRedirect(req, via); err != nil {
			return err
		}
		if previous != nil {
			if err := previous(req, via); err != nil {
				return err
			}
		}
		return sameOriginRedirect(req, via)
	}
	return &copy
}

func sameOriginRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("HTTP redirect limit exceeded")
	}
	if len(via) == 0 {
		return nil
	}
	from, to := via[0].URL, req.URL
	if !strings.EqualFold(from.Scheme, to.Scheme) || !strings.EqualFold(from.Hostname(), to.Hostname()) ||
		originPort(from) != originPort(to) || to.User != nil {
		return errors.New("cross-origin HTTP redirect refused")
	}
	return nil
}

func originPort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	if strings.EqualFold(u.Scheme, "https") {
		return "443"
	}
	return "80"
}

// SafeError preserves cancellation and timeout classification without exposing URLs or transport diagnostics.
func SafeError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	var timeout interface{ Timeout() bool }
	if errors.Is(err, context.DeadlineExceeded) || errors.As(err, &timeout) && timeout.Timeout() {
		return context.DeadlineExceeded
	}
	return errors.New("HTTP request failed")
}

// Proxy lookup and redirects are disabled so the socket is the only possible destination.
func NewUnixClient(sockPath string, timeout time.Duration) *http.Client {
	client := NewClient(Options{Timeout: timeout})
	transport := client.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.ForceAttemptHTTP2 = false
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", sockPath)
	}
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

func positiveDuration(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}
