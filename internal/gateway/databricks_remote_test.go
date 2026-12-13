package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

func TestResolveLoginMachineUsesTailscaleSelfAndNickname(t *testing.T) {
	origLookup, origHost := lookupMachineFn, localHostnameFn
	t.Cleanup(func() {
		lookupMachineFn = origLookup
		localHostnameFn = origHost
	})

	ctx := context.Background()
	client := remote.New(remote.Options{})

	// Tailscale resolves wks to Self -> local browser path (no SSH loop).
	lookupMachineFn = func(_ context.Context, _ *remote.Client, host string) (remote.Machine, error) {
		if host == "wks" {
			return remote.Machine{Name: "wks0003289670-1", DNSName: "wks0003289670-1.tailbb611b.ts.net", OS: "windows", Self: true}, nil
		}
		return remote.Machine{}, errors.New("not found")
	}
	if _, ok := resolveLoginMachine(ctx, client, "wks", false, ""); ok {
		t.Fatal("resolveLoginMachine(Self) = true, want false")
	}

	// Tailscale resolves wks on Mac Studio to online Windows peer -> remote browser forward.
	lookupMachineFn = func(_ context.Context, _ *remote.Client, host string) (remote.Machine, error) {
		if host == "wks" {
			return remote.Machine{Name: "wks0003289670-1", DNSName: "wks0003289670-1.tailbb611b.ts.net", OS: "windows", Online: true}, nil
		}
		return remote.Machine{}, errors.New("not found")
	}
	m, ok := resolveLoginMachine(ctx, client, "wks", false, "")
	if !ok || m.Name != "wks0003289670-1" || !m.IsWindows() {
		t.Fatalf("resolveLoginMachine(wks peer) = (%+v, %v), want online Windows peer", m, ok)
	}

	// Paste/no-browser flow ignores ambient REMOTE_HOST unless --remote is explicit.
	t.Setenv(loginRemoteVar, "wks")
	if _, ok := resolveLoginMachine(ctx, client, "", true, ""); ok {
		t.Fatal("resolveLoginMachine(otherFlow without explicit --remote) = true, want false")
	}
}

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func TestRemoteOpenSessionExtractsDynamicBoundPortAndClosesPrevious(t *testing.T) {
	ctx := context.Background()
	var active, maxConcurrent atomic.Int32
	var seenPorts []int
	openFwd := func(_ context.Context, _ remote.Machine, port int, _ string, _ io.Writer) (io.Closer, error) {
		seenPorts = append(seenPorts, port)
		cur := active.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		return closerFunc(func() error {
			active.Add(-1)
			return nil
		}), nil
	}
	var errBuf bytes.Buffer
	mode := dbxLoginMode{
		hasRemote: true,
		machine:   remote.Machine{Name: "wks0003289670-1", DNSName: "wks0003289670-1.tail.ts.net", OS: "windows"},
		openFwdFn: openFwd,
	}
	openFn, closeFn := mode.opener(ctx, verb.IO{Out: io.Discard, Err: &errBuf})
	if err := openFn("https://dev.example/oidc/v1/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A8023&state=1"); err != nil {
		t.Fatalf("openFn(dev): %v", err)
	}
	if err := openFn("https://prod.example/oidc/v1/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A8024&state=2"); err != nil {
		t.Fatalf("openFn(prod): %v", err)
	}
	closeFn()
	if maxConcurrent.Load() > 1 || active.Load() != 0 {
		t.Fatalf("concurrency=(max=%d, active=%d), want (1, 0)", maxConcurrent.Load(), active.Load())
	}
	if len(seenPorts) != 2 || seenPorts[0] != 8023 || seenPorts[1] != 8024 {
		t.Fatalf("seenPorts = %v, want [8023 8024]", seenPorts)
	}
	if strings.Contains(errBuf.String(), "falling back to manual URL") {
		t.Fatalf("unexpected fallback message: %s", errBuf.String())
	}
}
