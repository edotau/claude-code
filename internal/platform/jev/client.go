package jev

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const maxResponseBytes = 4 << 20 // 4 MiB cap prevents unbounded memory growth from local responses.

// Client calls a local loopback Open-Jev /v1/systemone endpoint without linking net/http.
type Client struct {
	host       string
	hostPort   string
	path       string
	healthPath string
	timeout    time.Duration
	skip       func() error
}

// WithSkip returns a shallow copy that short-circuits Ask and Health when fn returns a non-nil error.
func (c *Client) WithSkip(fn func() error) *Client {
	if c == nil {
		return nil
	}
	copyClient := *c
	copyClient.skip = fn
	return &copyClient
}

// NewClient constructs a loopback-only System One HTTP/1.1 client.
func NewClient(endpoint string, timeout time.Duration) (*Client, error) {
	if endpoint == "" {
		endpoint = DefaultEndpoint
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	u, err := validateLoopbackURL(endpoint)
	if err != nil {
		return nil, err
	}
	port := u.Port()
	if port == "" {
		port = "80"
	}
	reqPath := u.RequestURI()
	if reqPath == "" {
		reqPath = "/"
	}
	return &Client{
		host:       u.Host,
		hostPort:   net.JoinHostPort(u.Hostname(), port),
		path:       reqPath,
		healthPath: "/health",
		timeout:    timeout,
	}, nil
}

// Ask posts a batched Request to /v1/systemone and validates calibrated outputs.
func (c *Client) Ask(ctx context.Context, req Request) (Response, error) {
	if c == nil || c.hostPort == "" {
		return Response{}, errors.New("jev: nil client")
	}
	if c.skip != nil {
		if err := c.skip(); err != nil {
			return Response{}, err
		}
	}
	if len(req.Questions) == 0 {
		return Response{}, errors.New("jev: request requires at least one question")
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return Response{}, fmt.Errorf("jev: marshal request: %w", err)
	}
	body, err := c.doJSON(ctx, "POST", c.path, payload)
	if err != nil {
		return Response{}, err
	}
	var out Response
	if err := json.Unmarshal(body, &out); err != nil {
		return Response{}, fmt.Errorf("jev: decode response: %w", err)
	}
	if err := validateResponse(out); err != nil {
		return Response{}, err
	}
	return out, nil
}

// Health queries GET /health on the configured loopback server.
func (c *Client) Health(ctx context.Context) (HealthInfo, error) {
	if c == nil || c.hostPort == "" {
		return HealthInfo{}, errors.New("jev: nil client")
	}
	if c.skip != nil {
		if err := c.skip(); err != nil {
			return HealthInfo{}, err
		}
	}
	body, err := c.doJSON(ctx, "GET", c.healthPath, nil)
	if err != nil {
		return HealthInfo{}, err
	}
	var info HealthInfo
	if err := json.Unmarshal(body, &info); err != nil {
		return HealthInfo{}, fmt.Errorf("jev: decode health: %w", err)
	}
	return info, nil
}

func (c *Client) doJSON(ctx context.Context, method, reqPath string, payload []byte) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if c.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.timeout)
		defer cancel()
	}
	conn, err := dialLoopback(ctx, "tcp", c.hostPort)
	if err != nil {
		return nil, fmt.Errorf("jev: request failed: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	if err := writeHTTPRequest(conn, method, reqPath, c.host, payload); err != nil {
		return nil, fmt.Errorf("jev: request failed: %w", err)
	}
	return readHTTPResponse(bufio.NewReader(conn))
}

func writeHTTPRequest(w io.Writer, method, reqPath, host string, payload []byte) error {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", method, reqPath, host)
	if payload != nil {
		fmt.Fprintf(&buf, "Content-Type: application/json\r\nContent-Length: %d\r\n", len(payload))
	}
	buf.WriteString("\r\n")
	if payload != nil {
		buf.Write(payload)
	}
	_, err := w.Write(buf.Bytes())
	return err
}

func readHTTPResponse(r *bufio.Reader) ([]byte, error) {
	status, err := readStatusCode(r)
	if err != nil {
		return nil, err
	}
	contentLen, chunked, err := readHeaders(r)
	if err != nil {
		return nil, err
	}
	if status != 200 {
		return nil, fmt.Errorf("jev: unexpected status %d", status)
	}
	if chunked {
		return readChunkedBody(r, maxResponseBytes)
	}
	return readFixedOrClosedBody(r, contentLen, maxResponseBytes)
}

func readStatusCode(r *bufio.Reader) (int, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return 0, fmt.Errorf("jev: read status: %w", err)
	}
	parts := strings.SplitN(strings.TrimSpace(line), " ", 3)
	if len(parts) < 2 || !strings.HasPrefix(parts[0], "HTTP/") {
		return 0, fmt.Errorf("jev: malformed status line %q", strings.TrimSpace(line))
	}
	code, err := strconv.Atoi(parts[1])
	if err != nil {
		return 0, fmt.Errorf("jev: invalid status code %q", parts[1])
	}
	return code, nil
}

