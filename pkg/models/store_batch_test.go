// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// store_batch_test.go covers Store.UpdateSlotMappings (the S1b batched write)
// and the prefix-based refill loaders: they must be equivalent to the per-key
// code they replaced, including the non-BatchWriter fallback.
package models_test

import (
	stderrors "errors"
	"reflect"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
)

// countingClient hides the optional batch capability (it embeds only
// models.Client), so Store falls back to the per-key Update loop, and counts
// those calls.
type countingClient struct {
	models.Client
	updates int
}

func (c *countingClient) Update(path string, data []byte) error {
	c.updates++
	return c.Client.Update(path, data)
}

func newCountingStore(t *testing.T, state *modelstest.State, product string) (*models.Store, *countingClient) {
	t.Helper()
	client := &countingClient{Client: state.NewClient()}
	t.Cleanup(func() { _ = client.Close() })
	return models.NewStore(client, product), client
}

func TestUpdateSlotMappingsEquivalenceWithPerKeyLoop(t *testing.T) {
	batched := modelstest.NewState()
	serial := modelstest.NewState()
	batchStore, batchClient := newPrefixStore(t, batched, prefixProduct)
	serialStore, serialClient := newCountingStore(t, serial, prefixProduct)

	slots := []*models.SlotMapping{
		{Id: 0, GroupId: 1},
		{Id: 7, GroupId: 2},
		{Id: 512, GroupId: 3},
		{Id: models.MaxSlotNum - 1, GroupId: 4},
	}

	if err := batchStore.UpdateSlotMappings(slots); err != nil {
		t.Fatalf("batched UpdateSlotMappings: %v", err)
	}
	if err := serialStore.UpdateSlotMappings(slots); err != nil {
		t.Fatalf("serial UpdateSlotMappings: %v", err)
	}

	if got := batchClient.UpdateBatchCallCount(); got != 1 {
		t.Fatalf("UpdateBatch calls = %d, want 1", got)
	}
	var client models.Client = batchClient
	if _, ok := client.(models.BatchWriter); !ok {
		t.Fatal("modelstest client no longer implements BatchWriter")
	}
	if serialClient.updates != len(slots) {
		t.Fatalf("fallback Update calls = %d, want %d", serialClient.updates, len(slots))
	}

	// Byte-for-byte equality of the stored values, not just the decoded form.
	for _, m := range slots {
		got, err := batchClient.Read(batchStore.SlotPath(m.Id), true)
		if err != nil {
			t.Fatalf("read batched slot %d: %v", m.Id, err)
		}
		want, err := serialClient.Read(serialStore.SlotPath(m.Id), true)
		if err != nil {
			t.Fatalf("read serial slot %d: %v", m.Id, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("slot %d stored %q, want the per-key loop's %q", m.Id, got, want)
		}
	}

	// A slot that was never written stays absent in both.
	if b, err := batchClient.Read(batchStore.SlotPath(1), false); err != nil || b != nil {
		t.Fatalf("unwritten slot = %q, %v; want absent", b, err)
	}
	if b, err := serialClient.Read(serialStore.SlotPath(1), false); err != nil || b != nil {
		t.Fatalf("unwritten slot = %q, %v; want absent", b, err)
	}
}

func TestUpdateSlotMappingsSkipsNilAndLastDuplicateWins(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)

	slots := []*models.SlotMapping{
		nil,
		{Id: 3, GroupId: 1},
		{Id: 3, GroupId: 2},
		nil,
	}
	if err := store.UpdateSlotMappings(slots); err != nil {
		t.Fatalf("UpdateSlotMappings: %v", err)
	}
	m, err := store.LoadSlotMapping(3, true)
	if err != nil {
		t.Fatalf("load slot 3: %v", err)
	}
	if m.GroupId != 2 {
		t.Fatalf("slot 3 group = %d, want 2 (the last duplicate wins)", m.GroupId)
	}

	// The same result through the per-key fallback.
	serialState := modelstest.NewState()
	serialStore, serialClient := newCountingStore(t, serialState, prefixProduct)
	if err := serialStore.UpdateSlotMappings(slots); err != nil {
		t.Fatalf("serial UpdateSlotMappings: %v", err)
	}
	if serialClient.updates != 2 {
		t.Fatalf("fallback Update calls = %d, want 2 (nil entries skipped)", serialClient.updates)
	}
	want, err := serialClient.Read(serialStore.SlotPath(3), true)
	if err != nil {
		t.Fatalf("read serial slot 3: %v", err)
	}
	got, err := client.Read(store.SlotPath(3), true)
	if err != nil {
		t.Fatalf("read batched slot 3: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("batched slot 3 = %q, want %q", got, want)
	}
}

func TestUpdateSlotMappingsEmptyIsNoOp(t *testing.T) {
	store, client := newPrefixStore(t, modelstest.NewState(), prefixProduct)
	if err := store.UpdateSlotMappings(nil); err != nil {
		t.Fatalf("UpdateSlotMappings(nil): %v", err)
	}
	if got := client.UpdateBatchCallCount(); got != 0 {
		t.Fatalf("UpdateBatch calls = %d, want 0 for an empty set", got)
	}
}

// emptySlotCache returns a slot cache with every entry nil, as a cold cache is.
func emptySlotCache() []*models.SlotMapping {
	return make([]*models.SlotMapping, models.MaxSlotNum)
}

func TestLoadSlotMappingsIntoRefillsOnlyDirty(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)

	for sid, gid := range map[int]int{0: 1, 7: 2, models.MaxSlotNum - 1: 3} {
		if err := store.UpdateSlotMapping(&models.SlotMapping{Id: sid, GroupId: gid}); err != nil {
			t.Fatalf("seed slot %d: %v", sid, err)
		}
	}
	// A nested-only slot keeps the zero mapping, like LoadSlotMapping(sid, false).
	if err := client.Update(store.SlotPath(8)+"/legacy", []byte("nested")); err != nil {
		t.Fatalf("seed nested slot key: %v", err)
	}

	cached := &models.SlotMapping{Id: 5, GroupId: 42}
	slots := emptySlotCache()
	slots[5] = cached

	client.ResetReadPrefixCallCount()
	if err := store.LoadSlotMappingsInto(slots); err != nil {
		t.Fatalf("LoadSlotMappingsInto: %v", err)
	}
	if n := client.ReadPrefixCallCount(); n != 1 {
		t.Fatalf("ReadPrefix calls = %d, want 1 for all dirty slots", n)
	}
	if slots[5] != cached {
		t.Fatal("a non-dirty slot was reloaded")
	}
	for sid, gid := range map[int]int{0: 1, 7: 2, models.MaxSlotNum - 1: 3} {
		if slots[sid] == nil || slots[sid].GroupId != gid {
			t.Fatalf("slot %d = %+v, want group %d", sid, slots[sid], gid)
		}
	}
	for sid, m := range slots {
		if m == nil || m.Id != sid {
			t.Fatalf("slot %d = %+v, want a mapping carrying its own id", sid, m)
		}
	}
	if slots[8].GroupId != 0 || slots[8].Action.State != models.ActionNothing {
		t.Fatalf("nested-only slot 8 = %+v, want the zero mapping", slots[8])
	}
}

