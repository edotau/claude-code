package gateway

import (
	"context"
	"os"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/pki"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

// caEnv names the machine's CA bundle (paths.CABundle) in the standard variables every TLS stack reads.
func caEnv() map[string]string {
	bundle := paths.CABundle()
	if _, err := os.Stat(bundle); err != nil {
		return nil
	}
	return pki.ExportEnv(bundle)
}

// applyNetworkEnv sets the CA and corporate proxy variables in this process where unset, before any HTTP client exists.
func applyNetworkEnv(ctx context.Context) {
	env := caEnv()
	if _, _, active := remote.ActiveRemoteEnv(); !active {
		env = mergeVaultCorpProxyEnv(ctx, env)
	}
	for k, v := range env {
		if os.Getenv(k) == "" {
			_ = os.Setenv(k, v)
		}
	}
}

func mergeVaultCorpProxyEnv(ctx context.Context, env map[string]string) map[string]string {
	store, err := OpenVaultReadOnly(ctx, "")
	if err != nil {
		return env
	}
	defer func() { _ = store.Close() }()
	venv, err := store.AllEnv()
	if err != nil {
		return env
	}
	for k, v := range corpProxyEnv(venv) {
		if env == nil {
			env = map[string]string{}
		}
		env[k] = v
	}
	return env
}

// corpProxyEnv maps the vault's CORP_PROXY and CORP_NO_PROXY onto the standard proxy variables when that proxy works.
func corpProxyEnv(env map[string]string) map[string]string {
	proxy := strings.TrimSpace(env["CORP_PROXY"])
	if proxy == "" || !httpx.OptionalProxy(proxy) {
		return nil
	}
	noProxy := verb.SplitCSV(env["CORP_NO_PROXY"])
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
