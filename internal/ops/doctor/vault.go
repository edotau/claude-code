package doctor

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/edotau/claude-code/internal/store/vault"
)

// vaultWait bounds the shared-lock wait so a vault held by a writer is reported instead of stalling the run.
const vaultWait = 500 * time.Millisecond

// Vault reports the file, its mode and the entry count of each bucket; it never reads a value.
func Vault(path string) Check {
	return NewCheck("vault", "store", func(ctx context.Context) []Finding {
		info, err := os.Stat(path)
		if os.IsNotExist(err) {
			return []Finding{finding(StatusWarn, "vault file missing: "+path, "", "claude-code vault init")}
		}
		if err != nil {
			return []Finding{finding(StatusFail, "vault file unreadable: "+path, err.Error(), "")}
		}
		out := []Finding{finding(StatusOK, fmt.Sprintf("vault file %s (%d bytes)", path, info.Size()), "", "")}
		if info.Mode().Perm()&0o077 != 0 {
			out = append(out, finding(StatusWarn, fmt.Sprintf("vault file mode %v is wider than owner-only", info.Mode().Perm()),
				"", "chmod 600 "+path))
		}
		return append(out, bucketCounts(ctx, path))
	})
}

func bucketCounts(ctx context.Context, path string) (f Finding) {
	store, err := vault.OpenReadOnly(ctx, vault.Options{Path: path, Timeout: vaultWait})
	if err != nil {
		return finding(StatusWarn, "vault did not open read-only", err.Error(), "")
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			f = finding(StatusFail, "vault did not close", cerr.Error(), "")
		}
	}()
	counts, err := store.Counts()
	if err != nil {
		return finding(StatusFail, "vault bucket counts not read", err.Error(), "")
	}
	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	slices.Sort(names)
	parts := make([]string, len(names))
	for i, name := range names {
		parts[i] = fmt.Sprintf("%s %d", name, counts[name])
	}
	return finding(StatusOK, "vault entries: "+strings.Join(parts, ", "), "", "")
}
