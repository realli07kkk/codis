// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/sync2/atomic2"
)

// hotKeyCacheShardCount is the number of independently locked cache shards.
// A sharded table removes the single global mutex from the hot key hit path:
// readers of different keys only contend for the shard of their key.
const hotKeyCacheShardCount = 64

// hotKeyCacheSlotsBitmapWords is the number of 64-bit words needed to hold one
// bit per slot. MaxSlotNum is 1024, so one batch invalidation costs a fixed
// 16-word bitmap regardless of how many slots the batch touches.
const hotKeyCacheSlotsBitmapWords = (MaxSlotNum + 63) / 64

type hotKeyCacheKey struct {
	database int32
	key      string
}

// hotKeyCacheEntry is immutable once it is published in a shard map:
// resp/raw/slot/expireAt are written before the entry becomes reachable and
// are never modified afterwards, so a hit can hand them out without copying.
// A refresh publishes a new entry instead of mutating the old one; readers
// that already hold the old pointer keep observing the old immutable value.
//
// raw is the complete pre-encoded RESP2 frame of the cached bulk reply
// ($<len>\r\n<value>\r\n, or $-1\r\n for a nil value).
//
// Ownership: the entry owns exactly one reference to raw for its whole life.
// That reference is created by storeClaimed and dropped by release, which the
// single path that removes the entry from its shard map calls after deleting
// it. A hit takes one more reference with Retain while it still holds the
// shard read lock (see acquireEntry) and hands that reference to the writer,
// so a hit never observes a frame that a concurrent delete already recycled.
//
// slotVersion is the Router slot version the value was captured under. A
// lookup rejects the entry once the slot version has moved on, which is what
// closes the stale-read window of a batched re-route (the routing switch bumps
// the version before it unblocks the slot, while the cache scan that removes
// the entry only runs at the end of the batch).
type hotKeyCacheEntry struct {
	key         hotKeyCacheKey
	resp        *redis.Resp
	raw         *redis.RawBuffer
	slot        int32
	slotVersion int64
	expireAt    int64

	// accessed is the Clock reference bit. A hit only sets it with an atomic
	// store, so the hit path never needs a write lock.
	accessed atomic.Bool
}

// release drops one reference to the entry's frame. Exactly one reference is
// owned by the entry itself (dropped by the path that removes it from the
// shard map), and any additional reference belongs to the hit that took it.
// Both use this method, so the frame is recycled exactly when the last holder
// lets go.
func (e *hotKeyCacheEntry) release() {
	if e != nil && e.raw != nil {
		e.raw.Release()
	}
}

// hotKeyCacheShard is one independently locked slice of the cache. The clock
// ring holds every entry that was ever published to this shard; entries that
// were removed or replaced stay in the ring as stale slots (detected by the
// map identity check) until the ring is compacted.
type hotKeyCacheShard struct {
	mu      sync.RWMutex
	entries map[hotKeyCacheKey]*hotKeyCacheEntry
	clock   []*hotKeyCacheEntry
	hand    int
}

func (sh *hotKeyCacheShard) maybeCompactClockLocked() {
	if len(sh.entries) == 0 {
		sh.clock = nil
		sh.hand = 0
		return
	}
	if len(sh.clock) > 4*len(sh.entries)+64 {
		sh.rebuildClockLocked()
	}
}

func (sh *hotKeyCacheShard) rebuildClockLocked() {
	if cap(sh.clock) >= len(sh.entries) {
		sh.clock = sh.clock[:0]
	} else {
		sh.clock = make([]*hotKeyCacheEntry, 0, len(sh.entries))
	}
	for _, e := range sh.entries {
		sh.clock = append(sh.clock, e)
	}
	sh.hand = 0
}

// evictClockLocked removes one entry from the shard using the Clock
// (second-chance) algorithm: entries whose accessed bit is set get one more
// chance and are re-armed with accessed = 0; the first entry whose bit is
// clear is evicted. It returns nil only when the shard holds no entry.
// The caller owns the returned entry's frame reference and must release it
// once the shard write lock is no longer held (see evictOne).
func (sh *hotKeyCacheShard) evictClockLocked() *hotKeyCacheEntry {
	for attempt := 0; attempt < 2; attempt++ {
		for walked := 0; walked <= len(sh.clock); walked++ {
			if len(sh.clock) == 0 {
				break
			}
			if sh.hand >= len(sh.clock) {
				sh.hand = 0
			}
			e := sh.clock[sh.hand]
			if e == nil || sh.entries[e.key] != e {
				sh.clock[sh.hand] = nil
				sh.hand++
				continue
			}
			if e.accessed.Swap(false) {
				sh.hand++
				continue
			}
			delete(sh.entries, e.key)
			sh.clock[sh.hand] = nil
			sh.hand++
			return e
		}
		if len(sh.entries) == 0 {
			sh.clock = nil
			sh.hand = 0
			return nil
		}
		// The ring holds stale slots only: rebuild it from the live map and
		// retry once with a fresh hand.
		sh.rebuildClockLocked()
	}
	return nil
}

