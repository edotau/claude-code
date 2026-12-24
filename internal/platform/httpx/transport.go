package httpx

import (
	"bufio"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func newTransport(opts Options) *http.Transport {
	dialer := &net.Dialer{Timeout: positiveDuration(opts.DialTimeout, 10*time.Second), KeepAlive: 30 * time.Second}
	headerFallback := max(30*time.Second, opts.InactivityTimeout)
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     !opts.HTTP1,
		TLSHandshakeTimeout:   positiveDuration(opts.TLSHandshakeTimeout, 10*time.Second),
		ResponseHeaderTimeout: positiveDuration(opts.ResponseHeaderTimeout, headerFallback),
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: time.Second,
		MaxIdleConns:          opts.MaxIdleConns,
		MaxIdleConnsPerHost:   32,
	}
	if transport.MaxIdleConns <= 0 {
		transport.MaxIdleConns = 100
	}
	configureTLS(transport, opts.TLSConfig, opts.CABundlePath)
	configureProxy(transport, opts.ProxyURL, opts.NoProxy)
	return transport
}

// macOS ignores SSL_CERT_FILE unless RootCAs is explicitly populated on TLSClientConfig.
func configureTLS(transport *http.Transport, base *tls.Config, bundlePath string) {
	var cfg *tls.Config
	if base != nil {
		cfg = base.Clone()
		transport.TLSClientConfig = cfg
	}
	if bundlePath == "" {
		return
	}
	pemBytes, err := os.ReadFile(bundlePath)
	if err != nil || len(pemBytes) == 0 {
		return
	}
	pool := rootCertPool(cfg)
	if !pool.AppendCertsFromPEM(pemBytes) {
		return
	}
	if cfg == nil {
		cfg = &tls.Config{MinVersion: tls.VersionTLS12}
	} else if cfg.MinVersion == 0 {
		cfg.MinVersion = tls.VersionTLS12
	}
	cfg.RootCAs = pool
	transport.TLSClientConfig = cfg
}

func rootCertPool(cfg *tls.Config) *x509.CertPool {
	if cfg != nil && cfg.RootCAs != nil {
		return cfg.RootCAs.Clone()
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		return x509.NewCertPool()
	}
	return pool
}

func configureProxy(transport *http.Transport, proxyURL, noProxy string) {
	raw := strings.TrimSpace(proxyURL)
	rules := parseNoProxy(noProxy)
	if raw != "" {
		parsed, err := parseProxyURL(raw)
		transport.Proxy = proxySelector(parsed, err, rules)
		if err == nil && strings.EqualFold(parsed.Scheme, "https") {
			disableHTTP2(transport)
		}
		return
	}
	transport.Proxy = func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil || (len(rules) > 0 && bypassProxy(req.URL, rules)) {
			return nil, nil
		}
		proxy, err := http.ProxyFromEnvironment(req)
		return liveProxy(proxy), err
	}
	envProxy := strings.TrimSpace(cmp.Or(os.Getenv("HTTPS_PROXY"), os.Getenv("https_proxy")))
	if envProxy == "" {
		return
	}
	if parsed, err := parseProxyURL(envProxy); err == nil && strings.EqualFold(parsed.Scheme, "https") {
		disableHTTP2(transport)
	}
}

// Go #26479 fails HTTP/2 negotiation through https:// forward proxies unless TLSNextProto is non-nil and empty.
func disableHTTP2(transport *http.Transport) {
	transport.ForceAttemptHTTP2 = false
	transport.TLSNextProto = make(map[string]func(string, *tls.Conn) http.RoundTripper)
}

func parseProxyURL(raw string) (*url.URL, error) {
	candidate := raw
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil {
		return nil, fmt.Errorf("invalid proxy URL %q", redactProxyRaw(raw))
	}
	if u.Scheme == "" || u.Hostname() == "" {
		return nil, fmt.Errorf("invalid proxy URL %q: missing host", redactProxyRaw(raw))
	}
	return u, nil
}

