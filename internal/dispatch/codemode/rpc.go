package codemode

import (
	"bytes"
	"cmp"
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

	"github.com/edotau/claude-code/internal/core/ids"
	"github.com/edotau/claude-code/internal/core/memo"
	"github.com/edotau/claude-code/internal/core/subagents"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/httpx"
	"github.com/edotau/claude-code/internal/platform/parallel"
	"github.com/edotau/claude-code/internal/platform/proc"
)

const workerScopeHeader = "X-Claude-Code-Worker-Scope"

// bridgeEnv lazily starts the loopback HTTP bridge and returns env vars for run_script children.
func (h *Hub) bridgeEnv() ([]string, error) {
	h.mu.Lock()
	if h.rpcURL != "" {
		env := formatBridgeEnv(h.rpcURL, h.rpcToken, h.helperDir)
		h.mu.Unlock()
		return env, nil
	}
	h.mu.Unlock()
	return h.startBridge()
}

// startBridge discards its listener and helpers if another concurrent run_script already started the bridge.
func (h *Hub) startBridge() ([]string, error) {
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
	if h.rpcURL != "" {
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
		RPCURLEnv + "=" + url,
		RPCTokenEnv + "=" + token,
		JSEnv + "=" + filepath.Join(helperDir, "codemode.cjs"),
		"PYTHONPATH=" + pyPath,
	}
}

type rpcCallArgs struct {
	Server string         `json:"server"`
	Tool   string         `json:"tool"`
	Args   map[string]any `json:"args"`
}

