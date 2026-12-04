// Package browser detects installed browsers, probes local CDP ports, and opens URLs.
package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/httpx"
)

// DefaultCDPPort is the standard local Chrome DevTools Protocol port.
const DefaultCDPPort = 9222

const (
	cdpProbeTimeout = 1500 * time.Millisecond
	maxCDPBodyBytes = 64 << 10
)

// CDPVersion describes the JSON payload returned by a browser's /json/version endpoint.
type CDPVersion struct {
	Browser              string `json:"Browser"`
	ProtocolVersion      string `json:"Protocol-Version"`
	UserAgent            string `json:"User-Agent"`
	V8Version            string `json:"V8-Version"`
	WebKitVersion        string `json:"WebKit-Version"`
	WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
}

// CDPPortFromEnv resolves the configured Chrome DevTools port from environment variables or DefaultCDPPort.
func CDPPortFromEnv() int {
	for _, key := range []string{"CDP_PORT", "CHROME_REMOTE_DEBUGGING_PORT"} {
		raw := strings.TrimSpace(os.Getenv(key))
		if raw == "" {
			continue
		}
		port, err := strconv.Atoi(raw)
		if err == nil && port > 0 && port <= 65535 {
			return port
		}
	}
	return DefaultCDPPort
}

// ProbeCDP queries http://127.0.0.1:<port>/json/version using httpx.NewLoopbackClient.
func ProbeCDP(ctx context.Context, port int) (CDPVersion, bool) {
	if port <= 0 || port > 65535 {
		port = CDPPortFromEnv()
	}
	client := httpx.NewLoopbackClient(cdpProbeTimeout)
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/json/version", port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return CDPVersion{}, false
	}
	resp, err := client.Do(req)
	if err != nil {
		return CDPVersion{}, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return CDPVersion{}, false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxCDPBodyBytes))
	if err != nil {
		return CDPVersion{}, false
	}
	var ver CDPVersion
	if err := json.Unmarshal(data, &ver); err != nil {
		return CDPVersion{}, true
	}
	return ver, true
}

// CDPAvailable reports whether a local Chrome DevTools endpoint responds on 127.0.0.1:<port>.
func CDPAvailable(ctx context.Context, port int) bool {
	_, ok := ProbeCDP(ctx, port)
	return ok
}
