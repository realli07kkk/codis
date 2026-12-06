// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"testing"
	"unsafe"
)

// backendQueueCacheLine is the line size the padding in backendQueue targets.
// It matches the pattern already used by slotStripe (slots.go) and
// RequestChan (request.go): one contended counter per 64-byte line.
const backendQueueCacheLine = 64

// backendQueueLine returns the cache-line index of off, relative to the start
// of the struct.
func backendQueueLine(off uintptr) uintptr { return off / backendQueueCacheLine }

// TestBackendQueueCountersOnSeparateCacheLines locks the GAP-4 layout: the
// producers' enqueuePos and the single consumer's dequeuePos must not share a
// cache line, or every enqueue/dequeue pair bounces the line between cores.
func TestBackendQueueCountersOnSeparateCacheLines(t *testing.T) {
	var q backendQueue

	if got := unsafe.Sizeof(q.enqueuePos); got != 8 {
		t.Fatalf("atomic.Uint64 size = %d, want 8; the pad sizes below assume it", got)
	}
	enq := unsafe.Offsetof(q.enqueuePos)
	deq := unsafe.Offsetof(q.dequeuePos)

	if deq <= enq {
		t.Fatalf("dequeuePos offset %d is not after enqueuePos offset %d", deq, enq)
	}
	if dist := deq - enq; dist < backendQueueCacheLine {
		t.Fatalf("enqueuePos..dequeuePos distance = %d bytes, want >= %d (shared cache line)", dist, backendQueueCacheLine)
	}
	// Exactly one padded line apart: the 8-byte counter plus a 56-byte pad.
	if dist := deq - enq; dist != backendQueueCacheLine {
		t.Fatalf("enqueuePos..dequeuePos distance = %d bytes, want exactly %d", dist, backendQueueCacheLine)
	}
}

// TestBackendQueueRingMetadataOutsideCounterLines locks the second half of the
// layout: mask and nodes are read by both the producers and the consumer, so
// they must live outside the lines the two counters write. Sharing a line with
// enqueuePos (the pre-fix layout put them at offsets 0..31, with enqueuePos at
// 32) meant every producer CAS evicted the metadata the consumer was reading.
func TestBackendQueueRingMetadataOutsideCounterLines(t *testing.T) {
	var q backendQueue

	enq := unsafe.Offsetof(q.enqueuePos)
	deq := unsafe.Offsetof(q.dequeuePos)
	mask := unsafe.Offsetof(q.mask)
	nodes := unsafe.Offsetof(q.nodes)

	for _, field := range []struct {
		name string
		off  uintptr
	}{{"mask", mask}, {"nodes", nodes}} {
		if line, counterLine := backendQueueLine(field.off), backendQueueLine(enq); line == counterLine {
			t.Fatalf("%s at offset %d shares cache line %d with enqueuePos at offset %d", field.name, field.off, line, enq)
		}
		if line, counterLine := backendQueueLine(field.off), backendQueueLine(deq); line == counterLine {
			t.Fatalf("%s at offset %d shares cache line %d with dequeuePos at offset %d", field.name, field.off, line, deq)
		}
	}

	// The metadata sits directly after dequeuePos's padded line.
	if want := deq + backendQueueCacheLine; mask != want {
		t.Fatalf("mask offset = %d, want %d (first byte after dequeuePos's line)", mask, want)
	}
	if nodes <= mask {
		t.Fatalf("nodes offset %d is not after mask offset %d", nodes, mask)
	}
	// mask and nodes are both read-only after construction, so they may share
	// a line; what matters is that the line belongs to neither counter.
	if backendQueueLine(nodes) != backendQueueLine(mask) {
		t.Fatalf("mask (line %d) and nodes (line %d) are on different lines; the metadata should stay together",
			backendQueueLine(mask), backendQueueLine(nodes))
	}
	if size, want := unsafe.Sizeof(q), nodes+unsafe.Sizeof(q.nodes); size != want {
		t.Fatalf("backendQueue size = %d bytes, want %d (no trailing padding)", size, want)
	}
}

// TestBackendQueueStillFunctionsAfterPadding keeps the layout change honest:
// the ring still round-trips requests at every capacity.
func TestBackendQueueStillFunctionsAfterPadding(t *testing.T) {
	for _, capacity := range []int{2, 8, backendInputQueueSize} {
		q := newBackendQueue(capacity)
		n := int(q.mask) + 1
		reqs := make([]*Request, n)
		for i := range reqs {
			reqs[i] = &Request{}
			if pos, ok := q.tryEnqueue(reqs[i]); !ok || pos != uint64(i) {
				t.Fatalf("capacity %d: enqueue %d = (%d, %v)", capacity, i, pos, ok)
			}
		}
		if !q.full() {
			t.Fatalf("capacity %d: queue is not full after %d entries (len=%d)", capacity, n, q.length())
		}
		if _, ok := q.tryEnqueue(&Request{}); ok {
			t.Fatalf("capacity %d: enqueue past capacity succeeded", capacity)
		}
		for i := 0; i < n; i++ {
			got, ok := q.tryDequeue()
			if !ok || got != reqs[i] {
				t.Fatalf("capacity %d: dequeue %d = (%p, %v), want %p", capacity, i, got, ok, reqs[i])
			}
		}
		if _, ok := q.tryDequeue(); ok {
			t.Fatalf("capacity %d: dequeue from an empty queue succeeded", capacity)
		}
	}
}
