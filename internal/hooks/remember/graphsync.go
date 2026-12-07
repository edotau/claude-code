package remember

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/servers"
)

const (
	proxyStateFile   = "proxy.json"
	graphSyncPath    = "/_graph/sync"
	graphPingTimeout = 50 * time.Millisecond
)

var graphHTTPClient = &http.Client{Timeout: graphPingTimeout}

// triggerGraphSync asks the running loopback proxy daemon to enqueue a debounced background codegraph+memory sync
// for root. It is best-effort and bounded to 50 ms so hooks never stall when the daemon is stopped or busy.
func (h *handler) triggerGraphSync(ctx context.Context, root string) {
	if root == "" || h.opts.StateDir == "" || isUnderMemory(root, h.opts.MemoryDir) {
		return
	}
	addr := proxyLoopbackAddr(h.opts.StateDir)
	if addr == "" {
		return
	}
	body, err := json.Marshal(struct {
		Root string `json:"root"`
	}{Root: root})
	if err != nil {
		return
	}
	reqCtx, cancel := context.WithTimeout(ctx, graphPingTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, "http://"+addr+graphSyncPath, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := graphHTTPClient.Do(req)
	if err == nil {
		_ = resp.Body.Close()
	}
}

func isUnderMemory(root, memDir string) bool {
	if memDir == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(memDir), filepath.Clean(root))
	return err == nil && (rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))))
}

func proxyLoopbackAddr(stateDir string) string {
	raw, err := os.ReadFile(filepath.Join(stateDir, proxyStateFile))
	if err != nil {
		return ""
	}
	var rt servers.ServerRuntime
	if err := json.Unmarshal(raw, &rt); err != nil {
		return ""
	}
	for _, ep := range rt.Endpoints {
		if ep.Link == servers.LinkLoopback && ep.Addr != "" {
			return ep.Addr
		}
	}
	return ""
}
