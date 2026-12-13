//go:build unix

package daemon

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// dupListenerFile duplicates a TCP listener's descriptor atomically with close-on-exec set in the parent process.
func dupListenerFile(ln net.Listener) (*os.File, error) {
	tcpLn, ok := ln.(*net.TCPListener)
	if !ok {
		return nil, ErrHandoffUnsupported
	}
	f, err := tcpLn.File()
	if err != nil {
		return nil, fmt.Errorf("daemon: dup listener fd: %w", err)
	}
	return f, nil
}

// ClaimInheritedListener adopts InheritListenerFDEnv at process entry before worker pools spawn, closing the raw FD.
func ClaimInheritedListener() (net.Listener, error) {
	raw := strings.TrimSpace(os.Getenv(InheritListenerFDEnv))
	if raw == "" {
		return nil, nil
	}
	_ = os.Unsetenv(InheritListenerFDEnv)
	fd, err := strconv.Atoi(raw)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("daemon: invalid %s=%q", InheritListenerFDEnv, raw)
	}
	f := os.NewFile(uintptr(fd), "proxy-inherited-listener")
	if f == nil {
		return nil, fmt.Errorf("daemon: invalid inherited fd %d", fd)
	}
	ln, err := net.FileListener(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("daemon: adopt listener fd %d: %w", fd, err)
	}
	return ln, nil
}
