// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// hotKeyRefcountKeys returns n distinct hot keys and their slots.
func hotKeyRefcountKeys(n int) ([]string, []int) {
	keys := make([]string, n)
	slots := make([]int, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("hot-refcount-%d", i)
		slots[i] = int(Hash([]byte(keys[i])) % MaxSlotNum)
	}
	return keys, slots
}

func hotKeyRefcountAssertLive(t *testing.T, want int64, step string) {
	t.Helper()
	if got := redis.RawBuffersLive(); got != want {
		t.Fatalf("%s: live RawBuffers = %d, want %d (a cached frame was not released, or was released twice)",
			step, got, want)
	}
}

// TestHotKeyCacheRawFrameRefcountReturnsToBaseline is the Defect-1 acceptance
// test: the frame a cache entry owns is handed back on every way an entry can
// leave the cache — overwrite, expire, evict, key/database/slot invalidation,
// route change and router close — so the live-buffer count (and therefore the
// borrowed 4 KiB slab, which Release returns to the pool at the same moment)
// returns to exactly its baseline.
func TestHotKeyCacheRawFrameRefcountReturnsToBaseline(t *testing.T) {
	startRawBufferTracking(t)
	base := redis.RawBuffersLive()

	const n = 8
	keys, slots := hotKeyRefcountKeys(n)
	now := time.Now().UnixNano()

	t.Run("overwrite", func(t *testing.T) {
		c := newShardCacheForTest(t, 64, time.Hour, keys...)
		for i, k := range keys {
			c.storeClaimed(hotKeyCacheKey{key: k}, slots[i], 0, []byte("value"), now)
		}
		hotKeyRefcountAssertLive(t, base+n, "after storing")
		for i, k := range keys {
			c.storeClaimed(hotKeyCacheKey{key: k}, slots[i], 0, []byte("value-2"), now)
		}
		// A refresh replaces the entry: the previous frame must be gone and the
		// new one live, so the total is unchanged, not doubled.
		hotKeyRefcountAssertLive(t, base+n, "after overwriting")
		for _, k := range keys {
			c.invalidateKey(0, []byte(k))
		}
		hotKeyRefcountAssertLive(t, base, "after invalidating")
	})

	t.Run("expire", func(t *testing.T) {
		c := newShardCacheForTest(t, 64, time.Millisecond, keys...)
		const t0 = int64(1)
		for i, k := range keys {
			c.storeClaimed(hotKeyCacheKey{key: k}, slots[i], 0, []byte("value"), t0)
		}
		hotKeyRefcountAssertLive(t, base+n, "after storing")
		for _, k := range keys {
			if _, ok := c.getEntry(hotKeyCacheKey{key: k}, t0+int64(2*time.Millisecond), 0); ok {
				t.Fatalf("key %q did not expire", k)
			}
		}
		hotKeyRefcountAssertLive(t, base, "after expiring")
	})

	t.Run("evict", func(t *testing.T) {
		c := newShardCacheForTest(t, 2, time.Hour, keys...)
		for i, k := range keys {
			c.storeClaimed(hotKeyCacheKey{key: k}, slots[i], 0, []byte("value"), now)
		}
		hotKeyRefcountAssertLive(t, base+2, "after eviction")
		if evictions := c.Stats().Evictions; evictions != int64(n-2) {
			t.Fatalf("evictions = %d, want %d", evictions, n-2)
		}
		for _, k := range keys {
			c.invalidateKey(0, []byte(k))
		}
		hotKeyRefcountAssertLive(t, base, "after invalidating the survivors")
	})

	t.Run("invalidate", func(t *testing.T) {
		c := newShardCacheForTest(t, 64, time.Hour, keys...)
		storeAll := func() {
			for i, k := range keys {
				c.storeClaimed(hotKeyCacheKey{key: k}, slots[i], 0, []byte("value"), now)
			}
			hotKeyRefcountAssertLive(t, base+n, "after storing")
		}

		storeAll()
		if removed := c.invalidateRemote(0, [][]byte{[]byte(keys[0]), []byte(keys[1])}); removed != 2 {
			t.Fatalf("invalidateRemote removed %d entries, want 2", removed)
		}
		hotKeyRefcountAssertLive(t, base+n-2, "after invalidateRemote")
		for _, k := range keys {
			c.invalidateKey(0, []byte(k))
		}
		hotKeyRefcountAssertLive(t, base, "after invalidateKey")

		storeAll()
		c.invalidateDatabase(0)
		hotKeyRefcountAssertLive(t, base, "after invalidateDatabase")

		// A single slot invalidation scans immediately (no open batch).
		storeAll()
		for _, slot := range slots {
			c.invalidateSlot(slot)
		}
		hotKeyRefcountAssertLive(t, base, "after invalidateSlot")
	})

	t.Run("route change", func(t *testing.T) {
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
			{"Router.Close", func(t *testing.T, router *Router) {
				router.Close()
			}},
		}
		for _, tt := range entryPoints {
			t.Run(tt.name, func(t *testing.T) {
				router := hotKeyInvalidationRouter(t)
				slot := hotKeyInvalidationSlot()
				router.hotKeyCache.storeClaimed(
					hotKeyCacheKey{database: 0, key: hotKeyInvalidationKey},
					slot, router.slotVersions[slot].Int64(), []byte("value"), now,
				)
				hotKeyRefcountAssertLive(t, base+1, "after storing")
				tt.apply(t, router)
				hotKeyRefcountAssertLive(t, base, "after the route change")
			})
		}
	})

	t.Run("hit", func(t *testing.T) {
		c := newShardCacheForTest(t, 64, time.Hour, keys...)
		value := []byte("serve-me")
		c.storeClaimed(hotKeyCacheKey{key: keys[0]}, slots[0], 0, value, now)
		hotKeyRefcountAssertLive(t, base+1, "after storing")

		// RawBuffersLive counts buffers that still hold a reference, so a hit
		// does not change it; the reference count of the frame is what proves
		// the hit took exactly one reference of its own.
		want := hotKeyLegacyFrame(t, value)
		e1, ok := c.acquireEntry(hotKeyCacheKey{key: keys[0]}, now, 0)
		if !ok {
			t.Fatal("expected a hit")
		}
		e2, ok := c.acquireEntry(hotKeyCacheKey{key: keys[0]}, now, 0)
		if !ok {
			t.Fatal("expected a second hit")
		}
		hotKeyRefcountAssertLive(t, base+1, "while two hits hold the frame")
		if refcnt := e1.raw.Refcnt(); refcnt != 3 {
			t.Fatalf("frame refcnt with the entry and two hits = %d, want 3", refcnt)
		}
		if got := e2.raw.Bytes(); !bytes.Equal(got, want) {
			t.Fatalf("hit frame = %q, want %q", got, want)
		}
		if &e1.raw.Bytes()[0] != &e2.raw.Bytes()[0] {
			t.Fatal("a hit copied the cached frame instead of sharing it")
		}
		e2.release()
		if refcnt := e1.raw.Refcnt(); refcnt != 2 {
			t.Fatalf("frame refcnt after one hit released = %d, want 2", refcnt)
		}

		// Invalidate while the hit still owns a reference: the entry drops its
		// own reference, the frame must stay valid for the hit (this is what a
		// delete-time Release without a hit-side Retain would break).
		c.invalidateKey(0, []byte(keys[0]))
		if refcnt := e1.raw.Refcnt(); refcnt != 1 {
			t.Fatalf("frame refcnt after invalidation = %d, want 1", refcnt)
		}
		if got := e1.raw.Bytes(); !bytes.Equal(got, want) {
			t.Fatalf("frame bytes after invalidation = %q, want %q", got, want)
		}
		hotKeyRefcountAssertLive(t, base+1, "after invalidating an entry a hit still holds")
		e1.release()
		hotKeyRefcountAssertLive(t, base, "after the last holder released")
	})
}

