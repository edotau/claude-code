package serving

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/platform/hosttest"
	"github.com/edotau/claude-code/internal/platform/vault"
	"github.com/edotau/claude-code/internal/platform/vault/vaulttest"
	"github.com/edotau/claude-code/internal/routing/providers"
	"github.com/edotau/claude-code/internal/routing/served"
)

type discoveryTransport func(*http.Request) (*http.Response, error)

func (f discoveryTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type discoveryFake struct {
	me, list  atomic.Int32
	identity  atomic.Value
	status    atomic.Int32
	listCode  atomic.Int32
	auth      atomic.Value
	retryOnce atomic.Bool
}

func discoveryEnv(t *testing.T) (*providers.Provider, *discoveryFake) {
	t.Helper()
	vaulttest.Use(t)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("DISCOVERY_TEST_TOKEN", "synthetic-discovery-token")
	f := &discoveryFake{}
	f.identity.Store(`{"id":"subject-one","active":true}`)
	f.status.Store(200)
	f.listCode.Store(200)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.auth.Store(r.Header.Get("Authorization"))
		if r.Method != http.MethodGet {
			t.Errorf("unexpected method %s", r.Method)
		}
		switch r.URL.Path {
		case "/api/2.0/preview/scim/v2/Me":
			f.me.Add(1)
			if r.URL.Query().Get("attributes") != "id,active" || len(r.URL.Query()) != 1 {
				t.Errorf("identity query = %q", r.URL.RawQuery)
			}
			status := f.status.Load()
			if f.retryOnce.CompareAndSwap(true, false) {
				f.status.Store(200)
			}
			w.WriteHeader(int(status))
			_, _ = w.Write([]byte(f.identity.Load().(string)))
		case "/api/2.0/serving-endpoints":
			f.list.Add(1)
			w.WriteHeader(int(f.listCode.Load()))
			_, _ = w.Write([]byte(`{"endpoints":[{"name":"databricks-encrypted-sentinel","task":"llm/v1/chat","state":{"ready":"READY"}}]}`))
		case "/api/2.1/unity-catalog/models": // the gateway-only lookup; nothing extra here
			_, _ = w.Write([]byte(`{"registered_models":[{"name":"databricks-encrypted-sentinel"}]}`))
		default:
			t.Errorf("unexpected HTTP path %s", r.URL.Path)
			http.Error(w, "unexpected path", 404)
		}
	}))
	old := http.DefaultClient.Transport
	http.DefaultClient.Transport = discoveryTransport(func(r *http.Request) (*http.Response, error) {
		if "https://"+r.URL.Host != srv.URL {
			return nil, errors.New("test blocked nonlocal request")
		}
		return srv.Client().Transport.RoundTrip(r)
	})
	t.Cleanup(func() { http.DefaultClient.Transport = old; srv.Close() })
	return &providers.Provider{Name: "discovery-test", Preset: providers.PresetDatabricks, Host: srv.URL,
		Auth: providers.Auth{Type: providers.AuthKey, Env: "DISCOVERY_TEST_TOKEN"}}, f
}

