// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"bytes"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// This file holds the per-defect regression tests of the reactor audit. Each
// test is focused on one failure mode; see the reactor implementation files for
// the matching fixes.

// ---------------------------------------------------------------------------
// Defect 1: growing the pendingRing while replies are outstanding.

func TestReactorRingGrowsWithOutstandingReplies(t *testing.T) {
	held := newReactorGateServer(t)
	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()

	held.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("v:" + args[1])) },
		func(args []string) <-chan struct{} {
			if strings.HasPrefix(args[1], "ring:deep:") {
				return release
			}
			return nil
		},
	)

	const warm = 20
	const deep = 3000
	router := newReactorTestRouter(t, held.Addr(), func(c *Config) {
		c.SessionMaxPipeline = 10000
		c.ProxyRawPassthrough = true
	})
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)
	c := dialReactorTest(t, addr)

	// Advance head away from 0, which is what made the old relative copy
	// corrupt every already-enqueued slot.
	for i := 0; i < warm; i++ {
		c.send("GET", "ring:warm")
		if got, want := c.replyValue(), "v:ring:warm"; got != want {
			t.Fatalf("warm reply %d = %q, want %q", i, got, want)
		}
	}

	var payload []byte
	for i := 0; i < deep; i++ {
		payload = append(payload, rawRespCommand("GET", fmt.Sprintf("ring:deep:%d", i))...)
	}
	c.sendRaw(payload)

	waitFor(t, "deep pipeline dispatched", 15*time.Second, func() bool {
		return clientState(t, rt, c.remoteAddr()).pending == deep
	})
	if st := clientState(t, rt, c.remoteAddr()); st.capacity < deep || st.capacity&(st.capacity-1) != 0 {
		t.Fatalf("ring capacity = %d after growth, want a power of two >= %d", st.capacity, deep)
	}

	unlock()
	for i := 0; i < deep; i++ {
		want := fmt.Sprintf("v:ring:deep:%d", i)
		if got := c.replyValue(); got != want {
			t.Fatalf("deep reply %d = %q, want %q (slot corrupt after ring growth)", i, got, want)
		}
	}
}

// ---------------------------------------------------------------------------
// Defect 2: the raw reply zero-copy path was never taken.

// reactorRawReplyServer answers every command with fixed raw RESP bytes, which
// lets a test produce a reply the encoder would never emit (e.g. a non-canonical
// integer header).
type reactorRawReplyServer struct {
	ln    net.Listener
	reply []byte
}

func newReactorRawReplyServer(tb testing.TB, reply []byte) *reactorRawReplyServer {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s := &reactorRawReplyServer{ln: ln, reply: reply}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(c)
		}
	}()
	tb.Cleanup(func() { ln.Close() })
	return s
}

func (s *reactorRawReplyServer) Addr() string { return s.ln.Addr().String() }

func (s *reactorRawReplyServer) serve(c net.Conn) {
	defer c.Close()
	dec := redis.NewDecoder(c)
	for {
		if _, err := dec.Decode(); err != nil {
			return
		}
		if _, err := c.Write(s.reply); err != nil {
			return
		}
	}
}

func TestReactorRawReplyZeroCopy(t *testing.T) {
	canonical := newReactorGateServer(t)
	canonical.set(func(args []string) *redis.Resp {
		return redis.NewBulkBytes([]byte("foo"))
	}, nil)
	// "$03\r\nfoo\r\n" is a valid bulk with a non-canonical length header.
	nonCanonical := newReactorRawReplyServer(t, []byte("$03\r\nfoo\r\n"))

	router := newReactorTestRouter(t, canonical.Addr(), func(c *Config) {
		c.ProxyRawPassthrough = true
	})
	keys := reactorKeys(t, 2)
	fillReactorSlot(t, router, nonCanonical.Addr(), keys[1])
	_, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)

	enableReactorReplyStats()
	defer disableReactorReplyStats()

	if got, want := c.roundTrip(rawRespCommand("GET", keys[0])), []byte("$3\r\nfoo\r\n"); !bytes.Equal(got, want) {
		t.Fatalf("canonical reply = %q, want %q", got, want)
	}
	raw, decoded := reactorReplyCounts()
	if raw != 1 || decoded != 0 {
		t.Fatalf("canonical reply path: raw=%d decoded=%d, want raw=1 decoded=0", raw, decoded)
	}

	// A second canonical reply must keep taking the raw path.
	if got, want := c.roundTrip(rawRespCommand("GET", keys[0])), []byte("$3\r\nfoo\r\n"); !bytes.Equal(got, want) {
		t.Fatalf("second canonical reply = %q, want %q", got, want)
	}
	if raw, decoded := reactorReplyCounts(); raw != 2 || decoded != 0 {
		t.Fatalf("canonical replies: raw=%d decoded=%d, want raw=2 decoded=0", raw, decoded)
	}

	// A non-canonical reply must fall back to decode+encode, normalizing it.
	if got, want := c.roundTrip(rawRespCommand("GET", keys[1])), []byte("$3\r\nfoo\r\n"); !bytes.Equal(got, want) {
		t.Fatalf("non-canonical reply = %q, want normalized %q", got, want)
	}
	if raw, decoded := reactorReplyCounts(); raw != 2 || decoded != 1 {
		t.Fatalf("non-canonical reply: raw=%d decoded=%d, want raw=2 decoded=1", raw, decoded)
	}
}

