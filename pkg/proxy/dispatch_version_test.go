// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"net"
	"strings"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
)

func testRouter(t *testing.T) *Router {
	t.Helper()
	r := NewRouter(newProxyConfig())
	t.Cleanup(func() { r.Close() })
	return r
}

func mustErrorPrefix(t *testing.T, err error, prefix string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected a %s error, got nil", prefix)
	}
	if !strings.Contains(err.Error(), prefix+":") {
		t.Fatalf("error = %q, want token %q", err.Error(), prefix)
	}
}

func mustNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// refusedAddr returns a loopback address nobody listens on, so the backend
// conn machinery never dials successfully during a unit test.
func refusedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// TestDispatchVersionPrepareTimeoutRollbackRejectsLatePrepared is acceptance
// path 1: Prepared -> timeout -> Preparing rollback -> late Prepared is
// rejected by the per-slot sequence, leaving the rollback routing in place.
func TestDispatchVersionPrepareTimeoutRollbackRejectsLatePrepared(t *testing.T) {
	r := testRouter(t)
	const sid = 7
	const epoch = 100

	source := refusedAddr(t)
	target := refusedAddr(t)

	prepared := &models.Slot{
		Id: sid, Locked: true,
		BackendAddr: target, BackendAddrGroupId: 2,
		DispatchEpoch: epoch, DispatchSeq: 10,
	}
	rollback := &models.Slot{
		Id: sid, Locked: false,
		BackendAddr: source, BackendAddrGroupId: 1,
		DispatchEpoch: epoch, DispatchSeq: 11,
	}

	mustNoError(t, r.FillSlot(prepared))
	mustNoError(t, r.FillSlot(rollback))

	slot := r.GetSlot(sid)
	if slot.BackendAddr != source || slot.Locked {
		t.Fatalf("after rollback slot = %+v, want backend %s unlocked", slot, source)
	}

	// The Prepared dispatch was emitted before the rollback in the same
	// tenure, so it is now stale for this slot.
	mustErrorPrefix(t, r.FillSlot(prepared), errStaleSeqPrefix)

	slot = r.GetSlot(sid)
	if slot.BackendAddr != source || slot.Locked {
		t.Fatalf("late Prepared changed routing: %+v", slot)
	}
	if r.slots[sid].lastSeq != 11 {
		t.Fatalf("slot lastSeq = %d, want 11", r.slots[sid].lastSeq)
	}
	if r.proxyMaxEpoch != epoch {
		t.Fatalf("proxyMaxEpoch = %d, want %d", r.proxyMaxEpoch, epoch)
	}
}

// TestDispatchVersionGroupOnlyChangeUnderNewVersion is acceptance path 2's
// proxy half: a group-only change carries the same slot mapping but a new
// dispatch version, so the routing updates and a late old dispatch is
// rejected. The topom half (no slot KV write) lives in
// pkg/topom/topom_dispatch_version_test.go.
func TestDispatchVersionGroupOnlyChangeUnderNewVersion(t *testing.T) {
	r := testRouter(t)
	const sid = 9
	const epoch = 100

	oldMaster := refusedAddr(t)
	newMaster := refusedAddr(t)

	before := &models.Slot{
		Id: sid, BackendAddr: oldMaster, BackendAddrGroupId: 1,
		DispatchEpoch: epoch, DispatchSeq: 1,
	}
	after := &models.Slot{
		Id: sid, BackendAddr: newMaster, BackendAddrGroupId: 1,
		DispatchEpoch: epoch, DispatchSeq: 2,
	}

	mustNoError(t, r.FillSlot(before))
	mustNoError(t, r.FillSlot(after))
	if got := r.GetSlot(sid).BackendAddr; got != newMaster {
		t.Fatalf("backend after group-only change = %s, want %s", got, newMaster)
	}

	mustErrorPrefix(t, r.FillSlot(before), errStaleSeqPrefix)
	if got := r.GetSlot(sid).BackendAddr; got != newMaster {
		t.Fatalf("late old dispatch changed backend to %s", got)
	}
}

