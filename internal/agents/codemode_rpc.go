package agents

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/httpx"
)

// bridgeEnv lazily starts the loopback HTTP bridge and returns env vars for run_script children.
func (h *codemodeHub) bridgeEnv() ([]string, error) {
	h.mu.Lock()
	if h.rpcURL != "" {
		env := formatBridgeEnv(h.rpcURL, h.rpcToken, h.helperDir)
		h.mu.Unlock()
		return env, nil
	}
	h.mu.Unlock()
	return h.startBridge()
}

func (h *codemodeHub) startBridge() ([]string, error) {
	var tokBytes [16]byte
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return nil, fmt.Errorf("codemode bridge token: %w", err)
	}
	token := hex.EncodeToString(tokBytes[:])
	helperDir, err := writeBridgeHelpers()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = os.RemoveAll(helperDir)
		return nil, fmt.Errorf("codemode bridge listen: %w", err)
	}
	srv := &http.Server{Handler: h.rpcHandler(token), ReadHeaderTimeout: 10 * time.Second}
	url := "http://" + ln.Addr().String()
	h.mu.Lock()
	if h.rpcURL != "" { // another concurrent run_script won the race
		env := formatBridgeEnv(h.rpcURL, h.rpcToken, h.helperDir)
		h.mu.Unlock()
		_ = ln.Close()
		_ = os.RemoveAll(helperDir)
		return env, nil
	}
	h.rpcURL, h.rpcToken, h.rpcSrv, h.helperDir = url, token, srv, helperDir
	h.mu.Unlock()
	go func() { _ = srv.Serve(ln) }()
	return formatBridgeEnv(url, token, helperDir), nil
}

func formatBridgeEnv(url, token, helperDir string) []string {
	pyPath := helperDir
	if cur := os.Getenv("PYTHONPATH"); cur != "" {
		pyPath = helperDir + string(os.PathListSeparator) + cur
	}
	return []string{
		codemodeRPCURLEnv + "=" + url,
		codemodeRPCTokenEnv + "=" + token,
		codemodeJSEnv + "=" + filepath.Join(helperDir, "codemode.cjs"),
		"PYTHONPATH=" + pyPath,
	}
}

func (h *codemodeHub) rpcHandler(token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/call", h.handleRPCCall)
	mux.HandleFunc("/tools", h.handleRPCTools)
	mux.HandleFunc("/store", h.handleRPCStore)
	mux.HandleFunc("/load", h.handleRPCLoad)
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (h *codemodeHub) handleRPCCall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Server string         `json:"server"`
		Tool   string         `json:"tool"`
		Args   map[string]any `json:"args"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, codemodeRPCBodyCap)).Decode(&req); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	res, err := h.callTool(r.Context(), req.Server, req.Tool, req.Args)
	if err != nil {
		writeRPCJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeRPCJSON(w, http.StatusOK, map[string]any{"result": res})
}

func (h *codemodeHub) handleRPCTools(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	srv := r.URL.Query().Get("server")
	tools, errs := h.searchTools(r.Context(), q, srv, 50)
	writeRPCJSON(w, http.StatusOK, map[string]any{"tools": tools, "errors": errs})
}

func (h *codemodeHub) handleRPCStore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, codemodeRPCBodyCap)).Decode(&req); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := h.storeKV(req.Key, req.Value); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeRPCJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *codemodeHub) handleRPCLoad(w http.ResponseWriter, r *http.Request) {
	val, ok := h.loadKV(r.URL.Query().Get("key"))
	if !ok {
		writeRPCJSON(w, http.StatusOK, map[string]any{"found": false})
		return
	}
	writeRPCJSON(w, http.StatusOK, map[string]any{"found": true, "value": val})
}

func writeRPCJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// invokeBridgeRPC calls the active CODEMODE_RPC_URL loopback server from CLI helper flags (--call, --store, --load).
func invokeBridgeRPC(ctx context.Context, method, path string, payload any) ([]byte, error) {
	base := strings.TrimRight(os.Getenv(codemodeRPCURLEnv), "/")
	token := os.Getenv(codemodeRPCTokenEnv)
	if base == "" || token == "" {
		return nil, errors.New("codemode RPC bridge is not active (run inside an agents codemode --mcp run_script)")
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpx.NewLoopbackClient(2 * time.Minute).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, codemodeRPCBodyCap))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("codemode bridge (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

const codemodePyHelper = `import json, os, urllib.error, urllib.parse, urllib.request

def _req(method, path, body=None):
    url = os.environ["CODEMODE_RPC_URL"].rstrip("/") + path
    headers = {"Authorization": "Bearer " + os.environ["CODEMODE_RPC_TOKEN"]}
    data = None
    if body is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(body).encode("utf-8")
    req = urllib.request.Request(url, data=data, headers=headers, method=method)
    try:
        with urllib.request.urlopen(req) as resp:
            return json.loads(resp.read().decode("utf-8"))
    except urllib.error.HTTPError as e:
        raise RuntimeError(f"HTTP {e.code}: {e.read().decode('utf-8', 'replace').strip()}") from None

def call(server, tool, args=None):
    return _req("POST", "/call", {"server": server, "tool": tool, "args": args or {}})["result"]

def tools(query="", server=""):
    qs = urllib.parse.urlencode({"q": query, "server": server})
    return _req("GET", "/tools?" + qs)

def store(key, value):
    return _req("POST", "/store", {"key": key, "value": value})

def load(key, default=None):
    res = _req("GET", "/load?" + urllib.parse.urlencode({"key": key}))
    return res["value"] if res.get("found") else default
`

const codemodeJSHelper = `const req = async (method, path, body) => {
  const url = process.env.CODEMODE_RPC_URL.replace(/\/+$/, "") + path;
  const headers = { Authorization: "Bearer " + process.env.CODEMODE_RPC_TOKEN };
  const opts = { method, headers };
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(url, opts);
  const data = await res.json();
  if (!res.ok) throw new Error(data.error || ("HTTP " + res.status));
  return data;
};
module.exports = {
  call: async (server, tool, args = {}) => (await req("POST", "/call", { server, tool, args })).result,
  tools: (query = "", server = "") => req("GET", "/tools?" + new URLSearchParams({ q: query, server })),
  store: (key, value) => req("POST", "/store", { key, value }),
  load: async (key, fallback = undefined) => {
    const r = await req("GET", "/load?" + new URLSearchParams({ key }));
    return r.found ? r.value : fallback;
  },
};
`

func writeBridgeHelpers() (string, error) {
	dir, err := os.MkdirTemp("", "codemode-helpers-*")
	if err != nil {
		return "", fmt.Errorf("create codemode helpers dir: %w", err)
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, "codemode.py"), []byte(codemodePyHelper), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, "codemode.cjs"), []byte(codemodeJSHelper), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}
