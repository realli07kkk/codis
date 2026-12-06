// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build linux

package proxy

import (
	"runtime"

	"golang.org/x/sys/unix"
)

// reactorEngineSupported reports whether proxy_engine = "reactor" can run here.
// The reactor needs epoll and per-core descriptor ownership, so it is Linux
// only; every other platform logs a warning and keeps the legacy engine.
func reactorEngineSupported() bool {
	return runtime.GOOS == "linux"
}

// reactorPinCPU pins the calling (locked) OS thread to one CPU, best effort.
// Failing to pin is not fatal: the reactor still owns its own descriptors and
// makes progress on whatever core the scheduler gives it.
func reactorPinCPU(id int) {
	// GOMAXPROCS can exceed the number of CPUs (GOMAXPROCS is settable); fold
	// the id so the affinity mask always names a real CPU.
	if n := runtime.NumCPU(); n > 0 {
		id = ((id % n) + n) % n
	}
	var set unix.CPUSet
	set.Set(id)
	_ = unix.SchedSetaffinity(0, &set)
}