// TestDispatchVersionProxyEpochBlocksOldTenureForUntouchedSlot is acceptance
// path 3: once a new-tenure dispatch has taken effect on slot 1, the old
// tenure cannot overwrite slot 2 even though slot 2 still carries no version.
func TestDispatchVersionProxyEpochBlocksOldTenureForUntouchedSlot(t *testing.T) {
	r := testRouter(t)

	newAddr := refusedAddr(t)
	oldAddr := refusedAddr(t)

	mustNoError(t, r.FillSlot(&models.Slot{
		Id: 1, BackendAddr: newAddr, DispatchEpoch: 200, DispatchSeq: 1,
	}))

	mustErrorPrefix(t, r.FillSlot(&models.Slot{
		Id: 2, BackendAddr: oldAddr, DispatchEpoch: 100, DispatchSeq: 999,
	}), errStaleEpochPrefix)

	if got := r.GetSlot(2).BackendAddr; got != "" {
		t.Fatalf("slot 2 was overwritten by the old tenure: %s", got)
	}
	if r.slots[2].lastEpoch != 0 || r.slots[2].lastSeq != 0 {
		t.Fatalf("slot 2 watermark moved: (%d,%d)", r.slots[2].lastEpoch, r.slots[2].lastSeq)
	}

	// A whole old-tenure batch is rejected in full.
	mustErrorPrefix(t, r.FillSlots([]*models.Slot{
		{Id: 2, BackendAddr: oldAddr, DispatchEpoch: 100, DispatchSeq: 1000},
		{Id: 3, BackendAddr: oldAddr, DispatchEpoch: 100, DispatchSeq: 1000},
	}), errStaleEpochPrefix)
	if r.GetSlot(2).BackendAddr != "" || r.GetSlot(3).BackendAddr != "" {
		t.Fatalf("old-tenure batch was partially applied")
	}
}

// TestDispatchVersionIdempotentReplayAndConflict is acceptance path 4.
func TestDispatchVersionIdempotentReplayAndConflict(t *testing.T) {
	r := testRouter(t)
	const sid = 0
	addrA := refusedAddr(t)
	addrB := refusedAddr(t)

	original := &models.Slot{
		Id: sid, BackendAddr: addrA, BackendAddrGroupId: 1,
		DispatchEpoch: 5, DispatchSeq: 1,
	}
	mustNoError(t, r.FillSlot(original))

	// Same version, same normalized payload: idempotent success.
	replay := *original
	mustNoError(t, r.FillSlot(&replay))
	if got := r.GetSlot(sid).BackendAddr; got != addrA {
		t.Fatalf("idempotent replay changed backend: %s", got)
	}

	// Same version, different payload: conflict.
	conflict := *original
	conflict.BackendAddr = addrB
	mustErrorPrefix(t, r.FillSlot(&conflict), errDispatchConflictPrefix)
	if got := r.GetSlot(sid).BackendAddr; got != addrA {
		t.Fatalf("conflicting dispatch changed backend: %s", got)
	}
}

// TestDispatchVersionUnversionedAllowedUntilWatermark covers compatibility
// requirement 7 and acceptance path 5 (unversioned anti-bypass over HTTP).
func TestDispatchVersionUnversionedAllowedUntilWatermark(t *testing.T) {
	p, addr := openProxy(t)
	defer p.Close()

	c := NewApiClient(addr)
	c.SetXAuth(config.ProductName, config.ProductAuth, p.Model().Token)

	// No watermark yet: an unversioned push (local --fillslots / old
	// Dashboard) is accepted.
	mustNoError(t, c.FillSlots(&models.Slot{Id: 1, BackendAddr: "127.0.0.1:7001"}))

	// Establish a versioned watermark.
	mustNoError(t, c.FillSlots(&models.Slot{
		Id: 0, BackendAddr: "127.0.0.1:7002", DispatchEpoch: 9, DispatchSeq: 1,
	}))

	// From now on unversioned HTTP FillSlots is rejected.
	mustErrorPrefix(t, c.FillSlots(&models.Slot{Id: 2, BackendAddr: "127.0.0.1:7003"}), errStaleEpochPrefix)

	slots, err := c.Slots()
	mustNoError(t, err)
	if slots[2].BackendAddr != "" {
		t.Fatalf("unversioned request bypassed the watermark: %s", slots[2].BackendAddr)
	}
	if slots[1].BackendAddr != "127.0.0.1:7001" {
		t.Fatalf("pre-watermark unversioned routing was lost: %s", slots[1].BackendAddr)
	}
}

