//go:build !linux

package control

import (
	"errors"
	"net"
)

// peerUID is unavailable off Linux (desktop mode only runs on Linux; this
// keeps `make build-mac` compiling). The 0700 runtime dir and 0600 socket
// still apply there.
func peerUID(*net.UnixConn) (uint32, error) {
	return 0, errors.New("control: SO_PEERCRED not supported on this platform")
}
