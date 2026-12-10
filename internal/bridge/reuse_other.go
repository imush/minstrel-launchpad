//go:build !unix

package bridge

import (
	"syscall"
)

// reuseAddr lets the SSDP socket share port 1900 with other UPnP software
// on the same host.
func reuseAddr(_, _ string, c syscall.RawConn) error {
	var serr error
	err := c.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	})
	if err != nil {
		return err
	}
	return serr
}
