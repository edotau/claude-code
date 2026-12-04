//go:build darwin

package proc

import (
	"errors"
	"fmt"
	"net"
	"syscall"
	"unsafe"
)

// Darwin's LOCAL_PEERCRED ABI uses a versioned xucred with 16 advisory group IDs.
type xucred struct {
	version uint32
	uid     uint32
	ngroups int16
	padding uint16
	groups  [16]uint32
}

func PeerUID(conn *net.UnixConn) (int, error) {
	if conn == nil {
		return -1, errors.New("peer UID: nil Unix connection")
	}
	raw, err := conn.SyscallConn()
	if err != nil {
		return -1, fmt.Errorf("peer UID descriptor: %w", err)
	}
	uid := -1
	var credentialErr error
	err = raw.Control(func(fd uintptr) { uid, credentialErr = darwinPeerUID(fd) })
	if err != nil {
		return -1, fmt.Errorf("peer UID control: %w", err)
	}
	if credentialErr != nil {
		return -1, fmt.Errorf("peer UID credentials: %w", credentialErr)
	}
	return uid, nil
}

func darwinPeerUID(fd uintptr) (int, error) {
	const solLocal, localPeercred = 0, 0x001
	var credential xucred
	length := uint32(unsafe.Sizeof(credential))
	_, _, errno := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, solLocal, localPeercred,
		uintptr(unsafe.Pointer(&credential)), uintptr(unsafe.Pointer(&length)), 0)
	if errno != 0 {
		return -1, errno
	}
	if length != uint32(unsafe.Sizeof(credential)) || credential.version != 0 {
		return -1, fmt.Errorf("unsupported xucred layout: length %d, version %d", length, credential.version)
	}
	return int(credential.uid), nil
}
