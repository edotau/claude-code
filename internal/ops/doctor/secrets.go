package doctor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/edotau/claude-code/internal/store/vault"
)

// Secrets never decrypts vault values or opens suspected plaintext credential files.
func Secrets(vaultPath, configDir string) Check {
	return NewCheck("vault-names", "vault", func(ctx context.Context) []Finding {
		return append(secretNames(ctx, vaultPath), credentialFiles(configDir)...)
	})
}

func secretNames(ctx context.Context, path string) (out []Finding) {
	store, err := vault.OpenReadOnly(ctx, vault.Options{Path: path, Timeout: vaultWait})
	if errors.Is(err, vault.ErrNotInitialized) {
		return []Finding{finding(StatusSkip, "no vault, so no secret or env names", "", "claude-code vault init")}
	}
	if err != nil {
		return []Finding{finding(StatusWarn, "vault did not open read-only", err.Error(), "")}
	}
	defer func() {
		if err := store.Close(); err != nil {
			out = append(out, finding(StatusWarn, "vault did not close", "", ""))
		}
	}()
	names, err := store.ListSecrets()
	if err != nil {
		out = append(out, finding(StatusWarn, "vault secret names unavailable", "", ""))
	} else {
		out = append(out, namedEntries("secrets", names)...)
	}
	// The vault exposes env through AllEnv; discard values before constructing any findings.
	env, err := store.AllEnv()
	if err != nil {
		return append(out, finding(StatusWarn, "vault env names unavailable", "", ""))
	}
	return append(out, namedEntries("env", slices.Sorted(maps.Keys(env)))...)
}

func namedEntries(kind string, names []string) []Finding {
	slices.Sort(names)
	out := []Finding{finding(StatusOK, fmt.Sprintf("vault %s: %d names", kind, len(names)), "", "")}
	for _, name := range names {
		out = append(out, finding(StatusOK, fmt.Sprintf("%s name %q", kind, name), "", ""))
	}
	return out
}

func credentialFiles(configDir string) []Finding {
	entries, err := os.ReadDir(configDir)
	if err != nil {
		return []Finding{finding(StatusWarn, "config directory cannot be listed", "", "")}
	}
	var out []Finding
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !credentialName(entry.Name()) {
			continue
		}
		out = append(out, finding(StatusWarn, fmt.Sprintf("possible plaintext credentials: %q", entry.Name()), "", ""))
	}
	if len(out) == 0 {
		out = append(out, finding(StatusOK, "no credential-like plain filenames in config directory", "", ""))
	}
	return out
}

func credentialName(name string) bool {
	name = strings.ToLower(name)
	if name == ".env" || strings.HasPrefix(name, ".env.") || strings.HasSuffix(name, ".env") {
		return true
	}
	for _, marker := range []string{"credential", "secret", "token", "password", "api_key", "apikey"} {
		if strings.Contains(name, marker) {
			return true
		}
	}
	switch filepath.Ext(name) {
	case ".pem", ".key", ".p12", ".pfx":
		return true
	}
	return false
}
