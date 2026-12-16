package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
)

// RootKeySize is the byte length of every root key and derived subkey; nonceSize and infoPrefix shape each seal.
const (
	RootKeySize = 32
	nonceSize   = 12
	infoPrefix  = "claude-code:vault:v1:"
)

// envelope is the JSON form of one sealed secret in the secrets bucket.
type envelope struct {
	KID        string `json:"kid"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

// sealContext names the vault and key generation a secret is bound to.
type sealContext struct {
	vaultID string
	kid     string
}

func newRootKey() ([]byte, error) {
	key := make([]byte, RootKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("vault: mint root key: %w", err)
	}
	return key, nil
}

// decodeKey accepts hex or base64 (standard, URL, padded or raw) text decoding to exactly 32 bytes.
func decodeKey(text string) ([]byte, error) {
	text = strings.TrimSpace(text)
	if len(text) == hex.EncodedLen(RootKeySize) {
		if key, err := hex.DecodeString(text); err == nil {
			return key, nil
		}
	}
	encodings := []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	}
	for _, enc := range encodings {
		key, err := enc.DecodeString(text)
		if err == nil && len(key) == RootKeySize {
			return key, nil
		}
	}
	return nil, fmt.Errorf("vault: root key must be %d bytes as hex or base64", RootKeySize)
}

func encodeKey(key []byte) string {
	return base64.StdEncoding.EncodeToString(key)
}

func deriveKey(root []byte, sc sealContext, name string) ([]byte, error) {
	if len(root) != RootKeySize {
		return nil, fmt.Errorf("vault: root key is %d bytes, want %d", len(root), RootKeySize)
	}
	info := infoPrefix + sc.kid + ":" + name
	key, err := hkdf.Key(sha256.New, root, []byte(sc.vaultID), info, RootKeySize)
	if err != nil {
		return nil, fmt.Errorf("vault: derive subkey: %w", err)
	}
	return key, nil
}

func additionalData(sc sealContext, name string) []byte {
	return []byte(sc.vaultID + ":" + sc.kid + ":" + name)
}

func newAEAD(root []byte, sc sealContext, name string) (cipher.AEAD, error) {
	subkey, err := deriveKey(root, sc, name)
	if err != nil {
		return nil, err
	}
	defer clear(subkey)
	block, err := aes.NewCipher(subkey)
	if err != nil {
		return nil, fmt.Errorf("vault: cipher: %w", err)
	}
	aead, err := cipher.NewGCMWithNonceSize(block, nonceSize)
	if err != nil {
		return nil, fmt.Errorf("vault: gcm: %w", err)
	}
	return aead, nil
}

// seal encrypts plaintext for name and returns the JSON envelope stored in the secrets bucket.
func seal(root []byte, sc sealContext, name string, plaintext []byte) ([]byte, error) {
	aead, err := newAEAD(root, sc, name)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, nonceSize)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("vault: nonce: %w", err)
	}
	env := envelope{KID: sc.kid, Nonce: nonce, Ciphertext: aead.Seal(nil, nonce, plaintext, additionalData(sc, name))}
	raw, err := json.Marshal(env)
	if err != nil {
		return nil, fmt.Errorf("vault: encode envelope: %w", err)
	}
	return raw, nil
}

// openSealed decrypts an envelope; the envelope kid must match the key generation the caller holds.
func openSealed(root []byte, sc sealContext, name string, raw []byte) ([]byte, error) {
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("vault: decode envelope %q: %w", name, err)
	}
	if env.KID != sc.kid {
		return nil, fmt.Errorf("vault: secret %q sealed with kid %q, current kid is %q", name, env.KID, sc.kid)
	}
	if len(env.Nonce) != nonceSize {
		return nil, fmt.Errorf("vault: secret %q has a %d-byte nonce", name, len(env.Nonce))
	}
	aead, err := newAEAD(root, sc, name)
	if err != nil {
		return nil, err
	}
	plaintext, err := aead.Open(nil, env.Nonce, env.Ciphertext, additionalData(sc, name))
	if err != nil {
		return nil, fmt.Errorf("vault: open secret %q: %w", name, ErrDecrypt)
	}
	return plaintext, nil
}
