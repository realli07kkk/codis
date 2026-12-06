// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"runtime"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
	"github.com/CodisLabs/codis/pkg/utils/bytesize"
)

func newShardCacheForTest(t *testing.T, maxEntries int, ttl time.Duration, keys ...string) *HotKeyCache {
	t.Helper()
	config := newHotKeyCacheTestConfig(keys...)
	config.HotKeyCacheMaxEntries = maxEntries
	config.HotKeyCacheTTL.Set(ttl)
	if len(keys) == 0 {
		config.HotKeyCacheKeys = []string{"hot"}
	}
	return newHotKeyCache(config)
}

func hotKeyTestKey(i int) hotKeyCacheKey {
	return hotKeyCacheKey{database: 0, key: "hot-" + strconv.Itoa(i)}
}

// getResp is the read-only *redis.Resp view of a hit, for the tests and
// benchmarks that only inspect the cached tree.
func getResp(c *HotKeyCache, k hotKeyCacheKey, now int64) (*redis.Resp, bool) {
	e, ok := c.getEntry(k, now, 0)
	if !ok {
		return nil, false
	}
	return e.resp, true
}

// TestHotKeyCacheSemanticsMatchLegacyOracle replays the same operation script
// against the sharded cache and against the frozen pre-sharding implementation
// and requires identical counters and values.
func TestHotKeyCacheSemanticsMatchLegacyOracle(t *testing.T) {
	const maxEntries = 8
	const ttl = 100 * time.Millisecond

	sharded := newShardCacheForTest(t, maxEntries, ttl)
	legacy := newLegacyHotKeyCache(maxEntries, ttl)

	now := int64(1000)
	value := []byte("value-0123456789")

	probe := func(step string, i int) bool {
		t.Helper()
		resp, ok := getResp(sharded, hotKeyTestKey(i), now)
		value, legacyOK := legacy.get(hotKeyTestKey(i), now)
		if ok != legacyOK {
			t.Fatalf("%s: sharded hit = %v, legacy hit = %v", step, ok, legacyOK)
		}
		if ok && string(resp.Value) != string(value) {
			t.Fatalf("%s: sharded value = %q, legacy value = %q", step, resp.Value, value)
		}
		return ok
	}

	checkStats := func(step string) {
		t.Helper()
		got := sharded.Stats()
		want := HotKeyCacheStats{
			Enabled:       true,
			Entries:       legacy.entriesCount(),
			Hits:          legacy.hits.Int64(),
			Misses:        legacy.misses.Int64(),
			Stores:        legacy.stores.Int64(),
			Invalidations: legacy.invalidations.Int64(),
			Evictions:     legacy.evictions.Int64(),
		}
		if got != want {
			t.Fatalf("%s: sharded stats = %+v, legacy stats = %+v", step, got, want)
		}
	}

	// Misses, then stores and hits.
	for i := 0; i < 5; i++ {
		k := hotKeyTestKey(i)
		if resp, ok := getResp(sharded, k, now); ok || resp != nil {
			t.Fatalf("%s: unexpected hit", k.key)
		}
		if v, ok := legacy.get(k, now); ok || v != nil {
			t.Fatalf("%s: unexpected legacy hit", k.key)
		}
		sharded.store(k, i, value, now)
		legacy.store(k, i, value, now)
	}
	checkStats("store")

	for i := 0; i < 5; i++ {
		k := hotKeyTestKey(i)
		resp, ok := getResp(sharded, k, now)
		if !ok || string(resp.Value) != string(value) || !resp.IsBulkBytes() {
			t.Fatalf("%s: sharded get = %v %v", k.key, resp, ok)
		}
		v, ok := legacy.get(k, now)
		if !ok || string(v) != string(value) {
			t.Fatalf("%s: legacy get = %q %v", k.key, v, ok)
		}
	}
	checkStats("hit")

	// TTL expiry: both implementations drop the entry on the next access.
	now += int64(ttl)
	for i := 0; i < 5; i++ {
		k := hotKeyTestKey(i)
		if _, ok := getResp(sharded, k, now); ok {
			t.Fatalf("%s: expired entry must miss", k.key)
		}
		if _, ok := legacy.get(k, now); ok {
			t.Fatalf("%s: expired legacy entry must miss", k.key)
		}
	}
	checkStats("expired")
	if entries := sharded.Stats().Entries; entries != 0 {
		t.Fatalf("entries after expiry = %d", entries)
	}

	// Invalidations: key, database and slot.
	for i := 0; i < 5; i++ {
		k := hotKeyTestKey(i)
		sharded.store(k, i, value, now)
		legacy.store(k, i, value, now)
	}
	sharded.invalidateKey(0, []byte(hotKeyTestKey(0).key))
	legacy.invalidateKey(0, hotKeyTestKey(0).key)
	checkStats("invalidate-key")
	if !probe("invalidate-key", 1) {
		t.Fatal("invalidateKey dropped an unrelated key")
	}

	sharded.invalidateSlot(2)
	legacy.invalidateSlot(2)
	checkStats("invalidate-slot")
	if probe("invalidate-slot", 2) {
		t.Fatal("invalidateSlot did not drop the slot entry")
	}

	sharded.invalidateDatabase(0)
	legacy.invalidateDatabase(0)
	checkStats("invalidate-db")
	if entries := sharded.Stats().Entries; entries != 0 {
		t.Fatalf("entries after invalidateDatabase = %d", entries)
	}

	// Capacity: maxEntries is a global bound in both implementations and the
	// eviction counters agree. The Clock victim may differ from the exact LRU
	// victim, which is the accepted approximation.
	for i := 0; i < maxEntries+3; i++ {
		k := hotKeyTestKey(i)
		sharded.store(k, i%MaxSlotNum, value, now)
		legacy.store(k, i%MaxSlotNum, value, now)
	}
	checkStats("capacity")
	if entries := sharded.Stats().Entries; entries != maxEntries {
		t.Fatalf("entries after capacity overflow = %d, want %d", entries, maxEntries)
	}
	if evictions := sharded.Stats().Evictions; evictions != 3 {
		t.Fatalf("evictions after capacity overflow = %d, want 3", evictions)
	}

	// A refresh of an existing key must not grow the entry count.
	before := sharded.Stats()
	sharded.store(hotKeyTestKey(maxEntries+2), 0, []byte("refreshed"), now)
	legacy.store(hotKeyTestKey(maxEntries+2), 0, []byte("refreshed"), now)
	if after := sharded.Stats(); after.Entries != before.Entries || after.Evictions != before.Evictions {
		t.Fatalf("refresh changed the entry count: before %+v after %+v", before, after)
	}
	checkStats("refresh")
	if resp, ok := getResp(sharded, hotKeyTestKey(maxEntries+2), now); !ok || string(resp.Value) != "refreshed" {
		t.Fatalf("refresh not visible: %v %v", resp, ok)
	}
}