func redactProxyRaw(raw string) string {
	schemeIdx := strings.Index(raw, "://")
	rest := raw
	prefix := ""
	if schemeIdx >= 0 {
		prefix = raw[:schemeIdx+3]
		rest = raw[schemeIdx+3:]
	}
	slashIdx := strings.IndexAny(rest, "/?#")
	authority := rest
	suffix := ""
	if slashIdx >= 0 {
		authority = rest[:slashIdx]
		suffix = rest[slashIdx:]
	}
	if atIdx := strings.LastIndex(authority, "@"); atIdx >= 0 {
		return prefix + "[REDACTED]@" + authority[atIdx+1:] + suffix
	}
	return raw
}

func proxySelector(proxy *url.URL, parseErr error, rules []noProxyRule) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if parseErr != nil {
			return nil, parseErr
		}
		if req == nil || req.URL == nil || bypassProxy(req.URL, rules) {
			return nil, nil
		}
		cp := *proxy
		return liveProxy(&cp), nil
	}
}

const (
	proxyDialTimeout  = 1500 * time.Millisecond
	proxyReplyTimeout = 2 * time.Second
	proxyRecheck      = 30 * time.Second
	proxyProbeHost    = "example.com:443"
)

// optionalProxies holds a *proxyProbe per host:port of each proxy OptionalProxy was given; hasOptional is set with it.
var (
	optionalProxies sync.Map
	hasOptional     atomic.Bool
)

type proxyProbe struct {
	mu      sync.Mutex
	checked time.Time
	up      bool
}

// OptionalProxy reports whether raw works as a proxy now, and lets every client go direct while it does not.
func OptionalProxy(raw string) bool {
	u, err := parseProxyURL(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	optionalProxies.LoadOrStore(proxyAddr(u), &proxyProbe{})
	hasOptional.Store(true)
	return liveProxy(u) != nil
}

// liveProxy returns proxy, or nil for an optional one that does not work now; a required proxy is never skipped.
func liveProxy(proxy *url.URL) *url.URL {
	if proxy == nil || !hasOptional.Load() {
		return proxy
	}
	addr := proxyAddr(proxy)
	if v, ok := optionalProxies.Load(addr); ok && !v.(*proxyProbe).answers(proxy, addr) {
		return nil
	}
	return proxy
}

func proxyAddr(u *url.URL) string {
	return net.JoinHostPort(strings.ToLower(u.Hostname()), originPort(u))
}

func (p *proxyProbe) answers(proxy *url.URL, addr string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Since(p.checked) >= proxyRecheck {
		p.up = proxyWorks(proxy, addr)
		p.checked = time.Now()
	}
	return p.up
}

// proxyWorks asks addr for a tunnel: off its network the name can lead to a web server that only accepts connections.
func proxyWorks(proxy *url.URL, addr string) bool {
	conn, err := net.DialTimeout("tcp", addr, proxyDialTimeout)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	if !strings.EqualFold(proxy.Scheme, "http") {
		return true
	}
	_ = conn.SetDeadline(time.Now().Add(proxyReplyTimeout))
	if _, err := io.WriteString(conn, "CONNECT "+proxyProbeHost+" HTTP/1.1\r\nHost: "+proxyProbeHost+"\r\n\r\n"); err != nil {
		return false
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: http.MethodConnect})
	if err != nil {
		var slow net.Error
		return errors.As(err, &slow) && slow.Timeout()
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusBadRequest, http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return false
	}
	return true
}

func bypassProxy(u *url.URL, rules []noProxyRule) bool {
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" || IsLoopbackHost(host) || strings.HasSuffix(host, ".localhost") {
		return true
	}
	port := originPort(u)
	addr, addrErr := netip.ParseAddr(host)
	hasIP := addrErr == nil
	if hasIP {
		addr = addr.Unmap()
	}
	for _, r := range rules {
		if r.matches(host, port, addr, hasIP) {
			return true
		}
	}
	return false
}

