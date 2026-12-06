// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// newP3Router fills every slot with the same synchronous backend so a request
// of any key lands on one BackendConn, in request order.
func newP3Router(tb testing.TB, backendAddr string) *Router {
	tb.Helper()
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	tb.Cleanup(router.Close)
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   backendAddr,
			ForwardMethod: models.ForwardSync,
		}); err != nil {
			tb.Fatal(err)
		}
	}
	return router
}

func waitBatch(tb testing.TB, r *Request) {
	tb.Helper()
	done := make(chan struct{})
	go func() {
		r.Batch.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		tb.Fatal("request did not complete")
	}
	if !r.IsDone() {
		tb.Fatal("request Batch completed but IsDone() is false")
	}
}

func burstRequests(n int) []*Request {
	reqs := make([]*Request, n)
	for i := range reqs {
		reqs[i] = newRequest()
		reqs[i].Multi = redisMultiBulk("GET", fmt.Sprintf("k%d", i))
	}
	return reqs
}

// TestRequestChanPopBatchFIFO checks PopBatch preserves FIFO order across
// partial batches and drains after Close.
func TestRequestChanPopBatchFIFO(t *testing.T) {
	const n = 1000
	ch := NewRequestChanBuffer(4)
	for i := 0; i < n; i++ {
		if got := ch.PushBack(&Request{UnixNano: int64(i)}); got != i+1 {
			t.Fatalf("PushBack() = %d, want %d", got, i+1)
		}
	}
	dst := make([]*Request, 64)
	got := 0
	for got < n {
		m := ch.PopBatch(dst)
		if m == 0 {
			t.Fatalf("PopBatch() returned 0 with %d requests left", n-got)
		}
		if m > len(dst) {
			t.Fatalf("PopBatch() = %d, want <= %d", m, len(dst))
		}
		for j := 0; j < m; j++ {
			if dst[j].UnixNano != int64(got+j) {
				t.Fatalf("PopBatch item %d = %d, want %d", got+j, dst[j].UnixNano, got+j)
			}
			dst[j] = nil
		}
		got += m
	}
	if !ch.IsEmpty() {
		t.Fatalf("Buffered() = %d after drain", ch.Buffered())
	}
	ch.Close()
	if m := ch.PopBatch(dst); m != 0 {
		t.Fatalf("PopBatch() after Close = %d, want 0", m)
	}
}

// TestRequestChanPopBatchBlocksUntilPush checks PopBatch sleeps on an empty
// queue and returns as soon as a request arrives.
func TestRequestChanPopBatchBlocksUntilPush(t *testing.T) {
	ch := NewRequestChan()
	res := make(chan int, 1)
	go func() { res <- ch.PopBatch(make([]*Request, 8)) }()
	select {
	case n := <-res:
		t.Fatalf("PopBatch() returned %d on an empty open queue", n)
	case <-time.After(50 * time.Millisecond):
	}
	ch.PushBack(&Request{})
	select {
	case n := <-res:
		if n != 1 {
			t.Fatalf("PopBatch() = %d, want 1", n)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("PopBatch() did not wake on PushBack")
	}
	ch.Close()
}

// TestRequestChanWakesOnlyWhenParked pins the wake-up policy: a push while no
// consumer is parked must not enqueue a wakeup token, and a parked consumer is
// woken by the next push.
func TestRequestChanWakesOnlyWhenParked(t *testing.T) {
	ch := NewRequestChan()
	for i := 0; i < 256; i++ {
		ch.PushBack(&Request{UnixNano: int64(i)})
	}
	if n := len(ch.notify); n != 0 {
		t.Fatalf("notify tokens = %d while consumer is not parked, want 0", n)
	}
	// Drain synchronously (this goroutine is the consumer at this point).
	for {
		if _, ok := ch.popOne(); !ok {
			break
		}
	}

	woke := make(chan struct{})
	go func() {
		if r, ok := ch.PopFront(); ok && r != nil {
			close(woke)
		}
	}()
	waitUntil(t, ch.parked.Load)
	ch.PushBack(&Request{})
	select {
	case <-woke:
	case <-time.After(2 * time.Second):
		t.Fatal("parked consumer was not woken by PushBack")
	}
	ch.Close()
}

// TestRequestChanPopBatchConcurrentStress drives a single producer and a single
// batch consumer over a large burst under -race.
func TestRequestChanPopBatchConcurrentStress(t *testing.T) {
	const n = 200 * 1000
	ch := NewRequestChanBuffer(8)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			ch.PushBack(&Request{UnixNano: int64(i)})
			if i%1024 == 0 {
				runtime.Gosched()
			}
		}
	}()

	errCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		dst := make([]*Request, 97)
		got := 0
		for got < n {
			m := ch.PopBatch(dst)
			for j := 0; j < m; j++ {
				if dst[j].UnixNano != int64(got) {
					errCh <- fmt.Errorf("item %d = %d", got, dst[j].UnixNano)
					return
				}
				got++
			}
		}
		errCh <- nil
	}()
	wg.Wait()
	if err := <-errCh; err != nil {
		t.Fatal(err)
	}
	ch.Close()
}

