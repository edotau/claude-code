package pi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
)

const (
	healthPoll    = 250 * time.Millisecond
	healthRequest = 3 * time.Second
)

// waitHealthy polls the endpoint's origin until any HTTP response arrives or wait elapses; one try when wait is 0.
func waitHealthy(ctx context.Context, endpoint string, wait time.Duration) error {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" {
		return fmt.Errorf("endpoint %q is not a URL", endpoint)
	}
	target := u.Scheme + "://" + u.Host + "/healthz"
	client := httpx.NewClient(httpx.Options{Timeout: healthRequest})
	deadline := time.Now().Add(wait)
	for {
		lastErr := probe(ctx, client, target)
		if lastErr == nil {
			return nil
		}
		if ctx.Err() != nil || !time.Now().Add(healthPoll).Before(deadline) {
			return fmt.Errorf("%s did not answer within %s: %w", u.Host, wait, lastErr)
		}
		select {
		case <-ctx.Done():
		case <-time.After(healthPoll):
		}
	}
}

func probe(ctx context.Context, client *http.Client, target string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close() // any status means the server is up
}
