// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"io"
	"testing"
	"time"
)

// TestSocketDeadlineWriteRefreshedOncePerSecond is the mirror write-side
// contract: many socket writes inside one wall-clock second share one
// installed deadline instead of paying one SetWriteDeadline each.
func TestSocketDeadlineWriteRefreshedOncePerSecond(t *testing.T) {
	client, server := tcpPair(t)
	rec := &deadlineRecorder{Conn: client}

	done := make(chan struct{})
	go func() {
		defer close(done)
		io.Copy(io.Discard, server)
	}()

	waitForFreshSecond(t)
	dl := NewSocketWriteDeadline(30 * time.Second)
	for i := 0; i < 20; i++ {
		if err := dl.Refresh(rec); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
		if _, err := rec.Write([]byte("x")); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	if got := rec.setWrite.Load(); got != 1 {
		t.Fatalf("SetWriteDeadline calls for 20 writes in one second = %d, want 1", got)
	}
	// The installed deadline is now+30s, so the last write kept a nearly full
	// budget: the effective bound did not shrink for a connection that keeps
	// using its socket.
	if remain := time.Duration(rec.lastWrite.Load() - time.Now().UnixNano()); remain < 20*time.Second {
		t.Fatalf("remaining write budget = %v, want >= 20s", remain)
	}

	client.Close()
	<-done
}

// TestSocketDeadlineReadBoundsSilentPeer measures the effective bound of the
// lazy read deadline: a read that starts inside a refresh second inherits the
// deadline installed at its start, so it is bounded by [timeout-1s, timeout]
// measured from the refresh and never by more than the nominal timeout.
func TestSocketDeadlineReadBoundsSilentPeer(t *testing.T) {
	const timeout = 2 * time.Second

	client, _ := tcpPair(t) // the server never writes
	rec := &deadlineRecorder{Conn: client}
	dl := NewSocketReadDeadline(timeout)

	waitForFreshSecond(t)
	if err := dl.Refresh(rec); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	installed := time.Now()
	time.Sleep(700 * time.Millisecond)

	start := time.Now()
	buf := make([]byte, 1)
	_, err := rec.Read(buf)
	elapsed := time.Since(start)
	sinceInstall := time.Since(installed)
	refreshes := rec.setRead.Load()

	if !IsTimeout(err) {
		t.Fatalf("silent peer read error = %v, want a timeout", err)
	}
	t.Logf("late read: %v after the read started, %v after the deadline was installed, %d refresh(es)",
		elapsed.Round(time.Millisecond), sinceInstall.Round(time.Millisecond), refreshes)

	// Never later than the nominal timeout.
	if sinceInstall > timeout+300*time.Millisecond {
		t.Fatalf("peer was only detected %v after the deadline was installed, want <= %v", sinceInstall, timeout+300*time.Millisecond)
	}
	// The inherited deadline must end the read sooner than a fresh refresh.
	if elapsed >= timeout-100*time.Millisecond {
		t.Fatalf("late read got %v, want less than the full timeout %v: the deadline was refreshed", elapsed, timeout)
	}
	// A late read still keeps at least timeout-1s of budget.
	if elapsed < timeout-time.Second-100*time.Millisecond {
		t.Fatalf("read budget = %v, want >= %v (timeout-1s)", elapsed, timeout-time.Second)
	}
	// The read itself must not have installed a second deadline.
	if refreshes != 1 {
		t.Fatalf("SetReadDeadline calls = %d, want 1 (one refresh per second)", refreshes)
	}
}

// TestSocketDeadlineTimeoutZeroInstallsNone keeps "timeout == 0 means no
// deadline" exactly as redis.Conn implements it.
func TestSocketDeadlineTimeoutZeroInstallsNone(t *testing.T) {
	client, _ := tcpPair(t)
	rec := &deadlineRecorder{Conn: client}

	dl := NewSocketReadDeadline(0)
	for i := 0; i < 3; i++ {
		if err := dl.Refresh(rec); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
	}
	if got := rec.setRead.Load(); got != 0 {
		t.Fatalf("SetReadDeadline calls with timeout=0 = %d, want 0", got)
	}
}

// TestSocketDeadlineShortTimeoutKeepsExactBound keeps the per-call refresh for
// timeouts below lazyDeadlineMinTimeout, so their bound stays exactly nominal.
func TestSocketDeadlineShortTimeoutKeepsExactBound(t *testing.T) {
	const timeout = 500 * time.Millisecond

	client, _ := tcpPair(t)
	rec := &deadlineRecorder{Conn: client}
	dl := NewSocketReadDeadline(timeout)

	for i := 0; i < 3; i++ {
		if err := dl.Refresh(rec); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
	}
	if got := rec.setRead.Load(); got != 3 {
		t.Fatalf("SetReadDeadline calls = %d, want 3 (no lazy refresh below %v)", got, lazyDeadlineMinTimeout)
	}

	start := time.Now()
	buf := make([]byte, 1)
	_, err := rec.Read(buf)
	elapsed := time.Since(start)
	if !IsTimeout(err) {
		t.Fatalf("silent peer read error = %v, want a timeout", err)
	}
	t.Logf("short timeout detected after %v", elapsed.Round(time.Millisecond))
	if elapsed < timeout-100*time.Millisecond || elapsed > timeout+500*time.Millisecond {
		t.Fatalf("read failed after %v, want about %v", elapsed, timeout)
	}
}
