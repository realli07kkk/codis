// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// topom_slots_batch_test.go pins the D2b contract: the slot mutations of the
// five topology operations are written in batches, the local cache is only
// written through after every batch succeeded, and a mid-way batch failure
// leaves the cache dirty so the next linearizable re-read converges with what
// etcd actually committed.
package topom

import (
	"encoding/json"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
)

// legacyClient embeds only the lock-capable client interface, so the Store sees
// no PrefixReader/BatchReader/BatchWriter and every read and write takes the
// historical per-key path. It is the reference implementation the batched path
// must stay equivalent to.
type legacyClient struct {
	models.LockClient
}

func openTopomOn(t *testing.T, client models.Client) *Topom {
	t.Helper()
	s, err := New(client, config)
	if err != nil {
		t.Fatalf("new topom: %v", err)
	}
	if err := s.Start(false); err != nil {
		t.Fatalf("start topom: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// topomPair runs one topology against the batched coordinator client and the
// same topology against the per-key reference client.
type topomPair struct {
	batched   *Topom
	legacy    *Topom
	batchData *models.Store
	legacyRef *models.Store
}

func newTopomPair(t *testing.T) *topomPair {
	t.Helper()
	batchedState := modelstest.NewState()
	legacyState := modelstest.NewState()
	return &topomPair{
		batched:   openTopomOn(t, batchedState.NewClient()),
		legacy:    openTopomOn(t, legacyClient{LockClient: legacyState.NewClient()}),
		batchData: models.NewStore(batchedState.NewClient(), config.ProductName),
		legacyRef: models.NewStore(legacyState.NewClient(), config.ProductName),
	}
}

// topologyJSON renders the whole persisted topology, so two coordinators can be
// compared byte for byte.
func topologyJSON(t *testing.T, store *models.Store) string {
	t.Helper()
	slots, err := store.SlotMappings()
	if err != nil {
		t.Fatalf("slot mappings: %v", err)
	}
	group, err := store.ListGroup()
	if err != nil {
		t.Fatalf("list group: %v", err)
	}
	proxy, err := store.ListProxy()
	if err != nil {
		t.Fatalf("list proxy: %v", err)
	}
	b, err := json.Marshal(struct {
		Slots []*models.SlotMapping `json:"slots"`
		Group []*models.Group       `json:"group"`
		Proxy []*models.Proxy       `json:"proxy"`
	}{slots, models.SortGroup(group), models.SortProxy(proxy)})
	if err != nil {
		t.Fatalf("marshal topology: %v", err)
	}
	return string(b)
}

func seedGroup(t *testing.T, store *models.Store, gid int, addrs ...string) {
	t.Helper()
	g := &models.Group{Id: gid}
	for _, addr := range addrs {
		g.Servers = append(g.Servers, &models.GroupServer{Addr: addr})
	}
	if err := store.UpdateGroup(g); err != nil {
		t.Fatalf("seed group %d: %v", gid, err)
	}
}

func slotRange(beg, end int, gid int) []*models.SlotMapping {
	slots := make([]*models.SlotMapping, 0, end-beg+1)
	for sid := beg; sid <= end; sid++ {
		slots = append(slots, &models.SlotMapping{Id: sid, GroupId: gid})
	}
	return slots
}

// TestSlotsAssignGroupMidBatchFailureContract is the critical multi-batch
// failure test: 1024 slots split into 8 batches, batch 3 fails, and the
// Dashboard must not write through, must leave every involved slot dirty, and
// must converge with etcd's partial commit on the next re-read.
func TestSlotsAssignGroupMidBatchFailureContract(t *testing.T) {
	state := modelstest.NewState()
	client := state.NewClient()
	topom := openTopomOn(t, client)
	etcd := models.NewStore(state.NewClient(), config.ProductName)

	seedGroup(t, etcd, 2, "server-a:6379")

	slots := slotRange(0, MaxSlotNum-1, 2)
	client.ResetUpdateBatchStats()
	client.SetUpdateBatchFault(&modelstest.UpdateBatchFault{Batch: 3})
	defer client.SetUpdateBatchFault(nil)

	err := topom.SlotsAssignGroup(slots)
	if err == nil {
		t.Fatal("SlotsAssignGroup succeeded although batch 3 was injected to fail")
	}
	if err.Error() != "store: update slots failed" {
		t.Fatalf("error = %q, want the historical store failure text", err)
	}

	// (i) later batches were never attempted: 1024 slots / 128 per batch = 8
	// batches, and only the first two committed.
	if batches, keys := client.UpdateBatchStats(); batches != 2 || keys != 256 {
		t.Fatalf("applied %d batches / %d keys, want 2 / 256", batches, keys)
	}

	// (iii) nothing was written through to the slot cache.
	for _, sid := range []int{0, 127, 128, 255, 256, 500, 1023} {
		m := topom.cache.slots[sid]
		if m == nil {
			t.Fatalf("slot %d is nil in the cache before the re-read", sid)
		}
		if m.GroupId != 0 {
			t.Fatalf("slot %d was written through to the cache with group %d, want the old 0", sid, m.GroupId)
		}
	}

	// etcd really holds only the first two batches.
	committed, err := etcd.LoadSlotMapping(255, false)
	if err != nil || committed == nil || committed.GroupId != 2 {
		t.Fatalf("slot 255 in etcd = %+v, %v; want group 2 from the committed batches", committed, err)
	}
	if pending, err := etcd.LoadSlotMapping(256, false); err != nil || pending != nil {
		t.Fatalf("slot 256 in etcd = %+v, %v; want absent", pending, err)
	}

	// (iv) every involved slot was marked dirty: the next context re-reads the
	// slot directory and converges with etcd, including the partial commit.
	ctx, err := topom.newContext()
	if err != nil {
		t.Fatalf("newContext after the failed write: %v", err)
	}
	fresh, err := etcd.SlotMappings()
	if err != nil {
		t.Fatalf("read etcd slot mappings: %v", err)
	}
	for sid := 0; sid < MaxSlotNum; sid++ {
		if ctx.slots[sid] == nil || fresh[sid] == nil {
			t.Fatalf("slot %d is nil after the re-read", sid)
		}
		if *ctx.slots[sid] != *fresh[sid] {
			t.Fatalf("slot %d cache = %+v, etcd = %+v", sid, *ctx.slots[sid], *fresh[sid])
		}
		wantGroup := 0
		if sid < 256 {
			wantGroup = 2
		}
		if ctx.slots[sid].GroupId != wantGroup {
			t.Fatalf("slot %d group after the re-read = %d, want %d", sid, ctx.slots[sid].GroupId, wantGroup)
		}
	}

	// A retry after the fault is cleared is safe (OpPut overwrite semantics) and
	// completes the operation.
	client.SetUpdateBatchFault(nil)
	if err := topom.SlotsAssignGroup(slots); err != nil {
		t.Fatalf("retry of SlotsAssignGroup: %v", err)
	}
	for _, sid := range []int{256, 500, 1023} {
		if m := getSlotMapping(t, topom, sid); m.GroupId != 2 {
			t.Fatalf("slot %d group after the retry = %d, want 2", sid, m.GroupId)
		}
	}
}

// TestSlotsAssignGroupMidBatchCommitNotWrittenThrough covers the unknown-result
// case: the failing batch is committed before the error, and the next re-read
// must adopt it instead of the stale cache.
func TestSlotsAssignGroupMidBatchCommitNotWrittenThrough(t *testing.T) {
	state := modelstest.NewState()
	client := state.NewClient()
	topom := openTopomOn(t, client)
	etcd := models.NewStore(state.NewClient(), config.ProductName)

	seedGroup(t, etcd, 2, "server-a:6379")
	client.SetUpdateBatchFault(&modelstest.UpdateBatchFault{Batch: 2, Apply: true})
	defer client.SetUpdateBatchFault(nil)

	if err := topom.SlotsAssignGroup(slotRange(0, MaxSlotNum-1, 2)); err == nil {
		t.Fatal("SlotsAssignGroup succeeded although batch 2 reported an unknown result")
	}
	if m := topom.cache.slots[200]; m == nil || m.GroupId != 0 {
		t.Fatalf("slot 200 cache = %+v, want the untouched 0", m)
	}
	// Batch 2 (slots 128..255) was committed, so the re-read must adopt it.
	ctx, err := topom.newContext()
	if err != nil {
		t.Fatalf("newContext: %v", err)
	}
	if ctx.slots[200].GroupId != 2 {
		t.Fatalf("slot 200 group after the re-read = %d, want the committed 2", ctx.slots[200].GroupId)
	}
	if ctx.slots[300].GroupId != 0 {
		t.Fatalf("slot 300 group = %d, want 0 (batch 3 was never attempted)", ctx.slots[300].GroupId)
	}
}

// TestSlotBatchWritesMatchPerKeyFallback runs every batched topology operation
// twice, once through BatchWriter and once through the per-key reference, and
// requires the persisted topology to be identical.
func TestSlotBatchWritesMatchPerKeyFallback(t *testing.T) {
	cases := []struct {
		name  string
		seed  func(t *testing.T, store *models.Store)
		apply func(t *testing.T, s *Topom) error
	}{
		{
			name: "SlotsAssignGroup",
			seed: func(t *testing.T, store *models.Store) {
				seedGroup(t, store, 1, "server-1:6379")
				seedGroup(t, store, 2, "server-2:6379")
				if err := store.UpdateSlotMappings(slotRange(0, 99, 1)); err != nil {
					t.Fatalf("seed slots: %v", err)
				}
			},
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotsAssignGroup(slotRange(100, 1023, 2))
			},
		},
		{
			name: "SlotsAssignOffline",
			seed: func(t *testing.T, store *models.Store) {
				seedGroup(t, store, 1, "server-1:6379")
				if err := store.UpdateSlotMappings(slotRange(0, MaxSlotNum-1, 1)); err != nil {
					t.Fatalf("seed slots: %v", err)
				}
			},
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotsAssignOffline(slotRange(0, 511, 0))
			},
		},
		{
			name: "SlotCreateActionRange",
			seed: func(t *testing.T, store *models.Store) {
				seedGroup(t, store, 2, "server-2:6379")
			},
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotCreateActionRange(0, 700, 2, false)
			},
		},
		{
			name: "SlotCreateActionSome",
			seed: func(t *testing.T, store *models.Store) {
				seedGroup(t, store, 1, "server-1:6379")
				seedGroup(t, store, 2, "server-2:6379")
				if err := store.UpdateSlotMappings(slotRange(0, MaxSlotNum-1, 1)); err != nil {
					t.Fatalf("seed slots: %v", err)
				}
			},
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotCreateActionSome(1, 2, 600)
			},
		},
		{
			name: "SlotsRebalance",
			seed: func(t *testing.T, store *models.Store) {
				seedGroup(t, store, 1, "server-1:6379")
				seedGroup(t, store, 2, "server-2:6379")
				if err := store.UpdateSlotMappings(slotRange(0, MaxSlotNum-1, 1)); err != nil {
					t.Fatalf("seed slots: %v", err)
				}
			},
			apply: func(t *testing.T, s *Topom) error {
				if _, err := s.SlotsRebalance(true); err != nil {
					return err
				}
				return nil
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pair := newTopomPair(t)
			tc.seed(t, pair.batchData)
			tc.seed(t, pair.legacyRef)

			batchErr := tc.apply(t, pair.batched)
			legacyErr := tc.apply(t, pair.legacy)
			if (batchErr == nil) != (legacyErr == nil) {
				t.Fatalf("batched error = %v, per-key error = %v", batchErr, legacyErr)
			}
			if batchErr != nil && batchErr.Error() != legacyErr.Error() {
				t.Fatalf("batched error = %q, per-key error = %q", batchErr, legacyErr)
			}

			if got, want := topologyJSON(t, pair.batchData), topologyJSON(t, pair.legacyRef); got != want {
				t.Fatalf("batched etcd state differs from the per-key reference")
			}

			// The caches must agree too; the batched path writes through while
			// the reference re-reads.
			batchCtx, err := pair.batched.newContext()
			if err != nil {
				t.Fatalf("batched newContext: %v", err)
			}
			legacyCtx, err := pair.legacy.newContext()
			if err != nil {
				t.Fatalf("per-key newContext: %v", err)
			}
			for sid := 0; sid < MaxSlotNum; sid++ {
				if *batchCtx.slots[sid] != *legacyCtx.slots[sid] {
					t.Fatalf("slot %d cache differs: batched %+v, per-key %+v",
						sid, *batchCtx.slots[sid], *legacyCtx.slots[sid])
				}
			}
		})
	}
}

