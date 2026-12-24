package auth

import (
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/store/vault"
)

const authHTTPTimeout = 30 * time.Second

func defaultAuthClient(v *vault.Store) *http.Client {
	return httpx.NewClient(httpx.Options{
		Timeout: authHTTPTimeout,
		Proxy:   defaultAuthProxyOptions(v),
	})
}

func defaultAuthProxyOptions(v *vault.Store) httpx.ProxyOptions {
	opts := httpx.EnvProxy(paths.CABundle())
	exit := strings.EqualFold(strings.TrimSpace(os.Getenv("CLAUDE_CODE_REMOTE_PROXY")), "tailnet_exit")
	if v == nil || exit || opts.ProxyURL != "" {
		return opts
	}
	if corpProxy, corpNoProxy := resolveVaultCorpProxy(v); corpProxy != "" {
		opts.ProxyURL = corpProxy
		opts.NoProxy = mergeNoProxy(corpNoProxy, opts.NoProxy)
	}
	return opts
}

func resolveVaultCorpProxy(v *vault.Store) (proxyURL, noProxy string) {
	rawProxy, ok, err := v.GetEnv("CORP_PROXY")
	if err != nil || !ok {
		return "", ""
	}
	rawProxy = strings.TrimSpace(rawProxy)
	if rawProxy == "" || !httpx.OptionalProxy(rawProxy) {
		return "", ""
	}
	rawNoProxy, _, _ := v.GetEnv("CORP_NO_PROXY")
	return rawProxy, strings.TrimSpace(rawNoProxy)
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
