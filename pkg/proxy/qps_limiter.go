// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

const qpsLimitExceededMessage = "ERR proxy qps limit exceeded"

const (
	// qpsExactLimit is the threshold below which every deduction is a single
	// CAS against the one global bucket, so small limits (limit=5, ...) keep
	// 100% precise accounting.
	qpsExactLimit int64 = 1024

	// qpsShardCount is the number of cache-line isolated shards used above
	// qpsExactLimit. A shard pre-borrows a small batch of tokens from the
	// global bucket and hands them out locally.
	qpsShardCount = 64
	qpsShardMask  = qpsShardCount - 1

	qpsShardBorrow      int64 = 32
	qpsShardBorrowLarge int64 = 64
	// qpsShardBorrowThreshold is the limit at or above which a shard borrows
	// the larger batch.
	qpsShardBorrowThreshold = qpsShardCount * qpsShardBorrowLarge

	// qpsShardSize keeps neighbouring shards on different cache lines.
	qpsShardSize = 64
)

type QPSLimitStats struct {
	Revision int64 `json:"revision"`
	Limit    int64 `json:"limit"`
	Enabled  bool  `json:"enabled"`
	Accepted int64 `json:"accepted"`
	Rejected int64 `json:"rejected"`
}

type QPSLimitConfig struct {
	Revision int64 `json:"revision"`
	Limit    int64 `json:"limit"`
}

func (s QPSLimitStats) Visible() bool {
	return s.Enabled || s.Revision != 0 || s.Rejected != 0
}

// qpsGlobalBucket is the single authoritative token bucket. Its whole state is
// the theoretical arrival time (GCRA): tat == now means "full", and every
// token handed out pushes tat one interval into the future. Allowing a request
// is therefore one compare-and-swap and needs no lock, which keeps small
// limits exact and lets high limits scale across shards.
//
// last records when the bucket was last evaluated. It is only used by SetLimit
// to reproduce the token-bucket behavior of refilling inside Allow: a limit
// change sees exactly the tokens that were left after the last request.
type qpsGlobalBucket struct {
	tat  atomic.Int64
	last atomic.Int64
}

// qpsShard is one cache-line isolated sub-bucket. state packs the global
// generation in the high 32 bits and the number of parked tokens in the low 32
// bits, so adopting a new generation and discarding every token parked under
// the old limit happen in a single CAS.
type qpsShard struct {
	state atomic.Uint64
	_     [qpsShardSize - 8]byte
}

func qpsPackShard(gen, tokens uint32) uint64 {
	return uint64(gen)<<32 | uint64(tokens)
}

type QPSLimiter struct {
	// mu serializes SetLimit and Stats calls; Allow never takes it.
	mu sync.Mutex

	revision atomic.Int64
	limit    atomic.Int64
	// gen is bumped by every SetLimit. A shard only serves tokens parked
	// under the current generation, so lowering or disabling the limit makes
	// every pre-change token void before the next deduction.
	gen      atomic.Uint64
	accepted atomic.Int64
	rejected atomic.Int64

	global qpsGlobalBucket
	shards [qpsShardCount]qpsShard
}

func newQPSLimiter(limit int64) *QPSLimiter {
	l := &QPSLimiter{}
	if err := l.SetLimit(0, limit, time.Now()); err != nil {
		panic(err)
	}
	return l
}

func (l *QPSLimiter) Allow(now time.Time) bool {
	if l == nil {
		return true
	}
	limit := l.limit.Load()
	if limit <= 0 {
		return true
	}
	if now.IsZero() {
		now = time.Now()
	}
	if !l.allowAt(now.UnixNano(), limit) {
		l.rejected.Add(1)
		return false
	}
	l.accepted.Add(1)
	return true
}

func (l *QPSLimiter) allowAt(now int64, limit int64) bool {
	gen := l.gen.Load()
	for {
		if limit < qpsExactLimit {
			if l.global.take(now, limit) {
				return true
			}
		} else if l.takeSharded(now, limit, gen) {
			return true
		}
		// Reject unless the limit moved while we were deciding: a limit that
		// was just raised or disabled must not be judged by the stale one.
		next := l.gen.Load()
		if next == gen {
			return false
		}
		gen = next
		limit = l.limit.Load()
		if limit <= 0 {
			return true
		}
	}
}

func (l *QPSLimiter) takeSharded(now, limit int64, gen uint64) bool {
	shardGen := uint32(gen)
	sh := &l.shards[rand.Uint64()&qpsShardMask]
	for {
		state := sh.state.Load()
		if uint32(state>>32) != shardGen {
			// Tokens parked under an older limit are void: adopt the current
			// generation and drop them in the same CAS.
			sh.state.CompareAndSwap(state, qpsPackShard(shardGen, 0))
			continue
		}
		if uint32(state) == 0 {
			break
		}
		if sh.state.CompareAndSwap(state, state-1) {
			return true
		}
	}
	want := qpsShardBorrow
	if limit >= qpsShardBorrowThreshold {
		want = qpsShardBorrowLarge
	}
	n := l.global.borrow(now, limit, want)
	if n <= 0 {
		return false
	}
	l.parkShard(sh, shardGen, uint32(n-1))
	return true
}

