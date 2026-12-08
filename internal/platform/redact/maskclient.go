package redact

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

const defaultMaskTimeout = 250 * time.Millisecond
const maxMaskResponseBytes = 8 * 1024 * 1024
const maxMaskHeaderBytes = 64 * 1024

type MaskResult struct {
	Text   string `json:"text"`
	Masked int    `json:"masked"`
}

// The client holds only the socket path; each call is one short connection, so it is safe to share.
type MaskClient struct {
	sock    string
	timeout time.Duration
}

func NewMaskClient(sockPath string, timeout time.Duration) *MaskClient {
	if timeout <= 0 {
		timeout = defaultMaskTimeout
	}
	return &MaskClient{sock: sockPath, timeout: timeout}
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
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", c.sock)
	if errors.Is(err, os.ErrNotExist) {
		return fallback, nil
	}
	if err != nil {
		return fallback, fmt.Errorf("mask request: %w", err)
	}
	defer func() { _ = conn.Close() }()
	// Expiry and cancellation both end the blocked read or write through the connection's deadline.
	defer context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })()
	status, body, err := postJSON(conn, "/mask", payload)
	if err != nil {
		return fallback, fmt.Errorf("mask request: %w", err)
	}
	if status != 200 {
		return fallback, fmt.Errorf("mask response status: %d", status)
	}
	result, err := decodeMaskResponse(body)
	if err != nil {
		return fallback, err
	}
	return result, nil
}

// postJSON speaks HTTP/1.0 by hand: its reply is never chunked and ends at close, and net/http would add 3 MB and
// about 1 ms to every hook start for this one local call.
func postJSON(conn net.Conn, path string, payload []byte) (int, io.Reader, error) {
	head := fmt.Sprintf("POST %s HTTP/1.0\r\nHost: unix\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		path, len(payload))
	if _, err := conn.Write(append([]byte(head), payload...)); err != nil {
		return 0, nil, err
	}
	r := bufio.NewReader(io.LimitReader(conn, maxMaskResponseBytes+maxMaskHeaderBytes))
	line, err := r.ReadString('\n')
	if err != nil {
		return 0, nil, err
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return 0, nil, errors.New("malformed status line")
	}
	status, err := strconv.Atoi(fields[1])
	if err != nil {
		return 0, nil, errors.New("malformed status line")
	}
	for line != "\r\n" && line != "\n" {
		if line, err = r.ReadString('\n'); err != nil {
			return 0, nil, err
		}
	}
	return status, r, nil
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
