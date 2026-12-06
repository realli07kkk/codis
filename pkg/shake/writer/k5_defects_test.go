package writer

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/client/proto"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// ---------------------------------------------------------------------------
// defect 1: the barrier must never be written to a file export
// ---------------------------------------------------------------------------

func TestFileWriterSkipsBarrier(t *testing.T) {
	initLogForTest(t, "warn")
	path := t.TempDir() + "/out.cmd"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	w := NewFileWriter(ctx, &FileWriterOptions{Filepath: path, FileType: string(CMD)})
	w.StartWrite(ctx)

	w.Write(entry.NewBarrierEntry(0))
	w.Write(k5Cmd(0, "SET", "kept:key", "v"))
	w.Close()

	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read export: %v", err)
	}
	if strings.Contains(string(body), "PING") {
		t.Fatalf("barrier leaked into the file export: %q", body)
	}
	if got, want := string(body), "SET kept:key v\n"; got != want {
		t.Fatalf("file export = %q, want %q", got, want)
	}
	stat := w.Status().(fileWriterStat)
	if stat.EntryCount != 1 {
		t.Fatalf("exported entry count = %d, want 1 (the barrier must not be counted)", stat.EntryCount)
	}
}

// ---------------------------------------------------------------------------
// defect 1: the barrier must never turn into a real PING on the target
// ---------------------------------------------------------------------------

func TestBarrierNeverSentToTarget(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const parallel = 4
	w := newK5Writer(t, target.addr(), parallel, nil)
	w.Write(k5Cmd(0, "RESTORE", "bar:key", "0", "payload", "REPLACE"))
	w.Write(k5BarrierEntry(0))
	w.Write(k5Cmd(0, "SET", "bar:key", "after"))
	w.close()

	// Each lane sends exactly one handshake PING. A barrier that was forwarded
	// as a command would add one more PING (it is key-less, so it would go out
	// on lane 0).
	if got, want := target.pingCount(), parallel; got != want {
		t.Fatalf("target saw %d PINGs, want %d handshake PINGs (the barrier leaked as a command)", got, want)
	}
}

// ---------------------------------------------------------------------------
// defect 2: the limiter converges to the cap at low QPS and never oversleeps
// ---------------------------------------------------------------------------

func TestK5RateLimiterConvergesAtLowQPS(t *testing.T) {
	if testing.Short() {
		t.Skip("paced test skipped in -short mode")
	}
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const (
		qps      = 10
		parallel = 4
		total    = 20
	)
	w := newK5Writer(t, target.addr(), parallel, func(o *config.ShakeOptions) {
		o.Advanced.TargetRedisMaxQPS = qps
	})

	start := time.Now()
	for i := 0; i < total; i++ {
		w.Write(k5Cmd(0, "SET", fmt.Sprintf("lowqps:%03d", i), "v"))
	}
	w.close()
	elapsed := time.Since(start)
	observed := float64(total) / elapsed.Seconds()

	if observed > float64(qps)*1.2 {
		t.Fatalf("observed %.1f writes/s at cap %d with %d lanes, elapsed %v: the cap was exceeded", observed, qps, parallel, elapsed)
	}
	// A fixed borrow batch of 16 makes one lane hold 1.6s of budget and the
	// others sleep behind it, stretching ~2s of work past 5s. The bound is
	// deliberately loose (3s) so CI scheduling jitter cannot fail it while the
	// regression (5s+) still does.
	if elapsed > 3*time.Second {
		t.Fatalf("took %v for %d writes at %d writes/s with %d lanes: the limiter overslept", elapsed, total, qps, parallel)
	}
	if observed < float64(qps)*0.6 {
		t.Fatalf("observed %.1f writes/s at cap %d (elapsed %v): the rate did not converge to the cap", observed, qps, elapsed)
	}
	t.Logf("low QPS: cap=%d/s lanes=%d writes=%d elapsed=%v observed=%.1f/s", qps, parallel, total, elapsed.Round(time.Millisecond), observed)
}

