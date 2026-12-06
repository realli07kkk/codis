// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// legacyQPSLimiter is a frozen copy of the pre-P5 float token bucket. It is the
// behavioral reference the lock-free limiter is differentially tested and
// benchmarked against; do not "fix" it.
type legacyQPSLimiter struct {
	mu         sync.Mutex
	limit      int64
	tokens     float64
	lastRefill time.Time
	accepted   int64
	rejected   int64
}

func newLegacyQPSLimiter(limit int64, now time.Time) *legacyQPSLimiter {
	l := &legacyQPSLimiter{}
	l.setLimit(limit, now)
	return l
}

func (l *legacyQPSLimiter) Allow(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.limit <= 0 {
		return true
	}
	l.refillLocked(now, l.limit)
	if l.tokens >= 1 {
		l.tokens--
		l.accepted++
		return true
	}
	l.rejected++
	return false
}

func (l *legacyQPSLimiter) setLimit(limit int64, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	oldLimit := l.limit
	l.limit = limit
	switch {
	case limit <= 0:
		l.tokens = 0
	case oldLimit <= 0:
		l.tokens = float64(limit)
	case l.tokens > float64(limit):
		l.tokens = float64(limit)
	}
	l.lastRefill = now
}

func (l *legacyQPSLimiter) refillLocked(now time.Time, limit int64) {
	if l.lastRefill.IsZero() {
		l.lastRefill = now
		l.tokens = float64(limit)
		return
	}
	if now.Before(l.lastRefill) {
		return
	}
	elapsed := now.Sub(l.lastRefill).Seconds()
	if elapsed <= 0 {
		return
	}
	l.tokens += elapsed * float64(limit)
	if capacity := float64(limit); l.tokens > capacity {
		l.tokens = capacity
	}
	l.lastRefill = now
}

func TestQPSLimiterSmallLimitIsExact(t *testing.T) {
	now := time.Unix(100, 0)
	limiter := newTestQPSLimiter(t, 5, now)
	for i := 0; i < 5; i++ {
		if !limiter.Allow(now) {
			t.Fatalf("request %d of the initial burst was rejected", i+1)
		}
	}
	if limiter.Allow(now) {
		t.Fatal("6th request passed with limit=5")
	}
	stats := limiter.Stats()
	if stats.Accepted != 5 || stats.Rejected != 1 {
		t.Fatalf("stats = %+v, want accepted=5 rejected=1", stats)
	}
}

func TestQPSLimiterSmallLimitRefillIsExact(t *testing.T) {
	now := time.Unix(100, 0)
	limiter := newTestQPSLimiter(t, 5, now)
	for i := 0; i < 5; i++ {
		limiter.Allow(now)
	}
	// 200ms is exactly one token at limit=5.
	for i := 1; i <= 3; i++ {
		at := now.Add(time.Duration(i) * 200 * time.Millisecond)
		if !limiter.Allow(at) {
			t.Fatalf("token %d was not refilled", i)
		}
		if limiter.Allow(at) {
			t.Fatalf("more than one token was available at step %d", i)
		}
	}
	stats := limiter.Stats()
	if stats.Accepted != 8 || stats.Rejected != 3 {
		t.Fatalf("stats = %+v, want accepted=8 rejected=3", stats)
	}
}

