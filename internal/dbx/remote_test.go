package dbx

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"

	provdbx "github.com/edotau/claude-code/internal/provider/databricks"
	"github.com/edotau/claude-code/internal/tools/remote"
	"github.com/edotau/claude-code/internal/verb"
)

type closerFunc func() error

func (f closerFunc) Close() error { return f() }

func setLoginSeams(t *testing.T, seams remote.LoginMode) {
	t.Helper()
	orig := loginSeams
	t.Cleanup(func() { loginSeams = orig })
	loginSeams = seams
}

func noEgress(context.Context, remote.Machine) (*remote.Tunnel, error) {
	return nil, errors.New("no egress in test")
}

func TestLoginOpenerUsesTailscaleSelfAndNickname(t *testing.T) {
	ctx := context.Background()
	var forwards atomic.Int32
	openFwd := func(context.Context, remote.Machine, int, string, io.Writer) (io.Closer, error) {
		forwards.Add(1)
		return closerFunc(func() error { return nil }), nil
	}
	lookup := func(self bool) func(context.Context, *remote.Client, string) (remote.Machine, error) {
		return func(_ context.Context, _ *remote.Client, host string) (remote.Machine, error) {
			if host == "wks" {
				return remote.Machine{Name: "wks0003289670-1", DNSName: "wks0003289670-1.tailbb611b.ts.net", OS: "windows", Online: true, Self: self}, nil
			}
			return remote.Machine{}, errors.New("not found")
		}
	}
	run := func(flag string, paste bool) {
		var errBuf bytes.Buffer
		opts := &provdbx.LoginOpts{}
		cleanup := configureDbxLoginOpener(ctx, opts, paste, flag, "", "", verb.IO{Out: io.Discard, Err: &errBuf})
		defer cleanup()
		if err := opts.OpenURL("https://dev.example/oidc/v1/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A8023"); err != nil {
			t.Fatalf("OpenURL: %v", err)
		}
	}

	setLoginSeams(t, remote.LoginMode{Lookup: lookup(true), OpenForward: openFwd, Egress: noEgress})
	run("wks", true)
	if forwards.Load() != 0 {
		t.Fatalf("forwards after Self = %d, want 0", forwards.Load())
	}

	setLoginSeams(t, remote.LoginMode{Lookup: lookup(false), OpenForward: openFwd, Egress: noEgress})
	run("wks", true)
	if forwards.Load() != 1 {
		t.Fatalf("forwards after peer = %d, want 1", forwards.Load())
	}

	t.Setenv(loginRemoteVar, "wks")
	run("", true)
	if forwards.Load() != 1 {
		t.Fatalf("paste flow without --remote forwarded; forwards = %d, want 1", forwards.Load())
	}
}

func TestLoginOpenerExtractsDynamicBoundPortAndClosesPrevious(t *testing.T) {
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
	lookup := func(context.Context, *remote.Client, string) (remote.Machine, error) {
		return remote.Machine{Name: "wks0003289670-1", DNSName: "wks0003289670-1.tail.ts.net", OS: "windows", Online: true}, nil
	}
	setLoginSeams(t, remote.LoginMode{Lookup: lookup, OpenForward: openFwd, Egress: noEgress})
	var errBuf bytes.Buffer
	opts := &provdbx.LoginOpts{}
	closeFn := configureDbxLoginOpener(ctx, opts, false, "wks", "", "", verb.IO{Out: io.Discard, Err: &errBuf})
	if err := opts.OpenURL("https://dev.example/oidc/v1/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A8023&state=1"); err != nil {
		t.Fatalf("openFn(dev): %v", err)
	}
	if err := opts.OpenURL("https://prod.example/oidc/v1/authorize?redirect_uri=http%3A%2F%2Flocalhost%3A8024&state=2"); err != nil {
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
