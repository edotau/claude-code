package httpx

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"time"
)

type Options struct {
	Timeout               time.Duration
	DialTimeout           time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	TLSConfig             *tls.Config
	MaxIdleConns          int
}

// Timeout is not defaulted: streaming callers can bound each request with its context instead.
func NewClient(opts Options) *http.Client {
	dialer := &net.Dialer{Timeout: positiveDuration(opts.DialTimeout, 10*time.Second), KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   positiveDuration(opts.TLSHandshakeTimeout, 10*time.Second),
		ResponseHeaderTimeout: positiveDuration(opts.ResponseHeaderTimeout, 30*time.Second),
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          opts.MaxIdleConns,
	}
	if transport.MaxIdleConns <= 0 {
		transport.MaxIdleConns = 100
	}
	if opts.TLSConfig != nil {
		transport.TLSClientConfig = opts.TLSConfig.Clone()
	}
	return &http.Client{Timeout: opts.Timeout, Transport: transport}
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
