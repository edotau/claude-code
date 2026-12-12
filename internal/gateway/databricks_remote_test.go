package gateway

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

func TestIsSelfLoginHostDetectsWSLSelfAndPreservesPeer(t *testing.T) {
	origHost, origSSH, origIfaces, origLookup := localHostnameFn, resolveSSHHostFn, localInterfaceIPs, lookupHostIPsFn
	t.Cleanup(func() {
		localHostnameFn = origHost
		resolveSSHHostFn = origSSH
		localInterfaceIPs = origIfaces
		lookupHostIPsFn = origLookup
	})

	ctx := context.Background()
	localInterfaceIPs = func() map[string]bool {
		return map[string]bool{"100.103.138.44": true}
	}
	lookupHostIPsFn = func(_ context.Context, host string) []net.IP {
		if host == "wks0003289670.tailbb611b.ts.net" {
			return []net.IP{net.ParseIP("100.103.138.44")}
		}
		return nil
	}

	// Running ON WSL (WKS0003289670) with vault REMOTE_HOST=wks and no ssh-config alias -> treated as self.
	localHostnameFn = func() (string, error) { return "WKS0003289670", nil }
	resolveSSHHostFn = func(_ context.Context, target string) string { return target }
	if !isSelfLoginHost(ctx, "wks") {
		t.Fatal("isSelfLoginHost(wks on WKS0003289670) = false, want true")
	}
	if !isSelfLoginHost(ctx, "wks0003289670.tailbb611b.ts.net") {
		t.Fatal("isSelfLoginHost(wks MagicDNS on WKS0003289670) = false, want true")
	}

	// Running ON Mac Studio (EricsMacStudio) where ssh -G wks resolves to wks0003289670.tailbb611b.ts.net -> NOT self.
	localHostnameFn = func() (string, error) { return "EricsMacStudio", nil }
	localInterfaceIPs = func() map[string]bool { return map[string]bool{"100.80.29.57": true} }
	resolveSSHHostFn = func(_ context.Context, target string) string {
		if target == "wks" {
			return "wks0003289670.tailbb611b.ts.net"
		}
		return target
	}
	if isSelfLoginHost(ctx, "wks") {
		t.Fatal("isSelfLoginHost(wks on EricsMacStudio) = true, want false")
	}
}

func TestRemoteForwardSessionClosesPreviousBeforeNextAndRetriesStalePort(t *testing.T) {
	ctx := context.Background()
	var active, maxConcurrent, calls, reaps atomic.Int32
	fwd := func(_ context.Context, host string, _ int, _ []string, stdin io.Reader, _ io.Writer) (remote.Result, error) {
		if calls.Add(1) == 1 {
			return remote.Result{Machine: host, ExitCode: 255, SSHFailed: true}, nil
		}
		trackPeak(&active, &maxConcurrent)
		defer active.Add(-1)
		_, _ = io.Copy(io.Discard, stdin)
		return remote.Result{Machine: host, ExitCode: 0}, nil
	}
	var errBuf bytes.Buffer
	mode := dbxLoginMode{
		remote: "wks", port: 8020, forwardFn: fwd,
		reapFn: func(context.Context, string) { reaps.Add(1) },
	}
	openFn, closeFn := mode.opener(ctx, verb.IO{Out: io.Discard, Err: &errBuf})
	if err := openFn("https://dev.cloud.databricks.com/oidc/v1/authorize?state=1"); err != nil {
		t.Fatalf("openFn(dev): %v", err)
	}
	waitUntil(t, func() bool { return active.Load() > 0 })
	if reaps.Load() != 1 {
		t.Fatalf("reaps = %d, want 1", reaps.Load())
	}
	if err := openFn("https://prod.cloud.databricks.com/oidc/v1/authorize?state=2"); err != nil {
		t.Fatalf("openFn(prod): %v", err)
	}
	waitUntil(t, func() bool { return calls.Load() >= 3 })
	closeFn()
	if maxConcurrent.Load() > 1 || active.Load() != 0 {
		t.Fatalf("concurrency=(max=%d, active=%d), want (<=1, 0)", maxConcurrent.Load(), active.Load())
	}
	if strings.Contains(errBuf.String(), "falling back to manual URL") {
		t.Fatalf("unexpected fallback message: %s", errBuf.String())
	}
}

func trackPeak(active, maxConcurrent *atomic.Int32) {
	cur := active.Add(1)
	for {
		prev := maxConcurrent.Load()
		if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
			return
		}
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
}