// TestHotKeyCacheHitRefcountThroughSession drives a real cache hit through
// handleRequestGet and the session writer, which is the path that owns the
// request's frame reference. The entry's own frame stays live until the entry
// is invalidated, and nothing is left behind afterwards.
func TestHotKeyCacheHitRefcountThroughSession(t *testing.T) {
	var gets int
	s := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if strings.ToUpper(args[0]) == "GET" {
			gets++
			return redistest.Bulk("value")
		}
		t.Fatalf("unexpected command: %v", args)
		return nil
	})
	config := newHotKeyCacheTestConfig("hot")
	router := newHotKeyCacheTestRouter(t, config, s.Addr(), "hot")

	startRawBufferTracking(t)
	base := redis.RawBuffersLive()

	session := &Session{config: config}
	for i := 0; i < 3; i++ {
		resp := hotKeyCacheCall(t, session, router, "GET", "hot")
		if !resp.IsBulkBytes() || string(resp.Value) != "value" {
			t.Fatalf("GET resp = %v", resp)
		}
	}
	if gets != 1 {
		t.Fatalf("backend GET count = %d, want 1 (the rest must be hits)", gets)
	}
	// One cached entry, and no frame left over from the three requests.
	hotKeyRefcountAssertLive(t, base+1, "after the cached hits")

	router.Close()
	hotKeyRefcountAssertLive(t, base, "after router close")
}
