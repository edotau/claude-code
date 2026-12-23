package httpx

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"net/http"
	"net/url"
	"os"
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

// EnvProxy reads the proxy variables; a tailnet exit goes direct, and caBundle counts only when it is a file.
func EnvProxy(caBundle string) ProxyOptions {
	opts := ProxyOptions{NoProxy: firstEnv("NO_PROXY", "no_proxy")}
	if info, err := os.Stat(caBundle); err == nil && !info.IsDir() {
		opts.CABundlePath = caBundle
	}
	remote := firstEnv("CLAUDE_CODE_REMOTE_PROXY")
	if !strings.EqualFold(remote, "tailnet_exit") {
		opts.ProxyURL = cmp.Or(remote,
			firstEnv("ALL_PROXY", "all_proxy", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"))
	}
	return opts
}

func firstEnv(keys ...string) string {
	for _, key := range keys {
		if val := strings.TrimSpace(os.Getenv(key)); val != "" {
			return val
		}
	}
	return ""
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
	HTTP1                 bool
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

func positiveDuration(value, fallback time.Duration) time.Duration {
	if value <= 0 {
		return fallback
	}
	return value
}
