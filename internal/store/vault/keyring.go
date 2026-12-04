package vault

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"

	"github.com/edotau/claude-code/internal/platform/proc"
)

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
	EnvKeyVar = "HARNESS_VAULT_KEY"
	// EnvVaultIDVar is set for the key command so one command can serve several vaults.
	EnvVaultIDVar = "HARNESS_VAULT_ID"
	// KeyringService is the OS keyring service; the account carries the vault_id so vaults never share an item.
	KeyringService = "claude-code-vault"
	keyringPrefix  = "root-key-"
	// macOS security(1) exits 44 when the item does not exist.
	securityNotFound = 44
)

// KeyProvider errors wrap ErrKeyNotFound (Get, no key) or ErrKeyringUnavailable (Put), so headless callers fall back.
type KeyProvider interface {
	Get(ctx context.Context, vaultID string) ([]byte, KeySource, error)
	Put(ctx context.Context, vaultID string, key []byte) error
}

// KeyringAccount is the keyring account name holding the root key of vaultID.
func KeyringAccount(vaultID string) string {
	return keyringPrefix + vaultID
}

type defaultKeyProvider struct {
	keyCmd string
}

// DefaultKeyProvider reads HARNESS_VAULT_KEY, then the OS keyring, then keyCmd (run by /bin/sh when non-empty).
func DefaultKeyProvider(keyCmd string) KeyProvider {
	return &defaultKeyProvider{keyCmd: strings.TrimSpace(keyCmd)}
}

func (p *defaultKeyProvider) Get(ctx context.Context, vaultID string) ([]byte, KeySource, error) {
	if err := checkVaultID(vaultID); err != nil {
		return nil, "", err
	}
	if raw := os.Getenv(EnvKeyVar); strings.TrimSpace(raw) != "" {
		key, err := decodeKey(raw)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", EnvKeyVar, err)
		}
		return key, KeyEnv, nil
	}
	key, err := keyringLookup(ctx, vaultID)
	if err == nil {
		return key, KeyKeyring, nil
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

func (p *defaultKeyProvider) Put(ctx context.Context, vaultID string, key []byte) error {
	if err := checkVaultID(vaultID); err != nil {
		return err
	}
	if len(key) != RootKeySize {
		return fmt.Errorf("vault: root key is %d bytes, want %d", len(key), RootKeySize)
	}
	switch runtime.GOOS {
	case "darwin":
		return keychainStore(ctx, vaultID, key)
	case "linux":
		return secretToolStore(ctx, vaultID, key)
	default:
		return fmt.Errorf("%w: no keyring support on %s", ErrKeyringUnavailable, runtime.GOOS)
	}
}

func checkVaultID(vaultID string) error {
	if vaultID == "" {
		return errors.New("vault: empty vault_id")
	}
	return nil
}

func keyringLookup(ctx context.Context, vaultID string) ([]byte, error) {
	account := KeyringAccount(vaultID)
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
func keychainStore(ctx context.Context, vaultID string, key []byte) error {
	path, err := exec.LookPath("security")
	if err != nil {
		return fmt.Errorf("%w: security not found", ErrKeyringUnavailable)
	}
	line := fmt.Sprintf("add-generic-password -U -s %s -a %s -l %s -w %s\n",
		KeyringService, KeyringAccount(vaultID), strconv.Quote("claude-code vault "+vaultID),
		strconv.Quote(encodeKey(key)))
	res, err := proc.Run(ctx, proc.Spec{Name: path, Args: []string{"-i"}, Stdin: strings.NewReader(line)})
	if err != nil {
		return fmt.Errorf("%w: security exited %d: %s", ErrKeyringUnavailable, res.ExitCode, firstLine(res.Stderr))
	}
	return nil
}

// secretToolStore relies on secret-tool reading the secret from stdin when stdin is not a terminal.
func secretToolStore(ctx context.Context, vaultID string, key []byte) error {
	path, err := exec.LookPath("secret-tool")
	if err != nil {
		return fmt.Errorf("%w: secret-tool not found", ErrKeyringUnavailable)
	}
	args := []string{
		"store", "--label=claude-code vault " + vaultID,
		"service", KeyringService, "account", KeyringAccount(vaultID),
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
