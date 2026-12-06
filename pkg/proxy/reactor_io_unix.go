// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build linux || darwin

package proxy

import (
	"io"
	"net"
	"syscall"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// connFD returns the raw descriptor behind nc. The connection must expose one
// (a *net.TCPConn does); the descriptor stays owned by nc.
func connFD(nc net.Conn) (int, error) {
	sc, ok := nc.(syscall.Conn)
	if !ok {
		return -1, errors.New("reactor: connection does not expose a raw descriptor")
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return -1, errors.Trace(err)
	}
	var fd = -1
	if err := raw.Control(func(f uintptr) { fd = int(f) }); err != nil {
		return -1, errors.Trace(err)
	}
	if fd < 0 {
		return -1, errors.New("reactor: connection has no descriptor")
	}
	return fd, nil
}

// connSetNonblock makes the descriptor non-blocking. Go's net package already
// does this for sockets it dials or accepts, so the call is normally a no-op;
// it is kept so a descriptor injected by a test behaves the same way.
func connSetNonblock(fd int) error {
	return errors.Trace(syscall.SetNonblock(fd, true))
}

func connRead(fd int, p []byte) (int, error) {
	for {
		n, err := syscall.Read(fd, p)
		switch {
		case err == nil && n == 0:
			return 0, io.EOF
		case err == nil:
			return n, nil
		case err == syscall.EINTR:
			continue
		case err == syscall.EAGAIN || err == syscall.EWOULDBLOCK:
			return 0, errWouldBlock
		default:
			return 0, errors.Trace(err)
		}
	}
}

func connWrite(fd int, p []byte) (int, error) {
	for {
		n, err := syscall.Write(fd, p)
		switch {
		case err == nil:
			return n, nil
		case err == syscall.EINTR:
			continue
		case err == syscall.EAGAIN || err == syscall.EWOULDBLOCK:
			return 0, errWouldBlock
		default:
			return 0, errors.Trace(err)
		}
	}
}
