// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build !linux

package proxy

import "net"

// listenProxy creates the proxy listener with the platform default semantics.
// SO_REUSEPORT is only set on Linux; everywhere else this is exactly
// net.Listen(proto, addr), byte for byte.
func listenProxy(proto, addr string) (net.Listener, error) {
	return net.Listen(proto, addr)
}