// hotKeyCacheSlotsBitmap marks the slots affected by one FillSlots batch.
type hotKeyCacheSlotsBitmap [hotKeyCacheSlotsBitmapWords]uint64

func (b *hotKeyCacheSlotsBitmap) set(slot int) {
	b[slot>>6] |= 1 << (uint(slot) & 63)
}

func (b *hotKeyCacheSlotsBitmap) has(slot int) bool {
	return b[slot>>6]&(1<<(uint(slot)&63)) != 0
}

func (b *hotKeyCacheSlotsBitmap) empty() bool {
	for _, word := range b {
		if word != 0 {
			return false
		}
	}
	return true
}

// hotKeyCacheSlotsBatch collects the slots of one FillSlots push so the whole
// batch invalidates with exactly one scan instead of one full scan per slot.
// The per-slot version bump still happens immediately in
// Router.hotKeyCacheInvalidateSlot, so no stale value can be stored for a slot
// that the batch already applied.
type hotKeyCacheSlotsBatch struct {
	slots hotKeyCacheSlotsBitmap
}

type HotKeyCacheStats struct {
	Enabled             bool  `json:"enabled"`
	Entries             int   `json:"entries"`
	Hits                int64 `json:"hits"`
	Misses              int64 `json:"misses"`
	Stores              int64 `json:"stores"`
	Invalidations       int64 `json:"invalidations"`
	Evictions           int64 `json:"evictions"`
	BroadcastAttempts   int64 `json:"broadcast_attempts"`
	BroadcastFailures   int64 `json:"broadcast_failures"`
	BroadcastDropped    int64 `json:"broadcast_dropped"`
	BroadcastCoalesced  int64 `json:"broadcast_coalesced"`
	RemoteInvalidations int64 `json:"remote_invalidations"`
}

func (s HotKeyCacheStats) Visible() bool {
	return s.Enabled || s.Entries != 0 || s.Hits != 0 || s.Misses != 0 ||
		s.Stores != 0 || s.Invalidations != 0 || s.Evictions != 0 ||
		s.BroadcastAttempts != 0 || s.BroadcastFailures != 0 || s.BroadcastDropped != 0 ||
		s.BroadcastCoalesced != 0 || s.RemoteInvalidations != 0
}

type HotKeyCache struct {
	enabled      bool
	ttl          time.Duration
	maxEntries   int
	maxValueSize int
	keys         map[string]struct{}

	shards [hotKeyCacheShardCount]hotKeyCacheShard
	// size is the exact number of live entries across all shards. It is
	// updated under the owning shard's write lock and read without a lock to
	// enforce maxEntries globally (the same bound as the old single table).
	size       atomic2.Int64
	evictStart atomic.Uint32

	batchMu sync.Mutex
	batches []*hotKeyCacheSlotsBatch

	hits                atomic2.Int64
	misses              atomic2.Int64
	stores              atomic2.Int64
	invalidations       atomic2.Int64
	evictions           atomic2.Int64
	broadcastAttempts   atomic2.Int64
	broadcastFailures   atomic2.Int64
	broadcastDropped    atomic2.Int64
	broadcastCoalesced  atomic2.Int64
	remoteInvalidations atomic2.Int64
	version             atomic2.Int64
	// slotScans counts full-cache invalidation scans; tests assert that one
	// FillSlots batch performs exactly one of them.
	slotScans atomic2.Int64
}

type hotKeyCacheToken struct {
	ok           bool
	database     int32
	key          string
	slot         int
	slotVersion  int64
	cacheVersion int64
}

type hotKeyCacheInvalidationPlan struct {
	router   *Router
	database int32
	clearDB  bool
	keys     [][]byte
}

func newHotKeyCache(config *Config) *HotKeyCache {
	c := &HotKeyCache{
		enabled:      config.HotKeyCacheEnabled,
		ttl:          config.HotKeyCacheTTL.Duration(),
		maxEntries:   config.HotKeyCacheMaxEntries,
		maxValueSize: config.HotKeyCacheMaxValueSize.AsInt(),
		keys:         make(map[string]struct{}),
	}
	for i := range c.shards {
		c.shards[i].entries = make(map[hotKeyCacheKey]*hotKeyCacheEntry)
	}
	for _, key := range config.HotKeyCacheKeys {
		c.keys[key] = struct{}{}
	}
	return c
}