// TestSlotBatchOperationErrorsMatchPerKeyFallback pins the error behaviour of
// the five operations: same message, same absence of writes.
func TestSlotBatchOperationErrorsMatchPerKeyFallback(t *testing.T) {
	cases := []struct {
		name  string
		seed  func(t *testing.T, store *models.Store)
		apply func(t *testing.T, s *Topom) error
	}{
		{
			name: "assign to a missing group",
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotsAssignGroup(slotRange(0, 9, 7))
			},
		},
		{
			name: "assign to an empty group",
			seed: func(t *testing.T, store *models.Store) {
				if err := store.UpdateGroup(&models.Group{Id: 7}); err != nil {
					t.Fatalf("seed group 7: %v", err)
				}
			},
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotsAssignGroup(slotRange(0, 9, 7))
			},
		},
		{
			name: "offline assign with a non-zero group",
			seed: func(t *testing.T, store *models.Store) {
				seedGroup(t, store, 1, "server-1:6379")
			},
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotsAssignOffline(slotRange(0, 9, 1))
			},
		},
		{
			name: "invalid action range",
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotCreateActionRange(9, 0, 1, false)
			},
		},
		{
			name: "range over an existing action",
			seed: func(t *testing.T, store *models.Store) {
				seedGroup(t, store, 1, "server-1:6379")
				m := &models.SlotMapping{Id: 5}
				m.Action.State = models.ActionPending
				m.Action.TargetId = 1
				if err := store.UpdateSlotMapping(m); err != nil {
					t.Fatalf("seed pending slot 5: %v", err)
				}
			},
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotCreateActionRange(0, 9, 1, true)
			},
		},
		{
			name: "range over a slot already in the group",
			seed: func(t *testing.T, store *models.Store) {
				seedGroup(t, store, 1, "server-1:6379")
				if err := store.UpdateSlotMapping(&models.SlotMapping{Id: 5, GroupId: 1}); err != nil {
					t.Fatalf("seed slot 5: %v", err)
				}
			},
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotCreateActionRange(0, 9, 1, true)
			},
		},
		{
			name: "rebalance without a valid group",
			apply: func(t *testing.T, s *Topom) error {
				_, err := s.SlotsRebalance(true)
				return err
			},
		},
		{
			name: "create-some towards an empty group",
			seed: func(t *testing.T, store *models.Store) {
				if err := store.UpdateGroup(&models.Group{Id: 2}); err != nil {
					t.Fatalf("seed group 2: %v", err)
				}
			},
			apply: func(t *testing.T, s *Topom) error {
				return s.SlotCreateActionSome(1, 2, 10)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pair := newTopomPair(t)
			if tc.seed != nil {
				tc.seed(t, pair.batchData)
				tc.seed(t, pair.legacyRef)
			}

			batchErr := tc.apply(t, pair.batched)
			legacyErr := tc.apply(t, pair.legacy)
			if batchErr == nil || legacyErr == nil {
				t.Fatalf("batched error = %v, per-key error = %v; want both to fail", batchErr, legacyErr)
			}
			if batchErr.Error() != legacyErr.Error() {
				t.Fatalf("batched error = %q, per-key error = %q", batchErr, legacyErr)
			}
			if got, want := topologyJSON(t, pair.batchData), topologyJSON(t, pair.legacyRef); got != want {
				t.Fatalf("a rejected operation changed the etcd state")
			}
		})
	}
}

