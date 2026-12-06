// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build linux

package proxy

import (
	"context"
	"net"
	"syscall"

	"golang.org/x/sys/unix"
)

// reusePortSupported reports whether SO_REUSEPORT applies to the socket type a
// proto_type names. Unix sockets have no port to share, so they keep the plain
// net.Listen behavior.
func reusePortSupported(proto string) bool {
	switch proto {
	case "tcp", "tcp4", "tcp6":
		return true
	default:
		return false
	}
}

// listenProxy creates the proxy listener. On Linux a TCP listener sets
// SO_REUSEPORT before bind, so another process (or a rolling restart) can bind
// the very same address. The proto/address semantics are unchanged: anything
// other than a TCP proto_type goes through plain net.Listen, and a failed
// setsockopt fails the listen instead of silently degrading.
func listenProxy(proto, addr string) (net.Listener, error) {
	if !reusePortSupported(proto) {
		return net.Listen(proto, addr)
	}
	lc := net.ListenConfig{
		Control: func(_, _ string, c syscall.RawConn) error {
			var sockErr error
			if err := c.Control(func(fd uintptr) {
				sockErr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
			}); err != nil {
				return err
			}
			return sockErr
		},
	}
	return lc.Listen(context.Background(), proto, addr)
}