func readHeaders(r *bufio.Reader) (contentLen int64, chunked bool, err error) {
	contentLen = -1
	for {
		line, readErr := r.ReadString('\n')
		if readErr != nil {
			return -1, false, fmt.Errorf("jev: read headers: %w", readErr)
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			return contentLen, chunked, nil
		}
		name, val, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(name))
		v := strings.TrimSpace(val)
		if key == "content-length" {
			if n, convErr := strconv.ParseInt(v, 10, 64); convErr == nil && n >= 0 {
				contentLen = n
			}
		} else if key == "transfer-encoding" && strings.Contains(strings.ToLower(v), "chunked") {
			chunked = true
		}
	}
}

func readFixedOrClosedBody(r *bufio.Reader, contentLen, limit int64) ([]byte, error) {
	if contentLen >= 0 {
		if contentLen > limit {
			return nil, fmt.Errorf("jev: response exceeds %d bytes", limit)
		}
		data := make([]byte, contentLen)
		if _, err := io.ReadFull(r, data); err != nil {
			return nil, fmt.Errorf("jev: read response: %w", err)
		}
		return data, nil
	}
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, fmt.Errorf("jev: read response: %w", err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("jev: response exceeds %d bytes", limit)
	}
	return data, nil
}

func readChunkedBody(r *bufio.Reader, limit int64) ([]byte, error) {
	var out bytes.Buffer
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return nil, fmt.Errorf("jev: read chunk size: %w", err)
		}
		sizeHex, _, _ := strings.Cut(strings.TrimSpace(line), ";")
		size, err := strconv.ParseInt(strings.TrimSpace(sizeHex), 16, 64)
		if err != nil || size < 0 {
			return nil, errors.New("jev: invalid chunk size")
		}
		if size == 0 {
			return out.Bytes(), nil
		}
		if int64(out.Len())+size > limit {
			return nil, fmt.Errorf("jev: response exceeds %d bytes", limit)
		}
		if _, err := io.CopyN(&out, r, size); err != nil {
			return nil, fmt.Errorf("jev: read chunk body: %w", err)
		}
		if _, err := r.ReadString('\n'); err != nil {
			return nil, fmt.Errorf("jev: read chunk terminator: %w", err)
		}
	}
}

func validateLoopbackURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("jev: parse endpoint: %w", err)
	}
	if u.Scheme != "http" {
		return nil, fmt.Errorf("jev: unsupported scheme %q (require http)", u.Scheme)
	}
	if u.User != nil {
		return nil, errors.New("jev: endpoint userinfo is not allowed")
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("jev: endpoint fragment is not allowed")
	}
	host := u.Hostname()
	if host == "" || !isLoopbackHost(host) {
		return nil, fmt.Errorf("jev: non-loopback host %q", host)
	}
	return u, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.IsLoopback() || addr.Unmap().IsLoopback()
}

func dialLoopback(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, fmt.Errorf("jev: invalid address %q: %w", address, err)
	}
	if !isLoopbackHost(host) {
		return nil, fmt.Errorf("jev: non-loopback host %q", host)
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	if !strings.EqualFold(strings.TrimSuffix(host, "."), "localhost") {
		return dialer.DialContext(ctx, network, address)
	}
	// Never resolve localhost via DNS; dial loopback addresses directly.
	if network == "tcp6" {
		return dialer.DialContext(ctx, network, net.JoinHostPort("::1", port))
	}
	conn, err := dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	if err == nil || network == "tcp4" || ctx.Err() != nil {
		return conn, err
	}
	return dialer.DialContext(ctx, network, net.JoinHostPort("::1", port))
}

func validateResponse(resp Response) error {
	for id, ans := range resp.Answers {
		if err := validateAnswer(id, ans); err != nil {
			return err
		}
	}
	return nil
}

func validateAnswer(id string, ans Answer) error {
	for opt, p := range ans.Probabilities {
		if !isUnitFloat(p) {
			return fmt.Errorf("jev: answer %q option %q invalid probability %v", id, opt, p)
		}
	}
	if !isUnitFloat(ans.Noul) {
		return fmt.Errorf("jev: answer %q invalid noul %v", id, ans.Noul)
	}
	if !isUnitFloat(ans.Confidence) {
		return fmt.Errorf("jev: answer %q invalid confidence %v", id, ans.Confidence)
	}
	if !isUnitFloat(ans.PFrontier) {
		return fmt.Errorf("jev: answer %q invalid p_frontier %v", id, ans.PFrontier)
	}
	if math.IsNaN(ans.Score) || math.IsInf(ans.Score, 0) {
		return fmt.Errorf("jev: answer %q non-finite score %v", id, ans.Score)
	}
	return nil
}

func isUnitFloat(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && v <= 1
}
