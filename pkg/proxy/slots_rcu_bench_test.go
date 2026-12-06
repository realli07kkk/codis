// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"sync"
	"sync/atomic"
	"testing"
)

// legacyRoutingSlot freezes the pre-P2 per-request routing critical section so
// the benchmark can keep measuring the old path after the refactor:
//
//	forwardSync.Forward: s.lock.RLock(); process(); s.lock.RUnlock()
//	process:             reads backend/migrate/replicaGroups and does refs.Add(1)
//	setResponse:         refs.Done()
//
// The backend pointer is kept non-nil so the measured work is exactly the
// snapshot read plus the ref tracking, without branching on slot state.
type legacyRoutingSlot struct {
	lock struct {
		hold bool
		sync.RWMutex
	}
	refs sync.WaitGroup

	backend struct{ bc *sharedBackendConn }
	migrate struct{ bc *sharedBackendConn }
}

func (s *legacyRoutingSlot) route() {
	s.lock.RLock()
	bc := s.backend.bc
	s.refs.Add(1)
	s.lock.RUnlock()

	_ = bc

	s.refs.Done()
}

// BenchmarkRoutingSnapshotLegacy measures the old RWMutex + WaitGroup routing
// critical section with a single goroutine.
func BenchmarkRoutingSnapshotLegacy(b *testing.B) {
	s := &legacyRoutingSlot{}
	s.backend.bc = &sharedBackendConn{}
	b.ReportAllocs()
	for b.Loop() {
		s.route()
	}
}

// BenchmarkRoutingSnapshotLegacyParallel measures the same critical section
// with every P racing on one RWMutex, which is what made it scale badly.
func BenchmarkRoutingSnapshotLegacyParallel(b *testing.B) {
	s := &legacyRoutingSlot{}
	s.backend.bc = &sharedBackendConn{}
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s.route()
		}
	})
}

var benchRouteStateSink *slotState

func benchmarkRoutingSlot() (*Router, *Slot, *Request) {
	router := NewRouter(newProxyConfig())
	slot := &router.slots[0]
	// Make the measured work identical to the legacy benchmark: one snapshot
	// read plus the stripe accounting, no routing branch on a nil backend.
	slot.state.Store(&slotState{
		id:        0,
		backendBC: &sharedBackendConn{owner: &sharedBackendConnPool{}, refcnt: 1},
		method:    &forwardSync{},
	})
	return router, slot, &Request{SessionID: 1}
}

// BenchmarkRoutingSnapshotRCU measures the P2 hot path: per-stripe in-flight
// increment, immutable snapshot load, decrement.
func BenchmarkRoutingSnapshotRCU(b *testing.B) {
	router, slot, r := benchmarkRoutingSlot()
	defer router.Close()
	b.ReportAllocs()
	for b.Loop() {
		st, stripe := slot.acquireRoutingSnapshot(r)
		benchRouteStateSink = st
		stripe.inflight.Add(-1)
	}
}

// BenchmarkRoutingSnapshotRCUParallel measures the same hot path with every P
// on its own session stripe, which is the production access pattern.
func BenchmarkRoutingSnapshotRCUParallel(b *testing.B) {
	router, slot, _ := benchmarkRoutingSlot()
	defer router.Close()
	var seq atomic.Int64
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		r := &Request{SessionID: seq.Add(1)}
		var sink *slotState
		for pb.Next() {
			st, stripe := slot.acquireRoutingSnapshot(r)
			sink = st
			stripe.inflight.Add(-1)
		}
		_ = sink
	})
}
