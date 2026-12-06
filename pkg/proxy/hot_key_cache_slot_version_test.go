// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"strings"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// hotKeySwitchBackend is a backend that answers GET with value and INFO with a
// distinct run_id, which is what SwitchMasters compares to decide a slot moved.
func hotKeySwitchBackend(t *testing.T, value, runID string) *redistest.Server {
	t.Helper()
	return redistest.NewServer(t, func(args []string) *redistest.Resp {
		switch strings.ToUpper(args[0]) {
		case "GET":
			return redistest.Bulk(value)
		case "INFO":
			return redistest.Bulk("run_id:" + runID + "\r\n")
		case "PING":
			return redistest.OK()
		default:
			t.Fatalf("unexpected command: %v", args)
			return nil
		}
	})
}

// switchRouterToBackend points every slot except the hot key's own at an
// unreachable group-1 address and the hot key's slot at addr in group 2, so a
// SwitchMasters call that only moves group 2 touches exactly the slot under
// test (group 0 stays unset, which also keeps MigrateFrom untouched).
func switchRouterToBackend(t *testing.T, router *Router, addr string) {
	t.Helper()
	slot := hotKeyInvalidationSlot()
	slots := make([]*models.Slot, 0, MaxSlotNum)
	for i := 0; i < MaxSlotNum; i++ {
		if i == slot {
			continue
		}
		slots = append(slots, &models.Slot{
			Id:                 i,
			BackendAddr:        "127.0.0.1:1",
			BackendAddrGroupId: 1,
			ForwardMethod:      models.ForwardSync,
		})
	}
	if err := router.FillSlots(slots); err != nil {
		t.Fatal(err)
	}
	if err := router.FillSlot(&models.Slot{
		Id:                 slot,
		BackendAddr:        addr,
		BackendAddrGroupId: hotKeySwitchGroup,
		ForwardMethod:      models.ForwardSync,
	}); err != nil {
		t.Fatal(err)
	}
}

// hotKeySwitchGroup is the backend group of the slot under test in
// TestHotKeyCacheSwitchServesNewBackend.
const hotKeySwitchGroup = 2

// waitBackendReady waits until the router has a connected backend conn for
// addr, because the routing layer only forwards to a connected connection.
func waitBackendReady(t *testing.T, router *Router, addr string) {
	t.Helper()
	waitUntil(t, func() bool {
		s := router.pool.primary.Get(addr)
		return s != nil && s.BackendConn(0, 0, false) != nil
	})
}

// TestHotKeyCacheSlotVersionFenceClosesDeferredInvalidation reproduces the
// stale-read window of a batched re-route without relying on the batch scan:
// the batch is still open (so the scan has not run and the entry is still in
// the shard), the slot has already been unblocked to its new backend, and the
// lookup must still miss.
func TestHotKeyCacheSlotVersionFenceClosesDeferredInvalidation(t *testing.T) {
	router := hotKeyInvalidationRouter(t)
	slot := hotKeyInvalidationSlot()
	key := hotKeyCacheKey{database: 0, key: hotKeyInvalidationKey}
	now := time.Now().UnixNano()

	claim := router.slotVersions[slot].Int64()
	router.hotKeyCache.storeClaimed(key, slot, claim, []byte("value-A"), now)
	if _, _, ok := router.hotKeyCacheLookup(0, []byte(hotKeyInvalidationKey)); !ok {
		t.Fatal("expected a cache hit before the switch")
	}

	batch := router.hotKeyCacheBeginSlotsBatch()
	defer router.hotKeyCacheEndSlotsBatch(batch)

	// This is exactly what Router.FillSlots does per slot: blockAndWait, bump
	// the slot version, publish and unblock the new backend. The batch scan is
	// deferred to the end of the batch.
	router.mu.Lock()
	router.fillSlot(&models.Slot{
		Id:            slot,
		BackendAddr:   "127.0.0.1:2",
		ForwardMethod: models.ForwardSync,
	}, false, nil)
	router.mu.Unlock()

	// The scan has provably not run: the stale entry is still in its shard.
	if e, ok := router.hotKeyCache.getEntry(key, now, claim); !ok || e == nil {
		t.Fatal("the test did not reproduce the deferred-scan window: the entry is already gone")
	}
	if _, _, ok := router.hotKeyCacheLookup(0, []byte(hotKeyInvalidationKey)); ok {
		t.Fatal("lookup served the old backend's value after the slot was unblocked to the new backend")
	}
}