func discoverForTest(t *testing.T, p *providers.Provider, refresh bool) Snapshot {
	t.Helper()
	s, err := Discover(context.Background(), p, refresh)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestValidateIdentityRetriesTransientStatus(t *testing.T) {
	for _, tc := range []struct {
		status int32
		want   int32
	}{
		{500, 2},
		{403, 1},
	} {
		p, f := discoveryEnv(t)
		f.status.Store(tc.status)
		f.retryOnce.Store(true)
		id, err := ValidateIdentity(context.Background(), p)
		if f.me.Load() != tc.want || (tc.status == 500 && (err != nil || id != "subject-one")) ||
			(tc.status == 403 && (err == nil || err.Error() != "identity validation failed (HTTP 403); no cached discovery used")) {
			t.Fatalf("status %d: id=%q err=%v requests=%d, want %d", tc.status, id, err, f.me.Load(), tc.want)
		}
	}
}

func TestServingDiscoveryAuthenticatedHitAndRefresh(t *testing.T) {
	p, f := discoveryEnv(t)
	s := discoverAndSave(t, p, f)
	checkRotatedTokenHit(t, p, f, s)
	if fresh := discoverForTest(t, p, true); fresh.CacheHit || f.me.Load() != 3 || f.list.Load() != 2 {
		t.Fatalf("refresh: hit=%v Me=%d listing=%d", fresh.CacheHit, f.me.Load(), f.list.Load())
	}
	checkFailedRefreshKeepsCache(t, p, f, s)
}

// discoverAndSave runs the first discovery, checks it is a fresh unpersisted listing, then saves it.
func discoverAndSave(t *testing.T, p *providers.Provider, f *discoveryFake) Snapshot {
	t.Helper()
	s := discoverForTest(t, p, false)
	if s.CacheHit || s.Schema != 1 || s.DiscoveredAt.IsZero() || len(s.Models) != 1 || f.me.Load() != 1 || f.list.Load() != 1 {
		t.Fatalf("first discovery: %+v, Me=%d listing=%d", s, f.me.Load(), f.list.Load())
	}
	if _, found, err := vault.ReadCache(servingDiscoveryKey(s.Scope)); err != nil || found {
		t.Fatalf("discovery alone persisted cache: found=%v err=%v", found, err)
	}
	if err := Save(p, s); err != nil {
		t.Fatal(err)
	}
	return s
}

// checkRotatedTokenHit rotates the token and checks the next discovery re-authenticates yet serves the cache.
func checkRotatedTokenHit(t *testing.T, p *providers.Provider, f *discoveryFake, s Snapshot) {
	t.Helper()
	t.Setenv("DISCOVERY_TEST_TOKEN", "rotated-synthetic-token")
	hit := discoverForTest(t, p, false)
	if !hit.CacheHit || !reflect.DeepEqual(hit.Models, s.Models) || !hit.DiscoveredAt.Equal(s.DiscoveredAt) ||
		f.me.Load() != 2 || f.list.Load() != 1 || f.auth.Load() != "Bearer rotated-synthetic-token" {
		t.Fatalf("rotated-token hit: %+v, Me=%d listing=%d", hit, f.me.Load(), f.list.Load())
	}
}

// checkFailedRefreshKeepsCache fails the listing and checks a refresh errors without leaking or changing the cache.
func checkFailedRefreshKeepsCache(t *testing.T, p *providers.Provider, f *discoveryFake, s Snapshot) {
	t.Helper()
	before, _, err := vault.ReadCache(servingDiscoveryKey(s.Scope))
	if err != nil {
		t.Fatal(err)
	}
	f.listCode.Store(500)
	if _, err := Discover(context.Background(), p, true); err == nil || strings.Contains(err.Error(), "encrypted-sentinel") {
		t.Fatalf("failed refresh must fail without leaking body: %v", err)
	}
	after, _, err := vault.ReadCache(servingDiscoveryKey(s.Scope))
	if err != nil || before != after || f.me.Load() != 4 || f.list.Load() != 3 {
		t.Fatalf("failed refresh changed cache or skipped HTTP: err=%v Me=%d listing=%d", err, f.me.Load(), f.list.Load())
	}
}

func TestServingDiscoveryRejectsInvalidIdentityDespiteCache(t *testing.T) {
	p, f := discoveryEnv(t)
	s := discoverForTest(t, p, false)
	if err := Save(p, s); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		code int32
		body string
	}{
		{"revoked", 401, `synthetic-discovery-token upstream-private-body`},
		{"inactive", 200, `{"id":"subject-one","active":false}`},
		{"empty-id", 200, `{"id":"  ","active":true}`},
		{"malformed", 200, `upstream-private-body`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.status.Store(tc.code)
			f.identity.Store(tc.body)
			before := f.me.Load()
			_, err := Discover(context.Background(), p, false)
			if err == nil || f.me.Load() != before+1 || f.list.Load() != 1 {
				t.Fatalf("invalid identity accepted or listed: err=%v Me=%d listing=%d", err, f.me.Load(), f.list.Load())
			}
			for _, forbidden := range []string{"synthetic-discovery-token", "upstream-private-body"} {
				if strings.Contains(err.Error(), forbidden) {
					t.Error("identity error leaked private data")
				}
			}
		})
	}
	f.status.Store(200)
	f.identity.Store(`{"id":"subject-one"}`)
	if hit := discoverForTest(t, p, false); !hit.CacheHit || f.list.Load() != 1 {
		t.Fatal("omitted active should accept the authenticated subject's cache")
	}
}