// BenchmarkReactorRawReplyCanonical measures the canonical zero-copy branch:
// one RawBuffer copy plus one output copy.
func BenchmarkReactorRawReplyCanonical(b *testing.B) {
	frame := []byte("$128\r\n" + strings.Repeat("x", 128) + "\r\n")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rb := redis.NewRawBuffer(frame)
		rb.Canonical, rb.Type = true, redis.TypeBulkBytes
		out := append([]byte(nil), rb.Bytes()...)
		if len(out) != len(frame) {
			b.Fatal("bad copy")
		}
		rb.Release()
	}
}

// BenchmarkReactorRawReplyFallback measures the non-canonical branch the buggy
// reactor took for every reply: DecodeResp + EncodeToBytes.
func BenchmarkReactorRawReplyFallback(b *testing.B) {
	frame := []byte("$128\r\n" + strings.Repeat("x", 128) + "\r\n")
	dec := redis.NewFrameDecoder(8192)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		rb := redis.NewRawBuffer(frame)
		resp, err := dec.DecodeResp(rb.Bytes())
		if err != nil {
			b.Fatal(err)
		}
		out, err := redis.EncodeToBytes(resp)
		if err != nil {
			b.Fatal(err)
		}
		_ = out
		rb.Release()
	}
}

// ---------------------------------------------------------------------------
// Defect 3a: a full slow-path queue must not stall the event loop.

func TestReactorSlowQueueFullDoesNotStallCore(t *testing.T) {
	backend := newReactorGateServer(t)
	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()
	backend.set(
		func(args []string) *redis.Resp {
			if len(args) > 1 {
				return redis.NewBulkBytes([]byte("v:" + args[1]))
			}
			return redis.NewBulkBytes([]byte("ok"))
		},
		func(args []string) <-chan struct{} {
			if len(args) > 1 && strings.HasPrefix(args[1], "slow:") {
				return release
			}
			return nil
		},
	)

	router := newReactorTestRouter(t, backend.Addr(), nil)
	_, addr := startReactorEngine(t, router, reactorOptions{slowWorkers: 1, slowQueue: 1})

	// Two clients fill the single worker plus its single queue slot.
	first := dialReactorTest(t, addr)
	second := dialReactorTest(t, addr)
	first.send("MGET", "slow:1")
	second.send("MGET", "slow:2")
	waitFor(t, "slow worker busy", 5*time.Second, func() bool {
		return len(backend.commands()) >= 1
	})

	// The third job cannot be queued. It must be answered with an error instead
	// of blocking the reactor goroutine on the full channel.
	third := dialReactorTest(t, addr)
	third.send("MGET", "slow:3")
	if resp := third.reply(); !resp.IsError() || !strings.Contains(string(resp.Value), "slow path unavailable") {
		t.Fatalf("rejected slow job reply = %v, want a slow-path-unavailable error", resp)
	}

	// The core is still alive: a fast-path request on the same backend address
	// is answered while the worker is blocked.
	fast := dialReactorTest(t, addr)
	start := time.Now()
	fast.send("GET", "fast")
	if got, want := fast.replyValue(), "v:fast"; got != want {
		t.Fatalf("fast reply = %q, want %q", got, want)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("fast round trip took %s while the slow queue was full", d)
	}

	unlock()
	first.reply()
	second.reply()
}

