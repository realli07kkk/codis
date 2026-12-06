// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// mirrorDeadlineRecorder wraps the socket the mirror dialed and counts the
// deadline syscalls made on it.
type mirrorDeadlineRecorder struct {
	net.Conn

	setRead    atomic.Int64
	setWrite   atomic.Int64
	lastRead   atomic.Int64
	lastWrite  atomic.Int64
	clearRead  atomic.Int64
	clearWrite atomic.Int64
}

func (c *mirrorDeadlineRecorder) SetReadDeadline(t time.Time) error {
	c.setRead.Add(1)
	if t.IsZero() {
		c.clearRead.Add(1)
		c.lastRead.Store(0)
	} else {
		c.lastRead.Store(t.UnixNano())
	}
	return c.Conn.SetReadDeadline(t)
}

func (c *mirrorDeadlineRecorder) SetWriteDeadline(t time.Time) error {
	c.setWrite.Add(1)
	if t.IsZero() {
		c.clearWrite.Add(1)
		c.lastWrite.Store(0)
	} else {
		c.lastWrite.Store(t.UnixNano())
	}
	return c.Conn.SetWriteDeadline(t)
}

// waitMirrorFreshSecond returns just after a wall-clock second boundary so a
// test that must stay inside one second has almost the whole second ahead.
func waitMirrorFreshSecond(t *testing.T) {
	t.Helper()
	now := time.Now()
	nanos := time.Duration(now.Nanosecond())
	if nanos < 20*time.Millisecond {
		return
	}
	time.Sleep(time.Second - nanos + 5*time.Millisecond)
}

// installMirrorDeadlineRecorder routes every mirror dial through rec, so the
// test observes the deadlines of the socket the pump and the reader really use.
func installMirrorDeadlineRecorder(m *mirrorSink, rec *atomic.Pointer[mirrorDeadlineRecorder]) {
	m.dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{Timeout: m.dialTimeout}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		r := &mirrorDeadlineRecorder{Conn: c}
		rec.Store(r)
		return r, nil
	}
}

// TestMirrorDeadlineRefreshedOncePerSecond proves the mirror applies the same
// lazy deadline discipline as the main connection path: 20 pipelined replies
// no longer pay 20 SetReadDeadline + 20 SetWriteDeadline syscalls. The
// handshake (AUTH/SELECT) shares the same per-side state, so a login counts at
// most one refresh per side too.
func TestMirrorDeadlineRefreshedOncePerSecond(t *testing.T) {
	for _, tc := range []struct {
		name     string
		password string
		db       int32
	}{
		{name: "no-handshake"},
		{name: "auth-and-select", password: "secret", db: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testMirrorDeadlineRefreshedOncePerSecond(t, tc.password, tc.db)
		})
	}
}

func testMirrorDeadlineRefreshedOncePerSecond(t *testing.T, password string, db int32) {
	target := newMirrorTestServer(t)
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorIOTimeout.Set(30 * time.Second)
	config.MirrorPassword = password
	config.BackendNumberDatabases = 2
	m := newMirrorSink(config)
	var recPtr atomic.Pointer[mirrorDeadlineRecorder]
	installMirrorDeadlineRecorder(m, &recPtr)

	m.Start()
	defer m.Close()

	waitMirrorFreshSecond(t)

	const n = 20
	for i := 0; i < n; i++ {
		m.Submit(mirrorTestRequest("SET", FlagWrite, db, "k", fmt.Sprintf("v%d", i)))
	}
	waitUntil(t, func() bool {
		return m.written.Load() >= n && m.replies.Load() >= n
	})
	rec := recPtr.Load()
	if rec == nil {
		t.Fatal("mirror socket was not recorded")
	}

	// One refresh per wall-clock second; a boundary crossed during the run may
	// add one more. The pre-change behavior was one call per flush and one per
	// reply, i.e. n each.
	if got := rec.setWrite.Load(); got > 2 {
		t.Fatalf("SetWriteDeadline calls for %d replies = %d, want <= 2 (was %d before lazy refresh)", n, got, n)
	}
	if got := rec.setRead.Load(); got > 2 {
		t.Fatalf("SetReadDeadline calls for %d replies = %d, want <= 2 (was %d before lazy refresh)", n, got, n)
	}
	if got := rec.setWrite.Load(); got >= int64(n) {
		t.Fatalf("SetWriteDeadline still per reply: %d calls for %d commands", got, n)
	}
	if got := rec.setRead.Load(); got >= int64(n) {
		t.Fatalf("SetReadDeadline still per reply: %d calls for %d commands", got, n)
	}

	// The installed deadlines are still now+ioTimeout: the effective bound did
	// not move.
	if remain := time.Duration(rec.lastWrite.Load() - time.Now().UnixNano()); remain < 25*time.Second {
		t.Fatalf("remaining write budget = %v, want >= 25s (io_timeout = 30s)", remain)
	}
	if remain := time.Duration(rec.lastRead.Load() - time.Now().UnixNano()); remain < 25*time.Second {
		t.Fatalf("remaining read budget = %v, want >= 25s (io_timeout = 30s)", remain)
	}

	t.Logf("mirror deadlines for %d replies: setWrite=%d setRead=%d (pre-change: %d + %d)",
		n, rec.setWrite.Load(), rec.setRead.Load(), n, n)
}

// TestMirrorDeadlineBoundsSilentTarget measures the effective bound: a target
// that accepts but never answers is still detected within the nominal
// io_timeout plus scheduling slack.
func TestMirrorDeadlineBoundsSilentTarget(t *testing.T) {
	const timeout = 2 * time.Second

	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestBlackHole))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorIOTimeout.Set(timeout)
	m := newMirrorSink(config)
	var recPtr atomic.Pointer[mirrorDeadlineRecorder]
	installMirrorDeadlineRecorder(m, &recPtr)

	waitMirrorFreshSecond(t)
	m.Start()
	defer m.Close()

	start := time.Now()
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
	waitUntil(t, func() bool { return m.lost.Load() >= 1 })
	elapsed := time.Since(start)
	rec := recPtr.Load()

	t.Logf("silent target detected after %v (io_timeout = %v)", elapsed.Round(time.Millisecond), timeout)
	if rec == nil || rec.setRead.Load() == 0 {
		t.Fatal("the reader never installed a deadline")
	}
	if elapsed > timeout+700*time.Millisecond {
		t.Fatalf("silent target detected after %v, want <= %v", elapsed, timeout+700*time.Millisecond)
	}
}
