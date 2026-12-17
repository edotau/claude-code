package upstream

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
)

func TestWirePathAndClassify(t *testing.T) {
	if WirePath(route.WireAnthropic, "m", false) != "/v1/messages" || WirePath(route.WireResponses, "m", false) != "/responses" ||
		WirePath(route.WireOpenAI, "m", false) != "/chat/completions" || WirePath(route.WireInvocations, "a b", false) != "/a%20b/invocations" ||
		!strings.HasSuffix(WirePath(route.WireGemini, "g1", true), ":streamGenerateContent?alt=sse") ||
		!strings.HasSuffix(WirePath(route.WireGemini, "g1", false), ":generateContent") {
		t.Fatal("WirePath returned unexpected path")
	}
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	hdr := http.Header{"Retry-After": {"12"}}
	if ce := Classify(http.StatusTooManyRequests, []byte("exceeded Tokens Per Minute"), hdr, now); ce.Kind != ErrRateLimit || ce.Reason != ReasonTPM || ce.RetryAfter != 12*time.Second || !ce.MovesOn() || !ce.Holds() {
		t.Fatalf("TPM 429: %+v", ce)
	}
	if ce := Classify(http.StatusForbidden, []byte("use AI Gateway"), nil, now); ce.Kind != ErrFatal || ce.Reason != ReasonGatewayOnly || ce.MovesOn() || ce.Holds() {
		t.Fatalf("gateway 403: %+v", ce)
	}
	if ce := Classify(http.StatusBadRequest, []byte("endpoint is deprecated"), nil, now); ce.Kind != ErrUnserved || ce.Reason != ReasonDeprecated || ce.MovesOn() {
		t.Fatalf("deprecated 400: %+v", ce)
	}
	noRetry := http.Header{"X-Should-Retry": {"false"}}
	if ce := Classify(http.StatusTooManyRequests, nil, noRetry, now); ce.Reason != ReasonShouldNotRetry || ce.MovesOn() {
		t.Fatalf("x-should-retry=false: %+v", ce)
	}
	if ce := ClassifyTransport(context.Canceled); ce.Kind != ErrCanceled || ce.Reason != "" || ce.MovesOn() {
		t.Fatalf("canceled transport: %+v", ce)
	}
	if AsCallError(nil) != nil || AsCallError(errors.New("dial failed")).Reason != ReasonTransport {
		t.Fatal("AsCallError did not classify generic transport error")
	}
}

func TestGatewaySpendLimitIsQuotaRatherThanAuth(t *testing.T) {
	body := []byte(`{"error_code":"PERMISSION_DENIED","message":"Budget \"monthly\" has reached its limit of $100."}`)
	got := Classify(http.StatusForbidden, body, nil, time.Now())
	if got.Kind != ErrQuota || got.Reason != ReasonBudgetExceeded || !got.Holds() {
		t.Fatalf("spend limit classification = %+v", got)
	}
}