func (c *HotKeyCache) Enabled() bool {
	return c != nil && c.enabled && c.ttl > 0 && c.maxEntries > 0 && len(c.keys) != 0
}

func (c *HotKeyCache) isConfigured(key []byte) bool {
	if !c.Enabled() {
		return false
	}
	_, ok := c.keys[string(key)]
	return ok
}

// shard returns the shard that owns k. Both the key and the database take
// part, so the same key text in different databases may live in different
// shards. The hash walks the key text directly: converting it to []byte on
// every hit would allocate.
func (c *HotKeyCache) shard(k hotKeyCacheKey) *hotKeyCacheShard {
	const (
		offset32 = 2166136261
		prime32  = 16777619
	)
	h := uint32(offset32)
	for i := 0; i < len(k.key); i++ {
		h ^= uint32(k.key[i])
		h *= prime32
	}
	h ^= uint32(k.database) * 2654435761
	return &c.shards[h&(hotKeyCacheShardCount-1)]
}

// getEntry returns the cached, immutable entry for k. A hit only sets the
// Clock reference bit and returns the entry: it never copies the value, never
// re-encodes the reply and never takes a write lock.
//
// The entry itself is returned without a frame reference: it stays valid for
// the caller as long as no path removes it from the shard map, which is what
// the AST views (e.resp, garbage collected and immutable) need. A caller that
// also wants to serve e.raw must use acquireEntry.
func (c *HotKeyCache) getEntry(k hotKeyCacheKey, now int64, slotVersion int64) (*hotKeyCacheEntry, bool) {
	return c.lookupEntry(k, now, slotVersion, false)
}

// acquireEntry is getEntry plus one reference to the entry's frame, taken
// inside the shard read lock. The caller must drop it with e.release(), or
// hand it to the request writer (r.RawResp + rawReplyPending) which then owns
// it. Taking the reference under the read lock is what makes that safe: every
// delete path takes the same shard's write lock before removing the entry and
// releasing the entry's own reference, so a Retain can never follow the final
// Release.
func (c *HotKeyCache) acquireEntry(k hotKeyCacheKey, now int64, slotVersion int64) (*hotKeyCacheEntry, bool) {
	return c.lookupEntry(k, now, slotVersion, true)
}

// lookupEntry is the one lookup both accessors share. slotVersion is the claim
// the caller's routing token captured: an entry stored under a different
// version is a miss (and is counted as one), so a value from a slot that has
// already been re-routed is never served even before the batch scan removes
// it. The comparison lives here so the hit counter only ever counts a value
// the caller can actually use.
func (c *HotKeyCache) lookupEntry(k hotKeyCacheKey, now int64, slotVersion int64, retain bool) (*hotKeyCacheEntry, bool) {
	sh := c.shard(k)
	for attempt := 0; attempt < 4; attempt++ {
		sh.mu.RLock()
		e := sh.entries[k]
		if e == nil {
			sh.mu.RUnlock()
			c.misses.Incr()
			return nil, false
		}
		if now < e.expireAt {
			if e.slotVersion != slotVersion {
				// Fresh, but captured before a re-route: a genuine miss.
				// The entry stays in the shard for the batch scan (or its own
				// expiry) to drop; nothing is retained, so there is nothing
				// for the caller to release.
				sh.mu.RUnlock()
				c.misses.Incr()
				return nil, false
			}
			e.accessed.Store(true)
			if retain && e.raw != nil {
				e.raw.Retain()
			}
			sh.mu.RUnlock()
			c.hits.Incr()
			return e, true
		}
		sh.mu.RUnlock()

		// The entry is expired: drop it under the write lock, unless a
		// concurrent store already replaced it with a fresh one.
		sh.mu.Lock()
		cur := sh.entries[k]
		if cur == nil {
			sh.mu.Unlock()
			c.misses.Incr()
			return nil, false
		}
		if now < cur.expireAt {
			sh.mu.Unlock()
			continue
		}
		delete(sh.entries, k)
		c.size.Decr()
		sh.mu.Unlock()
		cur.release()
		c.misses.Incr()
		return nil, false
	}
	c.misses.Incr()
	return nil, false
}

