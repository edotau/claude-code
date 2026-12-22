package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/edotau/claude-code/internal/core/reach"
	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/platform/paths"
	"github.com/edotau/claude-code/internal/provider/registry"
)

const claudeKeychainTimeout = time.Second

// probeClaudeKeychain checks whether the macOS Keychain holds Claude Code's claude.ai entry without reading its secret.
var probeClaudeKeychain = defaultProbeClaudeKeychain

var claudeLoginCache struct {
	mu    sync.Mutex
	found map[string]bool
}

// claudeUsesClaudeAILogin reports whether a launch runs on the CLI's live claude.ai sign-in, not an injected login.
func claudeUsesClaudeAILogin(ctx context.Context, r route.Resolved, vaultPath string) bool {
	if os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") != "" {
		return false
	}
	if r.Provider == "" {
		return os.Getenv("ANTHROPIC_AUTH_TOKEN") == "" && os.Getenv("ANTHROPIC_API_KEY") == "" &&
			hasClaudeAILogin(ctx, paths.ConfigDir())
	}
	if r.ViaProxy || r.Provider != route.ProviderAnthropic {
		return false
	}
	reg, err := launchRegistry(ctx, vaultPath)
	if err != nil {
		return false
	}
	return cliSignIn(reg, r) && hasClaudeAILogin(ctx, paths.ConfigDir())
}

// cliSignIn reports a route on the sign-in the vendor CLI holds itself, not a named account.
func cliSignIn(reg *registry.Registry, r route.Resolved) bool {
	prov, prof, ok := reg.Profile(r.Provider, r.Profile)
	return ok && prov.EffectiveAuth(prof).Kind == string(reach.AuthCLI) && strings.TrimSpace(prof.Account) == ""
}

// hasClaudeAILogin checks .credentials.json and (on macOS) the Keychain entry once per process.
func hasClaudeAILogin(ctx context.Context, configDir string) bool {
	clean := filepath.Clean(configDir)
	claudeLoginCache.mu.Lock()
	if claudeLoginCache.found != nil {
		if ok, cached := claudeLoginCache.found[clean]; cached {
			claudeLoginCache.mu.Unlock()
			return ok
		}
	}
	claudeLoginCache.mu.Unlock()

	ok := hasClaudeCredentialsFile(clean, time.Now())
	if !ok && runtime.GOOS == "darwin" {
		home, _ := os.UserHomeDir()
		ok = probeClaudeKeychain(ctx, claudeKeychainService(clean, home))
	}

	claudeLoginCache.mu.Lock()
	if claudeLoginCache.found == nil {
		claudeLoginCache.found = map[string]bool{}
	}
	claudeLoginCache.found[clean] = ok
	claudeLoginCache.mu.Unlock()
	return ok
}

// hasClaudeCredentialsFile reports whether <configDir>/.credentials.json holds a live claude.ai OAuth record.
func hasClaudeCredentialsFile(configDir string, now time.Time) bool {
	rec, ok := readClaudeOAuth(configDir)
	if !ok {
		return false
	}
	return strings.TrimSpace(rec.RefreshToken) != "" || rec.live(now)
}

// claudeAccessToken is the CLI's live claude.ai access token from .credentials.json or the macOS Keychain, else "".
func claudeAccessToken(ctx context.Context, configDir string, now time.Time) string {
	if rec, ok := readClaudeOAuth(configDir); ok && rec.live(now) {
		return strings.TrimSpace(rec.AccessToken)
	}
	if runtime.GOOS != "darwin" {
		return ""
	}
	home, _ := os.UserHomeDir()
	if rec, ok := readClaudeKeychain(ctx, claudeKeychainService(configDir, home)); ok && rec.live(now) {
		return strings.TrimSpace(rec.AccessToken)
	}
	return ""
}

// claudeOAuth is the claudeAiOauth record Claude Code writes to .credentials.json (ExpiresAt in unix ms).
type claudeOAuth struct {
	AccessToken  string `json:"accessToken"`
	RefreshToken string `json:"refreshToken"`
	ExpiresAt    int64  `json:"expiresAt"`
}

func (c claudeOAuth) live(now time.Time) bool {
	return strings.TrimSpace(c.AccessToken) != "" && (c.ExpiresAt == 0 || c.ExpiresAt > now.UnixMilli())
}

func readClaudeOAuth(configDir string) (claudeOAuth, bool) {
	raw, err := os.ReadFile(filepath.Join(configDir, ".credentials.json"))
	if err != nil {
		return claudeOAuth{}, false
	}
	return parseClaudeOAuth(raw)
}

// readClaudeKeychain reads the claudeAiOauth record Claude Code keeps in the macOS Keychain under service.
func readClaudeKeychain(ctx context.Context, service string) (claudeOAuth, bool) {
	pctx, cancel := context.WithTimeout(ctx, claudeKeychainTimeout)
	defer cancel()
	raw, err := exec.CommandContext(pctx, "security", "find-generic-password", "-s", service, "-w").Output()
	if err != nil {
		return claudeOAuth{}, false
	}
	return parseClaudeOAuth(raw)
}

// parseClaudeOAuth decodes the claudeAiOauth record from a Claude Code credentials document.
func parseClaudeOAuth(raw []byte) (claudeOAuth, bool) {
	var doc struct {
		ClaudeAiOauth claudeOAuth `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return claudeOAuth{}, false
	}
	return doc.ClaudeAiOauth, true
}

// claudeKeychainService matches Claude Code's Keychain naming: no suffix for ~/.claude, else 8 hex of sha256(dir).
func claudeKeychainService(configDir, home string) string {
	const base = "Claude Code-credentials"
	clean := filepath.Clean(configDir)
	if home != "" && clean == filepath.Clean(filepath.Join(home, ".claude")) {
		return base
	}
	sum := sha256.Sum256([]byte(clean))
	return base + "-" + hex.EncodeToString(sum[:4])
}

func defaultProbeClaudeKeychain(ctx context.Context, service string) bool {
	pctx, cancel := context.WithTimeout(ctx, claudeKeychainTimeout)
	defer cancel()
	return exec.CommandContext(pctx, "security", "find-generic-password", "-s", service).Run() == nil
}
