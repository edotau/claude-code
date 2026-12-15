//go:build regression

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/edotau/claude-code/internal/assets"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/driver/pi"
	"github.com/edotau/claude-code/internal/observe/price"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/auth"
	"github.com/edotau/claude-code/internal/provider/routing/models"
	"github.com/edotau/claude-code/internal/proxy/daemon"
	"github.com/edotau/claude-code/internal/store/vault"
)

const piRegressionSecretName = "PI31_SEAL_KEY"

// newPiRegressionVault initializes a CLAUDE_CODE_VAULT_KEY vault at paths.VaultPath() under a t.TempDir() config dir.
func newPiRegressionVault(t *testing.T) string {
	t.Helper()
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv(vault.EnvKeyVar, strings.Repeat("ab", 32))
	t.Setenv("CLAUDE_CODE_VAULT_KEY_FILE", "")
	vaultPath := paths.VaultPath()
	store, _, _, err := vault.Init(context.Background(), vault.Options{Path: vaultPath})
	if err != nil {
		t.Fatalf("vault.Init: %v", err)
	}
	overlay := `{"schema":1,"providers":{"google":{"id":"google","wire":"gemini",
		"endpoint":{"base_url":"https://generativelanguage.googleapis.com/v1beta"},
		"profiles":{"work":{"id":"work","provider":"google","secret_name":"` + piRegressionSecretName + `"}}}}}`
	if err := store.SetOverlay("providers", []byte(overlay)); err != nil {
		t.Fatalf("SetOverlay(providers): %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	clearOverlayCache()
	return vaultPath
}

func withPiRegressionStore(t *testing.T, vaultPath string, fn func(*vault.Store)) {
	t.Helper()
	store, err := OpenVaultStore(context.Background(), vaultPath)
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	defer func() { _ = store.Close() }()
	fn(store)
}

func TestPiModelFactsStrictMetaAndPriceRegression(t *testing.T) {
	newPiRegressionVault(t)
	cat, err := models.NewCatalog([]models.ModelMeta{
		{ID: "claude-opus-5-5", Family: "claude", Wire: route.WireAnthropic, Reasoning: true,
			ContextWindow: 1_000_000, MaxOutput: 128_000},
		{ID: "pi31-unpriced", Family: "pi31", Wire: route.WireOpenAI, Reasoning: false},
	})
	if err != nil {
		t.Fatalf("NewCatalog: %v", err)
	}
	prices := price.DefaultTable()

	opus := piModelFacts(cat, prices, "claude-opus-5-5")
	if opus.Name != "claude-opus-5-5" || opus.Reasoning == nil || !*opus.Reasoning {
		t.Fatalf("opus name/reasoning = %q/%v, want claude-opus-5-5/true", opus.Name, opus.Reasoning)
	}
	if len(opus.Input) != 1 || opus.Input[0] != "text" {
		t.Fatalf("opus input = %v, want [text]", opus.Input)
	}
	wantCost := pi.PoolModelCost{Input: 4, Output: 20, CacheRead: 0.2, CacheWrite: 5}
	if opus.Cost != wantCost {
		t.Fatalf("opus cost = %+v, want %+v (micro-USD/Mtok divided by 1e6)", opus.Cost, wantCost)
	}
	if opus.ContextWindow != 1_000_000 || opus.MaxTokens != 128_000 {
		t.Fatalf("opus window/max = %d/%d", opus.ContextWindow, opus.MaxTokens)
	}

	free := piModelFacts(cat, prices, "pi31-unpriced")
	if free.Reasoning == nil || *free.Reasoning {
		t.Fatalf("unpriced reasoning = %v, want explicit false", free.Reasoning)
	}
	if free.Cost != (pi.PoolModelCost{}) {
		t.Fatalf("unpriced cost = %+v, want explicit zero", free.Cost)
	}
	raw, err := pi.BuildPoolModelsJSON("", []pi.PoolProviderSpec{{Wire: route.WireOpenAI, Profile: "p",
		BaseURL: "http://127.0.0.1:1/v1", Models: []string{"pi31-unpriced"},
		Facts: map[string]pi.PoolModelFacts{"pi31-unpriced": free}}})
	if err != nil {
		t.Fatalf("BuildPoolModelsJSON: %v", err)
	}
	for _, want := range []string{`"reasoning": false`, `"cost": {`, `"input": 0`, `"cacheWrite": 0`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("models.json lacks %s:\n%s", want, raw)
		}
	}
}

func TestPiModelsWatchOverlayDigestUpdatesPoolRegression(t *testing.T) {
	vaultPath := newPiRegressionVault(t)
	w := newPiModelsWatch(vaultPath, DefaultProxyAddr)
	var boot []byte
	withPiRegressionStore(t, vaultPath, func(store *vault.Store) {
		var err error
		if boot, err = w.prime(store); err != nil {
			t.Fatalf("prime: %v", err)
		}
	})
	agentDir, err := pi.WritePoolAgentDir(boot, "")
	if err != nil {
		t.Fatalf("WritePoolAgentDir: %v", err)
	}
	pool := pi.NewPool("pi-not-started", agentDir, "", nil, 1, pi.PoolOptions{})
	t.Cleanup(func() { _ = pool.Close() })
	updates := 0
	w.update = func(b []byte) error { updates++; return pool.UpdateModels(b) }
	ctx := context.Background()

	withPiRegressionStore(t, vaultPath, func(store *vault.Store) { _ = store.SetEnv("PI31_UNRELATED", "1") })
	w.mod = time.Time{}
	if changed, err := w.check(ctx); err != nil || changed || updates != 0 {
		t.Fatalf("env-only change: changed=%v err=%v updates=%d, want no rewrite", changed, err, updates)
	}

	doc := strings.Replace(string(assets.ModelDefaults()), `"models": [`, `"models": [
    {"id": "pi31-new-model", "family": "pi31", "wire": "openai", "reasoning": false},`, 1)
	withPiRegressionStore(t, vaultPath, func(store *vault.Store) {
		if err := store.SetOverlay("models", []byte(doc)); err != nil {
			t.Fatalf("SetOverlay(models): %v", err)
		}
	})
	w.mod = time.Time{}
	if changed, err := w.check(ctx); err != nil || !changed || updates != 1 {
		t.Fatalf("models overlay change: changed=%v err=%v updates=%d, want one rewrite", changed, err, updates)
	}
	got, err := os.ReadFile(filepath.Join(agentDir, "models.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(got) || !bytes.Contains(got, []byte(`"pi31-new-model"`)) || bytes.Contains(boot, []byte("pi31-new-model")) {
		t.Fatalf("models.json not rewritten with the overlay model (valid=%v)", json.Valid(got))
	}
	if changed, err := w.check(ctx); err != nil || changed || updates != 1 {
		t.Fatalf("unchanged vault: changed=%v err=%v updates=%d, want no rewrite", changed, err, updates)
	}
}

func TestMaskServerVaultAuthSealRedactsRegression(t *testing.T) {
	vaultPath := newPiRegressionVault(t)
	lazy := &lazyVault{acq: auth.NewAcquirer(nil, nil), vaultPath: vaultPath}
	g := newGatewayVaultAuth(lazy)
	var forgot []route.LoginID
	g.forget = func(ctx context.Context, l route.LoginID) error {
		forgot = append(forgot, l)
		return lazy.Forget(ctx, l)
	}
	client := startPiRegressionMask(t, lazy, g)

	const secret = "pi31-literal-Zq8vX2mN7rT4wY6uB1cE"
	line := "leaked " + secret + " here"
	if out := postMask(t, client, "/mask", map[string]string{"text": line}); out["text"] != line {
		t.Fatalf("before seal /mask = %v, want text unchanged", out["text"])
	}
	seal := postMask(t, client, "/vault/seal", map[string]string{"name": piRegressionSecretName, "value": secret})
	if seal["ok"] != true {
		t.Fatalf("/vault/seal = %v", seal)
	}
	withPiRegressionStore(t, vaultPath, func(store *vault.Store) {
		if v, err := store.GetSecret(context.Background(), piRegressionSecretName); err != nil || v != secret {
			t.Fatalf("sealed value round-trip = %q, %v", v, err)
		}
	})
	if raw, err := os.ReadFile(vaultPath); err != nil || bytes.Contains(raw, []byte(secret)) {
		t.Fatalf("vault-v1.db holds the literal in plain text (err=%v)", err)
	}
	if want := route.ProviderID("google").Login("work"); len(forgot) != 1 || forgot[0] != want {
		t.Fatalf("forgot = %v, want [%s]", forgot, want)
	}
	out := postMask(t, client, "/mask", map[string]string{"text": line})
	if text, _ := out["text"].(string); strings.Contains(text, secret) || out["masked"] == float64(0) {
		t.Fatalf("after seal /mask = %v, want the literal redacted", out)
	}
	login := postMask(t, client, "/auth/login", map[string]string{"provider": "pi31-none"})
	if login["ok"] != false || login["status"] != "unknown_profile" {
		t.Fatalf("/auth/login unknown provider = %v", login)
	}
}

// startPiRegressionMask serves a MaskServer with g registered on a short socket path and returns a client for it.
func startPiRegressionMask(t *testing.T, lazy *lazyVault, g daemon.VaultAuthHandler) *http.Client {
	t.Helper()
	sockDir, err := os.MkdirTemp("", "pm31")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sock := filepath.Join(sockDir, "mask.sock")
	mask, err := daemon.NewMaskServer(sock, lazy)
	if err != nil {
		t.Fatal(err)
	}
	mask.SetVaultAuth(g)
	if err := mask.Listen(context.Background()); err != nil {
		t.Fatalf("Listen: %v", err)
	}
	go func() { _ = mask.Serve() }()
	t.Cleanup(func() { _ = mask.Close() })
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}}}
}

func postMask(t *testing.T, client *http.Client, path string, body map[string]string) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(body)
	resp, err := client.Post("http://mask"+path, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	out := map[string]any{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("POST %s: status %d, decode: %v", path, resp.StatusCode, err)
	}
	return out
}
