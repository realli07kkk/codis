// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
)

const hotKeyInvalidationKey = "hot"

func hotKeyInvalidationSlot() int {
	return int(Hash([]byte(hotKeyInvalidationKey)) % MaxSlotNum)
}

// hotKeyInvalidationRouter builds a router whose slots point at an
// unreachable-but-valid backend address (Retain never dials until the
// connection is used) and whose hot key cache is enabled for one key.
func hotKeyInvalidationRouter(t *testing.T) *Router {
	t.Helper()
	config := newHotKeyCacheTestConfig(hotKeyInvalidationKey)
	router := NewRouter(config)
	t.Cleanup(router.Close)

	// Every slot but the hot key's own is in group 1, so a SwitchMasters call
	// for group 0 moves exactly the slot under test.
	slots := make([]*models.Slot, 0, MaxSlotNum)
	for i := 0; i < MaxSlotNum; i++ {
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
		Id:            hotKeyInvalidationSlot(),
		BackendAddr:   "127.0.0.1:1",
		ForwardMethod: models.ForwardSync,
	}); err != nil {
		t.Fatal(err)
	}
	return router
}

func cacheHotKeyForInvalidation(t *testing.T, router *Router) (*HotKeyCache, hotKeyCacheKey) {
	t.Helper()
	cache := router.hotKeyCache
	key := hotKeyCacheKey{database: 0, key: hotKeyInvalidationKey}
	cache.store(key, hotKeyInvalidationSlot(), []byte("value"), time.Now().UnixNano())
	if e, ok := cache.getEntry(key, time.Now().UnixNano(), 0); !ok || e == nil {
		t.Fatal("failed to prime the hot key cache")
	}
	return cache, key
}

// TestHotKeyCacheInvalidatedByEveryRouteChangeEntryPoint is the GAP-3
// acceptance test: every topology entry point drops a cached hot key and each
// one still performs exactly one invalidation scan for its whole batch.
func TestHotKeyCacheInvalidatedByEveryRouteChangeEntryPoint(t *testing.T) {
	slot := hotKeyInvalidationSlot()
	slotUpdate := func(locked bool) []*models.Slot {
		return []*models.Slot{{
			Id:            slot,
			BackendAddr:   "127.0.0.1:2",
			Locked:        locked,
			ForwardMethod: models.ForwardSync,
		}}
	}

	tests := []struct {
		name  string
		apply func(t *testing.T, router *Router)
	}{
		{
			name: "Proxy.FillSlots",
			apply: func(t *testing.T, router *Router) {
				p := &Proxy{config: router.config, router: router}
				if err := p.FillSlots(slotUpdate(false)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "Proxy.FillSlot",
			apply: func(t *testing.T, router *Router) {
				p := &Proxy{config: router.config, router: router}
				if err := p.FillSlot(slotUpdate(false)[0]); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "Router.FillSlots",
			apply: func(t *testing.T, router *Router) {
				if err := router.FillSlots(slotUpdate(false)); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "Router.FillSlot",
			apply: func(t *testing.T, router *Router) {
				if err := router.FillSlot(slotUpdate(false)[0]); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "Router.SwitchMasters",
			apply: func(t *testing.T, router *Router) {
				if err := router.SwitchMasters(map[int]string{0: "127.0.0.1:2"}); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "Router.Close",
			apply: func(t *testing.T, router *Router) {
				router.Close()
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := hotKeyInvalidationRouter(t)
			cache, key := cacheHotKeyForInvalidation(t, router)

			scans := cache.slotScans.Int64()
			tt.apply(t, router)

			if e, ok := cache.getEntry(key, time.Now().UnixNano(), 0); ok || e != nil {
				t.Fatalf("%s did not invalidate the cached hot key", tt.name)
			}
			if entries := cache.Stats().Entries; entries != 0 {
				t.Fatalf("%s left %d cache entries", tt.name, entries)
			}
			// The whole route change folds into one bitmap scan.
			if got := cache.slotScans.Int64() - scans; got != 1 {
				t.Fatalf("%s performed %d invalidation scans, want 1", tt.name, got)
			}
		})
	}
}
