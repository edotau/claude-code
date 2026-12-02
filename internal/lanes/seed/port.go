package seed

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"net"
	"syscall"
)

const (
	portBase  = 20000
	portSpan  = 20000
	portSteps = 64
)

// AllocatePort selects a free TCP port in [20000, 40000) hashed from repoPath and laneName, probing up to 64 steps.
func AllocatePort(repoPath, laneName string) (int, error) {
	start := portBase + int(fnv32a(repoPath+":"+laneName)%portSpan)
	var lc net.ListenConfig
	var lastErr error
	for step := range portSteps {
		port := portBase + (start-portBase+step)%portSpan
		ln, err := lc.Listen(context.Background(), "tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			_ = ln.Close()
			return port, nil
		}
		lastErr = err
		if !errors.Is(err, syscall.EADDRINUSE) {
			return 0, err
		}
	}
	return 0, fmt.Errorf("no free port in %d steps from %d: %w", portSteps, start, lastErr)
}

// fnv32a computes the 32-bit FNV-1a hash of s.
func fnv32a(s string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(s))
	return h.Sum32()
}
