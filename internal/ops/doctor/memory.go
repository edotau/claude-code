package doctor

import (
	"context"
	"fmt"
	"os"
	"time"
)

// Memory reports the index file and its age; the stale count is skipped because bank.CheckStale writes marks back.
func Memory(dbPath string, now func() time.Time) Check {
	return NewCheck("memory", "store", func(context.Context) []Finding {
		info, err := os.Stat(dbPath)
		if os.IsNotExist(err) {
			return []Finding{finding(StatusWarn, "memory index missing: "+dbPath, "", "claude-code memory reindex")}
		}
		if err != nil {
			return []Finding{finding(StatusFail, "memory index unreadable: "+dbPath, err.Error(), "")}
		}
		age := now().Sub(info.ModTime()).Round(time.Second)
		return []Finding{
			finding(StatusOK, fmt.Sprintf("memory index %d bytes, modified %s ago", info.Size(), age), dbPath, ""),
			finding(StatusSkip, "stale citation count not read", "bank.CheckStale writes marks; no read-only variant", ""),
		}
	})
}
