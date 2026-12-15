package vault

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/edotau/claude-code/internal/platform/proc"
)

var (
	keyringCacheMu sync.Mutex
	keyringCache   = map[string][]byte{}
)

func cachedKeyringGet(vaultID, kid string) ([]byte, bool) {
	keyringCacheMu.Lock()
	defer keyringCacheMu.Unlock()
	k, ok := keyringCache[vaultID+"\x00"+kid]
	if !ok {
		return nil, false
	}
	return bytes.Clone(k), true
}

func cachedKeyringSet(vaultID, kid string, key []byte) {
	keyringCacheMu.Lock()
	keyringCache[vaultID+"\x00"+kid] = bytes.Clone(key)
	keyringCacheMu.Unlock()
}

// KeySource says where a root key came from.
type KeySource string

const (
	KeyEnv       KeySource = "env"
	KeyKeyring   KeySource = "keyring"
	KeyCommand   KeySource = "command"
	KeyGenerated KeySource = "generated"
)

const (
	// EnvKeyVar holds a root key as hex or base64; it wins over the keyring and the key command.
	EnvKeyVar = "CLAUDE_CODE_VAULT_KEY"
	// EnvVaultIDVar is set for the key command so one command can serve several vaults.
	EnvVaultIDVar = "CLAUDE_CODE_VAULT_ID"
	// KeyringService is the OS keyring service; the account carries vault_id and kid, so no two keys share an item.
	KeyringService = "claude-code-vault"
	keyringPrefix  = "root-key-"
	// macOS security(1) exits 44 when the item does not exist.
	securityNotFound = 44
)

// A vault_id is lowercase hex (newMeta mints 32 digits) and a kid is k<n>; both end up in keyring account names.
var (
	vaultIDPattern = regexp.MustCompile(`^[0-9a-f]{16,64}$`)
	kidPattern     = regexp.MustCompile(`^k[1-9][0-9]{0,8}$`)
)

// KeyProvider errors wrap ErrKeyNotFound (Get, no key) or ErrKeyringUnavailable (Put), so headless callers fall back.
// Put stores one key generation and never replaces another kid's key.
type KeyProvider interface {
	Get(ctx context.Context, vaultID, kid string) ([]byte, KeySource, error)
	Put(ctx context.Context, vaultID, kid string, key []byte) error
}

// KeyringAccount is the keyring account name holding the root key generation kid of vaultID.
func KeyringAccount(vaultID, kid string) string {
	return keyringPrefix + vaultID + "-" + kid
}

// legacyAccount is where the key was stored before accounts carried the kid; it is read, never written.
func legacyAccount(vaultID string) string {
	return keyringPrefix + vaultID
}

type defaultKeyProvider struct {
	keyCmd string
}

// DefaultKeyProvider reads CLAUDE_CODE_VAULT_KEY, then the OS keyring, then keyCmd (run by /bin/sh when non-empty).
func DefaultKeyProvider(keyCmd string) KeyProvider {
	return &defaultKeyProvider{keyCmd: strings.TrimSpace(keyCmd)}
}

func (p *defaultKeyProvider) Get(ctx context.Context, vaultID, kid string) ([]byte, KeySource, error) {
	if err := checkKeyID(vaultID, kid); err != nil {
		return nil, "", err
	}
	if raw := os.Getenv(EnvKeyVar); strings.TrimSpace(raw) != "" {
		key, err := decodeKey(raw)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", EnvKeyVar, err)
		}
		return key, KeyEnv, nil
	}
	if key, ok := cachedKeyringGet(vaultID, kid); ok {
		return key, KeyKeyring, nil
	}
	key, err := keyringLookup(ctx, KeyringAccount(vaultID, kid))
	// Any kid may sit under the legacy name: rotation used to overwrite that one item in place.
	if errors.Is(err, ErrKeyNotFound) {
		key, err = keyringLookup(ctx, legacyAccount(vaultID))
	}
	if err == nil {
		cachedKeyringSet(vaultID, kid, key)
		return key, KeyKeyring, nil
	}
	if ctx.Err() != nil {
		// A lookup killed by its caller proves nothing about the keyring; saying "no root key" sends the reader astray.
		return nil, "", fmt.Errorf("vault %s: root key lookup interrupted: %w", vaultID, ctx.Err())
	}
	if !errors.Is(err, ErrKeyNotFound) && !errors.Is(err, ErrKeyringUnavailable) {
		return nil, "", err
	}
	if p.keyCmd != "" {
		key, err := runKeyCommand(ctx, p.keyCmd, vaultID)
		if err != nil {
			return nil, "", err
		}
		return key, KeyCommand, nil
	}
	return nil, "", fmt.Errorf("vault %s: %w", vaultID, ErrKeyNotFound)
}

func (p *defaultKeyProvider) Put(ctx context.Context, vaultID, kid string, key []byte) error {
	if err := checkKeyID(vaultID, kid); err != nil {
		return err
	}
	if len(key) != RootKeySize {
		return fmt.Errorf("vault: root key is %d bytes, want %d", len(key), RootKeySize)
	}
	var err error
	switch runtime.GOOS {
	case "darwin":
		err = keychainStore(ctx, vaultID, kid, key)
	case "linux":
		err = secretToolStore(ctx, vaultID, kid, key)
	default:
		return fmt.Errorf("%w: no keyring support on %s", ErrKeyringUnavailable, runtime.GOOS)
	}
	if err == nil {
		cachedKeyringSet(vaultID, kid, key)
	}
	return err
}