func TestServingDiscoveryScopeIsolation(t *testing.T) {
	p, f := discoveryEnv(t)
	s := discoverForTest(t, p, false)
	if err := Save(p, s); err != nil {
		t.Fatal(err)
	}
	checkScopeEditsMiss(t, p, f, s)
	f.identity.Store(`{"id":"subject-two","active":true}`)
	if got := discoverForTest(t, p, false); got.CacheHit || got.Scope.SubjectID != "subject-two" || f.list.Load() != 4 {
		t.Fatal("different authenticated subject reused discovery")
	}
	f.identity.Store(`{"id":"subject-one","active":true}`)
	p.Host += "/"
	if got := discoverForTest(t, p, false); !got.CacheHit || f.list.Load() != 4 {
		t.Fatal("equivalent normalized host missed the cache")
	}
	checkScopeRejectedEarly(t, p, f, s)
}

// checkScopeEditsMiss checks a changed profile or CLI profile misses the cache and cannot save another's snapshot.
func checkScopeEditsMiss(t *testing.T, p *providers.Provider, f *discoveryFake, s Snapshot) {
	t.Helper()
	for _, tc := range []struct {
		name string
		edit func(*providers.Provider)
	}{
		{"profile", func(p *providers.Provider) { p.Name = "other-profile" }},
		{"cli-profile", func(p *providers.Provider) { p.CLIProfile = "other-cli-profile" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := *p
			tc.edit(&other)
			before := f.list.Load()
			if got := discoverForTest(t, &other, false); got.CacheHit || f.list.Load() != before+1 {
				t.Fatal("changed scope reused another cache")
			}
			if err := Save(&other, s); err == nil {
				t.Fatal("accepted snapshot belonging to another scope")
			}
		})
	}
}

// checkScopeRejectedEarly checks another host and a non-Databricks preset are refused before any HTTP.
func checkScopeRejectedEarly(t *testing.T, p *providers.Provider, f *discoveryFake, s Snapshot) {
	t.Helper()
	// Scope construction must distinguish hosts without making a request to another workspace.
	other := *p
	other.Host = "https://other-workspace.invalid"
	if err := Save(&other, s); err == nil {
		t.Fatal("accepted snapshot belonging to another host")
	}
	before := f.me.Load()
	other = *p
	other.Preset = ""
	if _, err := Discover(context.Background(), &other, false); err == nil || f.me.Load() != before {
		t.Fatal("non-Databricks profile must be rejected before HTTP/cache access")
	}
}

func TestServingDiscoveryStoresPlainAndSanitizesSnapshot(t *testing.T) {
	p, _ := discoveryEnv(t)
	s := discoverForTest(t, p, false)
	s.CheckedAt = time.Now().UTC()
	s.Checks = []CheckResult{
		{ID: "encrypted-sentinel", Status: "fail", HTTP: 403, LatencyMS: 7, Tools: "private-tool-text", Error: "raw-upstream-body synthetic-discovery-token"},
		{ID: "accepted", Status: "ok", HTTP: 200, Tools: "yes"},
		{ID: "drop", Status: "raw-status-body"},
	}
	if err := Save(p, s); err != nil {
		t.Fatal(err)
	}
	name := servingDiscoveryKey(s.Scope)
	checkPlainRecord(t, name)
	want := []CheckResult{{ID: "encrypted-sentinel", Status: "fail", HTTP: 403, LatencyMS: 7}, {ID: "accepted", Status: "ok", HTTP: 200, Tools: "yes"}}
	checkSavedSnapshot(t, name, s, want)
	checkVaultBytesSanitized(t)
	if hit := discoverForTest(t, p, false); !hit.CacheHit || !reflect.DeepEqual(hit.Checks, want) {
		t.Fatal("historical checks did not survive authenticated cache read")
	}
}