// serveRPCPost decodes one JSON POST body, runs fn, and writes the result or a failStatus error envelope.
func serveRPCPost[Req, Res any](failStatus int, fn func(context.Context, Req) (Res, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req Req
		if err := json.NewDecoder(io.LimitReader(r.Body, rpcBodyCap)).Decode(&req); err != nil {
			writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		res, err := fn(r.Context(), req)
		if err != nil {
			writeRPCJSON(w, failStatus, map[string]any{"error": err.Error()})
			return
		}
		writeRPCJSON(w, http.StatusOK, res)
	}
}

func (h *Hub) rpcHandler(token string) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/call", serveRPCPost(http.StatusBadGateway, func(ctx context.Context, req rpcCallArgs) (map[string]any, error) {
		res, err := h.callTool(ctx, req.Server, req.Tool, req.Args)
		if err != nil {
			return nil, err
		}
		return map[string]any{"result": res}, nil
	}))
	mux.HandleFunc("/call_batch", h.handleRPCCallBatch)
	mux.HandleFunc("/tools", h.handleRPCTools)
	mux.HandleFunc("/store", h.handleRPCStore)
	mux.HandleFunc("/load", h.handleRPCLoad)
	mux.HandleFunc("/swarm", h.handleRPCSwarm)
	mux.HandleFunc("/goroutines", serveRPCPost(http.StatusBadRequest, h.ExecGoroutines))
	mux.HandleFunc("/slice", serveRPCPost(http.StatusBadGateway, execSlice))
	mux.HandleFunc("/ctx/search", serveRPCPost(http.StatusBadGateway, execCtxSearch))
	mux.HandleFunc("/ctx/batch", serveRPCPost(http.StatusBadGateway, func(ctx context.Context, req mcpCtxBatchArgs) (memo.CtxBatchResult, error) {
		return execCtxBatch(ctx, nil, req)
	}))
	want := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ctx := proc.WithWorkerScope(r.Context(), r.Header.Get(workerScopeHeader))
		mux.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *Hub) handleRPCCallBatch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	type batchItem struct {
		Result map[string]any `json:"result,omitempty"`
		Error  string         `json:"error,omitempty"`
	}
	var req struct {
		Calls []rpcCallArgs `json:"calls"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, rpcBodyCap)).Decode(&req); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	results, err := parallel.Map(r.Context(), min(len(req.Calls), 8), req.Calls, func(ctx context.Context, c rpcCallArgs) (batchItem, error) {
		res, err := h.callTool(ctx, c.Server, c.Tool, c.Args)
		if err != nil {
			return batchItem{Error: err.Error()}, nil
		}
		return batchItem{Result: res}, nil
	})
	if err != nil {
		writeRPCJSON(w, http.StatusBadGateway, map[string]any{"error": err.Error()})
		return
	}
	writeRPCJSON(w, http.StatusOK, map[string]any{"results": results})
}

func (h *Hub) handleRPCTools(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	srv := r.URL.Query().Get("server")
	tools, errs := h.searchTools(r.Context(), q, srv, 50)
	writeRPCJSON(w, http.StatusOK, map[string]any{"tools": tools, "errors": errs})
}

func (h *Hub) handleRPCStore(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Key   string          `json:"key"`
		Value json.RawMessage `json:"value"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, rpcBodyCap)).Decode(&req); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if err := h.storeKV(req.Key, req.Value); err != nil {
		writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeRPCJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (h *Hub) handleRPCLoad(w http.ResponseWriter, r *http.Request) {
	val, ok := h.loadKV(r.URL.Query().Get("key"))
	if !ok {
		writeRPCJSON(w, http.StatusOK, map[string]any{"found": false})
		return
	}
	writeRPCJSON(w, http.StatusOK, map[string]any{"found": true, "value": val})
}

func (h *Hub) handleRPCSwarm(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if h.opts.ListSwarm == nil {
			writeRPCJSON(w, http.StatusNotImplemented, map[string]any{"error": "swarm status is not wired"})
			return
		}
		parent := ids.DispatchID(cmp.Or(strings.TrimSpace(r.URL.Query().Get("parent")), strings.TrimSpace(os.Getenv(subagents.DispatchIDEnv))))
		writeRPCJSON(w, http.StatusOK, h.opts.ListSwarm(parent))
	case http.MethodPost:
		if h.opts.RunSwarm == nil {
			writeRPCJSON(w, http.StatusNotImplemented, map[string]any{"error": "swarm dispatch is not wired"})
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, rpcBodyCap))
		if err != nil {
			writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		rep, err := h.opts.RunSwarm(r.Context(), raw)
		if err != nil {
			writeRPCJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		writeRPCJSON(w, http.StatusOK, rep)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func writeRPCJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// InvokeBridgeRPC calls the active CODEMODE_RPC_URL loopback server from CLI helper flags (--call, --store, --load).
func InvokeBridgeRPC(ctx context.Context, method, path string, payload any) ([]byte, error) {
	base := strings.TrimRight(os.Getenv(RPCURLEnv), "/")
	token := os.Getenv(RPCTokenEnv)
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
	req.Header.Set(workerScopeHeader, proc.WorkerScope(ctx))
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpx.NewLoopbackClient(2 * time.Minute).Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, rpcBodyCap))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("codemode bridge (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

const pyHelper = `import http.client, json, os, threading, urllib.parse

_parsed = urllib.parse.urlsplit(os.environ["CODEMODE_RPC_URL"])
_host = _parsed.hostname or "127.0.0.1"
_port = _parsed.port or 80
_auth = "Bearer " + os.environ["CODEMODE_RPC_TOKEN"]
_tls = threading.local()

def _conn():
    c = getattr(_tls, "conn", None)
    if c is None:
        c = http.client.HTTPConnection(_host, _port, timeout=120)
        _tls.conn = c
    return c

def _req(method, path, body=None):
    headers = {"Authorization": _auth, "Connection": "keep-alive"}
    headers["X-Claude-Code-Worker-Scope"] = os.environ.get("CLAUDE_CODE_WORKER_SCOPE", "")
    data = None
    if body is not None:
        headers["Content-Type"] = "application/json"
        data = json.dumps(body).encode("utf-8")
    for attempt in range(2):
        c = _conn()
        try:
            c.request(method, path, body=data, headers=headers)
            resp = c.getresponse()
            raw = resp.read()
            if resp.status >= 300:
                raise RuntimeError(f"HTTP {resp.status}: {raw.decode('utf-8', 'replace').strip()}")
            return json.loads(raw.decode("utf-8"))
        except (http.client.HTTPException, OSError):
            c.close()
            _tls.conn = None
            if attempt == 1:
                raise

def call(server, tool, args=None):
    return _req("POST", "/call", {"server": server, "tool": tool, "args": args or {}})["result"]

def call_batch(calls):
    payload = [{"server": c[0], "tool": c[1], "args": c[2] if len(c) > 2 else {}} if isinstance(c, (tuple, list)) else c for c in calls]
    return _req("POST", "/call_batch", {"calls": payload})["results"]

def tools(query="", server=""):
    qs = urllib.parse.urlencode({"q": query, "server": server})
    return _req("GET", "/tools?" + qs)

def store(key, value):
    return _req("POST", "/store", {"key": key, "value": value})

def load(key, default=None):
    res = _req("GET", "/load?" + urllib.parse.urlencode({"key": key}))
    return res["value"] if res.get("found") else default

def swarm(tasks, schema=None, workdir="", parent="", resume=True):
    body = {"tasks": tasks, "resume": resume}
    if schema is not None:
        body["schema"] = schema
    if workdir:
        body["workdir"] = workdir
    if parent:
        body["parent"] = parent
    return _req("POST", "/swarm", body)

def swarm_results(parent=""):
    return _req("GET", "/swarm?" + urllib.parse.urlencode({"parent": parent}))

def goroutines(tasks, concurrency=0, policy="", timeout_ms=0):
    body = {"tasks": tasks}
    if concurrency > 0:
        body["concurrency"] = concurrency
    if policy:
        body["policy"] = policy
    if timeout_ms > 0:
        body["timeout_ms"] = timeout_ms
    return _req("POST", "/goroutines", body)

def slice(targets=None, callers=5, max_lines=160, no_callers=False, tests=False, root="", grep="", fixed_strings=False):
    if isinstance(targets, str):
        targets = [targets]
    body = {"targets": list(targets or []), "callers": callers, "max_lines": max_lines, "no_callers": no_callers, "tests": tests}
    if root:
        body["root"] = root
    if grep:
        body["grep"] = grep
        body["fixed_strings"] = bool(fixed_strings)
    return _req("POST", "/slice", body)

def ctx_search(queries, paths=None, depth=None, scope="", limit=5, offset=0, reverse=False, delta=False):
    if isinstance(queries, str):
        queries = [queries]
    if isinstance(paths, str):
        paths = [paths]
    body = {"queries": list(queries or []), "paths": list(paths or []), "limit": limit, "offset": offset, "reverse": bool(reverse)}
    body["delta"] = bool(delta)
    if depth is not None:
        body["depth"] = int(depth)
    if scope:
        body["scope"] = scope
    return _req("POST", "/ctx/search", body)

def ctx_batch(commands, queries=None, serial=False, timeout_ms=30000, limit=8):
    if isinstance(commands, str):
        commands = [commands]
    if isinstance(queries, str):
        queries = [queries]
    return _req("POST", "/ctx/batch", {"commands": list(commands or []), "queries": list(queries or []), "serial": bool(serial), "timeout_ms": timeout_ms, "limit": limit})
`

const jsHelper = `const http = require("http");
const base = new URL(process.env.CODEMODE_RPC_URL);
const auth = "Bearer " + process.env.CODEMODE_RPC_TOKEN;
const agent = new http.Agent({ keepAlive: true, maxSockets: 8 });
const req = (method, path, body) => new Promise((resolve, reject) => {
  const payload = body === undefined ? null : Buffer.from(JSON.stringify(body));
  const headers = { Authorization: auth };
  headers["X-Claude-Code-Worker-Scope"] = process.env.CLAUDE_CODE_WORKER_SCOPE || "";
  if (payload) {
    headers["Content-Type"] = "application/json";
    headers["Content-Length"] = payload.length;
  }
  const r = http.request({ hostname: base.hostname, port: base.port, path, method, headers, agent }, (res) => {
    const chunks = [];
    res.on("data", (c) => chunks.push(c));
    res.on("end", () => {
      const raw = Buffer.concat(chunks).toString("utf8");
      let data;
      try { data = JSON.parse(raw); } catch { return reject(new Error("HTTP " + res.statusCode + ": " + raw)); }
      if (res.statusCode >= 300) return reject(new Error(data.error || ("HTTP " + res.statusCode)));
      resolve(data);
    });
  });
  r.on("error", reject);
  if (payload) r.write(payload);
  r.end();
});
module.exports = {
  call: async (server, tool, args = {}) => (await req("POST", "/call", { server, tool, args })).result,
  callBatch: async (calls) => (await req("POST", "/call_batch", { calls })).results,
  tools: (query = "", server = "") => req("GET", "/tools?" + new URLSearchParams({ q: query, server })),
  store: (key, value) => req("POST", "/store", { key, value }),
  load: async (key, fallback = undefined) => {
    const r = await req("GET", "/load?" + new URLSearchParams({ key }));
    return r.found ? r.value : fallback;
  },
  swarm: (tasks, opts = {}) => req("POST", "/swarm", { tasks, ...opts }),
  swarmResults: (parent = "") => req("GET", "/swarm?" + new URLSearchParams({ parent })),
  goroutines: (tasks, opts = {}) => req("POST", "/goroutines", { tasks, ...opts }),
  slice: (targets = [], opts = {}) => req("POST", "/slice", { targets: Array.isArray(targets) ? targets : [targets], ...opts }),
  ctxSearch: (queries = [], opts = {}) => req("POST", "/ctx/search", { queries: Array.isArray(queries) ? queries : [queries], ...opts }),
  ctxBatch: (commands = [], opts = {}) => req("POST", "/ctx/batch", { commands: Array.isArray(commands) ? commands : [commands], ...opts }),
};
`

func writeBridgeHelpers() (string, error) {
	dir, err := os.MkdirTemp("", "codemode-helpers-*")
	if err != nil {
		return "", fmt.Errorf("create codemode helpers dir: %w", err)
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, "codemode.py"), []byte(pyHelper), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	if err := fsx.WriteAtomic(filepath.Join(dir, "codemode.cjs"), []byte(jsHelper), 0o600); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}