// TestSessionPipelinedFIFO sends a pipelined burst on one client connection
// whose requests are a mix of successful and erroring commands, and checks the
// responses come back in exact request order even when the batch boundaries of
// both the session queue and the backend write queue fall mid-burst.
func TestSessionPipelinedFIFO(t *testing.T) {
	const order = "ok"
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		switch strings.ToUpper(args[0]) {
		case "GET":
			return redis.NewBulkBytes([]byte(args[1]))
		case "ERRCMD":
			return redis.NewErrorf("ERR order %s", args[1])
		default:
			return redis.NewString([]byte(order))
		}
	})
	router := newP3Router(t, backend.Addr())
	router.Start()

	client, server := net.Pipe()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	session := NewSession(server, router.config)
	session.Start(router)
	defer session.CloseWithError(nil)

	c := redis.NewConn(client, 8192, 8192)

	const n = 300
	type want struct {
		key   string
		isErr bool
	}
	wants := make([]want, n)
	for i := 0; i < n; i++ {
		key := fmt.Sprintf("k%03d", i)
		if i%7 == 0 {
			wants[i] = want{key: key, isErr: true}
			if err := c.EncodeMultiBulk(redisMultiBulk("ERRCMD", key), false); err != nil {
				t.Fatal(err)
			}
		} else {
			wants[i] = want{key: key}
			if err := c.EncodeMultiBulk(redisMultiBulk("GET", key), false); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}

	for i := 0; i < n; i++ {
		resp, err := c.Decode()
		if err != nil {
			t.Fatalf("decode response %d: %v", i, err)
		}
		if wants[i].isErr {
			if !resp.IsError() || !strings.Contains(string(resp.Value), wants[i].key) {
				t.Fatalf("response %d = %s %q, want error for %s", i, resp.Type, resp.Value, wants[i].key)
			}
		} else {
			if !resp.IsBulkBytes() || string(resp.Value) != wants[i].key {
				t.Fatalf("response %d = %s %q, want %q", i, resp.Type, resp.Value, wants[i].key)
			}
		}
	}
}

