// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build !linux

package proxy

// newPlatformPoller returns the portable poller. The reactor engine itself is
// only selectable on Linux, so on every other platform this poller is used by
// the reactor tests (which drive the identical engine) and never by a
// production proxy.
func newPlatformPoller() (reactorPoller, error) {
	return newProbePoller(), nil
}