// TestHotKeyCacheStoredValueIsImmutable guards the zero-copy contract: the
// cached bytes are copied once on store and never alias the caller's buffer,
// and a refresh publishes a new immutable response.
func TestHotKeyCacheStoredValueIsImmutable(t *testing.T) {
	c := newShardCacheForTest(t, 8, time.Hour)
	k := hotKeyTestKey(0)
	now := int64(0)

	buf := []byte("v1")
	c.store(k, 0, buf, now)
	first, ok := getResp(c, k, now)
	if !ok || string(first.Value) != "v1" {
		t.Fatalf("get = %v %v", first, ok)
	}

	buf[0] = 'X'
	if got, _ := getResp(c, k, now); string(got.Value) != "v1" {
		t.Fatalf("cached value aliases the caller buffer: %q", got.Value)
	}

	c.store(k, 0, []byte("v2"), now)
	second, ok := getResp(c, k, now)
	if !ok || string(second.Value) != "v2" {
		t.Fatalf("refreshed get = %v %v", second, ok)
	}
	if string(first.Value) != "v1" {
		t.Fatalf("refresh mutated a response that was already handed out: %q", first.Value)
	}
	if entries := c.Stats().Entries; entries != 1 {
		t.Fatalf("entries after refresh = %d", entries)
	}
}