// TestBackendConnBurstExactlyOneResponse covers the normal and backend-error
// paths: every queued request completes exactly once (a double Done would
// panic the WaitGroup).
func TestBackendConnBurstExactlyOneResponse(t *testing.T) {
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		if strings.EqualFold(args[0], "ERRCMD") {
			return redis.NewErrorf("ERR backend failure")
		}
		return redis.NewBulkBytes([]byte(args[1]))
	})
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	bc := NewBackendConn(backend.Addr(), 0, config)
	defer bc.Close()
	waitUntil(t, bc.IsConnected)

	const n = 512
	reqs := make([]*Request, n)
	for i := range reqs {
		reqs[i] = newRequest()
		if i%5 == 0 {
			reqs[i].Multi = redisMultiBulk("ERRCMD", "x")
		} else {
			reqs[i].Multi = redisMultiBulk("GET", fmt.Sprintf("v%d", i))
		}
	}
	for _, r := range reqs {
		bc.PushBack(r)
	}
	for i, r := range reqs {
		waitBatch(t, r)
		if r.Err != nil {
			t.Fatalf("request %d error = %v", i, r.Err)
		}
		if i%5 == 0 {
			if r.Resp == nil || !r.Resp.IsError() {
				t.Fatalf("request %d resp = %v, want error", i, r.Resp)
			}
		} else if r.Resp == nil || string(r.Resp.Value) != fmt.Sprintf("v%d", i) {
			t.Fatalf("request %d resp = %v", i, r.Resp)
		}
	}
}

// TestBackendConnCloseDeliversEveryQueuedRequest covers the backend-close path:
// requests still in the queue when Close runs get exactly one
// ErrBackendConnReset.
func TestBackendConnCloseDeliversEveryQueuedRequest(t *testing.T) {
	bc := &BackendConn{}
	bc.initQueue()

	const n = 400
	reqs := burstRequests(n)
	for _, r := range reqs {
		bc.PushBack(r)
	}
	bc.Close()
	for i, r := range reqs {
		waitBatch(t, r)
		if r.Err != ErrBackendConnReset {
			t.Fatalf("request %d err = %v, want %v", i, r.Err, ErrBackendConnReset)
		}
	}
}

// TestBackendConnInFlightGetsSingleErrorOnClose covers an in-flight request
// when the connection is closed under it: it must still complete exactly once
// (here via the reader's decode timeout).
func TestBackendConnInFlightGetsSingleErrorOnClose(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// Accept but never reply, so the proxy reader blocks in Decode.
			_ = c
		}
	}()

	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	config.BackendRecvTimeout.Set(200 * time.Millisecond)
	bc := NewBackendConn(ln.Addr().String(), 0, config)
	defer bc.Close()
	waitUntil(t, bc.IsConnected)

	r := newRequest()
	r.Multi = redisMultiBulk("GET", "k")
	bc.PushBack(r)
	bc.Close()

	waitBatch(t, r)
	if r.Err == nil {
		t.Fatal("in-flight request completed without an error after Close")
	}
}

// captureBackend is a raw TCP backend that records every byte the proxy writes
// (teeing the read stream) while replying OK to each decoded frame.
type captureBackend struct {
	ln  net.Listener
	mu  sync.Mutex
	buf bytes.Buffer
}

func newCaptureBackend(t *testing.T) *captureBackend {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	b := &captureBackend{ln: ln}
	go b.serve()
	t.Cleanup(func() { ln.Close() })
	return b
}

func (b *captureBackend) Addr() string { return b.ln.Addr().String() }

func (b *captureBackend) serve() {
	for {
		c, err := b.ln.Accept()
		if err != nil {
			return
		}
		go b.serveConn(c)
	}
}

type lockedWriter struct {
	b *captureBackend
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.b.mu.Lock()
	defer w.b.mu.Unlock()
	return w.b.buf.Write(p)
}

func (b *captureBackend) serveConn(c net.Conn) {
	defer c.Close()
	dec := redis.NewDecoder(io.TeeReader(c, lockedWriter{b: b}))
	enc := redis.NewEncoder(c)
	for {
		if _, err := dec.Decode(); err != nil {
			return
		}
		if err := enc.Encode(redis.NewString([]byte("OK")), true); err != nil {
			return
		}
	}
}

func (b *captureBackend) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf.Bytes()...)
}

