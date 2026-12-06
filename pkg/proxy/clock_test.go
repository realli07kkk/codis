// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"runtime"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/assert"
)

// TestCoarseClockSafeBeforeStart keeps the "no clock, no surprise" contract:
// before the ticker exists every reader falls back to time.Now().
func TestCoarseClockSafeBeforeStart(t *testing.T) {
	// Start from the "no clock published" state regardless of what earlier
	// tests left behind.
	redis.PublishCoarseClock(nil)
	if redis.CoarseClockRunning() {
		t.Fatal("a coarse clock is still published")
	}
	if d := time.Duration(redis.NowUnixNano() - time.Now().UnixNano()); d > 2*time.Millisecond || d < -2*time.Millisecond {
		t.Fatalf("NowUnixNano() before start is %v away from time.Now()", d)
	}
	if d := redis.NowUnix() - time.Now().Unix(); d > 0 || d < -1 {
		t.Fatalf("NowUnix() before start is %d seconds away from time.Now()", d)
	}
	if d := redis.Now().Sub(time.Now()); d > 2*time.Millisecond || d < -2*time.Millisecond {
		t.Fatalf("Now() before start is %v away from time.Now()", d)
	}
}

// TestCoarseClockAdvancesMonotonically checks the tick period and the ordering
// of the published sample.
func TestCoarseClockAdvancesMonotonically(t *testing.T) {
	c := newCoarseClock()
	c.Start()
	defer c.Close()

	var first, last int64
	var n int
	deadline := time.Now().Add(50 * time.Millisecond)
	for time.Now().Before(deadline) {
		now := redis.NowUnixNano()
		if d := time.Duration(now - time.Now().UnixNano()); d > 10*time.Millisecond || d < -10*time.Millisecond {
			t.Fatalf("coarse sample is %v away from real time", d)
		}
		if n == 0 {
			first = now
		} else if now < last {
			t.Fatalf("coarse clock went backwards: %d -> %d", last, now)
		}
		last = now
		n++
		time.Sleep(200 * time.Microsecond)
	}
	if n < 5 {
		t.Fatalf("only %d samples taken", n)
	}
	if elapsed := last - first; elapsed < int64(10*time.Millisecond) {
		t.Fatalf("coarse clock advanced by only %v", time.Duration(elapsed))
	}
	if redis.NowUnix() > time.Now().Unix() || redis.NowUnix() < time.Now().Unix()-1 {
		t.Fatalf("coarse seconds = %d, real = %d", redis.NowUnix(), time.Now().Unix())
	}
}

// TestCoarseClockStopsAndDoesNotLeak is the lifecycle contract: Close stops the
// ticker, waits for it, unpublishes the sample, and leaves no goroutine behind.
func TestCoarseClockStopsAndDoesNotLeak(t *testing.T) {
	base := runtime.NumGoroutine()

	c := newCoarseClock()
	c.Start()
	if !redis.CoarseClockRunning() {
		t.Fatal("clock did not publish a sample on Start")
	}
	// Start is idempotent while the loop runs.
	c.Start()

	time.Sleep(5 * time.Millisecond)
	c.Close()
	if redis.CoarseClockRunning() {
		t.Fatal("clock kept its sample after Close")
	}
	// After Close a reader is back on time.Now(), not on a frozen stamp.
	if d := time.Duration(redis.NowUnixNano() - time.Now().UnixNano()); d > 2*time.Millisecond || d < -2*time.Millisecond {
		t.Fatalf("NowUnixNano() after Close is %v away from time.Now()", d)
	}
	// A second tick must not appear after Close.
	closed := redis.NowUnixNano()
	time.Sleep(10 * time.Millisecond)
	if redis.NowUnixNano() <= closed {
		t.Fatalf("coarse clock kept ticking after Close")
	}
	// Close is idempotent.
	c.Close()

	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > base {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines: %d before, %d after Start/Close", base, runtime.NumGoroutine())
		}
		time.Sleep(time.Millisecond)
	}
}

// TestProxyLifecycleOwnsCoarseClock proves the clock is started and stopped
// with a real Proxy: it must be running while the proxy is up and stopped once
// Close returns.
func TestProxyLifecycleOwnsCoarseClock(t *testing.T) {
	if redis.CoarseClockRunning() {
		t.Skip("another test left a coarse clock running")
	}
	s, _ := openStartedProxy(t, newProxyConfig())
	assert.Must(t, redis.CoarseClockRunning())

	assert.MustNoError(t, s.Close())
	assert.Must(t, !redis.CoarseClockRunning())
	if d := time.Duration(redis.NowUnixNano() - time.Now().UnixNano()); d > 2*time.Millisecond || d < -2*time.Millisecond {
		t.Fatalf("NowUnixNano() after Proxy.Close() is %v away from time.Now()", d)
	}
}