// ---------------------------------------------------------------------------
// Defect 3b: shutdown must not panic and must not leak descriptors when a slow
// job is in flight.

func TestReactorCloseWithSlowJobInFlight(t *testing.T) {
	backend := newReactorGateServer(t)
	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	backend.set(
		func(args []string) *redis.Resp {
			if len(args) > 1 {
				return redis.NewBulkBytes([]byte("v:" + args[1]))
			}
			return redis.NewBulkBytes([]byte("ok"))
		},
		func(args []string) <-chan struct{} { return release },
	)

	router := newReactorTestRouter(t, backend.Addr(), nil)

	baseFDs := openFDs(t)
	engine, addr := startReactorEngine(t, router, reactorOptions{slowWorkers: 1, slowQueue: 4})
	rt := reactorOf(t, engine)
	c := dialReactorTest(t, addr)
	c.send("MGET", "close:in-flight")
	waitFor(t, "slow job in flight", 5*time.Second, func() bool {
		return clientState(t, rt, c.remoteAddr()).slowInFlight
	})

	closed := make(chan struct{})
	go func() {
		engine.Close()
		close(closed)
	}()
	// Close is waiting on the slow pool; release the worker and let it finish.
	time.Sleep(100 * time.Millisecond)
	unlock()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("engine.Close did not return after the slow job completed")
	}
	c.c.Close()
	// The shared backend pools of the router own the connection the slow path
	// used; closing the router releases them so the descriptor count can go
	// back to the pre-engine baseline.
	router.Close()
	waitFor(t, "descriptors released", 5*time.Second, func() bool {
		return openFDs(t) <= baseFDs+1
	})
}

// TestSlowPathPoolSubmitAfterClose proves the shutdown half of defect 3: a
// closed pool must make submit fail, never panic with "send on closed channel".
func TestSlowPathPoolSubmitAfterClose(t *testing.T) {
	p := newSlowPathPool(1, 1)
	p.Close()
	p.Close() // idempotent
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("submit on a closed pool panicked: %v", r)
		}
	}()
	if p.submit(&slowJob{}) {
		t.Fatal("submit on a closed pool was accepted")
	}
}

// ---------------------------------------------------------------------------
// Defect 4: the event loop must never block on a locked slot.

