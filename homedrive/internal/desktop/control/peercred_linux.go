package control

import (
	"fmt"
	"net"
	"syscall"
)

// peerUID returns the UID of the process on the other end of c (SO_PEERCRED).
func peerUID(c *net.UnixConn) (uint32, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, fmt.Errorf("control: peer credentials: %w", err)
	}
	var cred *syscall.Ucred
	var serr error
	if err := raw.Control(func(fd uintptr) {
		cred, serr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED) //nolint:gosec // fd fits in int
	}); err != nil {
		return 0, fmt.Errorf("control: peer credentials: %w", err)
	}
	if serr != nil {
		return 0, fmt.Errorf("control: SO_PEERCRED: %w", serr)
	}
	return cred.Uid, nil
}