func TestK5RateLimiterConvergesAtHighQPS(t *testing.T) {
	if testing.Short() {
		t.Skip("paced test skipped in -short mode")
	}
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const (
		qps      = 20000
		parallel = 4
		total    = 4000
	)
	w := newK5Writer(t, target.addr(), parallel, func(o *config.ShakeOptions) {
		o.Advanced.TargetRedisMaxQPS = qps
	})

	start := time.Now()
	for i := 0; i < total; i++ {
		w.Write(k5Cmd(0, "SET", fmt.Sprintf("hiqps:%05d", i), "v"))
	}
	w.close()
	elapsed := time.Since(start)
	observed := float64(total) / elapsed.Seconds()

	if observed > float64(qps)*1.2 {
		t.Fatalf("observed %.1f writes/s at cap %d with %d lanes: the cap was exceeded", observed, qps, parallel)
	}
	if observed < float64(qps)*0.3 {
		t.Fatalf("observed %.1f writes/s at cap %d (elapsed %v): the rate did not converge to the cap", observed, qps, elapsed)
	}
	t.Logf("high QPS: cap=%d/s lanes=%d writes=%d elapsed=%v observed=%.0f/s", qps, parallel, total, elapsed.Round(time.Millisecond), observed)
}

// ---------------------------------------------------------------------------
// defect 3: cancellation must not leave the lanes busy-spinning
// ---------------------------------------------------------------------------

// cpuSeconds lives in cpu_unix_test.go (rusage) and cpu_other_test.go
// (runtime/metrics fallback).

func TestCancelledLanesDoNotSpin(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	prev := config.Opt
	opt := config.Default()
	opt.Advanced.TargetRedisMaxQPS = 0
	config.Opt = opt
	t.Cleanup(func() { config.Opt = prev })

	const parallel = 16
	ctx, cancel := context.WithCancel(context.Background())
	w := NewRedisStandaloneWriter(ctx, &RedisWriterOptions{
		Address:        target.addr(),
		WriterParallel: parallel,
	}).(*redisStandaloneWriter)
	w.StartWrite(ctx)

	k5WaitFor(t, 5*time.Second, "the writer to open all lane connections", func() bool {
		return target.openConnsCount() == parallel
	})

	cancel()
	// Let the cancellation propagate and the lanes reach their idle path.
	time.Sleep(100 * time.Millisecond)

	before := cpuSeconds(t)
	time.Sleep(400 * time.Millisecond)
	spent := cpuSeconds(t) - before
	if spent > 0.5 {
		t.Fatalf("cancelled writer burned %.2fs of CPU over 400ms with %d lanes: the ctx.Done case busy-spins", spent, parallel)
	}

	// And shutdown still completes promptly.
	done := make(chan struct{})
	go func() {
		w.Close()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close did not return after cancellation")
	}
	t.Logf("cancelled %d lanes burned %.3fs CPU over 400ms", parallel, spent)
}

// ---------------------------------------------------------------------------
// defect 5: Close releases the target connections
// ---------------------------------------------------------------------------

func TestCloseClosesClientConnections(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const parallel = 4
	w := newK5Writer(t, target.addr(), parallel, nil)
	k5WaitFor(t, 5*time.Second, "the lane connections to open", func() bool {
		return target.openConnsCount() == parallel
	})
	w.close()

	k5WaitFor(t, 3*time.Second, "Close to release every target connection", func() bool {
		return target.openConnsCount() == 0
	})
}

// ---------------------------------------------------------------------------
// defect 5: the keep-alive PING must not force a full cross-lane drain
// ---------------------------------------------------------------------------

func newBareLane(name string, pending int64) *writerLane {
	l := &writerLane{
		name:        name,
		ch:          make(chan *entry.Entry, 8),
		chWaitReply: make(chan pendingReply, 8),
	}
	l.bpCond = sync.NewCond(&l.bpMu)
	atomic.StoreInt64(&l.pending, pending)
	return l
}