// TestQPSLimiterMatchesLegacySmallLimits differentially checks the new limiter
// against the frozen float token bucket. Times are multiples of 125ms and the
// limits divide the rate evenly, so both implementations compute with exactly
// representable values and must agree decision by decision.
func TestQPSLimiterMatchesLegacySmallLimits(t *testing.T) {
	gaps := []time.Duration{
		0,
		125 * time.Millisecond,
		250 * time.Millisecond,
		375 * time.Millisecond,
		500 * time.Millisecond,
	}
	limits := []int64{1, 2, 4, 5, 8, 10}
	for _, limit := range limits {
		t.Run(fmt.Sprintf("limit-%d", limit), func(t *testing.T) {
			start := time.Unix(1000, 0)
			cur := newTestQPSLimiter(t, limit, start)
			legacy := newLegacyQPSLimiter(limit, start)
			now := start
			seed := uint64(limit)*7919 + 13
			for i := 0; i < 4000; i++ {
				seed = seed*6364136223846793005 + 1442695040888963407
				now = now.Add(gaps[(seed>>33)%uint64(len(gaps))])
				if i%97 == 96 {
					next := limits[int((seed>>40)%uint64(len(limits)))]
					if err := cur.SetLimit(int64(i), next, now); err != nil {
						t.Fatal(err)
					}
					legacy.setLimit(next, now)
				}
				for j := 0; j < int((seed>>48)%4)+1; j++ {
					want := legacy.Allow(now)
					got := cur.Allow(now)
					if got != want {
						t.Fatalf("step %d request %d: new=%t legacy=%t", i, j, got, want)
					}
				}
			}
			curStats, legacyStats := cur.Stats(), [2]int64{legacy.accepted, legacy.rejected}
			if curStats.Accepted != legacyStats[0] || curStats.Rejected != legacyStats[1] {
				t.Fatalf("accepted/rejected = %d/%d, legacy %d/%d",
					curStats.Accepted, curStats.Rejected, legacyStats[0], legacyStats[1])
			}
		})
	}
}

func TestQPSLimiterHighLimitExactBurst(t *testing.T) {
	now := time.Unix(100, 0)
	const limit = int64(50000)
	limiter := newTestQPSLimiter(t, limit, now)
	for i := int64(0); i < limit*8; i++ {
		limiter.Allow(now)
	}
	if got := limiter.Stats().Accepted; got != limit {
		t.Fatalf("accepted = %d, want exactly %d", got, limit)
	}
}

func TestQPSLimiterHighLimitRefillCapIsExact(t *testing.T) {
	now := time.Unix(100, 0)
	const limit = int64(20000)
	limiter := newTestQPSLimiter(t, limit, now)
	if err := limiter.SetLimit(1, limit, now); err != nil {
		t.Fatal(err)
	}
	for i := int64(0); i < limit*4; i++ {
		limiter.Allow(now)
	}
	if got := limiter.Stats().Accepted; got != limit {
		t.Fatalf("accepted = %d after initial burst, want %d", got, limit)
	}
	// A full second of refill may only restore one full burst, never more.
	later := now.Add(time.Second)
	for i := int64(0); i < limit*4; i++ {
		limiter.Allow(later)
	}
	if got := limiter.Stats().Accepted; got != 2*limit {
		t.Fatalf("accepted = %d after refill, want %d", got, 2*limit)
	}
}

// TestQPSLimiterLoweredLimitInvalidatesShardTokens is the critical regression
// test: tokens parked inside shards under a high limit must be void as soon as
// SetLimit lowers the limit.
func TestQPSLimiterLoweredLimitInvalidatesShardTokens(t *testing.T) {
	now := time.Unix(100, 0)
	const limit = int64(50000)
	limiter := newTestQPSLimiter(t, limit, now)
	for i := int64(0); i < limit*8; i++ {
		limiter.Allow(now)
	}
	if got := limiter.Stats().Accepted; got != limit {
		t.Fatalf("accepted = %d, want %d", got, limit)
	}

	// The global bucket is exhausted, but shards may still hold parked tokens.
	if err := limiter.SetLimit(1, 10, now); err != nil {
		t.Fatal(err)
	}
	if limiter.Allow(now) {
		t.Fatal("token parked under the old limit leaked after the limit was lowered")
	}
	for i := 1; i <= 3; i++ {
		at := now.Add(time.Duration(i) * 100 * time.Millisecond)
		if !limiter.Allow(at) {
			t.Fatalf("token %d after refill was rejected", i)
		}
		if limiter.Allow(at) {
			t.Fatalf("more than one token was available at step %d under the new limit", i)
		}
	}
}

