//go:build unix

package bridge

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// reuseAddr lets the SSDP socket share port 1900 with other UPnP software
// on the same host (a media server, another control point).
func reuseAddr(_, _ string, c syscall.RawConn) error {
	var serr error
	err := c.Control(func(fd uintptr) {
		serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
		if serr == nil {
			serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		}
	})
	if err != nil {
		return err
	}
	return serr
}