func TestReactorEventLoopNeverBlocksOnLockedSlot(t *testing.T) {
	held := newReactorGateServer(t)
	fresh := newReactorGateServer(t)
	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()

	held.set(
		func(args []string) *redis.Resp {
			if args[1] == "locked-slot:k" {
				return redis.NewBulkBytes([]byte("old"))
			}
			return redis.NewBulkBytes([]byte("v:" + args[1]))
		},
		func(args []string) <-chan struct{} {
			if args[1] == "locked-slot:k" {
				return release
			}
			return nil
		},
	)
	fresh.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("v:" + args[1])) },
		nil,
	)

	router := newReactorTestRouter(t, held.Addr(), nil)
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)
	key := "locked-slot:k"
	slot := int(Hash([]byte(key)) % MaxSlotNum)
	otherKey := ""
	for i := 0; ; i++ {
		candidate := fmt.Sprintf("locked-slot:other:%d", i)
		if int(Hash([]byte(candidate))%MaxSlotNum) != slot {
			otherKey = candidate
			break
		}
	}
	// The second client's key is served by a different backend connection: the
	// gated backend cannot answer anything else while it is blocked on the
	// first request.
	fillReactorSlot(t, router, fresh.Addr(), otherKey)

	// The hook fires on the reactor goroutine in the window between
	// nativeEligible's unlocked check and the try-acquire. It locks the slot
	// from a helper goroutine and waits until the locked snapshot is published
	// (before blockAndWait's in-flight drain).
	var armed atomic.Bool
	var fired atomic.Bool
	fillDone := make(chan error, 1)
	hook := func() {
		if !armed.Load() || !fired.CompareAndSwap(false, true) {
			return
		}
		go func() {
			fillDone <- router.FillSlot(&models.Slot{
				Id:            slot,
				BackendAddr:   fresh.Addr(),
				ForwardMethod: models.ForwardSync,
			})
		}()
		deadline := time.Now().Add(5 * time.Second)
		for !router.slots[slot].state.Load().locked {
			if time.Now().After(deadline) {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	reactorForwardTestHook.Store(&hook)
	defer reactorForwardTestHook.Store(nil)

	client := dialReactorTest(t, addr)
	client.send("GET", key)
	waitFor(t, "first request reaches the old backend", 5*time.Second, func() bool {
		return len(held.commands()) >= 1
	})
	if n := router.slots[slot].inflightTotal(); n != 1 {
		t.Fatalf("slot inflight = %d before the lock, want 1", n)
	}

	// This request passes nativeEligible while the slot is still unlocked; the
	// hook then locks it, so the old code would park the whole reactor in
	// waitUnlocked.
	//
	// The second client is connected before the lock: a *new* connection's
	// accept gate needs router.mu (held by FillSlots), so only an already
	// established client can demonstrate that the event loop keeps serving
	// requests while the slot is locked.
	other := dialReactorTest(t, addr)
	waitFor(t, "second client registered", 5*time.Second, func() bool {
		return clientState(t, rt, other.remoteAddr()).found
	})
	armed.Store(true)
	client.send("GET", key)

	// Another client on the same core must still be served: the reactor is not
	// allowed to block on the locked slot.
	start := time.Now()
	other.send("GET", otherKey)
	if got, want := other.replyValue(), "v:"+otherKey; got != want {
		t.Fatalf("other client reply = %q, want %q", got, want)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("other client round trip took %s; the reactor blocked on a locked slot", d)
	}

	// Releasing the old request lets FillSlot drain and the deferred request
	// route on the new snapshot. Both replies must stay in request order.
	unlock()
	if got, want := client.replyValue(), "old"; got != want {
		t.Fatalf("first reply = %q, want %q", got, want)
	}
	if got, want := client.replyValue(), "v:"+key; got != want {
		t.Fatalf("deferred reply = %q, want %q", got, want)
	}
	select {
	case err := <-fillDone:
		if err != nil {
			t.Fatalf("FillSlot after drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("FillSlot did not complete after the in-flight request drained")
	}
	if n := router.slots[slot].inflightTotal(); n != 0 {
		t.Fatalf("slot inflight = %d after the fence, want 0", n)
	}
}

// ---------------------------------------------------------------------------
// Defect 5: r.RawKey must not alias the client input buffer.

func TestReactorRawKeySurvivesInputCompaction(t *testing.T) {
	source := newReactorGateServer(t)
	target := newReactorGateServer(t)
	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()

	source.set(
		func(args []string) *redis.Resp {
			if strings.EqualFold(args[0], "SLOTSMGRT-EXEC-WRAPPER") {
				return redis.NewArray([]*redis.Resp{
					redis.NewInt([]byte("2")),
					redis.NewBulkBytes([]byte("wrapped:" + args[1])),
				})
			}
			return redis.NewBulkBytes([]byte("src"))
		},
		func(args []string) <-chan struct{} {
			if strings.EqualFold(args[0], "SLOTSMGRT-EXEC-WRAPPER") {
				return release
			}
			return nil
		},
	)

	key := "rawkey:k"
	slot := int(Hash([]byte(key)) % MaxSlotNum)
	router := newReactorTestRouter(t, target.Addr(), func(c *Config) {
		c.ProxyRawPassthrough = true
	})
	if err := router.FillSlot(&models.Slot{
		Id:            slot,
		BackendAddr:   target.Addr(),
		MigrateFrom:   source.Addr(),
		ForwardMethod: models.ForwardSemiAsync,
	}); err != nil {
		t.Fatal(err)
	}
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)

	c := dialReactorTest(t, addr)
	c.send("GET", key)
	waitFor(t, "raw slow-path request parked", 5*time.Second, func() bool {
		return clientState(t, rt, c.remoteAddr()).slowInFlight
	})

	var rawKeyBefore, rawKeyAfter []byte
	inspect(t, rt, func() {
		var cl *reactorClient
		for _, cc := range rt.clients {
			if cc.session != nil && cc.session.Conn != nil && cc.session.Conn.RemoteAddr() == c.remoteAddr() {
				cl = cc
				break
			}
		}
		if cl == nil {
			t.Fatal("client not found on the reactor")
		}
		var r *Request
		for i := 0; i < cl.count; i++ {
			if req := cl.slots[(cl.head+i)&cl.ringMask()].req; req != nil && req.rawRequest {
				r = req
				break
			}
		}
		if r == nil {
			t.Fatal("raw request not found in the pending ring")
		}
		rawKeyBefore = append([]byte(nil), r.RawKey...)
		// Emulate compactClientInput reusing the client input buffer.
		if buf := cl.in[:cap(cl.in)]; len(buf) > 0 {
			for i := range buf {
				buf[i] = 'Z'
			}
		}
		rawKeyAfter = append([]byte(nil), r.RawKey...)
	})
	if string(rawKeyBefore) != key {
		t.Fatalf("RawKey before compaction = %q, want %q", rawKeyBefore, key)
	}
	if !bytes.Equal(rawKeyAfter, rawKeyBefore) {
		t.Fatalf("RawKey after compaction = %q, want %q (it still aliases c.in)", rawKeyAfter, rawKeyBefore)
	}

	unlock()
	if got, want := c.replyValue(), "wrapped:"+key; got != want {
		t.Fatalf("slow reply = %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// Defect 6: a burst larger than one encode batch must not stall.

func TestReactorBackendBatchBeyond256(t *testing.T) {
	backend := newReactorGateServer(t)
	// No replies at all: the test only observes the request side, so the
	// backend cannot drain pending entries and hide the stall.
	backend.set(func(args []string) *redis.Resp { return nil }, nil)

	router := newReactorTestRouter(t, backend.Addr(), func(c *Config) {
		c.SessionMaxPipeline = 4096
	})
	engine, _ := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)

	const burst = 300
	// Push the burst straight onto one in-core backend and run the reactor's
	// flush pass once. One flushBackend call encodes at most 256 requests; the
	// remaining 44 must be re-armed in the same pass.
	inspect(t, rt, func() {
		be := rt.backend(backend.Addr(), 0)
		if be == nil {
			t.Fatal("backend not created")
		}
	})
	waitFor(t, "backend connected", 5*time.Second, func() bool {
		var ok bool
		inspect(t, rt, func() {
			be := rt.backends[backendKey{addr: backend.Addr(), db: 0}]
			ok = be != nil && be.conn != nil
		})
		return ok
	})
	inspect(t, rt, func() {
		be := rt.backends[backendKey{addr: backend.Addr(), db: 0}]
		for i := 0; i < burst; i++ {
			r := newRequest()
			r.OpStr = "GET"
			r.Batch.Add(1)
			r.RawReq.Store(redis.NewRawBuffer(rawRespCommand("GET", fmt.Sprintf("batch:%d", i))))
			be.push(r, nil, 0)
		}
		rt.flushDirty()
	})

	waitFor(t, "whole burst reaches the backend", 3*time.Second, func() bool {
		return len(backend.commands()) >= burst
	})
}

// ---------------------------------------------------------------------------
// Defect 7: a failed dial must release the queued requests' in-flight accounts.

func deadBackendAddr(tb testing.TB) string {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func TestReactorDialFailureReleasesInflight(t *testing.T) {
	live := newReactorGateServer(t)
	live.set(func(args []string) *redis.Resp {
		return redis.NewBulkBytes([]byte("v:" + args[1]))
	}, nil)

	dead := deadBackendAddr(t)
	router := newReactorTestRouter(t, dead, nil)
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)

	key := "dialfail:k"
	slot := int(Hash([]byte(key)) % MaxSlotNum)
	c := dialReactorTest(t, addr)
	c.send("GET", key)

	// The slot account is taken before the dial starts, so once the backend
	// entry exists this request is definitely in flight.
	waitFor(t, "backend dial attempted", 5*time.Second, func() bool {
		return backendCount(t, rt) > 0
	})
	waitFor(t, "dial-failure in-flight drain", 6*time.Second, func() bool {
		return router.slots[slot].inflightTotal() == 0
	})
	if resp := c.reply(); !resp.IsError() {
		t.Fatalf("dial-failure reply = %v, want an error frame", resp)
	}

	// A later successful routing (FillSlot to a reachable backend) recovers.
	if err := router.FillSlot(&models.Slot{
		Id:            slot,
		BackendAddr:   live.Addr(),
		ForwardMethod: models.ForwardSync,
	}); err != nil {
		t.Fatal(err)
	}
	c.send("GET", key)
	if got, want := c.replyValue(), "v:"+key; got != want {
		t.Fatalf("recovered reply = %q, want %q", got, want)
	}
	if st := clientState(t, rt, c.remoteAddr()); st.closed {
		t.Fatal("client was closed by the failed dial")
	}
}

// ---------------------------------------------------------------------------
// Defects 8 and 9: exactly one OpTotal per request; exactly one incrOpStats on
// the slow path.

func globalOpCalls(name string) int64 {
	for _, s := range GetOpStatsAll() {
		if s.OpStr == name {
			return s.Calls
		}
	}
	return 0
}

func TestReactorOpAccounting(t *testing.T) {
	backend := newReactorGateServer(t)
	backend.set(func(args []string) *redis.Resp {
		if len(args) > 1 {
			return redis.NewBulkBytes([]byte("v:" + args[1]))
		}
		return redis.NewBulkBytes([]byte("ok"))
	}, nil)
	router := newReactorTestRouter(t, backend.Addr(), nil)
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)

	totalBefore := OpTotal()
	getBefore := globalOpCalls("GET")
	pingBefore := globalOpCalls("PING")

	c.send("GET", "opcount:k") // fast path
	if got, want := c.replyValue(), "v:opcount:k"; got != want {
		t.Fatalf("GET reply = %q, want %q", got, want)
	}
	c.send("PING") // slow path
	if resp := c.reply(); resp == nil || resp.IsError() {
		t.Fatalf("PING reply = %v", resp)
	}

	// Closing flushes every session counter into the process-wide stats.
	engine.Close()

	if got := OpTotal() - totalBefore; got != 2 {
		t.Fatalf("OpTotal delta = %d, want 2 (one per request, fast + slow)", got)
	}
	if got := globalOpCalls("GET") - getBefore; got != 1 {
		t.Fatalf("GET calls delta = %d, want 1", got)
	}
	if got := globalOpCalls("PING") - pingBefore; got != 1 {
		t.Fatalf("PING calls delta = %d, want 1 (slow path must not double count)", got)
	}
}

// ---------------------------------------------------------------------------
// Defect 10: a slow-path panic must clear slowInFlight and close the client.

func TestReactorSlowPanicClosesClient(t *testing.T) {
	backend := newReactorGateServer(t)
	router := newReactorTestRouter(t, backend.Addr(), nil)
	engine, addr := startReactorEngine(t, router, reactorOptions{slowWorkers: 1})
	rt := reactorOf(t, engine)

	c := dialReactorTest(t, addr)
	waitFor(t, "client registered", 5*time.Second, func() bool {
		return clientState(t, rt, c.remoteAddr()).found
	})

	inspect(t, rt, func() {
		var cl *reactorClient
		for _, cc := range rt.clients {
			if cc.session != nil && cc.session.Conn != nil && cc.session.Conn.RemoteAddr() == c.remoteAddr() {
				cl = cc
				break
			}
		}
		if cl == nil {
			t.Fatal("client not found")
		}
		cl.slowInFlight = true
		// A nil request makes the unmodified legacy handler panic, exactly like
		// a bug inside a real slow-path command.
		job := &slowJob{rt: rt, client: cl, idx: 0, req: nil, full: true}
		job.run()
	})

	waitFor(t, "client closed after the slow-path panic", 5*time.Second, func() bool {
		return !clientState(t, rt, c.remoteAddr()).found
	})
}

// ---------------------------------------------------------------------------
// Defect 11: a backend failure must apply session_break_on_failure.

func TestReactorBreakOnFailure(t *testing.T) {
	dead := deadBackendAddr(t)
	router := newReactorTestRouter(t, dead, func(c *Config) {
		c.SessionBreakOnFailure = true
	})
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)

	failsBefore := OpFails()
	c.send("GET", "break:k")
	if resp := c.reply(); !resp.IsError() {
		t.Fatalf("reply = %v, want an error frame", resp)
	}
	// session_break_on_failure closes the connection after the error frame.
	_ = c.c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.c.Read(make([]byte, 16)); err == nil {
		t.Fatal("connection stayed open after a backend failure with session_break_on_failure")
	}
	engine.Close()
	if got := OpFails() - failsBefore; got < 1 {
		t.Fatalf("OpFails delta = %d, want >= 1 for the broken session", got)
	}
}
