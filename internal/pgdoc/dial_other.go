//go:build !linux

package pgdoc

import (
	"syscall"
	"time"
)

// userTimeout: no TCP_USER_TIMEOUT here, the keepalive is what remains.
func userTimeout(time.Duration) func(network, address string, c syscall.RawConn) error { return nil }