// checkKeyID guards every keyring boundary: anything but lowercase hex and k<n> could reshape a keyring command.
func checkKeyID(vaultID, kid string) error {
	if !vaultIDPattern.MatchString(vaultID) {
		return fmt.Errorf("vault: vault_id %q is not 16 to 64 lowercase hex characters", vaultID)
	}
	if !kidPattern.MatchString(kid) {
		return fmt.Errorf("vault: kid %q is not k<n>", kid)
	}
	return nil
}

// keyringLookup takes an account built from checked ids only.
func keyringLookup(ctx context.Context, account string) ([]byte, error) {
	var tool string
	var args []string
	switch runtime.GOOS {
	case "darwin":
		tool, args = "security", []string{"find-generic-password", "-s", KeyringService, "-a", account, "-w"}
	case "linux":
		tool, args = "secret-tool", []string{"lookup", "service", KeyringService, "account", account}
	default:
		return nil, fmt.Errorf("%w: no keyring support on %s", ErrKeyringUnavailable, runtime.GOOS)
	}
	path, err := exec.LookPath(tool)
	if err != nil {
		return nil, fmt.Errorf("%w: %s not found", ErrKeyringUnavailable, tool)
	}
	res, err := proc.Run(ctx, proc.Spec{Name: path, Args: args})
	if err != nil {
		return nil, lookupFailure(tool, res, err)
	}
	key, err := decodeKey(string(res.Stdout))
	if err != nil {
		return nil, fmt.Errorf("keyring item %s/%s: %w", KeyringService, account, err)
	}
	return key, nil
}

// lookupFailure separates "no item" from real failures, so a denied keyring prompt never leads to minting a new key.
func lookupFailure(tool string, res proc.Result, err error) error {
	if res.ExitCode < 0 {
		return fmt.Errorf("%w: %s: %w", ErrKeyringUnavailable, tool, err)
	}
	if tool == "security" && res.ExitCode == securityNotFound {
		return ErrKeyNotFound
	}
	if tool == "secret-tool" {
		if len(bytes.TrimSpace(res.Stderr)) == 0 {
			return ErrKeyNotFound
		}
		return fmt.Errorf("%w: secret-tool: %s", ErrKeyringUnavailable, firstLine(res.Stderr))
	}
	return fmt.Errorf("keyring lookup via %s exited %d: %s", tool, res.ExitCode, firstLine(res.Stderr))
}

// keychainStore feeds the command on stdin through security -i, so the key never appears in a process listing.
func keychainStore(ctx context.Context, vaultID, kid string, key []byte) error {
	path, err := exec.LookPath("security")
	if err != nil {
		return fmt.Errorf("%w: security not found", ErrKeyringUnavailable)
	}
	line := fmt.Sprintf("add-generic-password -U -s %s -a %s -l %s -w %s\n",
		strconv.Quote(KeyringService), strconv.Quote(KeyringAccount(vaultID, kid)),
		strconv.Quote("claude-code vault "+vaultID+" "+kid),
		strconv.Quote(encodeKey(key)))
	res, err := proc.Run(ctx, proc.Spec{Name: path, Args: []string{"-i"}, Stdin: strings.NewReader(line)})
	if err != nil {
		return fmt.Errorf("%w: security exited %d: %s", ErrKeyringUnavailable, res.ExitCode, firstLine(res.Stderr))
	}
	return nil
}

// secretToolStore relies on secret-tool reading the secret from stdin when stdin is not a terminal.
func secretToolStore(ctx context.Context, vaultID, kid string, key []byte) error {
	path, err := exec.LookPath("secret-tool")
	if err != nil {
		return fmt.Errorf("%w: secret-tool not found", ErrKeyringUnavailable)
	}
	args := []string{
		"store", "--label=claude-code vault " + vaultID + " " + kid,
		"service", KeyringService, "account", KeyringAccount(vaultID, kid),
	}
	res, err := proc.Run(ctx, proc.Spec{Name: path, Args: args, Stdin: strings.NewReader(encodeKey(key))})
	if err != nil {
		return fmt.Errorf("%w: secret-tool exited %d: %s", ErrKeyringUnavailable, res.ExitCode, firstLine(res.Stderr))
	}
	return nil
}

// runKeyCommand never echoes the command's output into errors, since it may carry key material.
func runKeyCommand(ctx context.Context, keyCmd, vaultID string) ([]byte, error) {
	env := append(os.Environ(), EnvVaultIDVar+"="+vaultID)
	res, err := proc.Run(ctx, proc.Spec{Name: "/bin/sh", Args: []string{"-c", keyCmd}, Env: env})
	if err != nil {
		return nil, fmt.Errorf("vault key command exited %d: %w", res.ExitCode, err)
	}
	key, err := decodeKey(string(res.Stdout))
	if err != nil {
		return nil, fmt.Errorf("vault key command output: %w", err)
	}
	return key, nil
}

func firstLine(b []byte) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(b)), "\n")
	return line
}
