package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/registry"
)

type stubCreds func(context.Context, registry.ProviderSpec, registry.ProfileSpec) (auth.Token, error)

func (f stubCreds) Acquire(ctx context.Context, p registry.ProviderSpec, pr registry.ProfileSpec) (auth.Token, error) {
	return f(ctx, p, pr)
}

type stubProfiles map[route.LoginID]struct {
	prov registry.ProviderSpec
	prof registry.ProfileSpec
}

func (m stubProfiles) Profile(p route.ProviderID, pr route.ProfileID) (registry.ProviderSpec, registry.ProfileSpec, bool) {
	row, ok := m[p.Login(pr)]
	return row.prov, row.prof, ok
}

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

func TestCallerDoBuffered(t *testing.T) {
	if _, err := NewCaller(Options{}); err == nil {
		t.Fatal("NewCaller without creds/profiles should fail")
	}
	var gotPath, gotBeta, gotAuth, gotDrop string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotBeta = r.URL.Path, r.Header.Get("anthropic-beta")
		gotAuth, gotDrop = r.Header.Get("Authorization"), r.Header.Get("X-Secret-Client")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	login := route.ProviderDatabricks.Login("p1")
	profiles := stubProfiles{login: {
		prov: registry.ProviderSpec{ID: route.ProviderDatabricks, BaseURL: srv.URL},
		prof: registry.ProfileSpec{ID: "p1", Provider: route.ProviderDatabricks},
	}}
	caller, err := NewCaller(Options{
		HTTP: srv.Client(), Profiles: profiles,
		Creds: stubCreds(func(context.Context, registry.ProviderSpec, registry.ProfileSpec) (auth.Token, error) {
			return auth.Token{Value: "opaque-fixture-token-98765", Kind: auth.KindBearer}, nil
		}),
	})
	if err != nil {
		t.Fatalf("NewCaller: %v", err)
	}
	req := Request{
		Target: route.Resolved{Provider: route.ProviderDatabricks, Profile: "p1", Login: login, Model: "m1", Wire: route.WireAnthropic},
		Body:   []byte(`{}`),
		Header: http.Header{"Anthropic-Beta": {"keep-beta, advisor-tool-2026-03-01"}, "X-Secret-Client": {"nope"}},
	}
	data, _, err := caller.DoBuffered(context.Background(), req, 64)
	if err != nil || string(data) != `{"ok":true}` || gotPath != "/v1/messages" || gotBeta != "keep-beta" || gotAuth != "Bearer opaque-fixture-token-98765" || gotDrop != "" {
		t.Fatalf("DoBuffered ok: err=%v data=%q path=%q beta=%q auth=%q drop=%q", err, data, gotPath, gotBeta, gotAuth, gotDrop)
	}
	if _, _, err := caller.DoBuffered(context.Background(), req, 4); AsCallError(err).Reason != "too_large" {
		t.Fatalf("DoBuffered limit: want too_large, got %v", err)
	}
}

func TestCallerErrorsAndRemint(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer srv.Close()

	login := route.ProviderOpenAI.Login("p1")
	profiles := stubProfiles{login: {
		prov: registry.ProviderSpec{ID: route.ProviderOpenAI, BaseURL: srv.URL},
		prof: registry.ProfileSpec{ID: "p1", Provider: route.ProviderOpenAI},
	}}
	var credErr, forgetErr error
	caller, err := NewCaller(Options{
		HTTP: srv.Client(), Profiles: profiles,
		Creds: stubCreds(func(context.Context, registry.ProviderSpec, registry.ProfileSpec) (auth.Token, error) {
			return auth.Token{Value: "opaque-fixture-token-98765", Kind: auth.KindBearer}, credErr
		}),
		Forget: func(context.Context, route.LoginID) error { return forgetErr },
	})
	if err != nil {
		t.Fatalf("NewCaller: %v", err)
	}
	req := Request{Target: route.Resolved{Provider: route.ProviderOpenAI, Profile: "p1", Login: login, Model: "m1", Wire: route.WireOpenAI}}
	if _, err := caller.Do(context.Background(), req); AsCallError(err).Kind != ErrUpstream || AsCallError(err).Login != login {
		t.Fatalf("502 classification: got %v", err)
	}
	credErr = errors.New("vault locked")
	if _, err := caller.Do(context.Background(), req); AsCallError(err).Reason != "no_credential" {
		t.Fatalf("cred error: got %v", err)
	}
	missing := Request{Target: route.Resolved{Provider: route.ProviderOpenAI, Profile: "none", Login: route.ProviderOpenAI.Login("none")}}
	if _, err := caller.Do(context.Background(), missing); AsCallError(err).Reason != "no_profile" {
		t.Fatalf("missing profile: got %v", err)
	}
	if !caller.Remint(context.Background(), login) {
		t.Fatal("Remint should succeed when Forget returns nil")
	}
	forgetErr = errors.New("fail")
	if caller.Remint(context.Background(), login) {
		t.Fatal("Remint should return false on Forget error")
	}
}
