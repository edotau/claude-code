//go:build !unix

package tree

import (
	"fmt"
	"os"
	"runtime"
)

func tryRecordLock(path string) (*os.File, error) {
	return nil, fmt.Errorf("record locking unsupported on %s", runtime.GOOS)
}