// parkShard stores the tokens of a batch that were not consumed right away. If
// the generation moved between borrowing and parking, the batch is dropped
// instead of being served under the new limit.
func (l *QPSLimiter) parkShard(sh *qpsShard, gen uint32, tokens uint32) {
	if tokens == 0 {
		return
	}
	for {
		state := sh.state.Load()
		if uint32(state>>32) != gen {
			return
		}
		if sh.state.CompareAndSwap(state, state+uint64(tokens)) {
			return
		}
	}
}

func (l *QPSLimiter) SetLimit(revision, limit int64, now time.Time) error {
	if limit < 0 {
		return errors.New("invalid proxy_qps_limit")
	}
	if now.IsZero() {
		now = time.Now()
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	oldLimit := l.limit.Load()
	if current := l.revision.Load(); revision < current {
		return errors.New("stale QPS limit revision")
	} else if current > 0 && revision == current {
		if oldLimit != limit {
			return errors.New("conflicting QPS limit revision")
		}
		return nil
	}
	nowN := now.UnixNano()

	// Same burst accounting as before: disabling empties the bucket, enabling
	// from disabled hands out a full burst, and a new limit only ever cuts the
	// remaining burst down to the new capacity. The fractional remainder is
	// carried over instead of being truncated.
	l.global.retune(nowN, oldLimit, limit)

	l.revision.Store(revision)
	l.limit.Store(limit)
	l.gen.Add(1)
	return nil
}

func (l *QPSLimiter) Stats() QPSLimitStats {
	if l == nil {
		return QPSLimitStats{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	limit := l.limit.Load()
	return QPSLimitStats{
		Revision: l.revision.Load(),
		Limit:    limit,
		Enabled:  limit > 0,
		Accepted: l.accepted.Load(),
		Rejected: l.rejected.Load(),
	}
}

func (l *QPSLimiter) ResetStats() {
	if l == nil {
		return
	}
	l.accepted.Store(0)
	l.rejected.Store(0)
}

// qpsInterval returns the time needed to earn one token, in nanoseconds. The
// floor division makes the effective rate at most one part per billion faster
// than advertised, and the 1ns floor caps the rate at 1e9 QPS, far above any
// usable proxy limit.
func qpsInterval(limit int64) int64 {
	if limit <= 0 {
		return 0
	}
	interval := int64(time.Second) / limit
	if interval < 1 {
		interval = 1
	}
	return interval
}

// take removes one token from the global bucket.
func (b *qpsGlobalBucket) take(now int64, limit int64) bool {
	interval := qpsInterval(limit)
	maxAhead := (limit - 1) * interval
	b.last.Store(now)
	for {
		tat := b.tat.Load()
		base := tat
		if base < now {
			base = now
		}
		if base-now > maxAhead {
			return false
		}
		if b.tat.CompareAndSwap(tat, base+interval) {
			return true
		}
	}
}

// borrow removes up to want whole tokens and returns how many it got. The rate
// never exceeds the configured limit because every token is taken from the
// same global bucket.
func (b *qpsGlobalBucket) borrow(now int64, limit int64, want int64) int64 {
	interval := qpsInterval(limit)
	for {
		tat := b.tat.Load()
		base := tat
		if base < now {
			base = now
		}
		ahead := base - now
		used := ahead / interval
		if ahead%interval != 0 {
			used++
		}
		avail := limit - used
		if avail <= 0 {
			return 0
		}
		if avail > want {
			avail = want
		}
		if b.tat.CompareAndSwap(tat, base+avail*interval) {
			b.last.Store(now)
			return avail
		}
	}
}

// retune rebuilds the bucket state after a limit change. The remaining tokens
// are converted to the new rate instead of being truncated, so the burst
// accounting matches the previous float token bucket.
func (b *qpsGlobalBucket) retune(now int64, oldLimit int64, limit int64) {
	if limit <= 0 {
		b.tat.Store(0)
		return
	}
	newInterval := qpsInterval(limit)
	if oldLimit <= 0 {
		b.tat.Store(now) // enabled from disabled: full burst
		return
	}
	oldInterval := qpsInterval(oldLimit)
	tat := b.tat.Load()
	// The bucket only refilled inside Allow, so a limit change must not credit
	// tokens that accrued after the last request: evaluate the remainder at the
	// last evaluation time, exactly like the replaced token bucket.
	observed := now
	if last := b.last.Load(); last > 0 && last < observed {
		observed = last
	}
	var ahead int64
	if tat > observed {
		ahead = tat - observed
	}
	// Tokens left under the old limit, expressed in nanoseconds of the new
	// rate. ahead <= (oldLimit-1)*oldInterval keeps the product below 2^63.
	var remaining int64
	if room := oldLimit*oldInterval - ahead; room > 0 {
		if room > math.MaxInt64/newInterval {
			remaining = room / oldInterval * newInterval
		} else {
			remaining = room * newInterval / oldInterval
		}
	}
	capacity := limit * newInterval
	if remaining >= capacity {
		b.tat.Store(now) // still full at the new capacity
		return
	}
	b.tat.Store(now + capacity - remaining)
}
