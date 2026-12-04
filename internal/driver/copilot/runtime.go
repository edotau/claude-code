package copilot

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	sdk "github.com/github/copilot-sdk/go"

	"github.com/edotau/claude-code/internal/core/subagents"
)

// startClient retries a protocol mismatch once on a cached runtime, because the CLI updates itself past the SDK.
func (d *Driver) startClient(ctx context.Context, spec subagents.LaunchSpec) (*sdk.Client, error) {
	client, err := d.newClient(spec)
	if err != nil {
		return nil, err
	}
	err = client.Start(ctx)
	if err == nil {
		return client, nil
	}
	if !strings.Contains(err.Error(), "protocol version mismatch") {
		return nil, fmt.Errorf("copilot start: %w", err)
	}
	client.ForceStop()
	version := cachedRuntime(spec.Env)
	if version == "" {
		return nil, fmt.Errorf("copilot start: %w; no cached runtime speaks SDK protocol %d", err, sdk.SDKProtocolVersion)
	}
	if client, err = d.newClient(spec, "--prefer-version", version); err != nil {
		return nil, err
	}
	if err = client.Start(ctx); err != nil {
		return nil, fmt.Errorf("copilot start on runtime %s: %w", version, err)
	}
	return client, nil
}

// cachedRuntime is the newest runtime in the CLI's package cache that speaks the SDK's protocol, or "".
func cachedRuntime(env []string) string {
	want := fmt.Sprintf("SDK_PROTOCOL_VERSION = %d;", sdk.SDKProtocolVersion)
	best := ""
	for _, root := range cacheRoots(env) {
		files, _ := filepath.Glob(filepath.Join(root, "pkg", "*", "*", "copilot-sdk", "sdkProtocolVersion.d.ts"))
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil || !strings.Contains(string(data), want) {
				continue
			}
			if v := filepath.Base(filepath.Dir(filepath.Dir(f))); newer(v, best) {
				best = v
			}
		}
	}
	return best
}

// cacheRoots lists where the CLI keeps downloaded runtimes: its cache override, the user cache, then its home.
func cacheRoots(env []string) []string {
	var roots []string
	for _, kv := range env {
		if dir, ok := strings.CutPrefix(kv, "COPILOT_CACHE_HOME="); ok && filepath.IsAbs(dir) {
			roots = append(roots, dir)
		}
	}
	if cache, err := os.UserCacheDir(); err == nil {
		roots = append(roots, filepath.Join(cache, "copilot"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		roots = append(roots, filepath.Join(home, ".copilot"))
	}
	return roots
}

// newer reports whether dotted version a is higher than b; an unreadable part counts as zero.
func newer(a, b string) bool {
	as, bs := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < len(as) || i < len(bs); i++ {
		var x, y int
		if i < len(as) {
			x, _ = strconv.Atoi(as[i])
		}
		if i < len(bs) {
			y, _ = strconv.Atoi(bs[i])
		}
		if x != y {
			return x > y
		}
	}
	return false
}
