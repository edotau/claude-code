package doctor

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/edotau/claude-code/internal/bank"
)

// Memory reports the index file, its age and how many citations the bank's last stale check marked.
func Memory(dbPath string, now func() time.Time) Check {
	return NewCheck("memory", "store", func(ctx context.Context) []Finding {
		info, err := os.Stat(dbPath)
		if os.IsNotExist(err) {
			return []Finding{finding(StatusWarn, "memory index missing: "+dbPath, "", "claude-code memory reindex")}
		}
		if err != nil {
			return []Finding{finding(StatusFail, "memory index unreadable: "+dbPath, err.Error(), "")}
		}
		age := now().Sub(info.ModTime()).Round(time.Second)
		out := []Finding{finding(StatusOK, fmt.Sprintf("memory index %d bytes, modified %s ago", info.Size(), age), dbPath, "")}
		return append(out, staleCitations(ctx, dbPath))
	})
}

func staleCitations(ctx context.Context, dbPath string) (f Finding) {
	store, err := bank.OpenReadOnly("", dbPath)
	if err != nil {
		return finding(StatusFail, "memory index does not open read-only", err.Error(), "")
	}
	defer func() {
		if cerr := store.Close(); cerr != nil {
			f = finding(StatusFail, "memory index did not close", cerr.Error(), "")
		}
	}()
	n, err := store.StaleCount(ctx)
	switch {
	case err != nil:
		return finding(StatusFail, "stale citation count not read", err.Error(), "")
	case n > 0:
		return finding(StatusWarn, fmt.Sprintf("%d stale citations marked by the last check", n), "", "")
	}
	return finding(StatusOK, "no stale citations marked by the last check", "", "")
}
