package proc

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestWorkerContextScopeIsolation(t *testing.T) {
	dir := t.TempDir()
	ctx := WithWorkerScope(t.Context(), "")
	otherScope := foreignWorkerScope(t, ctx, dir)
	var scopes []string
	for range WorkerLimit() {
		release, scope, err := acquireWorker(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
		scopes = append(scopes, scope)
	}
	for _, scope := range scopes {
		borrowed := WithWorkerScope(ctx, scope)
		release, got, err := acquireWorker(borrowed, dir)
		if err != nil || got != scope {
			t.Fatalf("borrowed scope: %q %v", got, err)
		}
		release()
	}
	if WorkerScope(ctx) != "" {
		t.Fatal("borrowed request mutated its parent context")
	}
	for _, scope := range []string{"", otherScope, scopes[0] + "invalid"} {
		wait, cancel := context.WithTimeout(WithWorkerScope(ctx, scope), 30*time.Millisecond)
		release, _, err := acquireWorker(wait, dir)
		cancel()
		if release != nil {
			release()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("invalid or foreign scope bypassed capacity: %v", err)
		}
	}
}

func foreignWorkerScope(t *testing.T, ctx context.Context, dir string) string {
	t.Helper()
	otherRelease, otherScope, err := acquireWorker(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer otherRelease()
	release, scope, err := acquireWorker(WithWorkerScope(ctx, otherScope), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if scope == otherScope {
		t.Fatal("foreign state directory borrowed another scope")
	}
	return otherScope
}
