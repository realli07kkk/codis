// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
)

// slotStripeCount is a power of two so the session-stripe mapping is one AND.
// 64 stripes cover mainstream multi-core machines without false sharing (see
// slotStripe's padding) and keep the drain scan of blockAndWait cheap.
const slotStripeCount = 64

// slotStripe is one routing in-flight counter. It owns a full 64-byte cache
// line so two sessions on different stripes never bounce the same line.
type slotStripe struct {
	inflight atomic.Int64
	_        [56]byte
}

// slotState is the immutable routing snapshot of one slot. A new snapshot is
// built on the cold path and published with one atomic store; readers only
// ever load it, so every field may be read without a lock.
type slotState struct {
	id            int
	locked        bool
	switched      bool
	backendID     int
	backendBC     *sharedBackendConn
	migrateID     int
	migrateBC     *sharedBackendConn
	replicaGroups [][]*sharedBackendConn
	method        forwardMethod
}

type Slot struct {
	router *Router
	id     int

	// state is the current routing snapshot, published copy-on-write.
	state atomic.Pointer[slotState]

	// stripes account for every request that is using a routing snapshot,
	// per session stripe. blockAndWait drains all of them before it lets a
	// fillSlot release the backend connections the snapshot references.
	stripes [slotStripeCount]slotStripe

	// lockMu serializes the cold-path lock transitions (fillSlot writers and
	// the locked wait). It is never taken on the routing hot path.
	lockMu sync.Mutex

	// unlockC is the channel a request blocked on a locked snapshot waits on.
	// It is published before the locked snapshot and closed when that lock
	// is released, so a waiter always has a channel to block on.
	unlockC atomic.Pointer[chan struct{}]

	// lastEpoch/lastSeq are the accepted Dashboard dispatch version (D4),
	// guarded by Router.mu. lastDispatch is a copy of the accepted payload,
	// used to tell a same-version idempotent replay from a conflicting one.
	// The sentinel-driven SwitchMasters path never touches these fields.
	lastEpoch    int64
	lastSeq      int64
	lastDispatch *models.Slot
}

func (s *Slot) snapshot() *models.Slot {
	st := s.state.Load()
	var m = &models.Slot{
		Id:     st.id,
		Locked: st.locked,

		BackendAddr:        st.backendBC.Addr(),
		BackendAddrGroupId: st.backendID,
		MigrateFrom:        st.migrateBC.Addr(),
		MigrateFromGroupId: st.migrateID,
		ForwardMethod:      st.method.GetId(),

		DispatchEpoch: s.lastEpoch,
		DispatchSeq:   s.lastSeq,
	}
	for i := range st.replicaGroups {
		var group []string
		for _, bc := range st.replicaGroups[i] {
			group = append(group, bc.Addr())
		}
		m.ReplicaGroups = append(m.ReplicaGroups, group)
	}
	return m
}

// stripeFor returns the stripe this request is accounted on. A session always
// maps to the same stripe, so its requests never contend with themselves on
// another core's cache line.
func (s *Slot) stripeFor(r *Request) *slotStripe {
	return &s.stripes[uint64(r.SessionID)&(slotStripeCount-1)]
}

// acquireRoutingSnapshot returns the immutable routing snapshot the request
// must use and leaves it accounted on the session stripe.
//
// The increment happens before the snapshot load on purpose: a reader that
// still loads the pre-lock snapshot has already published its increment, so
// blockAndWait's drain sees it; a reader that loads the locked snapshot backs
// out immediately without ever touching a backend connection.
func (s *Slot) acquireRoutingSnapshot(r *Request) (*slotState, *slotStripe) {
	stripe := s.stripeFor(r)
	var timeout <-chan time.Time
	for {
		stripe.inflight.Add(1)
		if st := s.state.Load(); !st.locked {
			return st, stripe
		}
		stripe.inflight.Add(-1)
		if timeout == nil {
			timeout = time.After(3 * time.Second)
		}
		if c := s.unlockC.Load(); c != nil {
			select {
			case <-*c:
			case <-timeout:
				return nil, nil
			}
		} else {
			runtime.Gosched()
		}
	}
}

var errSlotLocked = errors.New("TRYAGAIN slot is locked")

// inflightTotal sums all stripes. It is only used by the cold path.
func (s *Slot) inflightTotal() int64 {
	var n int64
	for i := range s.stripes {
		n += s.stripes[i].inflight.Load()
	}
	return n
}

// waitInflightDrained spins briefly, then backs off, until no request uses a
// routing snapshot any more.
func (s *Slot) waitInflightDrained() {
	for spin := 0; ; spin++ {
		if s.inflightTotal() == 0 {
			return
		}
		switch {
		case spin < 32:
			runtime.Gosched()
		case spin < 128:
			time.Sleep(10 * time.Microsecond)
		default:
			time.Sleep(time.Millisecond)
		}
	}
}

// blockAndWait is the strong fence of the routing layer. It publishes a locked
// snapshot, then waits until every request that could have obtained the old
// snapshot has finished with it. Only then may the caller release the backend
// connections the old snapshot references.
func (s *Slot) blockAndWait() {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()

	if st := s.state.Load(); !st.locked {
		ch := make(chan struct{})
		s.unlockC.Store(&ch)
		next := *st
		next.locked = true
		s.state.Store(&next)
	} else if s.unlockC.Load() == nil {
		// Defensive: a locked snapshot is always paired with an open channel.
		// Restore the pairing so waiters block instead of spinning.
		ch := make(chan struct{})
		s.unlockC.Store(&ch)
	}
	s.waitInflightDrained()
}

// unblock publishes the new snapshot and wakes every request waiting for the
// slot lock. The caller must have called blockAndWait first.
func (s *Slot) unblock(next *slotState) {
	s.lockMu.Lock()
	defer s.lockMu.Unlock()

	if st := s.state.Load(); !st.locked {
		return
	}
	s.state.Store(next)
	if c := s.unlockC.Swap(nil); c != nil {
		close(*c)
	}
}

func (s *Slot) forward(r *Request, hkey []byte) error {
	st, stripe := s.acquireRoutingSnapshot(r)
	if st == nil {
		return errSlotLocked
	}
	// Arm the stripe so the backend response path releases it exactly once.
	r.SlotStripe = stripe
	queued, err := st.method.forward(s, st, r, hkey)
	if !queued {
		// The request never reached a backend queue (routing error, or a
		// migration wrapper that answered inline): setResponse will not run
		// for it, so release the snapshot here.
		r.SlotStripe = nil
		stripe.inflight.Add(-1)
	}
	return err
}