// TestHotKeyCacheSlotVersionFenceRejectsReinsertedEntry proves the fence for
// each public route-change entry point: once the slot version has moved on, an
// entry that still carries the previous version is rejected even when it is
// present in the shard. That is independent of when (or whether) the batch
// scan removes it.
func TestHotKeyCacheSlotVersionFenceRejectsReinsertedEntry(t *testing.T) {
	entryPoints := []struct {
		name  string
		apply func(t *testing.T, router *Router)
	}{
		{"Router.FillSlot", func(t *testing.T, router *Router) {
			if err := router.FillSlot(&models.Slot{
				Id: hotKeyInvalidationSlot(), BackendAddr: "127.0.0.1:2", ForwardMethod: models.ForwardSync,
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{"Router.FillSlots", func(t *testing.T, router *Router) {
			if err := router.FillSlots([]*models.Slot{{
				Id: hotKeyInvalidationSlot(), BackendAddr: "127.0.0.1:2", ForwardMethod: models.ForwardSync,
			}}); err != nil {
				t.Fatal(err)
			}
		}},
		{"Router.SwitchMasters", func(t *testing.T, router *Router) {
			if err := router.SwitchMasters(map[int]string{0: "127.0.0.1:2"}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range entryPoints {
		t.Run(tt.name, func(t *testing.T) {
			router := hotKeyInvalidationRouter(t)
			slot := hotKeyInvalidationSlot()
			key := hotKeyCacheKey{database: 0, key: hotKeyInvalidationKey}
			now := time.Now().UnixNano()
			stale := router.slotVersions[slot].Int64()
			if _, _, ok := router.hotKeyCacheLookup(0, []byte(hotKeyInvalidationKey)); ok {
				t.Fatal("expected a miss on an empty cache")
			}

			tt.apply(t, router)
			if got := router.slotVersions[slot].Int64(); got <= stale {
				t.Fatalf("slot version after the route change = %d, want > %d", got, stale)
			}

			// Re-publish the value the old backend produced, with the claim it
			// would have carried. The batch scan has already run, so only the
			// version fence can reject it now.
			router.hotKeyCache.storeClaimed(key, slot, stale, []byte("value-A"), now)
			if _, ok := router.hotKeyCache.getEntry(key, now, stale); !ok {
				t.Fatal("failed to re-publish the stale entry")
			}
			if resp, _, ok := router.hotKeyCacheLookup(0, []byte(hotKeyInvalidationKey)); ok {
				t.Fatalf("lookup served the stale value %q", resp.Value)
			}
		})
	}
}

// TestHotKeyCacheVersionMismatchCountsAsMiss pins the exact Hits/Misses
// accounting: an entry that is present but was captured under a previous slot
// version is a miss, not a hit. The lookup is the only path touching the
// counters, so the expected values are deterministic.
func TestHotKeyCacheVersionMismatchCountsAsMiss(t *testing.T) {
	router := hotKeyInvalidationRouter(t)
	slot := hotKeyInvalidationSlot()
	key := hotKeyCacheKey{database: 0, key: hotKeyInvalidationKey}
	now := time.Now().UnixNano()
	claim := router.slotVersions[slot].Int64()
	router.hotKeyCache.storeClaimed(key, slot, claim, []byte("value-A"), now)

	if _, _, ok := router.hotKeyCacheLookup(0, []byte(hotKeyInvalidationKey)); !ok {
		t.Fatal("expected a cache hit before the version bump")
	}
	if got := router.hotKeyCache.Stats(); got.Hits != 1 || got.Misses != 0 {
		t.Fatalf("after one hit: hits=%d misses=%d, want 1/0", got.Hits, got.Misses)
	}

	// Bump the version while a batch keeps the entry in its shard (the same
	// deferred-scan window a batched route change opens).
	batch := router.hotKeyCacheBeginSlotsBatch()
	defer router.hotKeyCacheEndSlotsBatch(batch)
	router.hotKeyCacheInvalidateSlot(slot)
	if got := router.slotVersions[slot].Int64(); got == claim {
		t.Fatalf("slot version did not move: %d", got)
	}

	if resp, _, ok := router.hotKeyCacheLookup(0, []byte(hotKeyInvalidationKey)); ok {
		t.Fatalf("lookup served %q from the previous slot version", resp.Value)
	}
	if got := router.hotKeyCache.Stats(); got.Hits != 1 || got.Misses != 1 {
		t.Fatalf("after a version-mismatch lookup: hits=%d misses=%d, want 1/1", got.Hits, got.Misses)
	}
}

// TestHotKeyCacheSwitchServesNewBackend is the end-to-end acceptance test: a
// hot key cached from backend A must be re-read from backend B immediately
// after the slot is re-routed, for both the explicit FillSlot path and the
// sentinel-driven SwitchMasters path.
func TestHotKeyCacheSwitchServesNewBackend(t *testing.T) {
	tests := []struct {
		name  string
		apply func(t *testing.T, router *Router, slot int, addr string)
	}{
		{"Router.FillSlot", func(t *testing.T, router *Router, slot int, addr string) {
			if err := router.FillSlot(&models.Slot{
				Id: slot, BackendAddr: addr, ForwardMethod: models.ForwardSync,
			}); err != nil {
				t.Fatal(err)
			}
		}},
		{"Router.SwitchMasters", func(t *testing.T, router *Router, slot int, addr string) {
			if err := router.SwitchMasters(map[int]string{hotKeySwitchGroup: addr}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backendA := hotKeySwitchBackend(t, "value-A", "run-a")
			backendB := hotKeySwitchBackend(t, "value-B", "run-b")

			const key = hotKeyInvalidationKey
			slot := hotKeyInvalidationSlot()
			config := newHotKeyCacheTestConfig(key)
			router := NewRouter(config)
			t.Cleanup(router.Close)
			switchRouterToBackend(t, router, backendA.Addr())
			waitBackendReady(t, router, backendA.Addr())

			session := &Session{config: config}
			for i := 0; i < 2; i++ {
				if resp := hotKeyCacheCall(t, session, router, "GET", key); string(resp.Value) != "value-A" {
					t.Fatalf("GET %d before the switch = %q, want value-A", i, resp.Value)
				}
			}
			if gets := backendA.CountCommand("GET"); gets != 1 {
				t.Fatalf("backend A GET count before the switch = %d, want 1 (the second GET must be a hit)", gets)
			}
			version := router.slotVersions[slot].Int64()

			tt.apply(t, router, slot, backendB.Addr())
			if got := router.slotVersions[slot].Int64(); got <= version {
				t.Fatalf("slot version after the switch = %d, want > %d", got, version)
			}
			// The entry the old backend produced must be unusable right away,
			// before any backend traffic re-populates the cache.
			if resp, _, ok := router.hotKeyCacheLookup(0, []byte(key)); ok {
				t.Fatalf("the old backend's value %q is still cached after the switch", resp.Value)
			}
			waitBackendReady(t, router, backendB.Addr())

			if resp := hotKeyCacheCall(t, session, router, "GET", key); string(resp.Value) != "value-B" {
				t.Fatalf("GET after the switch = %q, want value-B (stale value served from the old backend)", resp.Value)
			}
			if gets := backendA.CountCommand("GET"); gets != 1 {
				t.Fatalf("backend A served %d GETs, want 1: the switched slot went back to the old backend", gets)
			}
			if resp, _, ok := router.hotKeyCacheLookup(0, []byte(key)); ok && string(resp.Value) != "value-B" {
				t.Fatalf("cached value after the switch = %q, want value-B", resp.Value)
			}
		})
	}
}