// storeClaimed caches value for k under the routing claim {slot, slotVersion}.
// The claim is what a lookup compares the entry against, so a value that was
// captured from the slot's previous backend can never be served once the slot
// has been re-routed (see hotKeyCacheLookupEntry).
func (c *HotKeyCache) storeClaimed(k hotKeyCacheKey, slot int, slotVersion int64, value []byte, now int64) {
	if !c.Enabled() || value == nil || len(value) > c.maxValueSize {
		return
	}

	// The cached bytes are immutable: they are copied once here and shared by
	// every hit from then on. A non-nil but empty value keeps the pre-change
	// behavior (the copy of an empty slice is nil, so the cached frame is
	// $-1\r\n, exactly what the old cached *redis.Resp encoded).
	immutable := append([]byte(nil), value...)
	resp := redis.NewBulkBytes(immutable)

	// Pre-encode the reply once, with the same encoder that serves a cache
	// miss, so a hit is byte-identical by construction and needs no encode.
	// EncodeToBytes cannot fail for a bulk reply; a defensive failure simply
	// keeps the entry out of the cache instead of caching a wrong frame.
	frame, err := redis.EncodeToBytes(resp)
	if err != nil {
		return
	}
	// The frame is canonical RESP2 produced by the encoder itself, and the
	// writer must not decode it again. NewRawBuffer hands the entry its one
	// frame reference, which release returns when the entry leaves its shard.
	raw := redis.NewRawBuffer(frame)
	raw.Type, raw.Canonical = resp.Type, true

	entry := &hotKeyCacheEntry{
		key:         k,
		resp:        resp,
		raw:         raw,
		slot:        int32(slot),
		slotVersion: slotVersion,
		expireAt:    now + int64(c.ttl),
	}
	entry.accessed.Store(true)

	sh := c.shard(k)
	sh.mu.Lock()
	replaced := sh.entries[k]
	sh.entries[k] = entry
	sh.clock = append(sh.clock, entry)
	sh.maybeCompactClockLocked()
	sh.mu.Unlock()

	// A refresh replaced the previous entry, which owned the only reference to
	// its own frame. The map no longer holds it, so no lookup can acquire it
	// again and this is the one place that releases it.
	replaced.release()

	if replaced == nil {
		c.size.Incr()
	}
	c.stores.Incr()

	if replaced == nil {
		c.evictOverflow(sh)
	}
}

// evictOverflow trims the cache back to maxEntries, preferring victims from
// shards other than the one that just grew so a fresh store is not the first
// entry to be dropped.
func (c *HotKeyCache) evictOverflow(skip *hotKeyCacheShard) {
	for c.size.Int64() > int64(c.maxEntries) {
		if !c.evictOne(skip) {
			return
		}
	}
}

func (c *HotKeyCache) evictOne(skip *hotKeyCacheShard) bool {
	n := len(c.shards)
	start := int(c.evictStart.Add(1)-1) % n
	for pass := 0; pass < 2; pass++ {
		for i := 0; i < n; i++ {
			sh := &c.shards[(start+i)%n]
			if pass == 0 && sh == skip && n > 1 {
				continue
			}
			sh.mu.Lock()
			e := sh.evictClockLocked()
			sh.mu.Unlock()
			if e == nil {
				continue
			}
			e.release()
			c.size.Decr()
			c.evictions.Incr()
			return true
		}
	}
	return false
}

func (c *HotKeyCache) invalidateKey(database int32, key []byte) {
	if !c.Enabled() {
		return
	}
	c.version.Incr()
	k := hotKeyCacheKey{database: database, key: string(key)}

	sh := c.shard(k)
	sh.mu.Lock()
	e := sh.entries[k]
	if e != nil {
		delete(sh.entries, k)
		c.size.Decr()
		c.invalidations.Incr()
	}
	sh.mu.Unlock()
	e.release()
}

func (c *HotKeyCache) invalidateRemote(database int32, keys [][]byte) int64 {
	if !c.Enabled() {
		return 0
	}
	var configured bool
	for _, key := range keys {
		if c.isConfigured(key) {
			configured = true
			break
		}
	}
	if !configured {
		return 0
	}
	c.version.Incr()

	var n int64
	for _, key := range keys {
		ktext := string(key)
		if _, ok := c.keys[ktext]; !ok {
			continue
		}
		k := hotKeyCacheKey{database: database, key: ktext}
		sh := c.shard(k)
		sh.mu.Lock()
		e := sh.entries[k]
		if e != nil {
			delete(sh.entries, k)
			c.size.Decr()
			n++
		}
		sh.mu.Unlock()
		e.release()
	}
	if n != 0 {
		c.invalidations.Add(n)
		c.remoteInvalidations.Add(n)
	}
	return n
}

func (c *HotKeyCache) invalidateDatabase(database int32) {
	if !c.Enabled() {
		return
	}
	c.version.Incr()

	var n int64
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		var dropped []*hotKeyCacheEntry
		for k, e := range sh.entries {
			if e.key.database == database {
				delete(sh.entries, k)
				c.size.Decr()
				dropped = append(dropped, e)
				n++
			}
		}
		sh.mu.Unlock()
		for _, e := range dropped {
			e.release()
		}
	}
	if n != 0 {
		c.invalidations.Add(n)
	}
}

