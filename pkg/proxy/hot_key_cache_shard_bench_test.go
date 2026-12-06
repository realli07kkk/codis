// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"container/list"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/sync2/atomic2"
)

// This file keeps a frozen copy of the pre-sharding HotKeyCache (a single
// mutex, a container/list LRU and a copy-on-hit value) as the benchmark and
// behaviour oracle for the sharded cache. It is test-only on purpose: the
// production implementation must not regress against these numbers.
type legacyHotKeyCacheEntry struct {
	key      hotKeyCacheKey
	value    []byte
	slot     int
	expireAt int64
	element  *list.Element
}

type legacyHotKeyCache struct {
	ttl          time.Duration
	maxEntries   int
	maxValueSize int

	mu      sync.Mutex
	entries map[hotKeyCacheKey]*legacyHotKeyCacheEntry
	lru     *list.List

	hits          atomic2.Int64
	misses        atomic2.Int64
	stores        atomic2.Int64
	invalidations atomic2.Int64
	evictions     atomic2.Int64
}

func newLegacyHotKeyCache(maxEntries int, ttl time.Duration) *legacyHotKeyCache {
	return &legacyHotKeyCache{
		ttl:        ttl,
		maxEntries: maxEntries,
		// The production default is "64kb"; the oracle only ever stores
		// values well below that limit.
		maxValueSize: 64 * 1024,
		entries:      make(map[hotKeyCacheKey]*legacyHotKeyCacheEntry),
		lru:          list.New(),
	}
}

func (c *legacyHotKeyCache) get(k hotKeyCacheKey, now int64) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	e := c.entries[k]
	if e == nil {
		c.misses.Incr()
		return nil, false
	}
	if now >= e.expireAt {
		c.removeElement(e, false)
		c.misses.Incr()
		return nil, false
	}
	c.lru.MoveToFront(e.element)
	c.hits.Incr()
	return append([]byte(nil), e.value...), true
}

func (c *legacyHotKeyCache) store(k hotKeyCacheKey, slot int, value []byte, now int64) {
	if value == nil || len(value) > c.maxValueSize {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if e := c.entries[k]; e != nil {
		e.value = append(e.value[:0], value...)
		e.slot = slot
		e.expireAt = now + int64(c.ttl)
		c.lru.MoveToFront(e.element)
		c.stores.Incr()
		return
	}

	e := &legacyHotKeyCacheEntry{
		key:      k,
		value:    append([]byte(nil), value...),
		slot:     slot,
		expireAt: now + int64(c.ttl),
	}
	e.element = c.lru.PushFront(e)
	c.entries[k] = e
	c.stores.Incr()

	for len(c.entries) > c.maxEntries {
		back := c.lru.Back()
		if back == nil {
			break
		}
		c.removeElement(back.Value.(*legacyHotKeyCacheEntry), true)
	}
}

func (c *legacyHotKeyCache) removeElement(e *legacyHotKeyCacheEntry, eviction bool) {
	delete(c.entries, e.key)
	c.lru.Remove(e.element)
	if eviction {
		c.evictions.Incr()
	}
}

func (c *legacyHotKeyCache) invalidateKey(database int32, key string) {
	k := hotKeyCacheKey{database: database, key: key}
	c.mu.Lock()
	if e := c.entries[k]; e != nil {
		c.removeElement(e, false)
		c.invalidations.Incr()
	}
	c.mu.Unlock()
}

func (c *legacyHotKeyCache) invalidateDatabase(database int32) {
	c.mu.Lock()
	var n int64
	for _, e := range c.entries {
		if e.key.database == database {
			c.removeElement(e, false)
			n++
		}
	}
	if n != 0 {
		c.invalidations.Add(n)
	}
	c.mu.Unlock()
}

// invalidateSlot reproduces the pre-change FillSlots cost: one full scan of
// every cached entry per slot.
func (c *legacyHotKeyCache) invalidateSlot(slot int) {
	c.mu.Lock()
	var n int64
	for _, e := range c.entries {
		if e.slot == slot {
			c.removeElement(e, false)
			n++
		}
	}
	if n != 0 {
		c.invalidations.Add(n)
	}
	c.mu.Unlock()
}

func (c *legacyHotKeyCache) entriesCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

func legacyHotKeyCacheKeys(n int) []hotKeyCacheKey {
	keys := make([]hotKeyCacheKey, n)
	for i := range keys {
		keys[i] = hotKeyCacheKey{database: 0, key: fmt.Sprintf("hot-key-%04d", i)}
	}
	return keys
}

func BenchmarkLegacyHotKeyCacheHit(b *testing.B) {
	const valueSize = 64
	now := time.Now().UnixNano()
	c := newLegacyHotKeyCache(MaxSlotNum, time.Hour)
	keys := legacyHotKeyCacheKeys(MaxSlotNum)
	value := make([]byte, valueSize)
	for i := range keys {
		c.store(keys[i], i, value, now)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, ok := c.get(keys[i%MaxSlotNum], now)
		if !ok || len(v) != valueSize {
			b.Fatal("unexpected cache miss")
		}
	}
}

func BenchmarkLegacyFillSlotsInvalidation(b *testing.B) {
	now := time.Now().UnixNano()
	c := newLegacyHotKeyCache(MaxSlotNum, time.Hour)
	keys := legacyHotKeyCacheKeys(MaxSlotNum)
	value := make([]byte, 64)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		for j := range keys {
			c.store(keys[j], j, value, now)
		}
		b.StartTimer()

		// The pre-change FillSlots: one full-table scan per slot.
		for slot := 0; slot < MaxSlotNum; slot++ {
			c.invalidateSlot(slot)
		}
	}
}