// TestBackendBatchedWriteWireIdentical proves the batched writer emits exactly
// the same bytes as encoding every request individually, and uses far fewer
// flushes than requests for a burst.
func TestBackendBatchedWriteWireIdentical(t *testing.T) {
	backend := newCaptureBackend(t)
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	bc := NewBackendConn(backend.Addr(), 0, config)
	defer bc.Close()
	waitUntil(t, bc.IsConnected)

	const n = 512
	reqs := make([]*Request, n)
	var expected bytes.Buffer
	enc := redis.NewEncoder(&expected)
	for i := range reqs {
		reqs[i] = newRequest()
		reqs[i].Multi = redisMultiBulk("GET", fmt.Sprintf("key-%04d", i))
		if err := enc.EncodeMultiBulk(reqs[i].Multi, true); err != nil {
			t.Fatal(err)
		}
	}
	for _, r := range reqs {
		bc.PushBack(r)
	}
	for _, r := range reqs {
		waitBatch(t, r)
		if r.Err != nil {
			t.Fatalf("request err = %v", r.Err)
		}
	}

	got := backend.Bytes()
	if !bytes.Equal(got, expected.Bytes()) {
		t.Fatalf("wire bytes differ: got %d bytes, want %d", len(got), expected.Len())
	}
	flushes := bc.flushes.Load()
	t.Logf("batched backend write: %d requests in %d flushes (%.4f flushes/request)",
		n, flushes, float64(flushes)/float64(n))
	if flushes >= int64(n)/4 {
		t.Fatalf("flushes = %d for %d requests, want < %d", flushes, n, n/4)
	}
}

// TestBackendDequeueBatchAmortizes checks the queue hands out whole batches.
func TestBackendDequeueBatchAmortizes(t *testing.T) {
	bc := &BackendConn{}
	bc.initQueue()
	const n = 1000
	for i := 0; i < n; i++ {
		if _, ok := bc.queue.tryEnqueue(&Request{}); !ok {
			t.Fatalf("enqueue %d failed", i)
		}
	}
	buf := make([]*Request, backendWriteBatchSize)
	total, batches := 0, 0
	for {
		m := bc.dequeueBatch(buf)
		if m == 0 {
			break
		}
		if m > backendWriteBatchSize {
			t.Fatalf("dequeueBatch = %d > %d", m, backendWriteBatchSize)
		}
		total += m
		batches++
	}
	if total != n {
		t.Fatalf("dequeued %d, want %d", total, n)
	}
	wantBatches := (n + backendWriteBatchSize - 1) / backendWriteBatchSize
	if batches != wantBatches {
		t.Fatalf("batches = %d, want %d", batches, wantBatches)
	}
}

// TestLazyPerDBConnections pins the per-DB lazy creation contract: only used
// databases get connections, concurrent first access creates the set once, and
// KeepAlive only inspects created databases.
func TestLazyPerDBConnections(t *testing.T) {
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		return redis.NewString([]byte("OK"))
	})
	config := newProxyConfig()
	config.BackendNumberDatabases = 16
	config.BackendPrimaryParallel = 2
	pool := newSharedBackendConnPool(config, config.BackendPrimaryParallel, config.BackendAuthIdentity())
	defer pool.Close()

	s := pool.GetOrCreate(backend.Addr())
	if s == nil {
		t.Fatal("GetOrCreate returned nil")
	}
	created := func() int {
		n := 0
		for i := range s.conns {
			if p := s.conns[i].Load(); p != nil {
				n += len(*p)
			}
		}
		return n
	}
	if n := created(); n != 0 {
		t.Fatalf("created %d connections before any access, want 0", n)
	}

	if bc := s.BackendConn(0, 0, true); bc == nil {
		t.Fatal("BackendConn(0) returned nil")
	}
	if p := s.conns[0].Load(); p == nil || len(*p) != 2 {
		t.Fatalf("db0 conns = %v, want 2", p)
	}
	for i := 1; i < 16; i++ {
		if p := s.conns[i].Load(); p != nil {
			t.Fatalf("db%d was created before use", i)
		}
	}
	if n := created(); n != 2 {
		t.Fatalf("created %d connections with only db0 used, want 2", n)
	}

	s.KeepAlive()
	for i := 1; i < 16; i++ {
		if p := s.conns[i].Load(); p != nil {
			t.Fatalf("KeepAlive created db%d", i)
		}
	}

	// Many goroutines racing on the first access of db5 must create exactly
	// one set (the same published slice pointer).
	var wg sync.WaitGroup
	var nilCount atomic.Int64
	for g := 0; g < 64; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			if bc := s.BackendConn(5, uint(g), true); bc == nil {
				nilCount.Add(1)
			}
		}(g)
	}
	wg.Wait()
	if nilCount.Load() != 0 {
		t.Fatalf("%d goroutines got nil for db5", nilCount.Load())
	}
	p5 := s.conns[5].Load()
	if p5 == nil || len(*p5) != 2 {
		t.Fatalf("db5 conns = %v, want 2", p5)
	}
	if p := s.conns[1].Load(); p != nil {
		t.Fatal("db1 was created as a side effect of db5")
	}
	if n := created(); n != 4 {
		t.Fatalf("created %d connections (db0+db5), want 4", n)
	}
}