// beginSlotsBatch opens a batch that folds every slot invalidation of one
// FillSlots push into a single scan. It returns nil when the cache is off, and
// the caller must always hand the result back to endSlotsBatch.
func (c *HotKeyCache) beginSlotsBatch() *hotKeyCacheSlotsBatch {
	if !c.Enabled() {
		return nil
	}
	b := &hotKeyCacheSlotsBatch{}
	c.batchMu.Lock()
	c.batches = append(c.batches, b)
	c.batchMu.Unlock()
	return b
}

// endSlotsBatch performs the batch's single invalidation scan. Nested batches
// are supported: every active batch records the slot, and each batch scans its
// own bitmap on its way out, so a batch that failed halfway is still cleaned
// up for the slots that were applied.
func (c *HotKeyCache) endSlotsBatch(b *hotKeyCacheSlotsBatch) {
	if b == nil {
		return
	}
	c.batchMu.Lock()
	for i := len(c.batches) - 1; i >= 0; i-- {
		if c.batches[i] == b {
			c.batches = append(c.batches[:i], c.batches[i+1:]...)
			break
		}
	}
	c.batchMu.Unlock()

	if !b.slots.empty() {
		c.invalidateSlotsBitmap(&b.slots)
	}
}

// recordSlot adds slot to every open batch and reports whether the caller may
// defer the invalidation scan to the batch end.
func (c *HotKeyCache) recordSlot(slot int) bool {
	c.batchMu.Lock()
	defer c.batchMu.Unlock()
	if len(c.batches) == 0 {
		return false
	}
	for _, b := range c.batches {
		b.slots.set(slot)
	}
	return true
}

func (c *HotKeyCache) invalidateSlot(slot int) {
	if !c.Enabled() || slot < 0 || slot >= MaxSlotNum {
		return
	}
	c.version.Incr()
	if c.recordSlot(slot) {
		return
	}
	var bitmap hotKeyCacheSlotsBitmap
	bitmap.set(slot)
	c.invalidateSlotsBitmap(&bitmap)
}

// invalidateSlotsBitmap is the one scan shared by a single slot invalidation
// and a whole FillSlots batch: it walks the cache exactly once and drops every
// entry whose slot is in the bitmap.
func (c *HotKeyCache) invalidateSlotsBitmap(bitmap *hotKeyCacheSlotsBitmap) {
	c.slotScans.Incr()

	var n int64
	for i := range c.shards {
		sh := &c.shards[i]
		sh.mu.Lock()
		var dropped []*hotKeyCacheEntry
		for k, e := range sh.entries {
			if bitmap.has(int(e.slot)) {
				delete(sh.entries, k)
				c.size.Decr()
				dropped = append(dropped, e)
				n++
			}
		}
		sh.mu.Unlock()
		for _, e := range dropped {
			e.release()
		}
	}
	if n != 0 {
		c.invalidations.Add(n)
	}
}

func (c *HotKeyCache) Stats() HotKeyCacheStats {
	if c == nil {
		return HotKeyCacheStats{}
	}
	return HotKeyCacheStats{
		Enabled:             c.Enabled(),
		Entries:             int(c.size.Int64()),
		Hits:                c.hits.Int64(),
		Misses:              c.misses.Int64(),
		Stores:              c.stores.Int64(),
		Invalidations:       c.invalidations.Int64(),
		Evictions:           c.evictions.Int64(),
		BroadcastAttempts:   c.broadcastAttempts.Int64(),
		BroadcastFailures:   c.broadcastFailures.Int64(),
		BroadcastDropped:    c.broadcastDropped.Int64(),
		BroadcastCoalesced:  c.broadcastCoalesced.Int64(),
		RemoteInvalidations: c.remoteInvalidations.Int64(),
	}
}

func (s *Router) hotKeyCacheEnabled() bool {
	return s != nil && s.hotKeyCache != nil && s.hotKeyCache.Enabled()
}

func (s *Router) hotKeyCacheInvalidateRemote(database int32, keys [][]byte) int64 {
	if s == nil || s.hotKeyCache == nil {
		return 0
	}
	return s.hotKeyCache.invalidateRemote(database, keys)
}

