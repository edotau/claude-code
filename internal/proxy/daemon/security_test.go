package daemon

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestWireOfCodexResponsesAndSplitTags(t *testing.T) {
	profile, dispatch, slot, rest := splitPathTags("/p/qa/s/slot-abcd/codex/v1/responses")
	if profile != "qa" || dispatch != "" || slot != "slot-abcd" || rest != "/codex/v1/responses" {
		t.Fatalf("splitPathTags = (%q, %q, %q, %q)", profile, dispatch, slot, rest)
	}
	wire, model, stream, ok := wireOf(rest)
	if !ok || wire != route.WireResponses || model != "" || stream {
		t.Fatalf("wireOf(%q) = (%q, %q, %v, %v)", rest, wire, model, stream, ok)
	}
}

func TestCrossOriginBrowserCSRFGuard(t *testing.T) {
	cases := []struct {
		name      string
		origin    string
		fetchSite string
		wantBlock bool
	}{
		{name: "cli no origin", wantBlock: false},
		{name: "loopback origin", origin: "http://127.0.0.1:18765", wantBlock: false},
		{name: "localhost origin", origin: "http://localhost:3000", wantBlock: false},
		{name: "external origin", origin: "https://evil.example", wantBlock: true},
		{name: "cross-site fetch", fetchSite: "cross-site", wantBlock: true},
		{name: "same-origin fetch", fetchSite: "same-origin", wantBlock: false},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:18765/v1/messages", nil)
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.fetchSite != "" {
			req.Header.Set("Sec-Fetch-Site", tc.fetchSite)
		}
		if got := isCrossOriginBrowserRequest(req); got != tc.wantBlock {
			t.Errorf("%s: isCrossOriginBrowserRequest = %v, want %v", tc.name, got, tc.wantBlock)
		}
	}
}
