// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"bytes"
	"net"
	"strings"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
	"github.com/CodisLabs/codis/pkg/utils/assert"
)

func topomRefusedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	l.Close()
	return addr
}

// TestResyncSlotMappingsStampsDispatchVersion proves the Dashboard stamps
// every FillSlots intent with the tenure epoch (the /topom lock CreateRevision)
// and a monotonically increasing per-process sequence.
func TestResyncSlotMappingsStampsDispatchVersion(t *testing.T) {
	s := openTopom(t)
	defer s.Close()

	p, c := openProxy(t)
	contextCreateProxy(t, s, p)

	const sid = 12
	m := &models.SlotMapping{Id: sid}
	contextUpdateSlotMapping(t, s, m)

	ctx, err := s.newContext()
	assert.MustNoError(t, err)
	epoch := s.lock.CreateRevision

	s.mu.Lock()
	err = s.resyncSlotMappings(ctx, m)
	s.mu.Unlock()
	assert.MustNoError(t, err)

	slots, err := c.Slots()
	assert.MustNoError(t, err)
	if got, seq := slots[sid].DispatchEpoch, slots[sid].DispatchSeq; got != epoch || seq != 1 {
		t.Fatalf("first dispatch version = (%d,%d), want (%d,1)", got, seq, epoch)
	}

	s.mu.Lock()
	err = s.resyncSlotMappings(ctx, m)
	s.mu.Unlock()
	assert.MustNoError(t, err)

	slots, err = c.Slots()
	assert.MustNoError(t, err)
	if got, seq := slots[sid].DispatchEpoch, slots[sid].DispatchSeq; got != epoch || seq != 2 {
		t.Fatalf("second dispatch version = (%d,%d), want (%d,2)", got, seq, epoch)
	}
	if s.dispatchSeq != 2 {
		t.Fatalf("dispatchSeq = %d, want 2", s.dispatchSeq)
	}
}

// TestGroupPromoteDispatchAdvancesSeqWithoutSlotWrite is acceptance path 2's
// topom half: GroupPromote changes only the group (the slot KV is byte-for-byte
// unchanged) yet the routing reaches the proxy under a new (epoch, seq), and a
// late replay of the old dispatch is rejected with stale_seq.
func TestGroupPromoteDispatchAdvancesSeqWithoutSlotWrite(t *testing.T) {
	s := openTopom(t)
	defer s.Close()

	master := newFakeServer(t)
	defer master.Close()
	replica := newFakeServer(t)
	defer replica.Close()

	p, c := openProxy(t)
	contextCreateProxy(t, s, p)

	const gid = 200
	const sid = 100

	contextUpdateGroup(t, s, &models.Group{Id: gid, Servers: []*models.GroupServer{
		{Addr: master.Addr},
		{Addr: replica.Addr},
	}})
	m := &models.SlotMapping{Id: sid, GroupId: gid}
	contextUpdateSlotMapping(t, s, m)

	before := getSlotMapping(t, s, sid).Encode()

	assert.MustNoError(t, s.GroupPromoteServer(gid, replica.Addr))

	after := getSlotMapping(t, s, sid).Encode()
	if !bytes.Equal(before, after) {
		t.Fatalf("GroupPromote rewrote the slot KV:\nbefore=%s\nafter=%s", before, after)
	}

	slots, err := c.Slots()
	assert.MustNoError(t, err)
	slot := slots[sid]
	if slot.BackendAddr != replica.Addr {
		t.Fatalf("proxy backend = %s, want promoted master %s", slot.BackendAddr, replica.Addr)
	}
	epoch := s.lock.CreateRevision
	if slot.DispatchEpoch != epoch {
		t.Fatalf("proxy epoch = %d, want %d", slot.DispatchEpoch, epoch)
	}
	if slot.DispatchSeq < 2 {
		t.Fatalf("proxy seq = %d, want >= 2 (Preparing + Finished resync)", slot.DispatchSeq)
	}

	// Replay the dispatch that preceded the final one: the slot KV never
	// changed, but the version is old and must be rejected.
	err = c.FillSlots(&models.Slot{
		Id: sid, BackendAddr: master.Addr, BackendAddrGroupId: gid,
		DispatchEpoch: epoch, DispatchSeq: slot.DispatchSeq - 1,
	})
	if err == nil || !strings.Contains(err.Error(), "stale_seq:") {
		t.Fatalf("late old dispatch error = %v, want stale_seq", err)
	}

	slots, err = c.Slots()
	assert.MustNoError(t, err)
	if got := slots[sid].BackendAddr; got != replica.Addr {
		t.Fatalf("late old dispatch changed backend to %s", got)
	}
}

// TestSlotActionPrepareRollbackUsesNewDispatchSeq is acceptance path 1's topom
// half: when the Prepared push fails, the Preparing rollback is a new dispatch
// intent and therefore consumes a new DispatchSeq. A dead proxy forces both
// pushes to fail deterministically.
func TestSlotActionPrepareRollbackUsesNewDispatchSeq(t *testing.T) {
	s := openTopom(t)
	defer s.Close()

	source := newFakeServer(t)
	defer source.Close()
	target := newFakeServer(t)
	defer target.Close()

	const sid = 100
	const gid1 = 200
	const gid2 = 300

	contextUpdateGroup(t, s, &models.Group{Id: gid1, Servers: []*models.GroupServer{
		{Addr: source.Addr},
	}})
	contextUpdateGroup(t, s, &models.Group{Id: gid2, Servers: []*models.GroupServer{
		{Addr: target.Addr},
	}})
	m := &models.SlotMapping{Id: sid, GroupId: gid1}
	m.Action.State = models.ActionPending
	m.Action.TargetId = gid2
	contextUpdateSlotMapping(t, s, m)

	// A proxy that cannot be reached: every FillSlots push fails, including
	// the rollback push.
	contextCreateProxy(t, s, &models.Proxy{Token: "dead", AdminAddr: topomRefusedAddr(t)})

	before := s.dispatchSeq
	_, ok, err := s.SlotActionPrepare()
	if err == nil {
		t.Fatal("SlotActionPrepare succeeded against an unreachable proxy")
	}
	if ok {
		t.Fatal("SlotActionPrepare reported a prepared slot")
	}
	if got := s.dispatchSeq - before; got != 2 {
		t.Fatalf("dispatch seq advanced by %d, want 2 (Prepared + Preparing rollback)", got)
	}
	if m := getSlotMapping(t, s, sid); m.Action.State != models.ActionPreparing {
		t.Fatalf("slot action state = %s, want %s", m.Action.State, models.ActionPreparing)
	}
}

// TestDispatchEpochAdvancesAcrossDashboardTenures shows why the epoch is the
// lock CreateRevision: a successor Dashboard tenure always gets a strictly
// higher epoch, which is the protocol-level guarantee behind the
// --bump-revision recovery path.
func TestDispatchEpochAdvancesAcrossDashboardTenures(t *testing.T) {
	state := modelstest.NewState()

	first, err := New(state.NewClient(), config)
	assert.MustNoError(t, err)
	assert.MustNoError(t, first.Start(false))
	epoch1 := first.lock.CreateRevision
	assert.MustNoError(t, first.Close())

	second, err := New(state.NewClient(), config)
	assert.MustNoError(t, err)
	assert.MustNoError(t, second.Start(false))
	defer second.Close()
	epoch2 := second.lock.CreateRevision

	if epoch2 <= epoch1 {
		t.Fatalf("new tenure epoch = %d, want > %d", epoch2, epoch1)
	}
}
