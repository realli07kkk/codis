// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"net"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// errWouldBlock is the reactor's "nothing to do right now" signal. It is
// returned by reactorConn.Read/Write instead of blocking, which is what lets
// one goroutine own every socket of a core.
var errWouldBlock = errors.New("reactor: would block")

// reactorConn is one non-blocking socket owned by a reactor. All reads, writes
// and closes of a reactor connection go through this type; the underlying
// net.Conn is only used to obtain (and release) the descriptor, so the Go
// runtime netpoller never sees a blocking operation on it.
type reactorConn struct {
	nc     net.Conn
	fd     int
	closed bool
}

// newReactorConn extracts the raw descriptor of nc and puts the socket into
// non-blocking mode. The descriptor then belongs to the reactor poller.
func newReactorConn(nc net.Conn) (*reactorConn, error) {
	fd, err := connFD(nc)
	if err != nil {
		return nil, err
	}
	if err := connSetNonblock(fd); err != nil {
		return nil, err
	}
	return &reactorConn{nc: nc, fd: fd}, nil
}

// Read reads whatever is available. It returns errWouldBlock when the socket
// has no data and io.EOF when the peer closed.
func (c *reactorConn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return connRead(c.fd, p)
}

// Write writes as much as the socket accepts without blocking.
func (c *reactorConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	return connWrite(c.fd, p)
}

// Close releases the descriptor. The reactor poller must have forgotten the
// descriptor first (Del), otherwise the epoll/kqueue registration would outlive
// the socket.
func (c *reactorConn) Close() error {
	if c.closed {
		return nil
	}
	c.closed = true
	return c.nc.Close()
}