// TestBackendQueueStripeExactlyOnce pins P2/P1 integration: setResponse releases
// the armed slot stripe exactly once on both the reply path and the close/drain
// path.
func TestBackendQueueStripeExactlyOnce(t *testing.T) {
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		return redis.NewString([]byte("OK"))
	})
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	var slot Slot
	slot.id = 0
	slot.state.Store(&slotState{})

	bc := NewBackendConn(backend.Addr(), 0, config)
	defer bc.Close()
	waitUntil(t, bc.IsConnected)

	r := newRequest()
	r.Multi = redisMultiBulk("GET", "k")
	r.SessionID = 3
	stripe := slot.stripeFor(r)
	stripe.inflight.Add(1)
	r.SlotStripe = stripe
	bc.PushBack(r)
	waitBatch(t, r)
	if got := stripe.inflight.Load(); got != 0 {
		t.Fatalf("stripe inflight after reply = %d, want 0", got)
	}

	// Close/drain path.
	bc2 := &BackendConn{}
	bc2.initQueue()
	r2 := newRequest()
	r2.Multi = redisMultiBulk("GET", "k")
	r2.SessionID = 3
	stripe2 := slot.stripeFor(r2)
	stripe2.inflight.Add(1)
	r2.SlotStripe = stripe2
	bc2.PushBack(r2)
	bc2.Close()
	waitBatch(t, r2)
	if r2.Err != ErrBackendConnReset {
		t.Fatalf("r2 err = %v", r2.Err)
	}
	if got := stripe2.inflight.Load(); got != 0 {
		t.Fatalf("stripe inflight after reset = %d, want 0", got)
	}
}

// TestStripeFenceBlocksQueuedRequest proves the P2 fence still sees a request
// that the new BackendConn queue holds (not yet written): blockAndWait must not
// return until Close drains it and setResponse releases the stripe.
func TestStripeFenceBlocksQueuedRequest(t *testing.T) {
	var slot Slot
	slot.id = 0
	slot.state.Store(&slotState{})
	r := newRequest()
	r.Multi = redisMultiBulk("GET", "k")
	r.SessionID = 9
	stripe := slot.stripeFor(r)
	stripe.inflight.Add(1)
	r.SlotStripe = stripe

	bc := &BackendConn{}
	bc.initQueue()
	bc.PushBack(r)

	done := make(chan struct{})
	go func() {
		slot.blockAndWait()
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("blockAndWait returned while a request is still queued")
	case <-time.After(100 * time.Millisecond):
	}

	bc.Close()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("blockAndWait did not return after the request was drained")
	}
	if !r.IsDone() {
		t.Fatal("request was not completed by the drain")
	}
	if got := stripe.inflight.Load(); got != 0 {
		t.Fatalf("stripe inflight = %d, want 0", got)
	}
}
