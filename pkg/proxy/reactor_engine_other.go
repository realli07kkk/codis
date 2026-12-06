// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

//go:build !linux

package proxy

// reactorEngineSupported reports whether proxy_engine = "reactor" can run here.
// The reactor needs epoll, so every non-Linux platform logs a warning and keeps
// the legacy engine. The reactor core still builds and is exercised by the
// package tests through the portable poller.
func reactorEngineSupported() bool { return false }

// reactorPinCPU is a no-op: there is no per-core reactor on this platform.
func reactorPinCPU(id int) {}
