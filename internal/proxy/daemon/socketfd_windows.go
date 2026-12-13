//go:build windows

package daemon

import (
	"net"
	"os"
)

func dupListenerFile(net.Listener) (*os.File, error) {
	return nil, ErrHandoffUnsupported
}

// ClaimInheritedListener returns nil on Windows, where socket FD inheritance via ExtraFiles is not supported.
func ClaimInheritedListener() (net.Listener, error) {
	return nil, nil
}