// TestQPSLimiterDisabledInvalidatesShardTokens covers the disable/enable cycle:
// tokens parked under the old limit must not survive it.
func TestQPSLimiterDisabledInvalidatesShardTokens(t *testing.T) {
	now := time.Unix(100, 0)
	const limit = int64(50000)
	limiter := newTestQPSLimiter(t, limit, now)
	for i := int64(0); i < limit*8; i++ {
		limiter.Allow(now)
	}
	if err := limiter.SetLimit(1, 0, now); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if !limiter.Allow(now) {
			t.Fatal("disabled limiter rejected a request")
		}
	}
	if err := limiter.SetLimit(2, 10, now); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10; i++ {
		if !limiter.Allow(now) {
			t.Fatalf("request %d of the re-enabled burst was rejected", i+1)
		}
	}
	if limiter.Allow(now) {
		t.Fatal("tokens from before the disable leaked into the re-enabled burst")
	}
}

// TestQPSLimiterConcurrentLimitChanges stress-tests Allow against a flapping
// control plane. Run with -race.
func TestQPSLimiterConcurrentLimitChanges(t *testing.T) {
	now := time.Unix(100, 0)
	limiter := newTestQPSLimiter(t, 4096, now)

	var stop atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				limiter.Allow(now)
			}
		}()
	}
	values := []int64{0, 1, 5, 2048, 100000}
	for i := 0; i < 2000; i++ {
		if err := limiter.SetLimit(int64(i), values[i%len(values)], now); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()

	// A disabled -> enabled transition grants exactly one full burst.
	if err := limiter.SetLimit(1<<20, 0, now); err != nil {
		t.Fatal(err)
	}
	if err := limiter.SetLimit(1<<20+1, 3, now); err != nil {
		t.Fatal(err)
	}
	accepted := 0
	for i := 0; i < 100; i++ {
		if limiter.Allow(now) {
			accepted++
		}
	}
	if accepted != 3 {
		t.Fatalf("accepted %d requests after the final SetLimit, want 3", accepted)
	}
}

// TestQPSLimiterSessionStress drives the real session path (session.handleRequest
// -> Allow) from many sessions while the limit flaps. Run with -race.
func TestQPSLimiterSessionStress(t *testing.T) {
	config := newProxyConfig()
	config.ProxyQPSLimit = 1024
	router := NewRouter(config)
	defer router.Close()

	var stop atomic.Bool
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		session := &Session{config: config}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				r := &Request{
					Multi:    redisMultiBulk("SELECT", "0"),
					Batch:    &sync.WaitGroup{},
					UnixNano: time.Now().UnixNano(),
				}
				if err := session.handleRequest(r, router); err != nil {
					t.Error(err)
					return
				}
				if r.Resp == nil {
					t.Error("session produced no response")
					return
				}
			}
		}()
	}
	for i := 0; i < 500; i++ {
		limit := []int64{0, 512, 2048, 100000}[i%4]
		if err := router.qpsLimiter.SetLimit(int64(i), limit, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	stop.Store(true)
	wg.Wait()

	if stats := router.qpsLimiter.Stats(); stats.Accepted == 0 {
		t.Fatalf("no request was accepted: %+v", stats)
	}
}

// TestQPSLimiterConcurrentHighLimitDoesNotExceedBudget checks that parallel
// shard traffic can never issue more tokens than the global bucket holds.
func TestQPSLimiterConcurrentHighLimitDoesNotExceedBudget(t *testing.T) {
	now := time.Unix(100, 0)
	const limit = int64(100000)
	limiter := newTestQPSLimiter(t, limit, now)

	var accepted atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < int(limit); j++ {
				if limiter.Allow(now) {
					accepted.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if accepted.Load() > limit {
		t.Fatalf("accepted %d requests, budget is %d", accepted.Load(), limit)
	}
	if got := limiter.Stats().Accepted; got != accepted.Load() {
		t.Fatalf("stats accepted = %d, counted %d", got, accepted.Load())
	}
}
