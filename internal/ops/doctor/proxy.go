package doctor

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
)

// Proxy asks baseURL for one health response; an unreachable or failing proxy is a warn with the reason.
func Proxy(baseURL string, timeout time.Duration) Check {
	return NewCheck("proxy", "network", func(ctx context.Context) []Finding {
		if baseURL == "" {
			return []Finding{finding(StatusSkip, "no proxy URL given", "", "")}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/healthz", nil)
		if err != nil {
			return []Finding{finding(StatusFail, "proxy URL invalid: "+baseURL, err.Error(), "")}
		}
		resp, err := httpx.NewClient(httpx.Options{Timeout: timeout}).Do(req)
		if err != nil {
			return []Finding{finding(StatusWarn, "proxy not reachable: "+baseURL, err.Error(), "")}
		}
		defer func() { _ = resp.Body.Close() }()
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		if resp.StatusCode >= 400 {
			return []Finding{finding(StatusWarn, fmt.Sprintf("proxy health answered %d", resp.StatusCode), baseURL, "")}
		}
		return []Finding{finding(StatusOK, fmt.Sprintf("proxy health answered %d", resp.StatusCode), baseURL, "")}
	})
}
