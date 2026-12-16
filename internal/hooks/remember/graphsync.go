package remember

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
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

// triggerGraphSync asks the loopback proxy daemon for a debounced codegraph+memory sync of root, bounded to 50 ms.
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
	conn, err := (&net.Dialer{}).DialContext(reqCtx, "tcp", addr)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := reqCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	head := fmt.Sprintf("POST %s HTTP/1.0\r\nHost: %s\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n",
		graphSyncPath, addr, len(body))
	if _, err := conn.Write(append([]byte(head), body...)); err == nil {
		_, _ = bufio.NewReader(conn).ReadString('\n')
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
