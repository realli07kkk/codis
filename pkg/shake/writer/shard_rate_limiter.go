package writer

import (
	"sync"
	"time"
)

// shardRateLimiterMaxBatch is the largest number of slots a lane may borrow
// from the shared limiter in one reservation. Borrowing a batch means the lanes
// of a target shard take the shared lock once per batch instead of once per
// command, while the schedule itself stays global: the configured QPS cap is
// never multiplied by the lane count.
const shardRateLimiterMaxBatch = 16

// shardRateLimiterMaxBatchSpan bounds how far a single borrowed batch may
// extend on the virtual timeline. A fixed batch of 16 is wrong at a low cap: at
// 10 QPS each slot is 100 ms apart, so one batch spans 1.6 s and a lane that
// borrows it makes every other lane sleep for seconds. Sizing the batch from the
// interval keeps it at 1 when slots are far apart and only grows it when the
// interval is tiny (high QPS), so the observed rate converges to the cap at both
// ends.
const shardRateLimiterMaxBatchSpan = time.Millisecond

// staleReservation is how far behind schedule a lane's remaining reservation
// may fall before it is dropped. Without it an idle lane would accumulate
// unused slots and release them as a burst when traffic resumes; dropping them
// costs at most one lock acquisition and keeps the target rate smooth.
const staleReservation = time.Millisecond

// shardRateLimiter paces every write lane of one target shard against a single
// QPS budget. It hands out slots on a virtual timeline: reserve() returns the
// time the borrowed batch starts and advances the shared schedule, and each
// lane sleeps until the scheduled time of every slot it sends.
type shardRateLimiter struct {
	interval time.Duration
	batch    int

	mu   sync.Mutex
	next time.Time
}

// limiterBatchSize picks the borrow batch for a slot interval: 1 when slots are
// far apart (low QPS), growing towards shardRateLimiterMaxBatch only when the
// interval is small enough that a whole batch still fits in
// shardRateLimiterMaxBatchSpan. This bounds the worst-case oversleep of one
// reservation to that span.
func limiterBatchSize(interval time.Duration) int {
	if interval <= 0 {
		return shardRateLimiterMaxBatch
	}
	batch := int(shardRateLimiterMaxBatchSpan / interval)
	if batch < 1 {
		return 1
	}
	if batch > shardRateLimiterMaxBatch {
		return shardRateLimiterMaxBatch
	}
	return batch
}

// newShardRateLimiter returns nil when qps <= 0, meaning "unlimited": callers
// then skip the limiter entirely instead of taking an uncontended no-op lock
// per command.
func newShardRateLimiter(qps int) *shardRateLimiter {
	if qps <= 0 {
		return nil
	}
	interval := time.Second / time.Duration(qps)
	if interval < time.Nanosecond {
		interval = time.Nanosecond
	}
	return &shardRateLimiter{
		interval: interval,
		batch:    limiterBatchSize(interval),
	}
}

// reserve claims one batch of slots and returns the time the first slot of the
// batch may be sent at.
func (l *shardRateLimiter) reserve() (int, time.Time) {
	l.mu.Lock()
	start := l.next
	if now := time.Now(); start.Before(now) {
		start = now
	}
	l.next = start.Add(time.Duration(l.batch) * l.interval)
	l.mu.Unlock()
	return l.batch, start
}

// laneRate is one lane's view of the shard limiter.
type laneRate struct {
	limiter *shardRateLimiter
	slots   int
	next    time.Time
}

// wait blocks until this lane may send one more command.
func (r *laneRate) wait() {
	if r.limiter == nil {
		return
	}
	if r.slots > 0 && time.Since(r.next) > staleReservation {
		r.slots = 0
	}
	if r.slots == 0 {
		r.slots, r.next = r.limiter.reserve()
		if time.Since(r.next) > staleReservation {
			r.next = time.Now()
		}
	}
	r.slots--
	if delay := time.Until(r.next); delay > 0 {
		time.Sleep(delay)
	}
	r.next = r.next.Add(r.limiter.interval)
}