func TestLoadSlotMappingsIntoDecodesOnlyDirtyEntries(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	if err := client.Update(store.SlotPath(1), []byte("{bad")); err != nil {
		t.Fatalf("seed corrupt slot: %v", err)
	}

	// Slot 1 is cached, so the corrupt record is never decoded.
	slots := emptySlotCache()
	slots[0] = &models.SlotMapping{Id: 0}
	slots[1] = &models.SlotMapping{Id: 1}
	if err := store.LoadSlotMappingsInto(slots); err != nil {
		t.Fatalf("LoadSlotMappingsInto with a corrupt cached slot: %v", err)
	}

	// Once slot 1 is dirty the corrupt record must fail the refill, exactly like
	// the historical per-key LoadSlotMapping.
	slots[1] = nil
	if err := store.LoadSlotMappingsInto(slots); err == nil {
		t.Fatal("LoadSlotMappingsInto accepted corrupt JSON for a dirty slot")
	}
	if err := newPlainStore(t, state, prefixProduct).LoadSlotMappingsInto(slots); err == nil {
		t.Fatal("the per-key fallback accepted corrupt JSON")
	}
}

func TestLoadSlotMappingsIntoFallbackWithoutPrefixReader(t *testing.T) {
	state := modelstest.NewState()
	batchedStore, _ := newPrefixStore(t, state, prefixProduct)
	plainStore := newPlainStore(t, state, prefixProduct)
	if err := batchedStore.UpdateSlotMapping(&models.SlotMapping{Id: 9, GroupId: 5}); err != nil {
		t.Fatalf("seed slot 9: %v", err)
	}

	cached := &models.SlotMapping{Id: 2, GroupId: 8}
	slots := emptySlotCache()
	slots[2] = cached
	if err := plainStore.LoadSlotMappingsInto(slots); err != nil {
		t.Fatalf("fallback LoadSlotMappingsInto: %v", err)
	}
	if slots[2] != cached || slots[9].GroupId != 5 || slots[3].Id != 3 {
		t.Fatalf("fallback refill = slot2 %+v, slot9 %+v, slot3 %+v", slots[2], slots[9], slots[3])
	}

	// The prefix path must agree with the fallback.
	prefixSlots := emptySlotCache()
	prefixSlots[2] = cached
	if err := batchedStore.LoadSlotMappingsInto(prefixSlots); err != nil {
		t.Fatalf("prefix LoadSlotMappingsInto: %v", err)
	}
	if !reflect.DeepEqual(slots, prefixSlots) {
		t.Fatal("prefix refill differs from the per-key fallback")
	}
}

