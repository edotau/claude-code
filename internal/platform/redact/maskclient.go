package redact

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"time"
)

const defaultMaskTimeout = 250 * time.Millisecond
const maxMaskResponseBytes = 8 * 1024 * 1024

type MaskResult struct {
	Text   string `json:"text"`
	Masked int    `json:"masked"`
}

// The client owns its transport and can be shared by concurrent hook calls.
type MaskClient struct {
	client *http.Client
}

func NewMaskClient(sockPath string, timeout time.Duration) *MaskClient {
	if timeout <= 0 {
		timeout = defaultMaskTimeout
	}
	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", sockPath)
		},
		ResponseHeaderTimeout: timeout,
		IdleConnTimeout:       30 * time.Second,
		MaxIdleConns:          1,
		MaxIdleConnsPerHost:   1,
	}
	return &MaskClient{client: &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}
}

// Mask always preserves the input on failure; an absent socket is a normal, error-free fallback.
func (c *MaskClient) Mask(ctx context.Context, text string) (MaskResult, error) {
	fallback := MaskResult{Text: text}
	payload, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: text})
	if err != nil {
		return fallback, fmt.Errorf("encode mask request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/mask", bytes.NewReader(payload))
	if err != nil {
		return fallback, fmt.Errorf("create mask request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if errors.Is(err, os.ErrNotExist) {
		return fallback, nil
	}
	if err != nil {
		return fallback, fmt.Errorf("mask request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fallback, fmt.Errorf("mask response status: %d", resp.StatusCode)
	}
	result, err := decodeMaskResponse(resp.Body)
	if err != nil {
		return fallback, err
	}
	return result, nil
}

func (c *MaskClient) CloseIdleConnections() {
	c.client.CloseIdleConnections()
}

func decodeMaskResponse(body io.Reader) (MaskResult, error) {
	data, err := io.ReadAll(io.LimitReader(body, maxMaskResponseBytes+1))
	if err != nil {
		return MaskResult{}, fmt.Errorf("read mask response: %w", err)
	}
	if len(data) > maxMaskResponseBytes {
		return MaskResult{}, errors.New("mask response exceeds size limit")
	}
	var wire struct {
		Text   *string `json:"text"`
		Masked *int    `json:"masked"`
	}
	// Do not return decoder details, which may quote sensitive response fragments.
	if json.Unmarshal(data, &wire) != nil || wire.Text == nil || wire.Masked == nil || *wire.Masked < 0 {
		return MaskResult{}, errors.New("invalid mask response")
	}
	return MaskResult{Text: *wire.Text, Masked: *wire.Masked}, nil
}
