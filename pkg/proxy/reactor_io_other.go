// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build !linux && !darwin

package proxy

import (
	"net"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// The reactor engine is only selectable on Linux (see reactor_engine_supported
// in the platform files). This file keeps pkg/proxy building on every other
// platform by providing the same primitives, which simply report that raw
// descriptor I/O is unavailable.

func connFD(nc net.Conn) (int, error) {
	return -1, errors.New("reactor: raw descriptor I/O is not supported on this platform")
}

func connSetNonblock(fd int) error {
	return errors.New("reactor: raw descriptor I/O is not supported on this platform")
}

func connRead(fd int, p []byte) (int, error) {
	return 0, errWouldBlock
}

func connWrite(fd int, p []byte) (int, error) {
	return 0, errWouldBlock
}
