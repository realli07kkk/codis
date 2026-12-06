// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"runtime/debug"
	"sync/atomic"
	"testing"
)

// TestRawBufferReleaseReturnsSlabToPool proves the half of the buffer contract
// that a long-lived holder depends on: releasing the last reference of a small
// frame hands its pooled slab back. A store/expire cycle that creates one
// buffer per cached value therefore cannot leak 4 KiB blocks even though the
// frame bytes are not GC managed.
//
// The measurement counts how many slabs the pool has to create while buffers
// are borrowed and released over and over. If Release never reached the pool,
// every round would create one slab per buffer.
func TestRawBufferReleaseReturnsSlabToPool(t *testing.T) {
	const (
		concurrent = 32
		rounds     = 8
	)

	// sync.Pool drops its contents at a GC, which would force fresh slabs and
	// mask a missing Put; keep the collector away for the measurement.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))

	// Count creations through the pool's New hook. Only that one func field is
	// replaced, and the test is the only goroutine using the pool.
	origNew := rawSlabPool.New
	var created atomic.Int64
	rawSlabPool.New = func() any {
		created.Add(1)
		b := make([]byte, rawSlabSize)
		return &b
	}
	defer func() { rawSlabPool.New = origNew }()

	frame := []byte("$3\r\nabc\r\n")
	for round := 0; round < rounds; round++ {
		buffers := make([]*RawBuffer, concurrent)
		for i := range buffers {
			buffers[i] = NewRawBuffer(frame)
			if buffers[i].slab == nil {
				t.Fatalf("round %d: a frame smaller than the slab size did not borrow a pooled slab", round)
			}
		}
		for i, b := range buffers {
			if !b.Release() {
				t.Fatalf("round %d: buffer %d did not reach the last reference", round, i)
			}
		}
	}

	// A leaking release path would create rounds*concurrent = 256 slabs. The
	// bound is deliberately loose because the race detector randomly drops a
	// quarter of every Put, so some rounds legitimately have to allocate.
	if got := created.Load(); got > 4*concurrent {
		t.Fatalf("%d slabs created over %d rounds of %d buffers: released slabs never reached the pool",
			got, rounds, concurrent)
	}

	// A frame that outgrows the slab gets its own allocation, not a pooled
	// block; releasing it must not put a foreign slice into the pool.
	before := created.Load()
	big := NewRawBuffer(make([]byte, rawSlabSize+1))
	if big.slab != nil {
		t.Fatalf("a frame of %d bytes borrowed a %d-byte slab", rawSlabSize+1, rawSlabSize)
	}
	if !big.Release() {
		t.Fatal("the large frame did not release cleanly")
	}
	if got := created.Load(); got != before {
		t.Fatalf("the large frame asked the slab pool for a block (created %d -> %d)", before, got)
	}
}
