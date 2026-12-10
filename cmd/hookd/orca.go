package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	orcaDialTimeout = 100 * time.Millisecond
	orcaIODeadline  = 200 * time.Millisecond
)

type orcaConfig struct {
	paneKey     string
	tabID       string
	launchToken string
	worktreeID  string
	hookEnv     string
	hookVersion string
	port        string
	token       string
	transport   string
}

// startOrcaRelay launches a concurrent loopback relay to Orca when running inside an Orca pane.
// Outside Orca (ORCA_PANE_KEY and ORCA_AGENT_HOOK_ENDPOINT unset), it returns a zero-cost no-op.
func startOrcaRelay(agent, eventName string, payload []byte) func() {
	if len(payload) == 0 {
		return func() {}
	}
	if strings.TrimSpace(os.Getenv("ORCA_PANE_KEY")) == "" &&
		strings.TrimSpace(os.Getenv("ORCA_AGENT_HOOK_ENDPOINT")) == "" {
		return func() {}
	}
	body := append([]byte(nil), payload...)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		relayOrca(agent, eventName, body)
	}()
	return wg.Wait
}

func relayOrca(agent, eventName string, payload []byte) {
	cfg, ok := loadOrcaConfig()
	if !ok {
		return
	}
	source := orcaSource(agent)
	req := buildOrcaHTTPRequest(cfg, source, eventName, payload)
	addr := net.JoinHostPort("127.0.0.1", cfg.port)
	conn, err := net.DialTimeout("tcp", addr, orcaDialTimeout)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(orcaIODeadline))
	if _, err := conn.Write(req); err != nil {
		return
	}
	_, _ = bufio.NewReader(conn).ReadString('\n')
}

func loadOrcaConfig() (orcaConfig, bool) {
	cfg := orcaConfig{
		paneKey:     strings.TrimSpace(os.Getenv("ORCA_PANE_KEY")),
		tabID:       strings.TrimSpace(os.Getenv("ORCA_TAB_ID")),
		launchToken: strings.TrimSpace(os.Getenv("ORCA_AGENT_LAUNCH_TOKEN")),
		worktreeID:  strings.TrimSpace(os.Getenv("ORCA_WORKTREE_ID")),
		hookEnv:     strings.TrimSpace(os.Getenv("ORCA_AGENT_HOOK_ENV")),
		hookVersion: strings.TrimSpace(os.Getenv("ORCA_AGENT_HOOK_VERSION")),
		port:        strings.TrimSpace(os.Getenv("ORCA_AGENT_HOOK_PORT")),
		token:       strings.TrimSpace(os.Getenv("ORCA_AGENT_HOOK_TOKEN")),
		transport:   strings.TrimSpace(os.Getenv("ORCA_AGENT_HOOK_TRANSPORT")),
	}
	if ep := strings.TrimSpace(os.Getenv("ORCA_AGENT_HOOK_ENDPOINT")); ep != "" {
		applyOrcaEndpointFile(&cfg, ep)
	}
	portNum, err := strconv.Atoi(cfg.port)
	if cfg.paneKey == "" || cfg.token == "" || err != nil || portNum < 1 || portNum > 65535 {
		return orcaConfig{}, false
	}
	return cfg, true
}

func applyOrcaEndpointFile(cfg *orcaConfig, path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	cfg.transport = ""
	for line := range strings.SplitSeq(string(raw), "\n") {
		k, v, ok := parseShellAssign(line)
		if !ok {
			continue
		}
		switch k {
		case "ORCA_AGENT_HOOK_PORT":
			cfg.port = v
		case "ORCA_AGENT_HOOK_TOKEN":
			cfg.token = v
		case "ORCA_AGENT_HOOK_TRANSPORT":
			cfg.transport = v
		}
	}
}

func parseShellAssign(line string) (string, string, bool) {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "#") {
		return "", "", false
	}
	s = strings.TrimPrefix(s, "export ")
	k, v, ok := strings.Cut(s, "=")
	if !ok {
		return "", "", false
	}
	k = strings.TrimSpace(k)
	v = strings.TrimSpace(v)
	if len(v) >= 2 && ((v[0] == '\'' && v[len(v)-1] == '\'') || (v[0] == '"' && v[len(v)-1] == '"')) {
		v = v[1 : len(v)-1]
	}
	return k, v, k != ""
}

func orcaSource(agent string) string {
	switch strings.ToLower(strings.TrimSpace(agent)) {
	case "gemini":
		return "antigravity"
	case "codex":
		return "codex"
	case "copilot":
		return "copilot"
	default:
		return "claude"
	}
}

func buildOrcaHTTPRequest(cfg orcaConfig, source, eventName string, payload []byte) []byte {
	var buf bytes.Buffer
	host := net.JoinHostPort("127.0.0.1", cfg.port)
	fmt.Fprintf(&buf, "POST /hook/%s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", source, host)
	fmt.Fprintf(&buf, "X-Orca-Agent-Hook-Token: %s\r\n", cfg.token)
	if source == "claude" && cfg.transport == "raw-json-v1" {
		meta := strings.Join([]string{
			cfg.paneKey, cfg.tabID, cfg.launchToken, cfg.worktreeID, cfg.hookEnv, cfg.hookVersion,
		}, "\x1f")
		fmt.Fprintf(&buf, "Content-Type: application/json\r\n")
		fmt.Fprintf(&buf, "X-Orca-Agent-Hook-Meta-Encoding: base64\r\n")
		fmt.Fprintf(&buf, "X-Orca-Agent-Hook-Meta: %s\r\n", base64.StdEncoding.EncodeToString([]byte(meta)))
		fmt.Fprintf(&buf, "Content-Length: %d\r\n\r\n", len(payload))
		buf.Write(payload)
		return buf.Bytes()
	}
	form := url.Values{
		"paneKey":     {cfg.paneKey},
		"tabId":       {cfg.tabID},
		"launchToken": {cfg.launchToken},
		"worktreeId":  {cfg.worktreeID},
		"env":         {cfg.hookEnv},
		"version":     {cfg.hookVersion},
		"payload":     {string(payload)},
	}
	if eventName != "" {
		form.Set("hook_event_name", eventName)
	}
	encoded := form.Encode()
	fmt.Fprintf(&buf, "Content-Type: application/x-www-form-urlencoded\r\n")
	fmt.Fprintf(&buf, "Content-Length: %d\r\n\r\n", len(encoded))
	buf.WriteString(encoded)
	return buf.Bytes()
}
