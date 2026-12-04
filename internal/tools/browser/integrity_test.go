package browser

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestCDPPortFromEnv(t *testing.T) {
	t.Setenv("CDP_PORT", "")
	t.Setenv("CHROME_REMOTE_DEBUGGING_PORT", "")
	if got := CDPPortFromEnv(); got != DefaultCDPPort {
		t.Fatalf("CDPPortFromEnv() = %d, want %d", got, DefaultCDPPort)
	}

	// Invalid primary port falls back to CHROME_REMOTE_DEBUGGING_PORT.
	t.Setenv("CDP_PORT", "70000")
	t.Setenv("CHROME_REMOTE_DEBUGGING_PORT", "9333")
	if got := CDPPortFromEnv(); got != 9333 {
		t.Fatalf("fallback CDPPortFromEnv() = %d, want 9333", got)
	}

	t.Setenv("CDP_PORT", " 9444 ")
	if got := CDPPortFromEnv(); got != 9444 {
		t.Fatalf("explicit CDPPortFromEnv() = %d, want 9444", got)
	}
}

func TestProbeCDP(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/json/version" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(`{"Browser":"Chrome/130","Protocol-Version":"1.3","webSocketDebuggerUrl":"ws://127.0.0.1/dev"}`))
	}))
	defer srv.Close()

	port := srv.Listener.Addr().(*net.TCPAddr).Port
	ver, ok := ProbeCDP(context.Background(), port)
	if !ok {
		t.Fatalf("ProbeCDP(%d) ok = false, want true", port)
	}
	if ver.Browser != "Chrome/130" || ver.ProtocolVersion != "1.3" || ver.WebSocketDebuggerURL == "" {
		t.Fatalf("unexpected CDPVersion: %+v", ver)
	}
	if !CDPAvailable(context.Background(), port) {
		t.Fatalf("CDPAvailable(%d) = false, want true", port)
	}

	status.Store(http.StatusServiceUnavailable)
	if _, ok := ProbeCDP(context.Background(), port); ok {
		t.Fatalf("ProbeCDP(%d) ok = true on 503, want false", port)
	}
}

func TestOpenURLRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name        string
		rawURL      string
		browserPath string
	}{
		{"empty url", "", ""},
		{"whitespace url", "   ", ""},
		{"flag url", "-https://example.com", ""},
		{"control char", "https://example.com/a\nb", ""},
		{"inline space", "https://example.com/a b", ""},
		{"non-http scheme", "file:///etc/hosts", ""},
		{"missing host", "https://", ""},
		{"flag browser path", "https://example.com", "-a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := OpenURL(context.Background(), tc.rawURL, tc.browserPath); err == nil {
				t.Fatalf("OpenURL(%q, %q) = nil, want error", tc.rawURL, tc.browserPath)
			}
		})
	}
}
