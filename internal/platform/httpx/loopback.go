package httpx

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

var ErrNonLoopback = errors.New("non-loopback HTTP destination")

// IP literals are checked without DNS; the whole IPv4 loopback range and mapped IPv6 forms are local.
func IsLoopbackHost(host string) bool {
	if strings.Contains(host, ":") {
		if name, _, err := net.SplitHostPort(host); err == nil {
			host = name
		}
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if isLocalhost(host) {
		return true
	}
	if host == "" || (host[0] < '0' || host[0] > ':') && !strings.Contains(host, ":") {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Zone() == "" && ip.IsLoopback()
}

func NewLoopbackClient(timeout time.Duration) *http.Client {
	client := NewClient(Options{Timeout: timeout})
	transport := client.Transport.(*http.Transport)
	transport.Proxy = nil
	transport.DialContext = dialLoopback
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !IsLoopbackHost(req.URL.Hostname()) {
			return ErrNonLoopback
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return client
}

func dialLoopback(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("loopback address: %w", err)
	}
	if !IsLoopbackHost(host) {
		return nil, ErrNonLoopback
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	if !isLocalhost(host) {
		return dialer.DialContext(ctx, network, address)
	}
	// Never resolve localhost through DNS or hosts files that could point outside the machine.
	if network == "tcp6" {
		return dialer.DialContext(ctx, network, net.JoinHostPort("::1", port))
	}
	conn, err := dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	if err == nil || network == "tcp4" || ctx.Err() != nil {
		return conn, err
	}
	return dialer.DialContext(ctx, network, net.JoinHostPort("::1", port))
}

func isLocalhost(host string) bool {
	return strings.EqualFold(strings.TrimSuffix(host, "."), "localhost")
}