func (s *Router) hotKeyCacheToken(database int32, key []byte) hotKeyCacheToken {
	if !s.hotKeyCacheEnabled() || !s.hotKeyCache.isConfigured(key) {
		return hotKeyCacheToken{}
	}
	slot := int(Hash(key) % MaxSlotNum)
	// The slot state is read BEFORE the slot version on purpose. A re-route
	// publishes the locked state, then bumps the slot version, then unblocks:
	// observing an unlocked state first and the version second means the
	// version we hand out is the one that belongs to the state we observed (or
	// a newer one, which only makes the lookup more conservative). Reading the
	// version first would let a lookup read the pre-switch version and the
	// post-switch state, which is exactly the stale-read window this guards.
	if !s.hotKeyCacheSlotStable(slot) {
		return hotKeyCacheToken{}
	}
	slotVersion := s.slotVersions[slot].Int64()
	cacheVersion := s.hotKeyCache.version.Int64()
	return hotKeyCacheToken{
		ok:           true,
		database:     database,
		key:          string(key),
		slot:         slot,
		slotVersion:  slotVersion,
		cacheVersion: cacheVersion,
	}
}

func (s *Router) hotKeyCacheSlotStable(slot int) bool {
	if slot < 0 || slot >= MaxSlotNum {
		return false
	}
	st := s.slots[slot].state.Load()
	return !st.locked && st.backendBC != nil && st.migrateBC == nil
}

func (s *Router) hotKeyCacheLookup(database int32, key []byte) (*redis.Resp, hotKeyCacheToken, bool) {
	e, token, ok := s.hotKeyCacheLookupCached(database, key, false)
	if !ok {
		return nil, token, false
	}
	return e.resp, token, true
}

// hotKeyCacheLookupEntry is hotKeyCacheLookup for the GET hit path: it returns
// the whole immutable entry so the writer can serve the pre-encoded frame.
func (s *Router) hotKeyCacheLookupEntry(database int32, key []byte) (*hotKeyCacheEntry, hotKeyCacheToken, bool) {
	return s.hotKeyCacheLookupCached(database, key, true)
}

// hotKeyCacheLookupCached is the one lookup both callers share. With retain it
// takes the frame reference the writer will own (see acquireEntry); without it
// the caller only reads the immutable AST view.
//
// An entry is served only while its claim still matches the slot: the entry
// records the slot version its value was captured under, and a re-route bumps
// that version before it unblocks the slot. A batched FillSlots/SwitchMasters
// only removes the entries at the end of the batch, so this check — not the
// batch scan — is what stops an already re-routed slot from answering with the
// old backend's value. The comparison is done by lookupEntry, so a mismatch is
// also counted as a miss instead of a hit.
func (s *Router) hotKeyCacheLookupCached(database int32, key []byte, retain bool) (*hotKeyCacheEntry, hotKeyCacheToken, bool) {
	token := s.hotKeyCacheToken(database, key)
	if !token.ok {
		return nil, token, false
	}
	k := hotKeyCacheKey{database: database, key: token.key}
	var e *hotKeyCacheEntry
	var ok bool
	if retain {
		e, ok = s.hotKeyCache.acquireEntry(k, redis.NowUnixNano(), token.slotVersion)
	} else {
		e, ok = s.hotKeyCache.getEntry(k, redis.NowUnixNano(), token.slotVersion)
	}
	if !ok {
		return nil, token, false
	}
	return e, token, true
}

func (s *Router) hotKeyCacheStore(token hotKeyCacheToken, resp *redis.Resp) {
	if !token.ok || resp == nil || !resp.IsBulkBytes() || resp.Value == nil {
		return
	}
	if s.slotVersions[token.slot].Int64() != token.slotVersion ||
		s.hotKeyCache.version.Int64() != token.cacheVersion ||
		!s.hotKeyCacheSlotStable(token.slot) {
		return
	}
	s.hotKeyCache.storeClaimed(
		hotKeyCacheKey{database: token.database, key: token.key},
		token.slot, token.slotVersion, resp.Value, redis.NowUnixNano(),
	)
}

func (s *Router) handleRequestGet(r *Request) error {
	if len(r.Multi) != 2 || !s.hotKeyCacheEnabled() {
		return s.dispatch(r)
	}
	if e, _, ok := s.hotKeyCacheLookupEntry(r.Database, r.Multi[1].Value); ok {
		// The lookup owns one reference to the entry's frame. Either this
		// branch drops it or the request takes it over below.
		if err := s.aclDryRunKey(r, r.Multi[1].Value); err != nil || r.Resp != nil {
			e.release()
			return err
		}
		// Publish the entry's frame to the writer so the hit is written
		// without walking (or re-encoding) the RESP tree. The reference taken
		// by the lookup becomes the request's, and the writer (writeResponse /
		// slowJob.reply) or the abandon path releases it exactly once, exactly
		// like a backend reply frame.
		if raw := e.raw; raw != nil {
			r.RawResp.Store(raw)
			r.rawReplyPending.Store(true)
		} else {
			e.release()
		}
		r.Resp = e.resp
		return nil
	}
	token := s.hotKeyCacheToken(r.Database, r.Multi[1].Value)
	if err := s.dispatch(r); err != nil {
		return err
	}
	if token.ok {
		r.Coalesce = func() error {
			if r.Err != nil {
				return nil
			}
			s.hotKeyCacheStore(token, r.Resp)
			return nil
		}
	}
	return nil
}

