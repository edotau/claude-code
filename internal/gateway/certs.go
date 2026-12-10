package gateway

import (
	"context"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/pki"
)

// caEnv names the machine's CA bundle (paths.CABundle, under state/certs) in the standard variables every TLS stack
// reads: Go on Linux (SSL_CERT_FILE), Node CLIs (NODE_EXTRA_CA_CERTS), Python and curl. Empty when no bundle exists.
func caEnv() map[string]string {
	bundle := paths.CABundle()
	if _, err := os.Stat(bundle); err != nil {
		return nil
	}
	return pki.ExportEnv(bundle)
}

// applyNetworkEnv sets the CA and corporate proxy variables in this process where they are unset, before any HTTP
// client is built; the proxy calls it at start so its upstream calls see the network the agents it serves see.
func applyNetworkEnv(ctx context.Context) {
	env := caEnv()
	if store, err := OpenVaultReadOnly(ctx, ""); err == nil {
		if venv, err := store.AllEnv(); err == nil {
			for k, v := range corpProxyEnv(ctx, venv) {
				if env == nil {
					env = map[string]string{}
				}
				env[k] = v
			}
		}
		_ = store.Close()
	}
	for k, v := range env {
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

// corpProxyLookup bounds the DNS check that decides whether this machine is on the network the proxy serves.
const corpProxyLookup = 1500 * time.Millisecond

// corpProxyEnv maps the vault's CORP_PROXY and CORP_NO_PROXY onto the standard proxy variables, in both cases, when
// the proxy host resolves (on the corporate network); elsewhere it returns nil, so an unreachable proxy never breaks
// a launch. NO_PROXY always keeps loopback, so agents still reach the harness proxy.
func corpProxyEnv(ctx context.Context, env map[string]string) map[string]string {
	proxy := strings.TrimSpace(env["CORP_PROXY"])
	if proxy == "" {
		return nil
	}
	u, err := url.Parse(proxy)
	if err != nil || u.Hostname() == "" {
		if u, err = url.Parse("http://" + proxy); err != nil || u.Hostname() == "" {
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, corpProxyLookup)
	defer cancel()
	if _, err := net.DefaultResolver.LookupHost(ctx, u.Hostname()); err != nil {
		return nil
	}
	noProxy := splitList(env["CORP_NO_PROXY"])
	for _, local := range []string{"127.0.0.1", "localhost", "::1"} {
		if !slices.Contains(noProxy, local) {
			noProxy = append(noProxy, local)
		}
	}
	np := strings.Join(noProxy, ",")
	return map[string]string{
		"HTTPS_PROXY": proxy, "HTTP_PROXY": proxy, "NO_PROXY": np,
		"https_proxy": proxy, "http_proxy": proxy, "no_proxy": np,
	}
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}