// TestDispatchVersionRaisedTenureRecoveryRejectsOldHighVersion is acceptance
// path 6: after a tenure with a strictly higher epoch completes a full sync,
// a late request carrying the old tenure's (higher seq) version is rejected.
func TestDispatchVersionRaisedTenureRecoveryRejectsOldHighVersion(t *testing.T) {
	r := testRouter(t)

	oldAddr := refusedAddr(t)
	newAddr := refusedAddr(t)

	// Old tenure, far ahead in sequence.
	const oldEpoch = 100
	mustNoError(t, r.FillSlot(&models.Slot{
		Id: 0, BackendAddr: oldAddr, DispatchEpoch: oldEpoch, DispatchSeq: 50,
	}))

	// New tenure established by snapshot restore with --bump-revision: a
	// strictly higher CreateRevision, then a full sync of every slot.
	const newEpoch = 150
	mustNoError(t, r.FillSlots([]*models.Slot{
		{Id: 0, BackendAddr: newAddr, DispatchEpoch: newEpoch, DispatchSeq: 1},
		{Id: 2, BackendAddr: newAddr, DispatchEpoch: newEpoch, DispatchSeq: 1},
	}))
	if r.proxyMaxEpoch != newEpoch {
		t.Fatalf("proxyMaxEpoch = %d, want %d", r.proxyMaxEpoch, newEpoch)
	}

	// A late old-tenure request, even with a higher seq, is stale by epoch.
	mustErrorPrefix(t, r.FillSlot(&models.Slot{
		Id: 1, BackendAddr: oldAddr, DispatchEpoch: oldEpoch, DispatchSeq: 51,
	}), errStaleEpochPrefix)
	mustErrorPrefix(t, r.FillSlot(&models.Slot{
		Id: 0, BackendAddr: oldAddr, DispatchEpoch: oldEpoch, DispatchSeq: 51,
	}), errStaleEpochPrefix)

	if got := r.GetSlot(1).BackendAddr; got != "" {
		t.Fatalf("late old-tenure request reached slot 1: %s", got)
	}
	if got := r.GetSlot(0).BackendAddr; got != newAddr {
		t.Fatalf("late old-tenure request reverted slot 0: %s", got)
	}
}

// TestDispatchVersionMixedEpochBatchRejectsWholeBatch pins the D4 Level-1
// contract: the tenure check is a WHOLE-BATCH gate that runs before any slot is
// applied, so a batch mixing tenures is rejected with zero partial effect --
// regardless of the order the slots appear in. Applying an earlier slot would
// otherwise raise proxyMaxEpoch and let a stale slot of the same batch through.
func TestDispatchVersionMixedEpochBatchRejectsWholeBatch(t *testing.T) {
	newAddr := refusedAddr(t)
	oldAddr := refusedAddr(t)

	cases := []struct {
		name  string
		batch []*models.Slot
	}{
		{"newer-first", []*models.Slot{
			{Id: 0, BackendAddr: newAddr, DispatchEpoch: 10, DispatchSeq: 1},
			{Id: 1, BackendAddr: oldAddr, DispatchEpoch: 5, DispatchSeq: 999},
		}},
		{"older-first", []*models.Slot{
			{Id: 1, BackendAddr: oldAddr, DispatchEpoch: 5, DispatchSeq: 1},
			{Id: 0, BackendAddr: newAddr, DispatchEpoch: 10, DispatchSeq: 1},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := testRouter(t)
			mustErrorPrefix(t, r.FillSlots(c.batch), errStaleEpochPrefix)

			// Zero partial effect: neither slot is applied, the watermark does
			// not move, and no per-slot watermark is recorded.
			for _, sid := range []int{0, 1} {
				if got := r.GetSlot(sid).BackendAddr; got != "" {
					t.Fatalf("slot %d was applied despite the batch rejection: %q", sid, got)
				}
				if slot := &r.slots[sid]; slot.lastEpoch != 0 || slot.lastSeq != 0 {
					t.Fatalf("slot %d watermark moved: (%d,%d)", sid, slot.lastEpoch, slot.lastSeq)
				}
			}
			if r.proxyMaxEpoch != 0 {
				t.Fatalf("proxyMaxEpoch = %d, want 0 (nothing applied)", r.proxyMaxEpoch)
			}
		})
	}

	// A batch mixing tenures against an already-raised watermark is also
	// rejected as a whole.
	t.Run("against-raised-watermark", func(t *testing.T) {
		r := testRouter(t)
		mustNoError(t, r.FillSlots([]*models.Slot{
			{Id: 2, BackendAddr: oldAddr, DispatchEpoch: 5, DispatchSeq: 1},
		}))
		if r.proxyMaxEpoch != 5 {
			t.Fatalf("setup: proxyMaxEpoch = %d, want 5", r.proxyMaxEpoch)
		}
		mustErrorPrefix(t, r.FillSlots([]*models.Slot{
			{Id: 0, BackendAddr: newAddr, DispatchEpoch: 10, DispatchSeq: 1},
			{Id: 1, BackendAddr: oldAddr, DispatchEpoch: 2, DispatchSeq: 1},
		}), errStaleEpochPrefix)
		if got := r.GetSlot(0).BackendAddr; got != "" {
			t.Fatalf("newer-epoch slot 0 was applied despite the batch rejection: %q", got)
		}
		if r.proxyMaxEpoch != 5 {
			t.Fatalf("proxyMaxEpoch = %d, want 5 (unchanged)", r.proxyMaxEpoch)
		}
	})

	// A uniform batch is still applied in full.
	t.Run("uniform-batch-applies", func(t *testing.T) {
		r := testRouter(t)
		mustNoError(t, r.FillSlots([]*models.Slot{
			{Id: 0, BackendAddr: newAddr, DispatchEpoch: 10, DispatchSeq: 1},
			{Id: 1, BackendAddr: newAddr, DispatchEpoch: 10, DispatchSeq: 2},
		}))
		if got := r.GetSlot(0).BackendAddr; got != newAddr {
			t.Fatalf("slot 0 backend = %q, want %q", got, newAddr)
		}
		if got := r.GetSlot(1).BackendAddr; got != newAddr {
			t.Fatalf("slot 1 backend = %q, want %q", got, newAddr)
		}
		if r.proxyMaxEpoch != 10 {
			t.Fatalf("proxyMaxEpoch = %d, want 10", r.proxyMaxEpoch)
		}
	})
}