// TestHotKeyCacheHitIsZeroAlloc asserts the hit path neither copies the value
// nor allocates.
func TestHotKeyCacheHitIsZeroAlloc(t *testing.T) {
	const valueSize = 64
	c := newShardCacheForTest(t, 8, time.Hour)
	k := hotKeyTestKey(0)
	now := int64(1)
	c.store(k, 0, make([]byte, valueSize), now)

	if _, ok := getResp(c, k, now); !ok {
		t.Fatal("expected a hit")
	}

	allocs := testing.AllocsPerRun(1000, func() {
		resp, ok := getResp(c, k, now)
		if !ok || len(resp.Value) != valueSize {
			t.Fatalf("hit = %v %v", resp, ok)
		}
	})
	if allocs != 0 {
		t.Fatalf("hot key cache hit allocates %.2f times per hit, want 0", allocs)
	}
}

// TestHotKeyCacheLookupReturnsSharedResponse proves that the router-level
// lookup hands out the cached response without re-encoding or copying it.
func TestHotKeyCacheLookupReturnsSharedResponse(t *testing.T) {
	s := redistest.NewServer(t, func(args []string) *redistest.Resp {
		return redistest.Bulk("shared-value")
	})
	config := newHotKeyCacheTestConfig("hot")
	router := newHotKeyCacheTestRouter(t, config, s.Addr(), "hot")
	defer router.Close()

	session := &Session{config: config}
	_ = hotKeyCacheCall(t, session, router, "GET", "hot")

	first, _, ok := router.hotKeyCacheLookup(0, []byte("hot"))
	if !ok {
		t.Fatal("expected a cache hit")
	}
	second, _, ok := router.hotKeyCacheLookup(0, []byte("hot"))
	if !ok {
		t.Fatal("expected a second cache hit")
	}
	if first != second {
		t.Fatal("lookup re-encoded the cached response instead of sharing it")
	}
	if &first.Value[0] != &second.Value[0] {
		t.Fatal("lookup copied the cached value bytes")
	}
}

func fillSlotsForTest(t *testing.T, p *Proxy, slots []*models.Slot) {
	t.Helper()
	if err := p.FillSlots(slots); err != nil {
		t.Fatal(err)
	}
}

// TestFillSlotsBatchInvalidatesWithSingleScan is the P5-1 acceptance test: a
// full 1024-slot push performs exactly one invalidation scan, and every
// affected slot's entries are gone afterwards.
func TestFillSlotsBatchInvalidatesWithSingleScan(t *testing.T) {
	config := newHotKeyCacheTestConfig("hot")
	config.BackendNumberDatabases = 1
	p, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	slots := make([]*models.Slot, 0, MaxSlotNum)
	for i := 0; i < MaxSlotNum; i++ {
		slots = append(slots, &models.Slot{
			Id:            i,
			BackendAddr:   "127.0.0.1:1",
			ForwardMethod: models.ForwardSync,
		})
	}
	fillSlotsForTest(t, p, slots)

	cache := p.router.hotKeyCache
	populate := func() {
		now := time.Now().UnixNano()
		for i := 0; i < MaxSlotNum; i++ {
			cache.store(hotKeyCacheKey{key: hotKeyTestKey(i).key}, i, []byte("v"), now)
		}
	}

	populate()
	if entries := cache.Stats().Entries; entries != MaxSlotNum {
		t.Fatalf("entries before the batch = %d", entries)
	}
	scans := cache.slotScans.Int64()
	invalidations := cache.Stats().Invalidations
	fillSlotsForTest(t, p, slots)
	if got := cache.slotScans.Int64() - scans; got != 1 {
		t.Fatalf("full 1024-slot batch performed %d invalidation scans, want 1", got)
	}
	if entries := cache.Stats().Entries; entries != 0 {
		t.Fatalf("entries after the batch = %d", entries)
	}
	if got := cache.Stats().Invalidations - invalidations; got != MaxSlotNum {
		t.Fatalf("batch invalidated %d entries, want %d", got, MaxSlotNum)
	}

	// A batch that only carries a subset of the slots leaves the rest alone.

	// A partially applied batch: only the slots before the invalid one are
	// touched, and the batch still scans once.
	populate()
	partial := make([]*models.Slot, 0, MaxSlotNum)
	for _, m := range slots[:512] {
		partial = append(partial, m)
	}
	// Slot 256 fails midway with an invalid forward method. A malformed slot
	// (nil or out-of-range id) is rejected by Router.FillSlots before any slot
	// is applied, so it cannot exercise the midway-failure path this case is
	// about.
	partial[256] = &models.Slot{Id: 256, BackendAddr: "127.0.0.1:1", ForwardMethod: -1}
	scans = cache.slotScans.Int64()
	if err := p.FillSlots(partial); err == nil {
		t.Fatal("expected the invalid slot to fail the batch")
	}
	if got := cache.slotScans.Int64() - scans; got != 1 {
		t.Fatalf("partial batch performed %d invalidation scans, want 1", got)
	}
	if entries := cache.Stats().Entries; entries != MaxSlotNum-256 {
		t.Fatalf("entries after the partial batch = %d, want %d", entries, MaxSlotNum-256)
	}
	for i := 0; i < MaxSlotNum; i++ {
		_, ok := getResp(cache, hotKeyCacheKey{key: hotKeyTestKey(i).key}, time.Now().UnixNano())
		if applied := i < 256; applied == ok {
			t.Fatalf("slot %d cached = %v after the partial batch (applied = %v)", i, ok, applied)
		}
	}
}