type noProxyRule struct {
	wildcard  bool
	hasCIDR   bool
	cidr      netip.Prefix
	hasIP     bool
	ip        netip.Addr
	suffix    string
	matchHost bool
	port      string
}

func parseNoProxy(raw string) []noProxyRule {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	parts := strings.Split(raw, ",")
	rules := make([]noProxyRule, 0, len(parts))
	for _, part := range parts {
		if rule, ok := parseNoProxyEntry(part); ok {
			rules = append(rules, rule)
		}
	}
	return rules
}

func parseNoProxyEntry(raw string) (noProxyRule, bool) {
	entry := strings.ToLower(strings.TrimSpace(raw))
	if entry == "" {
		return noProxyRule{}, false
	}
	if entry == "*" {
		return noProxyRule{wildcard: true}, true
	}
	if prefix, err := netip.ParsePrefix(entry); err == nil {
		return noProxyRule{hasCIDR: true, cidr: prefix.Masked()}, true
	}
	host, port := splitNoProxyHostPort(entry)
	if host == "" {
		return noProxyRule{}, false
	}
	if !strings.HasPrefix(host, ".") {
		if ip, err := netip.ParseAddr(host); err == nil {
			return noProxyRule{hasIP: true, ip: ip.Unmap(), port: port}, true
		}
	}
	return buildDomainRule(host, port)
}

func splitNoProxyHostPort(entry string) (string, string) {
	if host, port, err := net.SplitHostPort(entry); err == nil {
		return strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"), port
	}
	if strings.HasPrefix(entry, ":") {
		return "", ""
	}
	return strings.TrimSuffix(strings.TrimPrefix(entry, "["), "]"), ""
}

func buildDomainRule(host, port string) (noProxyRule, bool) {
	domain := strings.TrimSuffix(host, ".")
	if domain == "" || domain == "." {
		return noProxyRule{}, false
	}
	if domain == "*" {
		return noProxyRule{wildcard: true, port: port}, true
	}
	if strings.HasPrefix(domain, "*.") {
		domain = domain[1:]
	}
	matchHost := !strings.HasPrefix(domain, ".")
	if matchHost {
		domain = "." + domain
	}
	return noProxyRule{suffix: domain, matchHost: matchHost, port: port}, true
}

func (r noProxyRule) matches(host, port string, addr netip.Addr, hasIP bool) bool {
	if r.port != "" && r.port != port {
		return false
	}
	if r.wildcard {
		return true
	}
	if r.hasCIDR {
		return hasIP && r.cidr.Contains(addr)
	}
	if r.hasIP {
		return hasIP && r.ip == addr
	}
	if hasIP {
		return false
	}
	return strings.HasSuffix(host, r.suffix) || (r.matchHost && host == r.suffix[1:])
}

type inactivityRoundTripper struct {
	base    http.RoundTripper
	timeout time.Duration
}

func (r *inactivityRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, state := newInactivityState(req.Context(), r.timeout)
	r2 := req.WithContext(ctx)
	wrapRequestBody(r2, req, state)
	resp, err := r.base.RoundTrip(r2)
	if err != nil {
		state.stop()
		if state.didTimeout() {
			return nil, state.err
		}
		return nil, err
	}
	if resp == nil || resp.Body == nil || resp.Body == http.NoBody {
		state.stop()
		return resp, nil
	}
	state.touch()
	if rwc, ok := resp.Body.(io.ReadWriteCloser); ok {
		resp.Body = &respActivityReadWriteCloser{rc: resp.Body, state: state, w: rwc}
		return resp, nil
	}
	resp.Body = &respActivityBody{rc: resp.Body, state: state}
	return resp, nil
}

