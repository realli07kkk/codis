// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// deadlineRecorder is a net.Conn that counts the deadline syscalls of the
// connection it wraps.
type deadlineRecorder struct {
	net.Conn

	setRead    atomic.Int64
	setWrite   atomic.Int64
	clearRead  atomic.Int64
	clearWrite atomic.Int64
	lastRead   atomic.Int64
	lastWrite  atomic.Int64
}

func (c *deadlineRecorder) SetReadDeadline(t time.Time) error {
	c.setRead.Add(1)
	if t.IsZero() {
		c.clearRead.Add(1)
		c.lastRead.Store(0)
	} else {
		c.lastRead.Store(t.UnixNano())
	}
	return c.Conn.SetReadDeadline(t)
}

func (c *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	c.setWrite.Add(1)
	if t.IsZero() {
		c.clearWrite.Add(1)
		c.lastWrite.Store(0)
	} else {
		c.lastWrite.Store(t.UnixNano())
	}
	return c.Conn.SetWriteDeadline(t)
}

func tcpPair(t *testing.T) (client, server net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	acceptErr := make(chan error, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			acceptErr <- err
			return
		}
		accepted <- c
	}()
	client, err = net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	select {
	case server = <-accepted:
	case err := <-acceptErr:
		t.Fatalf("accept: %v", err)
	}
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	return client, server
}

// waitForFreshSecond returns just after a wall-clock second boundary, so a test
// that must stay inside one second has almost the whole second ahead of it.
func waitForFreshSecond(t *testing.T) {
	t.Helper()
	now := time.Now()
	nanos := time.Duration(now.Nanosecond())
	if nanos < 20*time.Millisecond {
		return
	}
	time.Sleep(time.Second - nanos + 5*time.Millisecond)
}

func readN(t *testing.T, r *connReader, srv net.Conn, n int) {
	t.Helper()
	buf := make([]byte, 1)
	for i := 0; i < n; i++ {
		if _, err := srv.Write([]byte("x")); err != nil {
			t.Fatalf("server write %d: %v", i, err)
		}
		if _, err := r.Read(buf); err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
	}
}

// TestReadDeadlineRefreshedOncePerSecond is the lazy-refresh contract: inside
// one wall-clock second many reads share one installed deadline.
func TestReadDeadlineRefreshedOncePerSecond(t *testing.T) {
	client, server := tcpPair(t)
	rec := &deadlineRecorder{Conn: client}
	c := NewConn(rec, 4096, 4096)
	c.ReaderTimeout = 30 * time.Second

	waitForFreshSecond(t)
	r := &connReader{Conn: c}
	readN(t, r, server, 20)

	if got := rec.setRead.Load(); got != 1 {
		t.Fatalf("SetReadDeadline calls for 20 reads in one second = %d, want 1", got)
	}
	if got := rec.lastRead.Load(); got == 0 {
		t.Fatal("no read deadline was installed")
	}
	// The installed deadline is now+ReaderTimeout (never earlier), so a read
	// starting in the same second keeps a nearly full budget.
	if remain := time.Duration(rec.lastRead.Load() - time.Now().UnixNano()); remain < 20*time.Second {
		t.Fatalf("remaining read budget = %v, want >= 20s", remain)
	}
}

