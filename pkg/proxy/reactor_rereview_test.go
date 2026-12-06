// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/timesize"
)

// This file holds the regression tests of the second reactor re-review. Each
// test pins one failure mode described in the review; see the reactor
// implementation files for the matching fixes.

// ---------------------------------------------------------------------------
// Defect 1: a write-blocked backend must not encode its whole queue.

// reactorStalledServer accepts connections but reads nothing until drain is
// closed. The peer's socket therefore fills up and every reactor write returns
// EAGAIN.
type reactorStalledServer struct {
	ln    net.Listener
	drain chan struct{}
	once  sync.Once

	mu  sync.Mutex
	got int
}

func newReactorStalledServer(tb testing.TB) *reactorStalledServer {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s := &reactorStalledServer{ln: ln, drain: make(chan struct{})}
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

func (s *reactorStalledServer) Addr() string { return s.ln.Addr().String() }

func (s *reactorStalledServer) allowDrain() { s.once.Do(func() { close(s.drain) }) }

func (s *reactorStalledServer) commands() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got
}

func (s *reactorStalledServer) serve(c net.Conn) {
	defer c.Close()
	<-s.drain
	dec := redis.NewDecoder(c)
	for {
		if _, err := dec.Decode(); err != nil {
			return
		}
		s.mu.Lock()
		s.got++
		s.mu.Unlock()
	}
}

// TestReactorBlockedBackendKeepsOutputBounded proves that a backend whose peer
// never drains cannot grow its encoded output without bound, and that it makes
// progress again as soon as the peer reads.
func TestReactorBlockedBackendKeepsOutputBounded(t *testing.T) {
	backend := newReactorStalledServer(t)
	router := newReactorTestRouter(t, backend.Addr(), func(c *Config) {
		c.SessionMaxPipeline = 4096
	})
	engine, _ := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)

	key := backendKey{addr: backend.Addr(), db: 0}

	inspect(t, rt, func() { rt.backend(backend.Addr(), 0) })
	waitFor(t, "backend connected", 5*time.Second, func() bool {
		var ok bool
		inspect(t, rt, func() {
			be := rt.backends[key]
			if be == nil || be.conn == nil {
				return
			}
			// A small send buffer makes the socket block after a few KiB, so
			// the test does not have to queue an unrealistic volume.
			if tc, isTCP := be.conn.nc.(*net.TCPConn); isTCP {
				_ = tc.SetWriteBuffer(4096)
			}
			ok = true
		})
		return ok
	})

	frame := rawRespCommand("GET", strings.Repeat("K", 8192))
	const queued = 2000
	// One encode pass is reactorBackendWriteBatch (256) frames; allow a little
	// slack (320) and still stay far below the 2000 queued requests.
	limit := 320 * len(frame)

	inspect(t, rt, func() {
		be := rt.backends[key]
		for i := 0; i < queued; i++ {
			r := newRequest()
			r.OpStr = "GET"
			r.Batch.Add(1)
			r.RawReq.Store(redis.NewRawBuffer(frame))
			be.push(r, nil, 0)
		}
		rt.flushDirty()
		be = rt.backends[key]
		t.Logf("after flush: len(out)=%d pending=%d sent=%d outstanding=%d wantWrite=%v",
			len(be.out), len(be.out)-be.outOff, be.sent, be.outstanding(), be.interest.write)
		if len(be.out)-be.outOff == 0 || !be.interest.write {
			t.Fatalf("the backend socket is not write-blocked: the test cannot observe the growth")
		}
	})

	// Sample the encoded output while the socket stays blocked.
	peak := 0
	for i := 0; i < 20; i++ {
		inspect(t, rt, func() {
			if be := rt.backends[key]; be != nil && len(be.out) > peak {
				peak = len(be.out)
			}
		})
		time.Sleep(5 * time.Millisecond)
	}
	t.Logf("be.out peak = %d bytes for %d queued requests (bound %d, one frame = %d bytes)",
		peak, queued, limit, len(frame))
	if peak > limit {
		t.Fatalf("be.out grew to %d bytes (> %d = %d batches) while the peer was not draining",
			peak, limit, limit/len(frame))
	}

	// Once the peer reads, the backlog and the still un-encoded requests must
	// all reach the backend.
	backend.allowDrain()
	waitFor(t, "every queued request reaches the drained backend", 10*time.Second, func() bool {
		return backend.commands() == queued
	})
}

// ---------------------------------------------------------------------------
// Defect 2: sweep must handle conn == nil (reap + prompt in-flight release).

func backendHasAddr(tb testing.TB, rt *reactor, addr string) bool {
	tb.Helper()
	var found bool
	inspect(tb, rt, func() {
		for key := range rt.backends {
			if key.addr == addr {
				found = true
				return
			}
		}
	})
	return found
}