// TestFillSlotsBatchPreservesSingleSlotInvalidation makes sure a standalone
// FillSlot (no batch) still invalidates immediately.
func TestFillSlotsBatchPreservesSingleSlotInvalidation(t *testing.T) {
	config := newHotKeyCacheTestConfig("hot")
	config.BackendNumberDatabases = 1
	p, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	const slot = 7
	m := &models.Slot{Id: slot, BackendAddr: "127.0.0.1:1", ForwardMethod: models.ForwardSync}
	if err := p.FillSlot(m); err != nil {
		t.Fatal(err)
	}
	cache := p.router.hotKeyCache
	cache.store(hotKeyCacheKey{key: "hot"}, slot, []byte("v"), time.Now().UnixNano())
	if entries := cache.Stats().Entries; entries != 1 {
		t.Fatalf("entries = %d", entries)
	}
	scans := cache.slotScans.Int64()
	if err := p.FillSlot(m); err != nil {
		t.Fatal(err)
	}
	if got := cache.slotScans.Int64() - scans; got != 1 {
		t.Fatalf("single FillSlot performed %d scans, want 1", got)
	}
	if entries := cache.Stats().Entries; entries != 0 {
		t.Fatalf("single FillSlot did not invalidate: entries = %d", entries)
	}
}

// TestHotKeyCacheConcurrentReadersInvalidationsAndBatches stresses the sharded
// cache from readers, key/db invalidations and topology pushes at once; it must
// stay race free under -race.
func TestHotKeyCacheConcurrentReadersInvalidationsAndBatches(t *testing.T) {
	config := newHotKeyCacheTestConfig("hot")
	config.BackendNumberDatabases = 1
	p, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	slots := make([]*models.Slot, 0, MaxSlotNum)
	for i := 0; i < MaxSlotNum; i++ {
		slots = append(slots, &models.Slot{
			Id:            i,
			BackendAddr:   "127.0.0.1:1",
			ForwardMethod: models.ForwardSync,
		})
	}
	fillSlotsForTest(t, p, slots)
	cache := p.router.hotKeyCache

	keys := make([]hotKeyCacheKey, 256)
	for i := range keys {
		keys[i] = hotKeyCacheKey{key: hotKeyTestKey(i).key}
		cache.store(keys[i], i, []byte("value"), time.Now().UnixNano())
	}

	var stop atomic.Bool
	var wg sync.WaitGroup

	for reader := 0; reader < 6; reader++ {
		wg.Add(1)
		go func(reader int) {
			defer wg.Done()
			now := time.Now().UnixNano()
			for i := 0; !stop.Load(); i++ {
				k := keys[(reader*37+i)%len(keys)]
				if resp, ok := getResp(cache, k, now); ok && len(resp.Value) == 0 {
					t.Errorf("empty cached value")
					return
				}
			}
		}(reader)
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; !stop.Load(); i++ {
			k := keys[i%len(keys)]
			cache.store(k, i%MaxSlotNum, []byte("value"), time.Now().UnixNano())
			cache.invalidateKey(0, []byte(k.key))
			if i%5 == 0 {
				cache.invalidateDatabase(0)
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 5; i++ {
			batch := p.router.hotKeyCacheBeginSlotsBatch()
			for slot := 0; slot < MaxSlotNum; slot++ {
				p.router.hotKeyCacheInvalidateSlot(slot)
			}
			p.router.hotKeyCacheEndSlotsBatch(batch)
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 3; i++ {
			if err := p.FillSlots(slots); err != nil {
				t.Errorf("FillSlots: %v", err)
				return
			}
		}
	}()

	time.Sleep(150 * time.Millisecond)
	stop.Store(true)
	wg.Wait()

	if stats := cache.Stats(); stats.Entries < 0 || stats.Entries > config.HotKeyCacheMaxEntries {
		t.Fatalf("entries out of range: %+v", stats)
	}
}

// TestReadRuntimeStatsReportsMemoryFields checks the runtime/metrics based
// replacement for runtime.ReadMemStats: every field stays populated and the
// values agree with the old source within the expected tolerance (metrics are
// live, MemStats is the last GC snapshot).
func TestReadRuntimeStatsReportsMemoryFields(t *testing.T) {
	// Keep a large live allocation so the compared fields are well above zero.
	live := make([]byte, 4<<20)
	for i := range live {
		live[i] = byte(i)
	}
	for i := 0; i < 200; i++ {
		runtime.GC()
	}

	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	var stats RuntimeStats
	readRuntimeStats(&stats)

	if stats.General.Alloc == 0 || stats.General.Alloc != stats.Heap.Alloc {
		t.Fatalf("alloc = %d, heap.alloc = %d", stats.General.Alloc, stats.Heap.Alloc)
	}
	if stats.Heap.Objects == 0 || stats.General.Mallocs == 0 || stats.General.Frees == 0 {
		t.Fatalf("objects/mallocs/frees not populated: %+v", stats)
	}
	if stats.General.Sys == 0 {
		t.Fatalf("general.sys not populated: %+v", stats)
	}
	if stats.Heap.Sys != stats.Heap.Idle+stats.Heap.Inuse {
		t.Fatalf("heap.sys = %d != idle %d + inuse %d", stats.Heap.Sys, stats.Heap.Idle, stats.Heap.Inuse)
	}
	if stats.Heap.Sys < stats.General.Alloc {
		t.Fatalf("heap.sys = %d < alloc %d", stats.Heap.Sys, stats.General.Alloc)
	}
	if stats.GC.Num == 0 {
		t.Fatalf("gc.num = 0 although GC ran")
	}
	if stats.GC.CPUFraction < 0 || stats.GC.CPUFraction > 1 {
		t.Fatalf("gc.cpu_fraction = %v", stats.GC.CPUFraction)
	}
	if stats.GC.TotalPauseMs == 0 {
		t.Fatalf("gc.total_pausems = 0 although 200 GCs ran")
	}

	tolerance := func(got, want uint64) bool {
		diff := got
		if got < want {
			diff = want - got
		} else {
			diff = got - want
		}
		return diff <= want/10 || diff <= 8<<20
	}
	if !tolerance(stats.General.Alloc, mem.Alloc) {
		t.Fatalf("alloc = %d, memstats alloc = %d", stats.General.Alloc, mem.Alloc)
	}
	if !tolerance(stats.Heap.Sys, mem.HeapSys) {
		t.Fatalf("heap.sys = %d, memstats heap.sys = %d", stats.Heap.Sys, mem.HeapSys)
	}
	if !tolerance(stats.Heap.Idle, mem.HeapIdle) {
		t.Fatalf("heap.idle = %d, memstats heap.idle = %d", stats.Heap.Idle, mem.HeapIdle)
	}
	if !tolerance(stats.General.Sys, mem.Sys) {
		t.Fatalf("general.sys = %d, memstats sys = %d", stats.General.Sys, mem.Sys)
	}
	if !tolerance(stats.General.Mallocs, mem.Mallocs) {
		t.Fatalf("mallocs = %d, memstats mallocs = %d", stats.General.Mallocs, mem.Mallocs)
	}
	if !tolerance(stats.General.Frees, mem.Frees) {
		t.Fatalf("frees = %d, memstats frees = %d", stats.General.Frees, mem.Frees)
	}
	if stats.GC.Num < mem.NumGC {
		t.Fatalf("gc.num = %d, memstats numgc = %d", stats.GC.Num, mem.NumGC)
	}
	// Lookups has no runtime/metrics equivalent and is reported as 0.
	if stats.General.Lookups != 0 {
		t.Fatalf("general.lookups = %d, want 0", stats.General.Lookups)
	}
	runtime.KeepAlive(live)

	// The per-second metrics reporters read the same fields; make sure a real
	// Proxy wires them up unchanged.
	config := newProxyConfig()
	proxy := &Proxy{config: config, router: NewRouter(config)}
	defer proxy.router.Close()
	got := proxy.Stats(StatsRuntime)
	if got.Runtime == nil || got.Runtime.Heap.Alloc == 0 || got.Runtime.NumProcs == 0 {
		t.Fatalf("proxy stats runtime = %+v", got.Runtime)
	}
}

// TestProxyMemoryLimitAppliedOnlyWhenConfigured covers the new optional
// proxy_memory_limit option: absent it leaves the Go runtime alone, set it is
// forwarded to debug.SetMemoryLimit.
func TestProxyMemoryLimitAppliedOnlyWhenConfigured(t *testing.T) {
	previous := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(previous) })
	defer debug.SetMemoryLimit(previous)

	config := newProxyConfig()
	config.ProxyMemoryLimit = 0
	if prev, applied := applyProxyMemoryLimit(config); applied {
		t.Fatalf("unconfigured proxy_memory_limit was applied: prev = %d", prev)
	}
	if got := debug.SetMemoryLimit(-1); got != previous {
		t.Fatalf("memory limit changed to %d without configuration", got)
	}

	const limit = int64(512 << 20)
	config.ProxyMemoryLimit = bytesize.Int64(limit)
	prev, applied := applyProxyMemoryLimit(config)
	if !applied || prev != previous {
		t.Fatalf("apply = (%d, %v), want (%d, true)", prev, applied, previous)
	}
	if got := debug.SetMemoryLimit(-1); got != limit {
		t.Fatalf("memory limit = %d, want %d", got, limit)
	}

	// New() wires the same option, and leaves the runtime untouched otherwise.
	proxyConfig := newProxyConfig()
	proxyConfig.ProxyMemoryLimit = bytesize.Int64(256 << 20)
	p, err := New(proxyConfig)
	if err != nil {
		t.Fatal(err)
	}
	if got := debug.SetMemoryLimit(-1); got != int64(256<<20) {
		p.Close()
		t.Fatalf("proxy New did not apply proxy_memory_limit: %d", got)
	}
	p.Close()
	debug.SetMemoryLimit(previous)

	plainConfig := newProxyConfig()
	plain, err := New(plainConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if got := debug.SetMemoryLimit(-1); got != previous {
		t.Fatalf("proxy New changed the memory limit without configuration: %d", got)
	}

	invalid := NewDefaultConfig()
	invalid.ProxyMemoryLimit = -1
	if err := invalid.Validate(); err == nil {
		t.Fatal("negative proxy_memory_limit must be rejected")
	}
	if NewDefaultConfig().ProxyMemoryLimit != 0 {
		t.Fatal("proxy_memory_limit must default to 0 (disabled)")
	}
}

// TestHotKeyCacheChurnKeepsEntryBound exercises stores, refreshes and slot
// invalidations together and asserts the sharded bookkeeping (size counter)
// never drifts from the actual entry count.
func TestHotKeyCacheChurnKeepsEntryBound(t *testing.T) {
	c := newShardCacheForTest(t, 32, time.Hour)
	now := int64(0)
	for round := 0; round < 200; round++ {
		for i := 0; i < 48; i++ {
			k := hotKeyTestKey(i)
			c.store(k, i%MaxSlotNum, []byte("v"), now)
			if i%7 == 0 {
				c.invalidateKey(0, []byte(k.key))
			}
			if i%11 == 0 {
				c.invalidateSlot(i % MaxSlotNum)
			}
		}
		entries := 0
		for i := range c.shards {
			sh := &c.shards[i]
			sh.mu.RLock()
			entries += len(sh.entries)
			sh.mu.RUnlock()
		}
		if got := c.Stats().Entries; got != entries {
			t.Fatalf("round %d: size counter = %d, actual entries = %d", round, got, entries)
		}
		if entries > 32 {
			t.Fatalf("round %d: %d entries exceed maxEntries 32", round, entries)
		}
	}
	// Every cached entry must still be readable through the shared response.
	for i := 0; i < 48; i++ {
		if resp, ok := getResp(c, hotKeyTestKey(i), now); ok {
			if !resp.IsBulkBytes() || string(resp.Value) != "v" {
				t.Fatalf("bad cached response: %v", resp)
			}
		}
	}
}
