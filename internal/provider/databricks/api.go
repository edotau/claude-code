package databricks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

const (
	apiPrefix   = "/api/"
	apiTimeout  = 30 * time.Second
	apiMaxBytes = 8 << 20
)

// APIResult is one workspace GET response; Body is the raw JSON.
type APIResult struct {
	Status int
	Body   []byte
}

// APIGet sends a GET for an /api/ path with the profile's credential; redirects stay on the workspace origin.
func APIGet(
	ctx context.Context, reg *registry.Registry, acq *auth.Acquirer, profile, path string,
) (APIResult, error) {
	if err := ValidateAPIPath(path); err != nil {
		return APIResult{}, err
	}
	if acq == nil {
		acq = auth.NewAcquirer(nil, nil)
	}
	prov, prof, err := resolveEnvProfile(reg, strings.TrimSpace(profile))
	if err != nil {
		return APIResult{}, err
	}
	host := WorkspaceHost(prof, auth.DBXSection{})
	if host == "" {
		return APIResult{}, fmt.Errorf("databricks: %s: workspace host is not configured", prof.Login())
	}
	tok, _, err := acquireWorkspaceToken(ctx, acq, prov, prof, "")
	if err != nil {
		return APIResult{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, host+path, nil)
	if err != nil {
		return APIResult{}, fmt.Errorf("databricks: build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok.Value)
	req.Header.Set("Accept", "application/json")
	client := workspaceHTTPClient(apiTimeout)
	resp, err := client.Do(req)
	if err != nil {
		return APIResult{}, fmt.Errorf("databricks: GET %s: %w", path, httpx.SafeError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, apiMaxBytes))
	if err != nil {
		return APIResult{}, fmt.Errorf("databricks: read response: %w", httpx.SafeError(err))
	}
	return APIResult{Status: resp.StatusCode, Body: body}, nil
}

// ValidateAPIPath accepts only a bare /api/... path so the credential cannot be sent to another origin.
func ValidateAPIPath(path string) error {
	if !strings.HasPrefix(path, apiPrefix) {
		return fmt.Errorf("path %q must start with %s", path, apiPrefix)
	}
	parsed, err := url.Parse(path)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" {
		return errors.New("path must not carry a scheme or host")
	}
	return nil
}

func workspaceHTTPClient(timeout time.Duration) *http.Client {
	return httpx.WithSameOriginRedirects(httpx.NewClient(httpx.Options{
		Timeout: timeout,
		Proxy:   defaultProxyOptions(),
	}))
}

func defaultProxyOptions() httpx.ProxyOptions {
	opts := httpx.ProxyOptions{
		CABundlePath: caBundleIfPresent(),
		NoProxy:      firstEnv("NO_PROXY", "no_proxy"),
	}
	remoteProxy := strings.TrimSpace(os.Getenv("HARNESS_REMOTE_PROXY"))
	if strings.EqualFold(remoteProxy, "tailnet_exit") {
		return opts
	}
	opts.ProxyURL = firstNonEmpty(
		remoteProxy,
		firstEnv("ALL_PROXY", "all_proxy", "HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"),
	)
	return opts
}

func caBundleIfPresent() string {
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

func firstEnv(keys ...string) string {
	for _, k := range keys {
		if val := strings.TrimSpace(os.Getenv(k)); val != "" {
			return val
		}
	}
	return ""
}