// TestReactorSweepHandlesDisconnectedBackend pins both halves of the sweep fix:
// a request queued during the dial-backoff window gets its routing-snapshot
// account released within one sweep period (not when the next dial attempt
// happens, up to 5s later), and a backend whose address left the topology is
// reaped even while it cannot be dialled.
func TestReactorSweepHandlesDisconnectedBackend(t *testing.T) {
	live := newReactorGateServer(t)
	live.set(func(args []string) *redis.Resp {
		return redis.NewBulkBytes([]byte("v:" + args[1]))
	}, nil)
	dead := deadBackendAddr(t)

	key := "sweep:k"
	slot := int(Hash([]byte(key)) % MaxSlotNum)

	router := newReactorTestRouter(t, live.Addr(), func(c *Config) {
		c.SessionMaxPipeline = 1024
	})
	fillReactorSlot(t, router, dead, key)

	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)
	c := dialReactorTest(t, addr)

	// The first request creates the unreachable backend and drives one dial.
	c.send("GET", key)
	if resp := c.reply(); !resp.IsError() {
		t.Fatalf("reply for an unreachable backend = %v, want an error frame", resp)
	}
	waitFor(t, "unreachable backend registered", 5*time.Second, func() bool {
		return backendHasAddr(t, rt, dead)
	})

	// Park the backend in its long retry window: the state in which a queued
	// request used to wait for the next dial attempt.
	waitFor(t, "backend parked in dial backoff", 5*time.Second, func() bool {
		var ok bool
		inspect(t, rt, func() {
			be := rt.backends[backendKey{addr: dead, db: 0}]
			if be == nil || be.dialing {
				return
			}
			be.dialFails = 7
			be.nextDial = rt.now.Add(5 * time.Second)
			ok = !be.dialing && rt.now.Before(be.nextDial)
		})
		return ok
	})

	start := time.Now()
	c.send("GET", key)
	waitFor(t, "request accounted in flight", 2*time.Second, func() bool {
		return router.slots[slot].inflightTotal() == 1
	})
	waitFor(t, "in-flight account released during the dial backoff", 7*time.Second, func() bool {
		return router.slots[slot].inflightTotal() == 0
	})
	elapsed := time.Since(start)
	t.Logf("in-flight released %s after the request was queued during the backoff window", elapsed)
	// The negative complement of the slow-first-dial test: a backend that is
	// genuinely parked (dialing == false, nextDial in the future) must still
	// fail its queued request promptly, with the sweep's backoff message, not
	// only after the next dial attempt (up to retryDelay = 5s away).
	resp := c.reply()
	if !resp.IsError() {
		t.Fatalf("reply during dial backoff = %v, want an error frame", resp)
	}
	if !strings.Contains(string(resp.Value), "backend conn is waiting for a reconnect") {
		t.Fatalf("failure cause = %q, want the sweep's reconnect message", resp.Value)
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("in-flight account released after %s; the request waited for the next dial attempt", elapsed)
	}

	// Drop the unreachable address from the topology: the backend must be
	// reaped instead of reconnecting forever.
	fillReactorSlot(t, router, live.Addr(), key)
	waitFor(t, "removed backend reaped", 3*time.Second, func() bool {
		return !backendHasAddr(t, rt, dead)
	})

	// The client survived and the slot now routes to the live backend.
	c.send("GET", key)
	if got, want := c.replyValue(), "v:"+key; got != want {
		t.Fatalf("reply after re-routing = %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// Defect 3: one try-acquire primitive, used by both call sites.

// TestTryAcquireRoutingSnapshotSingleDefinition asserts that the non-blocking
// snapshot acquisition exists exactly once and that both the aggregation path
// and the reactor fast path call that single method (never a free function).
func TestTryAcquireRoutingSnapshotSingleDefinition(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	const name = "tryAcquireRoutingSnapshot"
	fset := token.NewFileSet()
	defs, defFile := 0, ""
	calls := make(map[string]int)
	for _, e := range entries {
		file := e.Name()
		if e.IsDir() || !strings.HasSuffix(file, ".go") || strings.HasSuffix(file, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, file, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncDecl:
				if n.Name.Name != name {
					return true
				}
				defs++
				defFile = file
				if n.Recv == nil || len(n.Recv.List) != 1 {
					t.Errorf("%s: %s must be a method (of *Slot), not a free function", file, name)
				}
			case *ast.CallExpr:
				switch fn := n.Fun.(type) {
				case *ast.SelectorExpr:
					if fn.Sel.Name == name {
						calls[file]++
					}
				case *ast.Ident:
					if fn.Name == name {
						t.Errorf("%s: free-function call to %s", file, name)
					}
				}
			}
			return true
		})
	}
	if defs != 1 {
		t.Fatalf("found %d definitions of %s (last in %s), want exactly 1", defs, name, defFile)
	}
	for _, file := range []string{"forward.go", "reactor_client.go"} {
		if calls[file] != 1 {
			t.Fatalf("%s has %d calls to %s, want 1 through the shared method", file, calls[file], name)
		}
	}
}

