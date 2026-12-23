//go:build !unix

package proc

import "os"

// maxRSS is unknown on systems without rusage.
func maxRSS(*os.ProcessState) int64 { return 0 }
