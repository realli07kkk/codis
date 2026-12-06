// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils"
)

// coarseClockPeriod is the resolution of the process-wide coarse clock. Every
// deadline, flush interval and duration statistic that reads it only needs to
// tell seconds or a handful of milliseconds apart, so a 1ms sample is far
// finer than anything observable, while a single ticker wake-up per millisecond
// replaces the two or three time.Now() calls each request used to make.
const coarseClockPeriod = time.Millisecond

// coarseClock owns the single background ticker that publishes the process-wide
// coarse time. The published sample lives in the redis package because that is
// where the consumers are (connection deadlines, FlushEncoder): pkg/proxy/redis
// cannot import pkg/proxy, and the tick must not go through an extra
// indirection on the hot path.
//
// The clock is safe before Start: with no sample published every reader falls
// back to time.Now(), which is exactly the behavior of a process that never
// starts it. Close waits for the ticker goroutine and then unpublishes the
// sample, so a stopped clock leaves no frozen timestamp behind and no goroutine
// running.
type coarseClock struct {
	mu     sync.Mutex
	stop   chan struct{}
	done   chan struct{}
	sample *redis.CoarseClockSample
}

func newCoarseClock() *coarseClock {
	return &coarseClock{}
}

// Start launches the ticker loop. It is a no-op while the loop is running, so
// the process-wide clock can be acquired by several owners.
func (c *coarseClock) Start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stop != nil {
		return
	}

	sample := &redis.CoarseClockSample{}
	sample.Set(time.Now())

	stop, done := make(chan struct{}), make(chan struct{})
	c.stop, c.done, c.sample = stop, done, sample
	// Publish only after the sample holds a sane value: a reader that observes
	// the sample must never see the zero time.
	redis.PublishCoarseClock(sample)

	go func() {
		defer close(done)
		defer utils.Recover("proxy coarse clock")
		ticker := time.NewTicker(coarseClockPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-ticker.C:
				sample.Set(now)
			}
		}
	}()
}

// Close stops the ticker loop and waits for it to exit. It is safe to call
// without Start and safe to call more than once.
func (c *coarseClock) Close() {
	c.mu.Lock()
	stop, done := c.stop, c.done
	c.stop, c.done, c.sample = nil, nil, nil
	c.mu.Unlock()
	if stop == nil {
		return
	}
	close(stop)
	<-done
	// Unpublish only after the loop is gone. From here on every reader uses
	// time.Now() again instead of a timestamp that no longer advances.
	redis.PublishCoarseClock(nil)
}

var proxyClock = newCoarseClock()

var clockWorker = newSharedWorker(proxyClock,
	(*coarseClock).Start, (*coarseClock).Close)

// startProxyClock starts the process-wide coarse clock if it is not running yet
// and returns the release hook for the proxy lifecycle.
func startProxyClock() func() {
	return clockWorker.acquire()
}