// TestWriteDeadlineRefreshedOncePerSecond is the write-side twin.
func TestWriteDeadlineRefreshedOncePerSecond(t *testing.T) {
	client, server := tcpPair(t)
	rec := &deadlineRecorder{Conn: client}
	c := NewConn(rec, 4096, 4096)
	c.WriterTimeout = 30 * time.Second

	drain := make(chan struct{})
	go func() {
		defer close(drain)
		io.Copy(io.Discard, server)
	}()

	waitForFreshSecond(t)
	w := &connWriter{Conn: c}
	for i := 0; i < 20; i++ {
		if _, err := w.Write([]byte("x")); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	if got := rec.setWrite.Load(); got != 1 {
		t.Fatalf("SetWriteDeadline calls for 20 writes in one second = %d, want 1", got)
	}
	if c.LastWrite.IsZero() {
		t.Fatal("LastWrite was not recorded")
	}
	client.Close()
	<-drain
}

// TestReadTimeoutBoundsSilentPeer proves a black-holed peer is still detected,
// and measures the effective bound documented on lazyDeadlineMinTimeout: the
// deadline never extends past the nominal timeout, and a read that starts late
// in the refresh second may get as little as timeout-1s of budget.
func TestReadTimeoutBoundsSilentPeer(t *testing.T) {
	const timeout = 2 * time.Second

	client, server := tcpPair(t)
	rec := &deadlineRecorder{Conn: client}
	c := NewConn(rec, 4096, 4096)
	c.ReaderTimeout = timeout
	r := &connReader{Conn: c}

	waitForFreshSecond(t)

	// Install a deadline, then keep the peer silent.
	readN(t, r, server, 1)
	refreshed := time.Now()

	buf := make([]byte, 1)
	start := time.Now()
	_, err := r.Read(buf)
	elapsed := time.Since(start)
	sinceRefresh := time.Since(refreshed)

	if !IsTimeout(err) {
		t.Fatalf("silent peer read error = %v, want a timeout", err)
	}
	t.Logf("dead peer detected: %v after the read started, %v after the deadline was installed",
		elapsed.Round(time.Millisecond), sinceRefresh.Round(time.Millisecond))

	// Never later than the nominal timeout: this is the invariant that must
	// not regress.
	if sinceRefresh > timeout+300*time.Millisecond {
		t.Fatalf("peer was only detected %v after the deadline was installed, want <= %v",
			sinceRefresh, timeout+300*time.Millisecond)
	}

	// A read that starts later in the refresh second inherits the deadline
	// installed at its beginning instead of getting a fresh one. That is the
	// documented shrinking of the budget: it must stay inside
	// [timeout-1s, timeout] measured from the refresh.
	waitForFreshSecond(t)
	readN(t, r, server, 1)
	refreshed = time.Now()
	time.Sleep(700 * time.Millisecond)

	start = time.Now()
	_, err = r.Read(buf)
	elapsed = time.Since(start)
	sinceRefresh = time.Since(refreshed)
	if !IsTimeout(err) {
		t.Fatalf("silent peer read error = %v, want a timeout", err)
	}
	t.Logf("late read: %v after the read started, %v after the deadline was installed",
		elapsed.Round(time.Millisecond), sinceRefresh.Round(time.Millisecond))
	if sinceRefresh > timeout+300*time.Millisecond {
		t.Fatalf("inherited deadline lasted %v, want <= %v", sinceRefresh, timeout+300*time.Millisecond)
	}
	if elapsed < timeout-time.Second-100*time.Millisecond {
		t.Fatalf("read budget = %v, want >= %v (timeout-1s)", elapsed, timeout-time.Second)
	}
	// A refresh would have given this read a full timeout again; inheriting
	// the deadline of the refresh second must end it sooner.
	if elapsed >= timeout-100*time.Millisecond {
		t.Fatalf("late read got %v, want less than the full timeout %v: the deadline was refreshed",
			elapsed, timeout)
	}
}

// TestWriteTimeoutBoundsSilentPeer is the write-side bound: a peer that never
// reads still gets a deadline and the write fails on it.
func TestWriteTimeoutBoundsSilentPeer(t *testing.T) {
	const timeout = 2 * time.Second

	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()

	c := NewConn(client, 4096, 4096)
	c.WriterTimeout = timeout
	w := &connWriter{Conn: c}

	// net.Pipe is synchronous: one read unblocks the first write.
	go func() {
		buf := make([]byte, 1)
		server.Read(buf)
	}()

	start := time.Now()
	_, err := w.Write([]byte("x"))
	if err != nil {
		t.Fatalf("first write: %v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("first write took %v", elapsed)
	}

	start = time.Now()
	_, err = w.Write([]byte("never read"))
	elapsed := time.Since(start)
	if !IsTimeout(err) {
		t.Fatalf("silent peer write error = %v, want a timeout", err)
	}
	t.Logf("silent write peer detected after %v", elapsed.Round(time.Millisecond))
	if elapsed > timeout+300*time.Millisecond {
		t.Fatalf("write took %v, want <= %v", elapsed, timeout+300*time.Millisecond)
	}
}

// TestTimeoutZeroInstallsNoDeadline keeps the "timeout == 0 means no deadline"
// contract exactly as before.
func TestTimeoutZeroInstallsNoDeadline(t *testing.T) {
	client, server := tcpPair(t)
	rec := &deadlineRecorder{Conn: client}
	c := NewConn(rec, 4096, 4096)

	if c.ReaderTimeout != 0 || c.WriterTimeout != 0 {
		t.Fatal("unexpected default timeouts")
	}

	r := &connReader{Conn: c}
	readN(t, r, server, 3)

	if got := rec.setRead.Load(); got != 0 {
		t.Fatalf("SetReadDeadline calls with ReaderTimeout=0 = %d, want 0", got)
	}

	w := &connWriter{Conn: c}
	if _, err := w.Write([]byte("x")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := rec.setWrite.Load(); got != 0 {
		t.Fatalf("SetWriteDeadline calls with WriterTimeout=0 = %d, want 0", got)
	}

	// No deadline is installed, so a silent peer keeps the read blocked until
	// the connection is closed.
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 1)
		_, err := r.Read(buf)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("read returned %v without a deadline (want it to block)", err)
	case <-time.After(200 * time.Millisecond):
	}
	client.Close()
	<-done
}

// TestShortTimeoutKeepsExactBound keeps the per-call refresh (and therefore the
// exact nominal bound) for timeouts below lazyDeadlineMinTimeout.
func TestShortTimeoutKeepsExactBound(t *testing.T) {
	const timeout = 500 * time.Millisecond

	client, server := tcpPair(t)
	rec := &deadlineRecorder{Conn: client}
	c := NewConn(rec, 4096, 4096)
	c.ReaderTimeout = timeout
	r := &connReader{Conn: c}

	readN(t, r, server, 3)
	if got := rec.setRead.Load(); got != 3 {
		t.Fatalf("SetReadDeadline calls for 3 reads = %d, want 3 (no lazy refresh below %v)",
			got, lazyDeadlineMinTimeout)
	}

	buf := make([]byte, 1)
	start := time.Now()
	_, err := r.Read(buf)
	elapsed := time.Since(start)
	if !IsTimeout(err) {
		t.Fatalf("silent peer read error = %v, want a timeout", err)
	}
	t.Logf("short timeout detected after %v", elapsed.Round(time.Millisecond))
	if elapsed < timeout-100*time.Millisecond || elapsed > timeout+500*time.Millisecond {
		t.Fatalf("read failed after %v, want about %v", elapsed, timeout)
	}
}

// TestFlushEncoderReadsCoarseClock proves NeedFlush takes its interval decision
// from the published coarse clock.
func TestFlushEncoderReadsCoarseClock(t *testing.T) {
	sample := &CoarseClockSample{}
	base := time.Unix(1700000000, 0)
	sample.Set(base)
	PublishCoarseClock(sample)
	defer PublishCoarseClock(nil)

	client, _ := tcpPair(t)
	c := NewConn(&deadlineRecorder{Conn: client}, 4096, 4096)
	c.LastWrite = Now()

	p := c.FlushEncoder()
	p.MaxInterval = time.Millisecond
	p.MaxBuffered = 100
	if err := p.Encode(NewString([]byte("OK"))); err != nil {
		t.Fatalf("encode: %v", err)
	}
	if p.NeedFlush() {
		t.Fatal("NeedFlush reported true while the coarse clock has not advanced")
	}
	sample.Set(base.Add(5 * time.Millisecond))
	if !p.NeedFlush() {
		t.Fatal("NeedFlush ignored the advance of the coarse clock")
	}
}

// nopConn is a net.Conn that accepts every write, so a benchmark measures the
// connection bookkeeping and not the kernel.
type nopConn struct{}

type nopAddr struct{}

func (nopAddr) Network() string { return "nop" }
func (nopAddr) String() string  { return "nop" }

func (nopConn) Read(b []byte) (int, error)         { return 0, io.EOF }
func (nopConn) Write(b []byte) (int, error)        { return len(b), nil }
func (nopConn) Close() error                       { return nil }
func (nopConn) LocalAddr() net.Addr                { return nopAddr{} }
func (nopConn) RemoteAddr() net.Addr               { return nopAddr{} }
func (nopConn) SetDeadline(t time.Time) error      { return nil }
func (nopConn) SetReadDeadline(t time.Time) error  { return nil }
func (nopConn) SetWriteDeadline(t time.Time) error { return nil }

// countingNopConn counts the deadline syscalls of the benchmark path.
type countingNopConn struct {
	nopConn
	setWrite atomic.Int64
}

func (c *countingNopConn) SetWriteDeadline(t time.Time) error {
	c.setWrite.Add(1)
	return nil
}

// legacyConnWriter is the pre-P1 write path: a fresh deadline and a
// time.Now() for every write. It is the "before" side of the deadline
// benchmark.
type legacyConnWriter struct {
	*Conn
}

func (w *legacyConnWriter) Write(b []byte) (int, error) {
	if timeout := w.WriterTimeout; timeout != 0 {
		if err := w.Sock.SetWriteDeadline(time.Now().Add(timeout)); err != nil {
			return 0, err
		}
	}
	n, err := w.Sock.Write(b)
	w.LastWrite = time.Now()
	return n, err
}

func BenchmarkConnWriterWrite(b *testing.B) {
	sample := &CoarseClockSample{}
	sample.Set(time.Now())
	PublishCoarseClock(sample)
	defer PublishCoarseClock(nil)

	sock := &countingNopConn{}
	c := NewConn(sock, 4096, 4096)
	c.WriterTimeout = 30 * time.Second
	w := &connWriter{Conn: c}
	payload := []byte("+OK\r\n")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := w.Write(payload); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(sock.setWrite.Load())/float64(b.N), "setwrite/op")
}

func BenchmarkLegacyConnWriterWrite(b *testing.B) {
	sock := &countingNopConn{}
	c := NewConn(sock, 4096, 4096)
	c.WriterTimeout = 30 * time.Second
	w := &legacyConnWriter{Conn: c}
	payload := []byte("+OK\r\n")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := w.Write(payload); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(float64(sock.setWrite.Load())/float64(b.N), "setwrite/op")
}

func BenchmarkCoarseNowUnixNano(b *testing.B) {
	sample := &CoarseClockSample{}
	sample.Set(time.Now())
	PublishCoarseClock(sample)
	defer PublishCoarseClock(nil)

	var sink int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink += NowUnixNano()
	}
	_ = sink
}

func BenchmarkTimeNowUnixNano(b *testing.B) {
	var sink int64
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		sink += time.Now().UnixNano()
	}
	_ = sink
}