func newShardBenchCache() *HotKeyCache {
	config := newHotKeyCacheTestConfig("hot")
	config.HotKeyCacheMaxEntries = MaxSlotNum
	config.HotKeyCacheTTL.Set(time.Hour)
	return newHotKeyCache(config)
}

func BenchmarkHotKeyCacheHit(b *testing.B) {
	const valueSize = 64
	now := time.Now().UnixNano()
	c := newShardBenchCache()
	keys := legacyHotKeyCacheKeys(MaxSlotNum)
	value := make([]byte, valueSize)
	for i := range keys {
		c.store(keys[i], i, value, now)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, ok := getResp(c, keys[i%MaxSlotNum], now)
		if !ok || len(resp.Value) != valueSize {
			b.Fatal("unexpected cache miss")
		}
	}
}

func BenchmarkHotKeyCacheHitParallel(b *testing.B) {
	const valueSize = 64
	now := time.Now().UnixNano()
	c := newShardBenchCache()
	keys := legacyHotKeyCacheKeys(MaxSlotNum)
	value := make([]byte, valueSize)
	for i := range keys {
		c.store(keys[i], i, value, now)
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			resp, ok := getResp(c, keys[i%MaxSlotNum], now)
			if !ok || len(resp.Value) != valueSize {
				b.Fatal("unexpected cache miss")
			}
			i++
		}
	})
}

func BenchmarkLegacyHotKeyCacheHitParallel(b *testing.B) {
	const valueSize = 64
	now := time.Now().UnixNano()
	c := newLegacyHotKeyCache(MaxSlotNum, time.Hour)
	keys := legacyHotKeyCacheKeys(MaxSlotNum)
	value := make([]byte, valueSize)
	for i := range keys {
		c.store(keys[i], i, value, now)
	}

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			v, ok := c.get(keys[i%MaxSlotNum], now)
			if !ok || len(v) != valueSize {
				b.Fatal("unexpected cache miss")
			}
			i++
		}
	})
}

func BenchmarkFillSlotsInvalidation(b *testing.B) {
	now := time.Now().UnixNano()
	c := newShardBenchCache()
	keys := legacyHotKeyCacheKeys(MaxSlotNum)
	value := make([]byte, 64)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		for j := range keys {
			c.store(keys[j], j, value, now)
		}
		b.StartTimer()

		// One FillSlots push: 1024 slots recorded in a bitmap, one scan.
		batch := c.beginSlotsBatch()
		for slot := 0; slot < MaxSlotNum; slot++ {
			c.invalidateSlot(slot)
		}
		c.endSlotsBatch(batch)
	}
}

// Large hot values are the case where the copy on every hit used to matter: the
// old implementation copied the whole value per hit, the sharded cache hands
// out the pre-encoded response.
func BenchmarkHotKeyCacheHitLargeValue(b *testing.B) {
	const valueSize = 64 * 1024
	now := time.Now().UnixNano()
	c := newShardBenchCache()
	keys := legacyHotKeyCacheKeys(MaxSlotNum)
	value := make([]byte, valueSize)
	for i := range keys {
		c.store(keys[i], i, value, now)
	}

	b.SetBytes(valueSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp, ok := getResp(c, keys[i%MaxSlotNum], now)
		if !ok || len(resp.Value) != valueSize {
			b.Fatal("unexpected cache miss")
		}
	}
}

func BenchmarkLegacyHotKeyCacheHitLargeValue(b *testing.B) {
	const valueSize = 64 * 1024
	now := time.Now().UnixNano()
	c := newLegacyHotKeyCache(MaxSlotNum, time.Hour)
	keys := legacyHotKeyCacheKeys(MaxSlotNum)
	value := make([]byte, valueSize)
	for i := range keys {
		c.store(keys[i], i, value, now)
	}

	b.SetBytes(valueSize)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		v, ok := c.get(keys[i%MaxSlotNum], now)
		if !ok || len(v) != valueSize {
			b.Fatal("unexpected cache miss")
		}
	}
}
