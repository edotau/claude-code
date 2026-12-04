//go:build linux

package proc

import (
	"errors"
	"fmt"
	"net"
	"syscall"
)

func PeerUID(conn *net.UnixConn) (int, error) {
	if conn == nil {
		return -1, errors.New("peer UID: nil Unix connection")
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return -1, fmt.Errorf("peer UID descriptor: %w", err)
	}
	var credential *syscall.Ucred
	var credentialErr error
	err = raw.Control(func(fd uintptr) {
		credential, credentialErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if err != nil {
		return -1, fmt.Errorf("peer UID control: %w", err)
	}
	if credentialErr != nil {
		return -1, fmt.Errorf("peer UID credentials: %w", credentialErr)
	}
	return int(credential.Uid), nil
}