// TestDispatchVersionMixedBatchUnversionedSlotStillRejected pins that the
// anti-bypass rule holds for a whole batch: once any slot in the batch carries
// a tenure, an unversioned slot in the SAME batch is rejected, and nothing is
// applied -- in either order.
func TestDispatchVersionMixedBatchUnversionedSlotStillRejected(t *testing.T) {
	addr := refusedAddr(t)

	cases := []struct {
		name  string
		batch []*models.Slot
	}{
		{"versioned-first", []*models.Slot{
			{Id: 0, BackendAddr: addr, DispatchEpoch: 9, DispatchSeq: 1},
			{Id: 1, BackendAddr: addr},
		}},
		{"unversioned-first", []*models.Slot{
			{Id: 1, BackendAddr: addr},
			{Id: 0, BackendAddr: addr, DispatchEpoch: 9, DispatchSeq: 1},
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := testRouter(t)
			mustErrorPrefix(t, r.FillSlots(c.batch), errStaleEpochPrefix)
			for _, sid := range []int{0, 1} {
				if got := r.GetSlot(sid).BackendAddr; got != "" {
					t.Fatalf("slot %d was applied despite the batch rejection: %q", sid, got)
				}
			}
			if r.proxyMaxEpoch != 0 {
				t.Fatalf("proxyMaxEpoch = %d, want 0 (nothing applied)", r.proxyMaxEpoch)
			}
		})
	}

	// The compatibility window is unchanged: a fully unversioned batch is
	// still accepted while no watermark exists.
	t.Run("fully-unversioned-batch-still-accepted", func(t *testing.T) {
		r := testRouter(t)
		mustNoError(t, r.FillSlots([]*models.Slot{
			{Id: 0, BackendAddr: addr},
			{Id: 1, BackendAddr: addr},
		}))
		if got := r.GetSlot(0).BackendAddr; got != addr {
			t.Fatalf("slot 0 backend = %q, want %q", got, addr)
		}
		if r.proxyMaxEpoch != 0 {
			t.Fatalf("proxyMaxEpoch = %d, want 0", r.proxyMaxEpoch)
		}
	})
}

