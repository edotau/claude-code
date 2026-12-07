package auth

import (
	"context"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/core/route"
	"github.com/edotau/claude-code/internal/store/vault"
)

const (
	// SessionPrefix marks a signed per-run proxy token; ClientPrefix marks a long-lived editor token.
	SessionPrefix = "cct_"
	ClientPrefix  = "cck_"
	// RouterSecretName is the vault secret holding the HMAC root; it never leaves the harness.
	RouterSecretName = "CLAUDE_CODE_ROUTER_SECRET"
	// SessionTTL is nominal: the bound process, checked by the proxy, is the real limit.
	SessionTTL = 365 * 24 * time.Hour

	sessionKeyLabel = "claude-code session token v1"
	routerSecretLen = 32
	clientTokenLen  = 32
	tokenIDLen      = 8
)

var (
	// ErrSessionToken covers every malformed or forged token; the cause is not told apart for callers.
	ErrSessionToken = errors.New("auth: invalid session token")
	// ErrSessionExpired means the signature is good and exp has passed.
	ErrSessionExpired = errors.New("auth: session token expired")
)

// SessionClaims is the signed payload of a cct_ token; a and d are attribution only, never enforced.
type SessionClaims struct {
	Profiles   []route.ProfileID `json:"p"`
	Failover   route.ProfileID   `json:"f,omitempty"`
	PID        int               `json:"pid"`
	Start      string            `json:"s"`
	IssuedAt   int64             `json:"iat"`
	ExpiresAt  int64             `json:"exp"`
	Nonce      string            `json:"n"`
	Fence      []route.ProfileID `json:"fz,omitempty"`
	Unconfined bool              `json:"fo,omitempty"`
	Agent      route.AgentID     `json:"a,omitempty"`
	Dispatch   string            `json:"d,omitempty"`
	Try        int               `json:"t,omitempty"` // which try of Dispatch this token was minted for
}

// SessionSigner mints and verifies cct_ tokens with a key derived from the router secret.
type SessionSigner struct {
	key []byte
	now func() time.Time
}

// NewSessionSigner derives the signing key by HKDF, so the router secret itself never signs anything.
func NewSessionSigner(routerSecret []byte) (*SessionSigner, error) {
	if len(routerSecret) < 16 {
		return nil, errors.New("auth: router secret is shorter than 16 bytes")
	}
	key, err := hkdf.Key(sha256.New, routerSecret, nil, sessionKeyLabel, sha256.Size)
	if err != nil {
		return nil, fmt.Errorf("auth: derive session key: %w", err)
	}
	return &SessionSigner{key: key, now: time.Now}, nil
}

// LoadRouterSecret reads the HMAC root from the vault, creating it on first use.
func LoadRouterSecret(ctx context.Context, v *vault.Store) ([]byte, error) {
	stored, err := v.GetSecret(ctx, RouterSecretName)
	if err == nil {
		secret, decodeErr := hex.DecodeString(stored)
		if decodeErr != nil {
			return nil, fmt.Errorf("auth: router secret %s is not hex", RouterSecretName)
		}
		return secret, nil
	}
	if !errors.Is(err, vault.ErrNotFound) {
		return nil, fmt.Errorf("auth: read router secret: %w", err)
	}
	secret := make([]byte, routerSecretLen)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("auth: generate router secret: %w", err)
	}
	if err := v.SetSecret(ctx, RouterSecretName, hex.EncodeToString(secret)); err != nil {
		return nil, fmt.Errorf("auth: store router secret: %w", err)
	}
	return secret, nil
}

// Mint signs claims as "cct_<base64url(claims)>.<base64url(HMAC)>", filling iat, exp and the nonce when unset.
func (s *SessionSigner) Mint(claims SessionClaims) (string, error) {
	if len(claims.Profiles) == 0 {
		return "", errors.New("auth: session token needs at least one profile")
	}
	if claims.IssuedAt == 0 {
		claims.IssuedAt = s.now().Unix()
	}
	if claims.ExpiresAt == 0 {
		claims.ExpiresAt = time.Unix(claims.IssuedAt, 0).Add(SessionTTL).Unix()
	}
	if claims.Nonce == "" {
		nonce, err := NewTokenID()
		if err != nil {
			return "", err
		}
		claims.Nonce = nonce
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("auth: encode session claims: %w", err)
	}
	body := base64.RawURLEncoding.EncodeToString(payload)
	return SessionPrefix + body + "." + base64.RawURLEncoding.EncodeToString(s.sign(body)), nil
}

// Verify checks the signature in constant time before decoding, then the expiry; errors never echo the token.
func (s *SessionSigner) Verify(token string) (SessionClaims, error) {
	rest, ok := strings.CutPrefix(token, SessionPrefix)
	body, mac, cut := strings.Cut(rest, ".")
	if !ok || !cut {
		return SessionClaims{}, ErrSessionToken
	}
	given, err := base64.RawURLEncoding.DecodeString(mac)
	if err != nil || !hmac.Equal(given, s.sign(body)) {
		return SessionClaims{}, ErrSessionToken
	}
	payload, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil {
		return SessionClaims{}, ErrSessionToken
	}
	var claims SessionClaims
	if err := json.Unmarshal(payload, &claims); err != nil || len(claims.Profiles) == 0 {
		return SessionClaims{}, ErrSessionToken
	}
	if s.now().Unix() >= claims.ExpiresAt {
		return SessionClaims{}, ErrSessionExpired
	}
	return claims, nil
}

func (s *SessionSigner) sign(body string) []byte {
	mac := hmac.New(sha256.New, s.key)
	mac.Write([]byte(body))
	return mac.Sum(nil)
}

// NewTokenID returns 16 lower-case hex characters for the n claim.
func NewTokenID() (string, error) {
	buf := make([]byte, tokenIDLen)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("auth: generate token id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// NewClientToken returns a random cck_ token and the SHA-256 hash to store; the token is shown once, never stored.
func NewClientToken() (token, hash string, err error) {
	random, err := randomText(clientTokenLen)
	if err != nil {
		return "", "", fmt.Errorf("auth: generate client token: %w", err)
	}
	token = ClientPrefix + random
	return token, HashToken(token), nil
}

// VerifyClientToken compares a presented cck_ token with its stored hash in constant time.
func VerifyClientToken(token, storedHash string) bool {
	if !strings.HasPrefix(token, ClientPrefix) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(HashToken(token)), []byte(storedHash)) == 1
}

// HashToken is the hex SHA-256 of a token: the only form of a cck_ token that is stored.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// Fingerprint is a 12-hex-character label for logs; it identifies a token without revealing it.
func Fingerprint(token string) string {
	if token == "" {
		return ""
	}
	return HashToken(token)[:12]
}