func TestKeepAliveDoesNotDrainLanes(t *testing.T) {
	lanes := []*writerLane{
		newBareLane("lane0", 0),
		newBareLane("lane1", 1), // never acknowledged: drain() would block on it
		newBareLane("lane2", 0),
		newBareLane("lane3", 0),
	}
	w := &redisStandaloneWriter{lanes: lanes, parallel: len(lanes), ch: make(chan *entry.Entry, 8)}

	done := make(chan struct{})
	w.dispatchWg.Add(1)
	go func() {
		w.processWrite(context.Background())
		close(done)
	}()

	w.ch <- entry.NewKeepAliveEntry()

	select {
	case e := <-lanes[0].ch:
		if !e.KeepAlive {
			t.Fatalf("lane 0 received %+v, want the keep-alive entry", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the keep-alive PING was not routed to a lane")
	}

	close(w.ch)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the dispatcher blocked on a drain: the keep-alive PING took the global-command barrier")
	}
}

// ---------------------------------------------------------------------------
// defect 6: the hot path writes the exact Serialize() bytes through WriteTo
// ---------------------------------------------------------------------------

// rawCaptureTarget is a minimal RESP server that records every byte it reads
// and answers the handshake correctly. With one lane the captured stream is
// exactly [handshake PING] + the serialized entries.
type rawCaptureTarget struct {
	ln  net.Listener
	mu  sync.Mutex
	buf bytes.Buffer
	wg  sync.WaitGroup
}

func newRawCaptureTarget(t *testing.T) *rawCaptureTarget {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f := &rawCaptureTarget{ln: ln}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				defer conn.Close()
				tee := io.TeeReader(conn, &lockedWriter{mu: &f.mu, buf: &f.buf})
				pr := proto.NewReader(bufio.NewReaderSize(tee, 64*1024))
				for {
					reply, err := pr.ReadReply()
					if err != nil {
						return
					}
					argv := client.ArrayString(reply, nil)
					if len(argv) > 0 && strings.EqualFold(argv[0], "PING") {
						_, _ = conn.Write([]byte("+PONG\r\n"))
					} else {
						_, _ = conn.Write([]byte("+OK\r\n"))
					}
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.wg.Wait()
	})
	return f
}

type lockedWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (f *rawCaptureTarget) bytes() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.buf.Bytes()...)
}

func TestWriterHotPathWireBytes(t *testing.T) {
	initLogForTest(t, "warn")
	target := newRawCaptureTarget(t)

	prev := config.Opt
	opt := config.Default()
	opt.Advanced.TargetRedisMaxQPS = 0
	config.Opt = opt
	t.Cleanup(func() { config.Opt = prev })

	w := NewRedisStandaloneWriter(context.Background(), &RedisWriterOptions{
		Address:        target.ln.Addr().String(),
		WriterParallel: 1,
	}).(*redisStandaloneWriter)
	w.StartWrite(context.Background())

	e1 := k5Cmd(0, "SET", "wire:key", "value")
	e2 := k5Cmd(0, "RESTORE", "wire:key", "0", "payload\x00\xff\r\n", "REPLACE", "ABSTTL")

	var want []byte
	want = proto.AppendStringSlice(want, []string{"ping"})
	want = append(want, e1.Serialize()...)
	want = append(want, e2.Serialize()...)

	w.Write(e1)
	w.Write(e2)
	w.Close()

	deadline := time.Now().Add(2 * time.Second)
	for len(target.bytes()) < len(want) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	if got := target.bytes(); !bytes.Equal(got, want) {
		t.Fatalf("wire bytes differ (%d vs %d)\n got: %q\nwant: %q", len(got), len(want), got, want)
	}
}

// BenchmarkLaneEncode is the measured hot-path allocation comparison: the old
// Serialize() into a []byte vs the zero-copy WriteTo into the connection
// buffer that the writer now uses.
func BenchmarkLaneEncode(b *testing.B) {
	e := entry.NewEntry()
	e.Argv = []string{"RESTORE", "bench:key", "0", strings.Repeat("x", 1024), "REPLACE"}
	bw := bufio.NewWriterSize(io.Discard, 64*1024)
	pw := proto.NewWriter(bw)

	b.Run("before_serialize_copy", func(b *testing.B) {
		b.ReportAllocs()
		var sink []byte
		for i := 0; i < b.N; i++ {
			sink = e.Serialize()
		}
		_ = sink
	})
	b.Run("after_writeto_zerocopy", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if _, err := e.WriteTo(pw); err != nil {
				b.Fatal(err)
			}
		}
	})
	_ = bw.Flush()
}
