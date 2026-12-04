//go:build !darwin && !linux

package proc

import (
	"fmt"
	"net"
	"runtime"
)

func PeerUID(conn *net.UnixConn) (int, error) {
	return -1, fmt.Errorf("peer credentials unsupported on %s", runtime.GOOS)
}