func TestLoadGroupsAndProxiesIntoRefillOnlyDirty(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	if err := store.UpdateGroup(&models.Group{Id: 1}); err != nil {
		t.Fatalf("seed group 1: %v", err)
	}
	if err := store.UpdateProxy(&models.Proxy{Token: "p1"}); err != nil {
		t.Fatalf("seed proxy p1: %v", err)
	}
	if err := client.Update(store.GroupPath(2)+"/legacy", []byte("nested")); err != nil {
		t.Fatalf("seed nested group: %v", err)
	}

	cachedGroup := &models.Group{Id: 3}
	group := map[int]*models.Group{1: nil, 2: nil, 3: cachedGroup, 4: nil}
	client.ResetReadPrefixCallCount()
	if err := store.LoadGroupsInto(group); err != nil {
		t.Fatalf("LoadGroupsInto: %v", err)
	}
	if n := client.ReadPrefixCallCount(); n != 1 {
		t.Fatalf("ReadPrefix calls = %d, want 1", n)
	}
	if group[3] != cachedGroup {
		t.Fatal("a cached group was reloaded")
	}
	if group[1] == nil || group[1].Id != 1 {
		t.Fatalf("group 1 = %+v, want the stored group", group[1])
	}
	// A missing group and a nested-only group are both dropped, exactly like
	// LoadGroup(i, false) returning nil.
	if _, ok := group[2]; ok {
		t.Fatal("nested-only group 2 was kept")
	}
	if _, ok := group[4]; ok {
		t.Fatal("missing group 4 was kept")
	}

	cachedProxy := &models.Proxy{Token: "keep"}
	proxy := map[string]*models.Proxy{"keep": cachedProxy, "p1": nil, "gone": nil}
	if err := store.LoadProxiesInto(proxy); err != nil {
		t.Fatalf("LoadProxiesInto: %v", err)
	}
	if proxy["keep"] != cachedProxy {
		t.Fatal("a cached proxy was reloaded")
	}
	if proxy["p1"] == nil || proxy["p1"].Token != "p1" {
		t.Fatalf("proxy p1 = %+v, want the stored proxy", proxy["p1"])
	}
	if _, ok := proxy["gone"]; ok {
		t.Fatal("missing proxy was kept")
	}

	// The per-key fallback agrees with the prefix path.
	plainStore := newPlainStore(t, state, prefixProduct)
	plainGroup := map[int]*models.Group{1: nil, 2: nil, 4: nil}
	if err := plainStore.LoadGroupsInto(plainGroup); err != nil {
		t.Fatalf("fallback LoadGroupsInto: %v", err)
	}
	if !reflect.DeepEqual(plainGroup, map[int]*models.Group{1: group[1]}) {
		t.Fatalf("fallback groups = %+v, want only group 1", plainGroup)
	}
	plainProxy := map[string]*models.Proxy{"p1": nil, "gone": nil}
	if err := plainStore.LoadProxiesInto(plainProxy); err != nil {
		t.Fatalf("fallback LoadProxiesInto: %v", err)
	}
	if !reflect.DeepEqual(plainProxy, map[string]*models.Proxy{"p1": proxy["p1"]}) {
		t.Fatalf("fallback proxies = %+v, want only p1", plainProxy)
	}
}

func TestLoadGroupsIntoPropagatesPrefixErrors(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	injected := stderrors.New("injected coordinator failure")
	client.SetReadPrefixError(injected)

	if err := store.LoadSlotMappingsInto(emptySlotCache()); !stderrors.Is(err, injected) {
		t.Fatalf("LoadSlotMappingsInto error = %v, want the injected error", err)
	}
	if err := store.LoadGroupsInto(map[int]*models.Group{1: nil}); !stderrors.Is(err, injected) {
		t.Fatalf("LoadGroupsInto error = %v, want the injected error", err)
	}
	if err := store.LoadProxiesInto(map[string]*models.Proxy{"p": nil}); !stderrors.Is(err, injected) {
		t.Fatalf("LoadProxiesInto error = %v, want the injected error", err)
	}
}
