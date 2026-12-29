//go:build linux

package pgdoc

import (
	"strings"
	"syscall"
	"time"
)

// tcpUserTimeout is TCP_USER_TIMEOUT of linux/tcp.h, the same number on every architecture. The syscall package
// names it on some of them only.
const tcpUserTimeout = 0x12

// userTimeout sets, before a TCP socket connects, how long data it sent may stay unacknowledged. Keepalive alone does
// not cover that case: it is silent while sent data waits for its acknowledgement.
func userTimeout(d time.Duration) func(network, address string, c syscall.RawConn) error {
	return func(network, _ string, c syscall.RawConn) error {
		if !strings.HasPrefix(network, "tcp") { // a Unix socket
			return nil
		}
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_TCP, tcpUserTimeout, int(d.Milliseconds()))
		}); err != nil {
			return err
		}
		return serr
	}
}
