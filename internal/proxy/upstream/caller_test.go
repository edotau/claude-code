package upstream

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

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
		prov: registry.ProviderSpec{
			ID:      route.ProviderDatabricks,
			BaseURL: srv.URL,
			Endpoint: route.EndpointSpec{
				BaseURL:     srv.URL,
				HeadersDrop: []string{"anthropic-beta:advisor-tool-2026-03-01", "anthropic-beta:context-1m-*"},
			},
		},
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
		Header: http.Header{"Anthropic-Beta": {"keep-beta, context-1m-2025-08-07, advisor-tool-2026-03-01"}, "X-Secret-Client": {"nope"}},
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

func TestCallerRefusesGatewayHopWithoutGatewayEndpoint(t *testing.T) {
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	login := route.ProviderDatabricks.Login("qa")
	profiles := stubProfiles{login: {
		prov: registry.ProviderSpec{ID: route.ProviderDatabricks, BaseURL: srv.URL},
		prof: registry.ProfileSpec{ID: "qa", Provider: route.ProviderDatabricks},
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
	cases := []struct {
		name string
		spec *route.EndpointSpec
	}{
		{name: "nil endpoint spec", spec: nil},
		{name: "empty base url", spec: &route.EndpointSpec{WirePaths: map[route.Wire]string{route.WireAnthropic: "/anthropic"}}},
		{name: "missing wire path", spec: &route.EndpointSpec{BaseURL: srv.URL, WirePaths: map[route.Wire]string{route.WireOpenAI: "/openai"}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := Request{Target: route.Resolved{
				Provider: route.ProviderDatabricks, Profile: "qa", Login: login,
				Model: "claude-fable-5-2-pre-efs-zdr", Wire: route.WireAnthropic,
				Surface: route.SurfaceGateway, EndpointSpec: tc.spec,
			}}
			_, err := caller.Do(context.Background(), req)
			ce := AsCallError(err)
			if ce == nil || ce.Kind != ErrUsage || ce.Reason != "endpoint" {
				t.Fatalf("Do(%s) = %v, want ErrUsage/endpoint", tc.name, err)
			}
		})
	}
	if called {
		t.Fatal("gateway hop without endpoint reached the HTTP server")
	}
}