func (r *inactivityRoundTripper) CloseIdleConnections() {
	type closeIdler interface{ CloseIdleConnections() }
	if ci, ok := r.base.(closeIdler); ok {
		ci.CloseIdleConnections()
	}
}

func wrapRequestBody(r2, req *http.Request, state *inactivityState) {
	if req.Body != nil && req.Body != http.NoBody {
		r2.Body = &reqActivityBody{rc: req.Body, state: state}
	}
	if req.GetBody == nil {
		return
	}
	origGetBody := req.GetBody
	r2.GetBody = func() (io.ReadCloser, error) {
		body, err := origGetBody()
		if err != nil || body == nil || body == http.NoBody {
			return body, err
		}
		return &reqActivityBody{rc: body, state: state}, nil
	}
}

type inactivityState struct {
	start      time.Time
	timeout    time.Duration
	parent     context.Context
	cancel     context.CancelCauseFunc
	err        error
	lastOffset atomic.Int64
	timedOut   atomic.Bool
	mu         sync.Mutex
	timer      *time.Timer
	disarmed   bool
	stopped    bool
}

func newInactivityState(parent context.Context, timeout time.Duration) (context.Context, *inactivityState) {
	ctx, cancel := context.WithCancelCause(parent)
	s := &inactivityState{
		start:   time.Now(),
		timeout: timeout,
		parent:  parent,
		cancel:  cancel,
		err:     fmt.Errorf("HTTP inactivity timeout after %s: %w", timeout, context.DeadlineExceeded),
	}
	s.mu.Lock()
	s.timer = time.AfterFunc(timeout, s.onTimeout)
	s.mu.Unlock()
	return ctx, s
}

func (s *inactivityState) touch() {
	s.lastOffset.Store(int64(time.Since(s.start)))
}

func (s *inactivityState) onTimeout() {
	s.mu.Lock()
	if s.stopped || s.disarmed {
		s.mu.Unlock()
		return
	}
	elapsed := time.Since(s.start) - time.Duration(s.lastOffset.Load())
	if rem := s.timeout - elapsed; rem > 0 {
		s.timer.Reset(rem)
		s.mu.Unlock()
		return
	}
	s.timedOut.Store(true)
	s.stopped = true
	cancel, err := s.cancel, s.err
	s.mu.Unlock()
	cancel(err)
}

func (s *inactivityState) disarm() {
	s.mu.Lock()
	if !s.stopped && !s.disarmed {
		s.disarmed = true
		if s.timer != nil {
			s.timer.Stop()
		}
	}
	s.mu.Unlock()
}

func (s *inactivityState) stop() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	s.disarmed = true
	if s.timer != nil {
		s.timer.Stop()
	}
	cancel := s.cancel
	s.mu.Unlock()
	cancel(nil)
}

func (s *inactivityState) didTimeout() bool {
	return s.timedOut.Load() && s.parent.Err() == nil
}

type reqActivityBody struct {
	rc    io.ReadCloser
	state *inactivityState
}

func (b *reqActivityBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.state.touch()
	}
	return n, err
}

func (b *reqActivityBody) Close() error {
	return b.rc.Close()
}

type respActivityBody struct {
	rc    io.ReadCloser
	state *inactivityState
}

func (b *respActivityBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.state.touch()
	}
	if err == io.EOF {
		b.state.disarm()
		return n, io.EOF
	}
	if err != nil && b.state.didTimeout() {
		return n, b.state.err
	}
	return n, err
}

func (b *respActivityBody) Close() error {
	b.state.disarm()
	err := b.rc.Close()
	b.state.stop()
	return err
}

type respActivityReadWriteCloser struct {
	respActivityBody
	w io.Writer
}

func (b *respActivityReadWriteCloser) Write(p []byte) (int, error) {
	n, err := b.w.Write(p)
	if n > 0 {
		b.state.touch()
	}
	if err != nil && b.state.didTimeout() {
		return n, b.state.err
	}
	return n, err
}
