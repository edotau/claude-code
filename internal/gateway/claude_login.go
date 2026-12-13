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
)

const claudeKeychainTimeout = time.Second

// probeClaudeKeychain checks whether the macOS Keychain holds Claude Code's claude.ai credentials entry without
// reading its secret payload; tests swap it so no subprocess runs.
var probeClaudeKeychain = defaultProbeClaudeKeychain

var claudeLoginCache struct {
	mu    sync.Mutex
	found map[string]bool
}

// claudeUsesClaudeAILogin reports whether a Claude launch runs on the CLI's live claude.ai OAuth sign-in (Keychain or
// .credentials.json) instead of an injected bearer, API key, or headless CLAUDE_CODE_OAUTH_TOKEN.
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
	prov, prof, ok := reg.Profile(r.Provider, r.Profile)
	if !ok || prov.EffectiveAuth(prof).Kind != string(reach.AuthCLI) || strings.TrimSpace(prof.Account) != "" {
		return false
	}
	return hasClaudeAILogin(ctx, paths.ConfigDir())
}

// hasClaudeAILogin checks <configDir>/.credentials.json and (on macOS) the matching Keychain service entry once per
// process so interactive launches prefer the live claude.ai session over a headless vault token without adding latency.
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

// claudeAccessToken is the CLI's unexpired claude.ai access token from <configDir>/.credentials.json, else "".
func claudeAccessToken(configDir string, now time.Time) string {
	if rec, ok := readClaudeOAuth(configDir); ok && rec.live(now) {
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
	var doc struct {
		ClaudeAiOauth claudeOAuth `json:"claudeAiOauth"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return claudeOAuth{}, false
	}
	return doc.ClaudeAiOauth, true
}

// claudeKeychainService matches Claude Code's macOS Keychain naming: default ~/.claude has no suffix, custom dirs add
// the first 8 hex chars of sha256(configDir).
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
	// Omit -w so Keychain only verifies item existence and never reads secret material or triggers a prompt.
	return exec.CommandContext(pctx, "security", "find-generic-password", "-s", service).Run() == nil
}