// TestTryAcquireRoutingSnapshotKeepsTheFence checks the increment-before-load
// ordering of the shared primitive: the account is visible to blockAndWait, a
// locked slot refuses it without leaving an account behind, and the fence
// completes once the account is released.
func TestTryAcquireRoutingSnapshotKeepsTheFence(t *testing.T) {
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	t.Cleanup(router.Close)
	slot := &router.slots[0]

	first := newRequest()
	first.SessionID = 1
	st, stripe, ok := slot.tryAcquireRoutingSnapshot(first)
	if !ok || st == nil || stripe == nil {
		t.Fatal("an unlocked slot refused a routing snapshot")
	}
	if got := slot.inflightTotal(); got != 1 {
		t.Fatalf("inflight = %d after a try-acquire, want 1", got)
	}

	// The increment was published before the snapshot load, so the fence must
	// wait for it.
	fillDone := make(chan error, 1)
	go func() {
		fillDone <- router.FillSlot(&models.Slot{
			Id: 0, BackendAddr: "127.0.0.1:1", ForwardMethod: models.ForwardSync,
		})
	}()
	waitSlotLocked(t, slot)
	select {
	case err := <-fillDone:
		t.Fatalf("FillSlot returned (%v) while the try-acquire account was held", err)
	case <-time.After(150 * time.Millisecond):
	}

	second := newRequest()
	second.SessionID = 2
	if _, _, ok := slot.tryAcquireRoutingSnapshot(second); ok {
		t.Fatal("a locked slot granted a routing snapshot")
	}
	if got := slot.inflightTotal(); got != 1 {
		t.Fatalf("inflight = %d after a refused try-acquire, want 1 (it must back out)", got)
	}

	stripe.inflight.Add(-1)
	select {
	case err := <-fillDone:
		if err != nil {
			t.Fatalf("FillSlot after the drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("FillSlot is still blocked after the account was released")
	}
	waitSlotDrained(t, slot)

	st, stripe, ok = slot.tryAcquireRoutingSnapshot(newRequest())
	if !ok || st == nil || stripe == nil {
		t.Fatal("the slot stayed locked after the fill completed")
	}
	if got := slot.inflightTotal(); got != 1 {
		t.Fatalf("inflight = %d after the post-fence try-acquire, want 1", got)
	}
	stripe.inflight.Add(-1)
}

// ---------------------------------------------------------------------------
// Defect 4: the handshake deadline must not leak into the reactor connection.

// reactorAuthServer answers the first two commands (AUTH, SELECT) with +OK and
// then keeps the socket open, counting whatever the client writes afterwards.
type reactorAuthServer struct {
	ln net.Listener

	mu  sync.Mutex
	got int
}

func newReactorAuthServer(tb testing.TB) *reactorAuthServer {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s := &reactorAuthServer{ln: ln}
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s.serve(c)
	}()
	tb.Cleanup(func() { ln.Close() })
	return s
}

func (s *reactorAuthServer) Addr() string { return s.ln.Addr().String() }

func (s *reactorAuthServer) received() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.got
}

func (s *reactorAuthServer) serve(c net.Conn) {
	defer c.Close()
	dec := redis.NewDecoder(c)
	enc := redis.NewEncoder(c)
	for i := 0; i < 2; i++ { // AUTH then SELECT
		if _, err := dec.Decode(); err != nil {
			return
		}
		if err := enc.Encode(redis.NewString([]byte("OK")), true); err != nil {
			return
		}
	}
	buf := make([]byte, 256)
	for {
		n, err := c.Read(buf)
		if n > 0 {
			s.mu.Lock()
			s.got += n
			s.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// TestReactorDialClearsHandshakeDeadline proves that a connection which
// completed its auth handshake is not poisoned by the backend timeouts the
// legacy helpers installed on it: it must still be writable once those
// deadlines would have expired.
func TestReactorDialClearsHandshakeDeadline(t *testing.T) {
	server := newReactorAuthServer(t)

	config := newProxyConfig()
	config.BackendAuthPassword = "secret"
	// Well below lazyDeadlineMinTimeout, so every protocol call installs a
	// fresh absolute deadline on the socket.
	config.BackendRecvTimeout = timesize.Duration(50 * time.Millisecond)
	config.BackendSendTimeout = timesize.Duration(50 * time.Millisecond)

	bc := newReactorBackendConn(server.Addr(), 1, config)
	rc, err := dialReactorBackend(backendKey{addr: server.Addr(), db: 1}, bc, config)
	if err != nil {
		t.Fatalf("dial with auth: %v", err)
	}
	defer rc.Close()

	// Let both handshake deadlines expire.
	time.Sleep(250 * time.Millisecond)

	// The net.Conn the reactor wraps must not carry the expired deadline: a
	// write through it fails with i/o timeout when the deadline was inherited.
	if _, err := rc.nc.Write([]byte("PING\r\n")); err != nil {
		t.Fatalf("write after the handshake deadlines expired: %v", err)
	}
	// The reactor's own descriptor write must work as well.
	if n, err := rc.Write(rawRespCommand("GET", "deadline:k")); err != nil || n == 0 {
		t.Fatalf("reactor write after the handshake: n=%d err=%v", n, err)
	}

	want := len("PING\r\n") + len(rawRespCommand("GET", "deadline:k"))
	waitFor(t, "server received the post-handshake writes", 5*time.Second, func() bool {
		return server.received() == want
	})
}
