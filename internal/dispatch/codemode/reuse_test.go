package codemode

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/edotau/claude-code/internal/core/graph"
	"github.com/edotau/claude-code/internal/platform/fsx"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/tools/codegraph"
	toolmcp "github.com/edotau/claude-code/internal/tools/mcp"
)

func sliceFixture(t testing.TB) (string, string, mcpGraphSliceArgs) {
	t.Helper()
	root := t.TempDir()
	root, err := fsx.Canonical(root)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	writeSliceFixture(t, root, "go.mod", "module sample\n\ngo 1.26\n")
	writeSliceFixture(t, root, "data.go", "package sample\n\nfunc Value() int { return 11 }\n")
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	return root, paths.StateDir(), mcpGraphSliceArgs{Root: root, Target: "data.go#Value", NoCallers: true}
}

func writeSliceFixture(t testing.TB, root, path, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, path), []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
}

func fixtureQuery(root string) graph.Query {
	return graph.Query{Op: graph.OpSlice, Root: root, Targets: []string{"data.go#Value"}, NoCallers: true, ReadOnlySync: true}
}

func clearSliceMemory() {
	defaultSliceCache.mu.Lock()
	clear(defaultSliceCache.entries)
	defaultSliceCache.mu.Unlock()
}

func TestSlicePersistentReuseAndInvalidation(t *testing.T) {
	root, state, args := sliceFixture(t)
	cold, err := execSlice(t.Context(), args)
	if err != nil || len(cold.Slices) != 1 {
		t.Fatalf("cold: %+v %v", cold, err)
	}
	key := sliceFingerprint(state, fixtureQuery(root))
	path := filepath.Join(state, "graph", "slices", key[:2]+".json")
	sliceWrites.Wait()
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	clearSliceMemory()
	warm, err := execSlice(t.Context(), args)
	if err != nil || !reflect.DeepEqual(cold, warm) {
		t.Fatalf("disk reuse differs: %+v %v", warm, err)
	}
	warm.Slices[0].Body = "caller mutation"
	warm.Snapshot.Langs[graph.LangGo] = 999
	if next, err := execSlice(t.Context(), args); err != nil || !reflect.DeepEqual(next, cold) {
		t.Fatal("returned cache data aliases stored data")
	}
	info, err := os.Stat(filepath.Join(root, "data.go"))
	if err != nil {
		t.Fatal(err)
	}
	writeSliceFixture(t, root, "data.go", "package sample\n\nfunc Value() int { return 22 }\n")
	if err := os.Chtimes(filepath.Join(root, "data.go"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	fresh, err := execSlice(t.Context(), args)
	if err != nil || len(fresh.Slices) != 1 || !strings.Contains(fresh.Slices[0].Body, "22") {
		t.Fatalf("same stamp edit missed: %+v %v", fresh, err)
	}
	if got := sliceFingerprint(state, fixtureQuery(root)); got == key {
		t.Fatal("same stamp edit retained fingerprint")
	}
}

func TestSliceDiscoveryBypassesCache(t *testing.T) {
	root, state, args := sliceFixture(t)
	q := fixtureQuery(root)
	q.NoCallers = false
	if key := sliceFingerprint(state, q); key != "" {
		t.Fatal("caller discovery was cached")
	}
	q.NoCallers, q.Targets = true, []string{"Value"}
	if key := sliceFingerprint(state, q); key != "" {
		t.Fatal("symbol discovery was cached")
	}
	args.Target, args.Grep = "", "Value"
	first, err := execSlice(t.Context(), args)
	if err != nil || len(first.Slices) != 1 {
		t.Fatalf("first grep: %+v %v", first, err)
	}
	writeSliceFixture(t, root, "other.go", "package sample\n\nfunc Another() int { return Value() }\n")
	second, err := execSlice(t.Context(), args)
	if err != nil || len(second.Slices) != 2 {
		t.Fatalf("added file missing from grep: %+v %v", second, err)
	}
	args.Target, args.Grep = "Another", ""
	found, err := execSlice(t.Context(), args)
	if err != nil || len(found.Slices) != 1 || found.Slices[0].Name != "Another" {
		t.Fatalf("added symbol missing: %+v %v", found, err)
	}
	args.Targets, args.Target, args.Grep = []string{"data.go"}, "", "Value"
	scoped, err := execSlice(t.Context(), args)
	if err != nil || len(scoped.Slices) != 1 || scoped.Slices[0].Path != "data.go" {
		t.Fatalf("grep scope leaked: %+v %v", scoped, err)
	}
}

func TestSliceCacheBoundsExpiryAndCancellation(t *testing.T) {
	root, state, args := sliceFixture(t)
	cache := &sliceCache{ttl: time.Second, cap: 2, entries: make(map[string]sliceCacheEntry)}
	res, err := codegraph.NewService(state).Query(t.Context(), fixtureQuery(root))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() {
			key := strings.Repeat(string(rune('a'+i)), 64)
			path := filepath.Join(t.TempDir(), "slot.json")
			cache.save(key, path, time.Now(), res)
			cache.get(key, path, time.Now())
		})
	}
	wg.Wait()
	if len(cache.entries) > cache.cap {
		t.Fatal("memory cache exceeded entry bound")
	}
	path := filepath.Join(t.TempDir(), "slot.json")
	cache.save("key", path, time.Now().Add(-25*time.Hour), res)
	if _, ok := cache.get("key", path, time.Now()); ok {
		t.Fatal("expired entry reused")
	}
	res.Slices[0].Body = strings.Repeat("x", sliceCacheMaxBytes)
	cache.save("large", path, time.Now(), res)
	if _, ok := cache.get("large", path, time.Now()); ok {
		t.Fatal("oversized entry cached")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := execSlice(ctx, args); err != context.Canceled {
		t.Fatalf("canceled slice: %v", err)
	}
}

func TestContextDeltaMCPAndPersistentPreview(t *testing.T) {
	t.Setenv("CONTEXT_MODE_DB_PATH", filepath.Join(t.TempDir(), "context.db"))
	t.Setenv("CLAUDE_SESSION_ID", "delta-mcp")
	t.Setenv("CLAUDE_CODE_DISPATCH_ID", "")
	root := t.TempDir()
	t.Chdir(root)
	content := strings.Repeat("needle complete output\n", 80)
	first := spillTruncatedScript(t.Context(), "bash", []byte(content), nil)
	second := spillTruncatedScript(t.Context(), "bash", []byte(content), nil)
	if first == "" || first != second {
		t.Fatalf("references differ: %q %q", first, second)
	}
	hub := NewHub(nil, nil, toolmcp.ManagerConfig{}, Options{})
	t.Cleanup(func() { _ = hub.Close() })
	client := connectTestCodemodeMCP(t, t.Context(), hub)
	args := map[string]any{"paths": []string{first}, "queries": []string{"needle"}, "delta": true}
	full := callContextText(t, client, args)
	delta := callContextText(t, client, args)
	args["delta"] = false
	recovered := callContextText(t, client, args)
	if !strings.Contains(delta, "[unchanged ") || recovered != full {
		t.Fatalf("MCP recovery failed: delta=%q full=%t", delta, recovered == full)
	}
	t.Logf("MCP bytes: first=%d delta=%d full=%d", len(full), len(delta), len(recovered))
	p := previewer{share: 512}
	p.store, p.openErr = openCtxStore(t.Context(), nil)
	if p.openErr != nil {
		t.Fatal(p.openErr)
	}
	defer func() { _ = p.store.Close() }()
	a, refA := p.text(t.Context(), "output", content, "")
	b, refB := p.text(t.Context(), "output", content, "")
	if a != b || refA != refB || !strings.Contains(b, "needle") || len(b) > p.share {
		t.Fatal("repeated preview lost text or changed reference")
	}
}

func callContextText(t *testing.T, client *mcp.ClientSession, args map[string]any) string {
	t.Helper()
	res, err := client.CallTool(t.Context(), &mcp.CallToolParams{Name: "ctx_search", Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("ctx_search: %+v %v", res, err)
	}
	var text strings.Builder
	for _, c := range res.Content {
		if c, ok := c.(*mcp.TextContent); ok {
			text.WriteString(c.Text)
		}
	}
	if text.Len() == 0 {
		raw, _ := json.Marshal(res)
		t.Fatalf("missing text: %s", raw)
	}
	return text.String()
}

func TestSliceRootOptionsAndRulesIsolation(t *testing.T) {
	root, state, _ := sliceFixture(t)
	q := fixtureQuery(root)
	original := sliceFingerprint(state, q)
	if original == "" {
		t.Fatal("direct request did not qualify for reuse")
	}
	for _, field := range []string{"root", "lines", "context", "tests", "limit", "scope"} {
		changed := q
		switch field {
		case "root":
			changed.Root, _, _ = sliceFixture(t)
		case "lines":
			changed.MaxLines = 12
		case "context":
			changed.ContextLines = 3
		case "tests":
			changed.Tests = true
		case "limit":
			changed.Limit = 1
		case "scope":
			changed.Targets = []string{"data.go:1-1"}
		}
		if key := sliceFingerprint(state, changed); key == "" || key == original {
			t.Fatalf("%s isolation: %q", field, key)
		}
	}
	writeSliceFixture(t, root, "layers.toml", "first")
	before := sliceFingerprint(state, q)
	info, err := os.Stat(filepath.Join(root, "layers.toml"))
	if err != nil {
		t.Fatal(err)
	}
	writeSliceFixture(t, root, "layers.toml", "other")
	if err := os.Chtimes(filepath.Join(root, "layers.toml"), info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if after := sliceFingerprint(state, q); after == before || after == "" {
		t.Fatal("same stamp rule edit did not invalidate cache")
	}
}