// checkPlainRecord checks the snapshot is an unsealed Cache row: no ciphertext, no key id, no prefix.
func checkPlainRecord(t *testing.T, name string) {
	t.Helper()
	if err := vault.View(func(tx *vault.Tx) error {
		r, found, err := tx.RecordIn(vault.Cache, name)
		if err != nil {
			return err
		}
		if !found || len(r.Sealed) != 0 || r.Kid != "" || r.Prefix != "" || r.Value == "" {
			t.Error("snapshot is not a plaintext cache record with empty prefix")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// checkSavedSnapshot reads the saved snapshot back: models and measurements kept, diagnostics dropped.
func checkSavedSnapshot(t *testing.T, name string, s Snapshot, want []CheckResult) {
	t.Helper()
	raw, found, err := vault.ReadCache(name)
	if err != nil || !found {
		t.Fatalf("ReadSecret: found=%v err=%v", found, err)
	}
	var saved Snapshot
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(saved.Checks, want) || !reflect.DeepEqual(saved.Models, s.Models) || !saved.CheckedAt.Equal(s.CheckedAt) {
		t.Fatalf("saved snapshot lost models/measurements or retained unsafe fields: %+v", saved)
	}
	for _, forbidden := range []string{"raw-upstream-body", "synthetic-discovery-token", "private-tool-text", "raw-status-body"} {
		if strings.Contains(raw, forbidden) {
			t.Error("saved snapshot retains private diagnostics")
		}
	}
}

// checkVaultBytesSanitized checks the vault file holds neither the credential nor the dropped private diagnostics.
func checkVaultBytesSanitized(t *testing.T) {
	t.Helper()
	disk, err := os.ReadFile(vault.Path())
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"synthetic-discovery-token", "raw-upstream-body", "private-tool-text", "raw-status-body"} {
		if strings.Contains(string(disk), forbidden) {
			t.Error("vault bytes contain the credential or private diagnostics")
		}
	}
}

func TestServingDiscoveryResolvedRoutesSeparateHistoricalChecks(t *testing.T) {
	p, f := discoveryEnv(t)
	p.Routes = map[string]string{
		providers.ProtocolAnthropic: p.Host + "/serving-endpoints/anthropic",
		providers.ProtocolOpenAI:    p.Host + "/serving-endpoints/chat",
		providers.ProtocolResponses: p.Host + "/serving-endpoints/responses",
	}
	s := discoverForTest(t, p, false)
	s.CheckedAt = time.Now().UTC()
	s.Checks = []CheckResult{{ID: "encrypted-sentinel", Status: "fail", HTTP: 400}}
	if err := Save(p, s); err != nil {
		t.Fatal(err)
	}
	for _, dialect := range []string{providers.ProtocolAnthropic, providers.ProtocolOpenAI, providers.ProtocolResponses} {
		t.Run(dialect, func(t *testing.T) {
			other := *p
			other.Routes = maps.Clone(p.Routes)
			other.Routes[dialect] += "/changed"
			before := f.list.Load()
			got := discoverForTest(t, &other, false)
			if got.CacheHit || len(got.Checks) != 0 || !got.CheckedAt.IsZero() || f.list.Load() != before+1 {
				t.Fatalf("changed %s reused historical route results: %+v", dialect, got)
			}
		})
	}
	if got := discoverForTest(t, p, false); !got.CacheHit || !reflect.DeepEqual(got.Checks, s.Checks) {
		t.Fatal("original route snapshot was not preserved")
	}
}

func TestServingDiscoveryRefreshCannotBypassUnreadableVault(t *testing.T) {
	for _, name := range []string{"corrupt-ciphertext", "locked-keyring"} {
		t.Run(name, func(t *testing.T) {
			p, f := discoveryEnv(t)
			ring := vaulttest.Keyring(t)
			s := discoverForTest(t, p, false)
			if err := Save(p, s); err != nil {
				t.Fatal(err)
			}
			key := servingDiscoveryKey(s.Scope)
			sealLegacy(t, key)
			makeUnreadable(t, name, key, ring)
			if _, _, err := vault.ReadCache(key); err == nil {
				t.Fatal("negative control: cache should be unreadable")
			}
			before, err := os.ReadFile(vault.Path())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := Discover(context.Background(), p, true); err == nil || f.me.Load() != 2 || f.list.Load() != 1 {
				t.Fatalf("refresh bypassed unreadable vault: err=%v Me=%d listing=%d", err, f.me.Load(), f.list.Load())
			}
			after, err := os.ReadFile(vault.Path())
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("failed refresh changed unreadable vault: %v", err)
			}
		})
	}
}

// sealLegacy rewrites key's plaintext Cache row as a pre-unsealing sealed row, the only kind a key can lock.
func sealLegacy(t *testing.T, key string) {
	t.Helper()
	raw, found, err := vault.ReadCache(key)
	if err != nil || !found {
		t.Fatalf("fixture lacks discovery: %v", err)
	}
	if err := vault.UpdateSealed(func(tx *vault.Tx, k *vault.Key) error {
		return tx.PutRecordIn(vault.Cache, key, vault.Record{Sealed: k.Seal(key, raw), Kid: k.Kid, Len: len(raw)})
	}); err != nil {
		t.Fatal(err)
	}
}

// makeUnreadable breaks the legacy sealed read of key: corrupt ciphertext, else a locked keyring.
func makeUnreadable(t *testing.T, name, key string, ring *vaulttest.FakeKeyring) {
	t.Helper()
	if name == "corrupt-ciphertext" {
		corruptSealed(t, key)
		return
	}
	t.Setenv("HARNESS_VAULT_KEY", "")
	ring.Down = true
}

func corruptSealed(t *testing.T, key string) {
	t.Helper()
	if err := vault.Update(func(tx *vault.Tx) error {
		r, found, err := tx.RecordIn(vault.Cache, key)
		if err != nil {
			return err
		}
		if !found || len(r.Sealed) == 0 {
			return errors.New("fixture lacks sealed discovery")
		}
		r.Sealed[len(r.Sealed)-1] ^= 0xff
		return tx.PutRecordIn(vault.Cache, key, r)
	}); err != nil {
		t.Fatal(err)
	}
}

// Save remembers the validated subject locally; a changed auth identity misses, so no profile reuses another's.
func TestRecallSubjectFollowsSaveAndAuthIdentity(t *testing.T) {
	p, f := discoveryEnv(t)
	if _, found, err := RecallSubjectCtx(context.Background(), p); err != nil || found {
		t.Fatalf("before save: found=%v err=%v", found, err)
	}
	if err := Save(p, discoverForTest(t, p, false)); err != nil {
		t.Fatal(err)
	}
	me := f.me.Load()
	if subject, found, err := RecallSubjectCtx(context.Background(), p); err != nil || !found || subject != "subject-one" || f.me.Load() != me {
		t.Fatalf("after save: %q found=%v err=%v Me %d→%d", subject, found, err, me, f.me.Load())
	}
	other := *p
	other.Auth.ClientID = "another-client"
	if _, found, err := RecallSubjectCtx(context.Background(), &other); err != nil || found {
		t.Fatalf("changed client id: found=%v err=%v, want a miss", found, err)
	}
}

// One profile used as the user and headlessly as its SP keeps a remembered subject per identity.
func TestRecallSubjectIsScopedByIdentity(t *testing.T) {
	p, f := discoveryEnv(t)
	p.Identity = providers.IdentityAuto
	userCtx := providers.WithIdentity(context.Background(), providers.IdentityUser)
	headless := providers.WithIdentity(context.Background(), providers.IdentityHeadless)
	for ctx, subject := range map[context.Context]string{userCtx: "subject-user", headless: "subject-sp"} {
		f.identity.Store(`{"id":"` + subject + `","active":true}`)
		s, err := Discover(ctx, p, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := Save(p, s); err != nil {
			t.Fatal(err)
		}
	}
	for ctx, want := range map[context.Context]string{userCtx: "subject-user", headless: "subject-sp"} {
		if got, found, err := RecallSubjectCtx(ctx, p); err != nil || !found || got != want {
			t.Errorf("%s: subject %q found=%v err=%v, want %q", providers.IdentityFrom(ctx), got, found, err, want)
		}
		if snap, ok := RecallCtx(ctx, p); !ok || snap.Scope.SubjectID != want {
			t.Errorf("%s: recalled snapshot for %q ok=%v, want %q", providers.IdentityFrom(ctx), snap.Scope.SubjectID, ok, want)
		}
	}
}

// A fresh sidecar for the same credential identity serves the cache with no /Me call; refresh always validates.
func TestServingDiscoverySidecarSkipsIdentityCall(t *testing.T) {
	p, f := discoveryEnv(t)
	t.Setenv("DISCOVERY_TEST_TOKEN", hosttest.UnsignedJWT(`{"sub":"user-a"}`))
	if err := Save(p, discoverForTest(t, p, false)); err != nil {
		t.Fatal(err)
	}
	if hit := discoverForTest(t, p, false); !hit.CacheHit || f.me.Load() != 1 || f.list.Load() != 1 {
		t.Fatalf("same identity: hit=%v Me=%d listing=%d", hit.CacheHit, f.me.Load(), f.list.Load())
	}
	if discoverForTest(t, p, true); f.me.Load() != 2 {
		t.Fatalf("refresh skipped identity validation: Me=%d", f.me.Load())
	}
}

// A cache written for one identity is never served to another, even with a fresh sidecar on the same profile.
func TestServingDiscoverySidecarIsIdentityScoped(t *testing.T) {
	p, f := discoveryEnv(t)
	t.Setenv("DISCOVERY_TEST_TOKEN", hosttest.UnsignedJWT(`{"sub":"user-a"}`))
	a := discoverForTest(t, p, false)
	if err := Save(p, a); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DISCOVERY_TEST_TOKEN", hosttest.UnsignedJWT(`{"sub":"user-b"}`))
	f.identity.Store(`{"id":"subject-two","active":true}`)
	b := discoverForTest(t, p, false)
	if b.CacheHit || b.Scope.SubjectID != "subject-two" || f.me.Load() != 2 || f.list.Load() != 2 {
		t.Fatalf("other identity: hit=%v subject=%q Me=%d listing=%d", b.CacheHit, b.Scope.SubjectID, f.me.Load(), f.list.Load())
	}
}

// An expired sidecar revalidates.
func TestServingDiscoverySidecarExpires(t *testing.T) {
	p, f := discoveryEnv(t)
	t.Setenv("DISCOVERY_TEST_TOKEN", hosttest.UnsignedJWT(`{"sub":"user-a"}`))
	if err := Save(p, discoverForTest(t, p, false)); err != nil {
		t.Fatal(err)
	}
	name, err := validatedKey(p, identityTag(context.Background(), p))
	if err != nil {
		t.Fatal(err)
	}
	rememberValidated(p, name, validated{Subject: "subject-one", TokenSub: "user-a", At: time.Now().Add(-identityTTL - time.Minute)})
	if hit := discoverForTest(t, p, false); !hit.CacheHit || f.me.Load() != 2 {
		t.Fatalf("expired sidecar: hit=%v Me=%d", hit.CacheHit, f.me.Load())
	}
}

// Read never needs the master key: an empty or keyed-but-locked vault misses, a saved plaintext snapshot hits.
func TestServingDiscoveryReadEmptyVaultIsMiss(t *testing.T) {
	_, ring := vaulttest.UseKeyring(t)
	scope := Scope{Profile: "discovery-test", SubjectID: "subject-one"}
	if _, found, err := Read(scope, false); err != nil || found {
		t.Fatalf("empty vault: found=%v err=%v, want a miss", found, err)
	}
	if _, err := vault.EnsureKey(); err != nil {
		t.Fatal(err)
	}
	ring.Down = true
	if _, found, err := Read(scope, false); err != nil || found {
		t.Fatalf("keyed vault with a locked keyring: found=%v err=%v, want a miss", found, err)
	}
	s := Snapshot{Schema: 1, Scope: scope, DiscoveredAt: time.Now().UTC(), Models: []providers.ModelInfo{{ID: "m-a"}}}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if err := vault.Update(func(tx *vault.Tx) error {
		return tx.PutCache(servingDiscoveryKey(scope), string(data), "databricks/test", s.DiscoveredAt)
	}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := Read(scope, false); err != nil || !found {
		t.Fatalf("plaintext snapshot under a locked keyring: found=%v err=%v, want a hit", found, err)
	}
}

// WarmServed is newer-wins: an older or empty listing leaves the file alone, a newer one replaces it.
func TestWarmServedNewerWins(t *testing.T) {
	vaulttest.Use(t)
	base := time.Now().UTC().Truncate(time.Second)
	if err := WarmServed("dev", []providers.ModelInfo{{ID: "m-a", Ready: "READY"}}, base); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		infos []providers.ModelInfo
		at    time.Time
		// the one model id on disk afterwards
		want string
	}{
		{"older than the file", []providers.ModelInfo{{ID: "m-old"}}, base.Add(-time.Minute), "m-a"},
		{"empty infos", nil, base.Add(time.Minute), "m-a"},
		{"newer", []providers.ModelInfo{{ID: "m-new", Task: "llm/v1/chat", Ready: "READY"}}, base.Add(time.Minute), "m-new"},
	} {
		if err := WarmServed("dev", c.infos, c.at); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got, ok := served.Load("dev")
		if !ok || len(got.Models) != 1 || got.Models[0].ID != c.want {
			t.Errorf("%s: on disk %+v (ok=%v), want only %s", c.name, got.Models, ok, c.want)
		}
	}
}

// Given a warmed listing, Then api_types and limits survive the cache and a model without them reads as unknown.
func TestWarmServedKeepsFoundationFacts(t *testing.T) {
	vaulttest.Use(t)
	infos := []providers.ModelInfo{{ID: "databricks-gpt-5-4", Task: "llm/v1/chat", Ready: "READY", ModelClass: "gpt",
		APITypes: []string{"openai/v1/responses"}, ContextToken: 400000, OutputToken: 128000}, {ID: "databricks-plain"}}
	if err := WarmServed("facts", infos, time.Now()); err != nil {
		t.Fatal(err)
	}
	s, ok := served.Load("facts")
	p := &providers.Provider{Name: "facts", Preset: providers.PresetDatabricks, ModelPrefix: "databricks-"}
	m, found := s.Find(p, "gpt-5-4")
	if !ok || !found || m.APITypes[0] != "openai/v1/responses" || m.Context != 400000 || m.Output != 128000 {
		t.Fatalf("Find = %+v, %v, %v", m, found, ok)
	}
	if plain, _ := s.Find(p, "plain"); plain.APITypes != nil || plain.Context != 0 {
		t.Errorf("plain = %+v, want unknown facts", plain)
	}
}
