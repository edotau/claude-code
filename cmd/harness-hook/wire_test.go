package main

import (
	"bytes"
	"encoding/json"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/event"
)

func TestTelemetryPathAndFailOpenRun(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("HARNESS_HOOK_AGENT", "")

	est := time.FixedZone("EST", -5*3600)
	ts := time.Date(2026, 12, 4, 22, 0, 0, 0, est)
	wantPath := filepath.Join(dir, "telemetry", "telemetry-20261205.jsonl")
	if got := telemetryPath(dir, ts); got != wantPath {
		t.Errorf("telemetryPath() = %q, want %q", got, wantPath)
	}

	var out, errBuf bytes.Buffer
	run([]string{string(event.Notification)}, strings.NewReader("{bad json"), &out, &errBuf)
	if errBuf.Len() == 0 {
		t.Error("malformed JSON produced no stderr warning")
	}
	if !json.Valid(out.Bytes()) {
		t.Errorf("fail-open stdout is not valid JSON: %q", out.String())
	}
}

const modulePath = "github.com/edotau/claude-code"

// The hook starts once per event: net/http alone added 3 MB and about 1 ms to every start, so it stays out.
func TestHookBinaryLinksNoHTTP(t *testing.T) {
	seen := map[string]string{}
	importers(t, filepath.Join("..", ".."), modulePath+"/cmd/harness-hook", seen)
	if _, ok := seen[modulePath+"/internal/hooks/remember"]; !ok {
		t.Fatal("the walk did not reach the hook modules")
	}
	for _, heavy := range []string{"net/http", "crypto/tls"} {
		if by, ok := seen[heavy]; ok {
			t.Errorf("%s imports %s, which the hook binary must not link", by, heavy)
		}
	}
}

// importers records, for every package the files built on this platform import, the package that imports it first.
func importers(t *testing.T, root, pkg string, seen map[string]string) {
	t.Helper()
	dir := packageDir(root, pkg)
	entries, _ := os.ReadDir(dir) // a third-party module is in neither tree and is not followed
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		if ok, _ := build.Default.MatchFile(dir, name); !ok {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range file.Imports {
			path, _ := strconv.Unquote(spec.Path.Value)
			if _, done := seen[path]; !done {
				seen[path] = pkg
				importers(t, root, path, seen)
			}
		}
	}
}

// packageDir maps an import path to its source: this repository, the standard library, or its vendored packages.
func packageDir(root, pkg string) string {
	if rel, ok := strings.CutPrefix(pkg, modulePath+"/"); ok {
		return filepath.Join(root, rel)
	}
	std := filepath.Join(runtime.GOROOT(), "src", pkg)
	if _, err := os.Stat(std); err != nil {
		return filepath.Join(runtime.GOROOT(), "src", "vendor", pkg)
	}
	return std
}
