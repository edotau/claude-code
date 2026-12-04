package doctor

import (
	"context"
	"fmt"
	"os"
)

// Binary is one installed binary and the largest size the caller accepts; zero MaxBytes means no limit.
type Binary struct {
	Path     string
	MaxBytes int64
}

// Binaries reports each binary's size against its limit; a missing binary is skip, not fail.
func Binaries(list []Binary) Check {
	return NewCheck("binaries", "install", func(context.Context) []Finding {
		out := make([]Finding, 0, len(list))
		for _, b := range list {
			out = append(out, binaryFinding(b))
		}
		return out
	})
}

func binaryFinding(b Binary) Finding {
	info, err := os.Stat(b.Path)
	if os.IsNotExist(err) {
		return finding(StatusSkip, "binary not installed: "+b.Path, "", "")
	}
	if err != nil {
		return finding(StatusFail, "binary unreadable: "+b.Path, err.Error(), "")
	}
	summary := fmt.Sprintf("%s %d bytes", b.Path, info.Size())
	if b.MaxBytes > 0 && info.Size() > b.MaxBytes {
		return finding(StatusFail, summary+fmt.Sprintf(" exceeds limit %d", b.MaxBytes), "", "")
	}
	return finding(StatusOK, summary, "", "")
}
