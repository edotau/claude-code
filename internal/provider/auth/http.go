package auth

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/vault"
)

const (
	authHTTPTimeout        = 30 * time.Second
	corpProxyLookupTimeout = 500 * time.Millisecond
)

func defaultAuthClient(v *vault.Store) *http.Client {
	return httpx.NewClient(httpx.Options{
		Timeout: authHTTPTimeout,
		Proxy:   defaultAuthProxyOptions(v),
	})
}

func defaultAuthProxyOptions(v *vault.Store) httpx.ProxyOptions {
	opts := httpx.ProxyOptions{
		CABundlePath: defaultCABundlePath(),
		NoProxy:      firstNonEmptyEnv("NO_PROXY", "no_proxy"),
	}
	remoteProxy := strings.TrimSpace(os.Getenv("CLAUDE_CODE_REMOTE_PROXY"))
	if strings.EqualFold(remoteProxy, "tailnet_exit") {
		return opts
	}
	if proxyURL := firstNonEmpty(
		remoteProxy,
		firstNonEmptyEnv("ALL_PROXY", "all_proxy", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"),
	); proxyURL != "" {
		opts.ProxyURL = proxyURL
		return opts
	}
	if v == nil {
		return opts
	}
	if corpProxy, corpNoProxy := resolveVaultCorpProxy(v); corpProxy != "" {
		opts.ProxyURL = corpProxy
		opts.NoProxy = mergeNoProxy(corpNoProxy, opts.NoProxy)
	}
	return opts
}

func defaultCABundlePath() string {
	bundle := paths.CABundle()
	if bundle == "" {
		return ""
	}
	info, err := os.Stat(bundle)
	if err != nil || info.IsDir() {
		return ""
	}
	return bundle
}

func resolveVaultCorpProxy(v *vault.Store) (proxyURL, noProxy string) {
	rawProxy, ok, err := v.GetEnv("CORP_PROXY")
	if err != nil || !ok {
		return "", ""
	}
	rawProxy = strings.TrimSpace(rawProxy)
	if rawProxy == "" || !proxyHostResolves(rawProxy, corpProxyLookupTimeout) {
		return "", ""
	}
	rawNoProxy, _, _ := v.GetEnv("CORP_NO_PROXY")
	return rawProxy, strings.TrimSpace(rawNoProxy)
}

func proxyHostResolves(rawProxy string, timeout time.Duration) bool {
	candidate := rawProxy
	if !strings.Contains(candidate, "://") {
		candidate = "http://" + candidate
	}
	u, err := url.Parse(candidate)
	if err != nil || u.Hostname() == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, err = net.DefaultResolver.LookupHost(ctx, u.Hostname())
	return err == nil
}

func firstNonEmptyEnv(keys ...string) string {
	for _, k := range keys {
		if val := strings.TrimSpace(os.Getenv(k)); val != "" {
			return val
		}
	}
	return ""
}

func mergeNoProxy(primary, extra string) string {
	switch {
	case primary == "":
		return extra
	case extra == "":
		return primary
	default:
		return primary + "," + extra
	}
}