func (s *Session) handleRequestMGetWithHotKeyCache(r *Request, d *Router) error {
	nkeys := len(r.Multi) - 1
	switch {
	case nkeys == 0:
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'MGET' command")
		return nil
	case !d.hotKeyCacheEnabled():
		return s.handleRequestMGet(r, d)
	}

	values := make([]*redis.Resp, nkeys)
	missed := make([]int, 0, nkeys)
	var tokens []hotKeyCacheToken
	sub := r.MakeSubRequest(nkeys)
	hasHit := false
	// Only a miss whose key is eligible for caching needs a backfill token;
	// while there is none, the aggregation can still forward the parent argv
	// as-is (zero-split fast path).
	backfill := false

	for i := 0; i < nkeys; i++ {
		key := r.Multi[i+1].Value
		if resp, _, ok := d.hotKeyCacheLookup(r.Database, key); ok {
			values[i] = resp
			hasHit = true
			continue
		}
		if tokens == nil {
			tokens = make([]hotKeyCacheToken, nkeys)
		}
		tokens[i] = d.hotKeyCacheToken(r.Database, key)
		if tokens[i].ok {
			backfill = true
		}
		missed = append(missed, i)
	}

	if hasHit {
		if err := d.aclDryRunKey(r, r.Multi[1].Value); err != nil || r.Resp != nil {
			return err
		}
	}
	if len(missed) == 0 {
		r.Coalesce = func() error {
			r.Resp = redis.NewArray(values)
			return nil
		}
		return nil
	}
	if d.multikeyAggregateEnabled() {
		allowParent := !backfill && !hasHit
		if handled, err := s.dispatchMGetAggregated(r, d, sub, missed, values, tokens, allowParent); handled {
			return err
		}
	}
	for _, i := range missed {
		x := &sub[i]
		x.Multi = []*redis.Resp{
			r.Multi[0],
			r.Multi[i+1],
		}
		if err := d.dispatch(x); err != nil {
			return err
		}
	}
	// Only a request that really reached a backend is a mirror candidate: an
	// MGET answered entirely from the local hot key cache is not mirrored,
	// which keeps the mirror traffic aligned with the primary traffic.
	r.mirrorRouted = true

	r.Coalesce = func() error {
		for _, i := range missed {
			x := &sub[i]
			if err := x.Err; err != nil {
				return err
			}
			switch resp := x.Resp; {
			case resp == nil:
				return ErrRespIsRequired
			case resp.IsArray() && len(resp.Array) == 1:
				values[i] = resp.Array[0]
				d.hotKeyCacheStore(tokens[i], resp.Array[0])
			default:
				return fmt.Errorf("bad mget resp: %s array.len = %d", resp.Type, len(resp.Array))
			}
		}
		r.Resp = redis.NewArray(values)
		return nil
	}
	return nil
}

func (p hotKeyCacheInvalidationPlan) active() bool {
	return p.router != nil && (p.clearDB || len(p.keys) != 0)
}

func (p hotKeyCacheInvalidationPlan) apply(resp *redis.Resp) {
	if !p.active() {
		return
	}
	if p.clearDB {
		p.router.hotKeyCache.invalidateDatabase(p.database)
		return
	}
	var keys [][]byte
	if resp != nil && !resp.IsError() {
		keys = p.broadcastKeys()
	}
	for _, key := range p.keys {
		p.router.hotKeyCache.invalidateKey(p.database, key)
	}
	p.router.hotKeyCacheBroadcastKeys(p.database, keys)
}

func (p hotKeyCacheInvalidationPlan) broadcastKeys() [][]byte {
	if !p.active() || p.clearDB || p.router == nil || p.router.hotKeyCache == nil {
		return nil
	}
	keys := make([][]byte, 0, len(p.keys))
	seen := make(map[string]struct{}, len(p.keys))
	for _, key := range p.keys {
		ktext := string(key)
		if _, ok := seen[ktext]; ok {
			continue
		}
		if !p.router.hotKeyCache.isConfigured(key) {
			continue
		}
		seen[ktext] = struct{}{}
		keys = append(keys, append([]byte(nil), key...))
	}
	return keys
}