// TestDispatchVersionSentinelSwitchMastersNotBlocked is acceptance path 7:
// the sentinel-driven SwitchMasters neither applies the dispatch-version
// check nor moves any watermark.
func TestDispatchVersionSentinelSwitchMastersNotBlocked(t *testing.T) {
	r := testRouter(t)
	const sid = 0
	const gid = 5
	const epoch = 7

	oldMaster := refusedAddr(t)
	sentinelMaster := refusedAddr(t)

	dispatched := &models.Slot{
		Id: sid, BackendAddr: oldMaster, BackendAddrGroupId: gid,
		DispatchEpoch: epoch, DispatchSeq: 3,
	}
	mustNoError(t, r.FillSlot(dispatched))

	mustNoError(t, r.SwitchMasters(map[int]string{gid: sentinelMaster}))
	if got := r.GetSlot(sid).BackendAddr; got != sentinelMaster {
		t.Fatalf("sentinel switch did not move the master: %s", got)
	}
	if r.proxyMaxEpoch != epoch {
		t.Fatalf("sentinel moved proxyMaxEpoch to %d", r.proxyMaxEpoch)
	}
	// Take a pointer: Slot embeds atomics and must not be copied.
	if slot := &r.slots[sid]; slot.lastEpoch != epoch || slot.lastSeq != 3 {
		t.Fatalf("sentinel moved slot watermarks to (%d,%d)", slot.lastEpoch, slot.lastSeq)
	}

	// An idempotent replay of the last Dashboard dispatch does not undo the
	// sentinel failover: the per-slot payload matches what the Dashboard sent.
	mustNoError(t, r.FillSlot(dispatched))
	if got := r.GetSlot(sid).BackendAddr; got != sentinelMaster {
		t.Fatalf("idempotent replay overwrote the sentinel failover: %s", got)
	}

	// A stale-tenure request is still rejected; the sentinel path did not
	// lower the fence.
	mustErrorPrefix(t, r.FillSlot(&models.Slot{
		Id: 1, BackendAddr: refusedAddr(t), DispatchEpoch: epoch - 1, DispatchSeq: 1000,
	}), errStaleEpochPrefix)
}

// TestFillSlotWaitsForInFlightRoutingSnapshot proves the Slot.blockAndWait()
// fence still holds with the striped-RCU snapshot: a FillSlots mutation cannot
// publish the new routing while a request is still running under the old
// routing snapshot, and the old backend is not released underneath it.
func TestFillSlotWaitsForInFlightRoutingSnapshot(t *testing.T) {
	r := testRouter(t)
	const sid = 0
	oldAddr := refusedAddr(t)
	newAddr := refusedAddr(t)

	mustNoError(t, r.FillSlot(&models.Slot{Id: sid, BackendAddr: oldAddr}))

	slot := &r.slots[sid]
	oldBC := slot.state.Load().backendBC
	if oldBC == nil || oldBC.Addr() != oldAddr {
		t.Fatalf("slot backend = %v, want %s", oldBC.Addr(), oldAddr)
	}

	// Simulate the window a routing request holds: the stripe counter was
	// incremented first, and only then was the old snapshot loaded. The
	// request has not been pushed to a backend yet.
	stripe := slot.stripeFor(&Request{SessionID: 1})
	stripe.inflight.Add(1)

	fillDone := make(chan error, 1)
	go func() {
		fillDone <- r.FillSlot(&models.Slot{Id: sid, BackendAddr: newAddr})
	}()

	// The fence publishes the locked snapshot before it waits, so the drain
	// loop has a definite point to observe.
	waitUntil(t, func() bool { return slot.state.Load().locked })
	select {
	case err := <-fillDone:
		t.Fatalf("FillSlot completed while a request held the old routing: %v", err)
	default:
	}
	if got := slot.state.Load().backendBC; got != oldBC {
		t.Fatalf("old routing snapshot was replaced while a request was in flight")
	}
	if n := oldBC.refcntLocked(); n <= 0 {
		t.Fatalf("old backend was released while a request still held the old snapshot: refcnt = %d", n)
	}

	// The request finished using the old snapshot.
	stripe.inflight.Add(-1)

	if err := <-fillDone; err != nil {
		t.Fatalf("FillSlot after drain: %v", err)
	}
	if got := slot.state.Load().backendBC.Addr(); got != newAddr {
		t.Fatalf("routing after drain = %s, want %s", got, newAddr)
	}
	if n := oldBC.refcntLocked(); n != 0 {
		t.Fatalf("old backend refcnt after drain = %d, want 0", n)
	}
}

// refcntLocked reads a sharedBackendConn reference count under its pool lock.
func (s *sharedBackendConn) refcntLocked() int {
	s.owner.mu.Lock()
	defer s.owner.mu.Unlock()
	return s.refcnt
}
