package doctor

import (
	"context"
	"fmt"
	"os"
)

// Vault reports that the vault file exists with owner-only permissions. Bucket counts are skipped: the vault package
// opens read-write (file lock, chmod) and has no read-only entry point.
func Vault(path string) Check {
	return NewCheck("vault", "store", func(context.Context) []Finding {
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
		return append(out, finding(StatusSkip, "vault bucket counts not read",
			"store/vault has no read-only open; opening would take the write lock", ""))
	})
}