func (s *Router) hotKeyCacheInvalidationPlanForRequest(r *Request) hotKeyCacheInvalidationPlan {
	if !s.hotKeyCacheEnabled() || r == nil || r.OpFlag.IsReadOnly() {
		return hotKeyCacheInvalidationPlan{}
	}

	plan := hotKeyCacheInvalidationPlan{router: s, database: r.Database}

	switch r.OpStr {
	case "GET", "MGET":
		return hotKeyCacheInvalidationPlan{}
	case "EVAL", "EVALSHA":
		plan.clearDB = true
		return plan
	case "MSET":
		for i := 1; i+1 < len(r.Multi); i += 2 {
			plan.keys = append(plan.keys, append([]byte(nil), r.Multi[i].Value...))
		}
		return plan
	case "DEL":
		for i := 1; i < len(r.Multi); i++ {
			plan.keys = append(plan.keys, append([]byte(nil), r.Multi[i].Value...))
		}
		return plan
	}

	if (r.OpFlag&FlagMayWrite) != 0 && (r.OpFlag&FlagWrite) == 0 {
		plan.clearDB = true
		return plan
	}
	if len(r.Multi) > 1 {
		plan.keys = append(plan.keys, append([]byte(nil), r.Multi[1].Value...))
	}
	return plan
}

func (s *Router) handleRequestWithHotKeyCacheInvalidation(r *Request, dispatch func() error) error {
	plan := s.hotKeyCacheInvalidationPlanForRequest(r)
	return s.handleRequestWithHotKeyCacheInvalidationPlan(r, plan, dispatch)
}

func (s *Router) hotKeyCacheInvalidationPlanForKeys(r *Request, keys [][]byte) hotKeyCacheInvalidationPlan {
	if !s.hotKeyCacheEnabled() || r == nil || r.OpFlag.IsReadOnly() {
		return hotKeyCacheInvalidationPlan{}
	}

	plan := hotKeyCacheInvalidationPlan{router: s, database: r.Database}
	if (r.OpFlag&FlagMayWrite) != 0 && (r.OpFlag&FlagWrite) == 0 {
		plan.clearDB = true
		return plan
	}
	for _, key := range keys {
		plan.keys = append(plan.keys, append([]byte(nil), key...))
	}
	return plan
}

func (s *Router) handleRequestWithHotKeyCacheInvalidationKeys(r *Request, keys [][]byte, dispatch func() error) error {
	plan := s.hotKeyCacheInvalidationPlanForKeys(r, keys)
	return s.handleRequestWithHotKeyCacheInvalidationPlan(r, plan, dispatch)
}

func (s *Router) handleRequestWithHotKeyCacheInvalidationPlan(r *Request, plan hotKeyCacheInvalidationPlan, dispatch func() error) error {
	if err := dispatch(); err != nil {
		return err
	}
	if !plan.active() {
		return nil
	}
	if r.Coalesce == nil && r.IsDone() {
		// The response arrived before this function could observe it. Apply the
		// plan now instead of dropping the invalidation.
		plan.apply(r.Resp)
		return nil
	}
	coalesce := r.Coalesce
	r.Coalesce = func() (err error) {
		if coalesce != nil {
			err = coalesce()
		}
		plan.apply(r.Resp)
		return err
	}
	return nil
}

func (s *Router) hotKeyCacheInvalidateSlot(slot int) {
	if s == nil || s.hotKeyCache == nil || slot < 0 || slot >= MaxSlotNum {
		return
	}
	s.slotVersions[slot].Incr()
	s.hotKeyCache.invalidateSlot(slot)
}

// hotKeyCacheBeginSlotsBatch opens a batch around a whole route change: every
// slot invalidation until hotKeyCacheEndSlotsBatch only costs one bitmap bit,
// and the whole change performs exactly one invalidation scan. Router.FillSlots,
// Router.SwitchMasters and Router.Close are the choke points, so Proxy.FillSlot(s)
// and Router.FillSlot inherit the batched path.
func (s *Router) hotKeyCacheBeginSlotsBatch() *hotKeyCacheSlotsBatch {
	if s == nil || s.hotKeyCache == nil {
		return nil
	}
	return s.hotKeyCache.beginSlotsBatch()
}

func (s *Router) hotKeyCacheEndSlotsBatch(b *hotKeyCacheSlotsBatch) {
	if s == nil || s.hotKeyCache == nil {
		return
	}
	s.hotKeyCache.endSlotsBatch(b)
}

func (s *Router) hotKeyCacheBroadcastKeys(database int32, keys [][]byte) {
	if s == nil || s.hotKeyCache == nil || s.hotKeyCacheBroadcast == nil || len(keys) == 0 {
		return
	}
	if !s.hotKeyCacheBroadcast.Enabled() {
		return
	}
	for len(keys) != 0 {
		n := len(keys)
		if n > HotKeyCacheBroadcastMaxKeys {
			n = HotKeyCacheBroadcastMaxKeys
		}
		s.hotKeyCacheBroadcast.Enqueue(database, keys[:n])
		keys = keys[n:]
	}
}
