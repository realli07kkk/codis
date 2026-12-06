// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/unsafe2"
)

// withProxyOffheapBudget forces unsafe2 to hand out off-heap connection
// buffers, so OffheapBytes really accounts for the read/write slices of a Conn.
func withProxyOffheapBudget(t *testing.T) {
	t.Helper()
	old := unsafe2.MaxOffheapBytes()
	unsafe2.SetMaxOffheapBytes(1 << 30)
	t.Cleanup(func() { unsafe2.SetMaxOffheapBytes(old) })
}

func waitOffheapBack(t *testing.T, base int64) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		got := unsafe2.OffheapBytes()
		if got == base {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("off-heap bytes = %d, want the baseline %d (a buffer was leaked)", got, base)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestSessionStartBeginsBothSidesBeforeGoroutines pins the fix for the
// heap-off-heap use-after-free: Start must mark the read side and the write side
// as started before either goroutine exists. If a Begin* call lives inside its
// goroutine, the side that exits first calls Conn.Close() while the other side
// has not been marked yet, Close frees that side's buffer, and the late
// goroutine then writes into freed C memory.
//
// The scheduler is pinned to one P and Close is called immediately after Start,
// so neither goroutine can have run in between: the assertion depends only on
// Start's own ordering, not on a race.
func TestSessionStartBeginsBothSidesBeforeGoroutines(t *testing.T) {
	withProxyOffheapBudget(t)

	oldProcs := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(oldProcs)

	backend := newKVBackend().serve(t)
	cfg := newProxyConfig()
	cfg.BackendNumberDatabases = 1
	router := newAggRouter(t, cfg, []string{backend.Addr()})

	base := unsafe2.OffheapBytes()
	client, server := net.Pipe()
	defer client.Close()
	s := NewSession(server, cfg)
	allocated := unsafe2.OffheapBytes() - base
	if allocated <= 0 {
		t.Skipf("connection buffers are not off-heap (allocated %d bytes), the accounting cannot prove ownership", allocated)
	}

	s.Start(router)

	// Start has returned and no session goroutine ran yet. Both sides belong to
	// goroutines that are about to use them, so Close must keep both buffers.
	if err := s.Conn.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := unsafe2.OffheapBytes() - base; got != allocated {
		t.Fatalf("Close released %d of %d off-heap buffer bytes whose goroutines had not started yet; "+
			"BeginReader/BeginWriter must run before the goroutines are launched",
			allocated-got, allocated)
	}

	// Unblock the reader and the writer: each must release its own side.
	client.Close()
	waitOffheapBack(t, base)
}

// TestSessionReaderExitReleasesBuffers is the lifecycle half of the same
// invariant: a session whose reader exits immediately (the client vanished)
// must not write into a released buffer and must give both off-heap buffers
// back.
func TestSessionReaderExitReleasesBuffers(t *testing.T) {
	withProxyOffheapBudget(t)

	backend := newKVBackend().serve(t)
	cfg := newProxyConfig()
	cfg.BackendNumberDatabases = 1
	router := newAggRouter(t, cfg, []string{backend.Addr()})

	base := unsafe2.OffheapBytes()
	for i := 0; i < 50; i++ {
		client, server := net.Pipe()
		s := NewSession(server, cfg)
		s.Start(router)
		// The client disappears at once: the reader hits EOF and closes the
		// connection while the writer is starting up.
		client.Close()
		waitOffheapBack(t, base)
		server.Close()
	}
}
