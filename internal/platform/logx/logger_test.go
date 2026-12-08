package logx

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
)

func TestLevelFilteringAndParse(t *testing.T) {
	if lv, ok := ParseLevel("WARN"); !ok || lv != Warn {
		t.Fatalf("ParseLevel(WARN) = (%v, %v), want (Warn, true)", lv, ok)
	}
	if _, ok := ParseLevel("unknown"); ok {
		t.Fatal("ParseLevel(unknown) = true, want false")
	}

	var buf bytes.Buffer
	l := New(&buf, Warn)
	l.Debug("hidden debug")
	l.Info("hidden info")
	l.Warn("visible warn", "k", 1)
	l.Error("visible error", "k", 2)
	out := buf.String()
	if strings.Contains(out, "hidden") {
		t.Fatalf("output leaked filtered levels: %s", out)
	}
	if !strings.Contains(out, "visible warn") || !strings.Contains(out, "visible error") {
		t.Fatalf("output missing expected warn/error: %s", out)
	}

	prev := GetLevel()
	t.Cleanup(func() { SetLevel(prev) })
	SetLevel(Debug)
	if got := GetLevel(); got != Debug {
		t.Fatalf("GetLevel() = %v, want Debug", got)
	}
}

func TestDispatchAttrsAndNilSafety(t *testing.T) {
	var buf bytes.Buffer
	base := New(&buf, Debug)
	l := base.Component("workflow.router").DispatchAttrs(Dispatch{
		AgentType: "opencode", Agent: "claude", Model: "databricks-claude-haiku-5-5", Provider: "databricks",
		Profile: "dev", Runner: "serve", ID: "20261208T150000.000-opencode", Depth: 1,
	})
	l.Info("stage routed")
	got := buf.String()
	for _, want := range []string{
		"component=workflow.router",
		"agent_type=opencode",
		"model=databricks-claude-haiku-5-5",
		"provider=databricks",
		"profile=dev",
		"runner=serve",
		"dispatch=20261208T150000.000-opencode",
		"depth=1",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("log line missing %q: %s", want, got)
		}
	}

	buf.Reset()
	base.DispatchAttrs(Dispatch{Agent: "pi-fallback", Model: "m"}).Info("fallback")
	if !strings.Contains(buf.String(), "agent_type=pi-fallback") {
		t.Fatalf("expected fallback agent_type, got: %s", buf.String())
	}

	// Nil receiver must safely route to Default() without panicking.
	prevDefault := Default()
	SetDefault(Discard())
	t.Cleanup(func() { SetDefault(prevDefault) })
	var nilLog *Logger
	nilLog.Component("nil").Info("safe")
	nilLog.DebugContext(context.Background(), "safe-ctx")
}

func TestContextRoundTripConcurrent(t *testing.T) {
	var buf bytes.Buffer
	custom := New(&buf, Info)
	ctx := WithContext(context.Background(), custom)
	if got := FromContext(ctx); got != custom {
		t.Fatalf("FromContext = %p, want %p", got, custom)
	}
	if got := FromContext(context.Background()); got == nil {
		t.Fatal("FromContext(empty) returned nil")
	}

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			FromContext(ctx).Component("worker").Info("tick", "n", n)
		}(i)
	}
	wg.Wait()
}
