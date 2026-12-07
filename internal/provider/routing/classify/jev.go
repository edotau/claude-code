package classify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/httpx"
)

const JevTimeout = 400 * time.Millisecond
const DefaultJevEndpoint = "http://127.0.0.1:11401/classify"

// JevClient is explicitly wired and loopback-only; no ambient environment variable enables it.
type JevClient struct {
	endpoint string
	client   *http.Client
}

// NewJevClient accepts a loopback endpoint or the default when empty; constructing it makes no HTTP request.
func NewJevClient(endpoint string) (*JevClient, error) {
	if endpoint == "" {
		endpoint = DefaultJevEndpoint
	}
	u, err := url.Parse(endpoint)
	if err != nil {
		return nil, fmt.Errorf("jev endpoint: %w", err)
	}
	if u.Scheme != "http" || !httpx.IsLoopbackHost(u.Hostname()) || u.User != nil || u.Fragment != "" {
		return nil, errors.New("jev endpoint must be loopback HTTP without user info or fragment")
	}
	client := httpx.NewLoopbackClient(JevTimeout)
	client.CheckRedirect = func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }
	return &JevClient{endpoint: u.String(), client: client}, nil
}

// Classify bounds the entire call, including reading the body, to 400ms; errors belong to the fail-open chain.
func (j *JevClient) Classify(ctx context.Context, task string) (route.Tier, error) {
	if j == nil || j.client == nil {
		return "", errors.New("jev is disabled")
	}
	ctx, cancel := context.WithTimeout(ctx, JevTimeout)
	defer cancel()
	body, err := json.Marshal(struct {
		Text    string       `json:"text"`
		Choices []route.Tier `json:"choices"`
	}{task, []route.Tier{route.TierFast, route.TierStandard, route.TierDeep, route.TierFrontier}})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	response, err := j.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("jev unavailable: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("jev returned HTTP %d", response.StatusCode)
	}
	return readVerdict(response.Body)
}

func readVerdict(body io.Reader) (route.Tier, error) {
	const maxBody = 64 << 10
	raw, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	if err != nil {
		return "", err
	}
	if len(raw) > maxBody {
		return "", fmt.Errorf("jev response exceeds %d bytes", maxBody)
	}
	var result struct {
		Tier route.Tier `json:"tier"`
		Pick route.Tier `json:"pick"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return "", fmt.Errorf("jev response: %w", err)
	}
	if result.Tier == "" {
		result.Tier = result.Pick
	}
	if !result.Tier.Valid() || (result.Pick != "" && result.Pick != result.Tier) {
		return "", errors.New("jev returned an invalid or conflicting tier")
	}
	return result.Tier, nil
}