// TestRefillCacheUsesOnePrefixScanPerDirectory pins requirement D2b item 7: a
// stale slot/group/proxy cache entry costs one prefix scan per directory, not
// one read per dirty entry.
func TestRefillCacheUsesOnePrefixScanPerDirectory(t *testing.T) {
	state := modelstest.NewState()
	client := state.NewClient()
	topom := openTopomOn(t, client)
	store := models.NewStore(state.NewClient(), config.ProductName)

	if err := store.UpdateSlotMapping(&models.SlotMapping{Id: 5, GroupId: 1}); err != nil {
		t.Fatalf("seed slot: %v", err)
	}
	if err := store.UpdateGroup(&models.Group{Id: 7, Servers: []*models.GroupServer{{Addr: "s7:6379"}}}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if err := store.UpdateProxy(&models.Proxy{Token: "p9"}); err != nil {
		t.Fatalf("seed proxy: %v", err)
	}

	topom.dirtySlotsCache(5)
	topom.dirtyGroupCache(7)
	topom.dirtyProxyCache("p9")

	client.ResetReadPrefixCallCount()
	ctx, err := topom.newContext()
	if err != nil {
		t.Fatalf("newContext: %v", err)
	}
	if n := client.ReadPrefixCallCount(); n != 3 {
		t.Fatalf("ReadPrefix calls = %d, want 3 (slots, group, proxy)", n)
	}
	if ctx.slots[5].GroupId != 1 {
		t.Fatalf("slot 5 group = %d, want 1", ctx.slots[5].GroupId)
	}
	if ctx.group[7] == nil || ctx.group[7].Id != 7 {
		t.Fatalf("group 7 = %+v, want the stored group", ctx.group[7])
	}
	if ctx.proxy["p9"] == nil || ctx.proxy["p9"].Token != "p9" {
		t.Fatalf("proxy p9 = %+v, want the stored proxy", ctx.proxy["p9"])
	}

	// A warm cache reads nothing, and a fully dirty cache still takes exactly
	// one scan per directory.
	client.ResetReadPrefixCallCount()
	if _, err := topom.newContext(); err != nil {
		t.Fatalf("newContext on a warm cache: %v", err)
	}
	if n := client.ReadPrefixCallCount(); n != 0 {
		t.Fatalf("ReadPrefix calls on a warm cache = %d, want 0", n)
	}

	topom.dirtyCacheAll()
	client.ResetReadPrefixCallCount()
	if _, err := topom.newContext(); err != nil {
		t.Fatalf("newContext on a cold cache: %v", err)
	}
	if n := client.ReadPrefixCallCount(); n != 3 {
		t.Fatalf("ReadPrefix calls on a cold cache = %d, want 3", n)
	}
}

// TestSlotCreateActionRangeBatchesWrites pins that a 1024-slot range is written
// in 8 batches of 128 operations instead of 1024 round trips.
func TestSlotCreateActionRangeBatchesWrites(t *testing.T) {
	state := modelstest.NewState()
	client := state.NewClient()
	topom := openTopomOn(t, client)
	seedGroup(t, models.NewStore(state.NewClient(), config.ProductName), 2, "server-2:6379")

	client.ResetUpdateBatchStats()
	if err := topom.SlotCreateActionRange(0, MaxSlotNum-1, 2, false); err != nil {
		t.Fatalf("SlotCreateActionRange: %v", err)
	}
	if batches, keys := client.UpdateBatchStats(); batches != 8 || keys != MaxSlotNum {
		t.Fatalf("applied %d batches / %d keys, want 8 / %d", batches, keys, MaxSlotNum)
	}
	if got := client.UpdateBatchCallCount(); got != 1 {
		t.Fatalf("UpdateBatch calls = %d, want 1", got)
	}
	for _, sid := range []int{0, 127, 128, 1023} {
		m := getSlotMapping(t, topom, sid)
		if m.Action.State != models.ActionPending || m.Action.TargetId != 2 {
			t.Fatalf("slot %d action = %+v, want pending towards group 2", sid, m.Action)
		}
	}
}
