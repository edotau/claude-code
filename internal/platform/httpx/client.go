package httpx

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ProxyOptions configures per-client proxy routing, root CA bundle loading, and idle stream timeouts.
type ProxyOptions struct {
	ProxyURL          string
	NoProxy           string
	CABundlePath      string
	InactivityTimeout time.Duration
}

// Apply overlays non-zero ProxyOptions onto opts and returns the updated copy.
func (p ProxyOptions) Apply(opts Options) Options {
	if p.ProxyURL != "" {
		opts.ProxyURL = p.ProxyURL
	}
	if p.NoProxy != "" {
		opts.NoProxy = p.NoProxy
	}
	if p.CABundlePath != "" {
		opts.CABundlePath = p.CABundlePath
	}
	if p.InactivityTimeout > 0 {
		opts.InactivityTimeout = p.InactivityTimeout
	}
	return opts
}

// WithProxy returns a copy of opts overlaid with non-zero fields from p.
func WithProxy(opts Options, p ProxyOptions) Options {
	return p.Apply(opts)
}

type Options struct {
	Timeout               time.Duration
	DialTimeout           time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	InactivityTimeout     time.Duration
	TLSConfig             *tls.Config
	CABundlePath          string
	ProxyURL              string
	NoProxy               string
	Proxy                 ProxyOptions
	MaxIdleConns          int
	// HTTP1 keeps the client on HTTP/1.1, for hosts whose HTTP/2 flow control paces large request bodies.
	HTTP1 bool
}

func effectiveOptions(opts Options) Options {
	opts.ProxyURL = cmp.Or(opts.ProxyURL, opts.Proxy.ProxyURL)
	opts.NoProxy = cmp.Or(opts.NoProxy, opts.Proxy.NoProxy)
	opts.CABundlePath = cmp.Or(opts.CABundlePath, opts.Proxy.CABundlePath)
	if opts.InactivityTimeout <= 0 {
		opts.InactivityTimeout = opts.Proxy.InactivityTimeout
	}
	return opts
}

// Timeout is not defaulted: streaming callers can bound each request with its context or InactivityTimeout instead.
func NewClient(opts Options) *http.Client {
	opts = effectiveOptions(opts)
	var rt http.RoundTripper = newTransport(opts)
	if opts.InactivityTimeout > 0 {
		rt = &inactivityRoundTripper{base: rt, timeout: opts.InactivityTimeout}
	}
	return &http.Client{Timeout: opts.Timeout, Transport: rt, CheckRedirect: sameOriginRedirect}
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
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		return "443"
	case "socks5", "socks5h":
		return "1080"
	default:
		return "80"
	}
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
	transport := newTransport(Options{Timeout: timeout})
	transport.Proxy = nil
	transport.ForceAttemptHTTP2 = false
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	transport.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", sockPath)
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func positiveDuration(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}
