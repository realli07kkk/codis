// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// ---------------------------------------------------------------------------
// (b) pendingRing high-water / (d) backpressure restore

func TestReactorBufferedInputRespectsWritePause(t *testing.T) {
	cfg := newProxyConfig()
	rt := &reactor{config: cfg}
	c := newReactorClient(rt, &Session{config: cfg}, nil)
	c.in = []byte("*1\r\n$4\r\nQUIT\r\n")
	c.writePaused = true
	rt.processClientInput(c)
	if c.closing || len(c.in) == 0 {
		t.Fatal("写出暂停时仍在消费已读入的命令")
	}
	c.writePaused = false
	rt.processClientInput(c)
	if !c.closing || len(c.in) != 0 {
		t.Fatal("解除背压后未恢复消费")
	}
}

// TestReactorPendingRingHighWater fills one client's pendingRing, checks that the
// reactor stopped reading from it, that the ring never exceeds
// session_max_pipeline, that a second client on the same core keeps working, and
// that EPOLLIN is restored once the ring drains below the low-water mark.
func TestReactorPendingRingHighWater(t *testing.T) {
	held := newReactorGateServer(t)
	fast := newReactorGateServer(t)

	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()

	const ring = 8
	held.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("A:" + args[1])) },
		func(args []string) <-chan struct{} { return release },
	)
	fast.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("B:" + args[1])) },
		nil,
	)

	router := newReactorTestRouter(t, held.Addr(), func(c *Config) { c.SessionMaxPipeline = ring })
	keys := reactorKeys(t, 2)
	fillReactorSlot(t, router, fast.Addr(), keys[1])

	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)

	const pipelined = 64
	slow := dialReactorTest(t, addr)
	for i := 0; i < pipelined; i++ {
		slow.send("GET", keys[0])
	}

	waitFor(t, "pendingRing high-water", 5*time.Second, func() bool {
		st := clientState(t, rt, slow.remoteAddr())
		return st.found && st.ringPaused && st.pending == ring && !st.readInterest
	})
	st := clientState(t, rt, slow.remoteAddr())
	if st.capacity > ring {
		t.Fatalf("pendingRing grew to %d slots, session_max_pipeline = %d", st.capacity, ring)
	}
	if st.inBytes > 1<<20 {
		t.Fatalf("input buffer grew to %d bytes while paused", st.inBytes)
	}

	// A second client on the very same core must be unaffected.
	other := dialReactorTest(t, addr)
	for i := 0; i < 5; i++ {
		start := time.Now()
		other.send("GET", keys[1])
		if got, want := other.replyValue(), "B:"+keys[1]; got != want {
			t.Fatalf("other client reply = %q, want %q", got, want)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("other client round trip took %s", d)
		}
	}

	// Drain: every pipelined reply must arrive, in order, and EPOLLIN must come
	// back once the ring falls under the low-water mark.
	unlock()
	for i := 0; i < pipelined; i++ {
		if got, want := slow.replyValue(), "A:"+keys[0]; got != want {
			t.Fatalf("pipelined reply %d = %q, want %q", i, got, want)
		}
	}
	waitFor(t, "read interest restored", 5*time.Second, func() bool {
		st := clientState(t, rt, slow.remoteAddr())
		return st.found && st.readInterest && !st.ringPaused && st.pending == 0
	})

	// The restored interest is real: the client can keep using the connection.
	unlock()
	slow.send("GET", keys[1])
	if got, want := slow.replyValue(), "B:"+keys[1]; got != want {
		t.Fatalf("post-restore reply = %q, want %q", got, want)
	}
}

// TestReactorWriteHighWater checks the second backpressure trigger: a client
// whose pending write buffer reaches the high-water mark gets EPOLLIN removed,
// and it comes back at 50% of the mark.
func TestReactorWriteHighWater(t *testing.T) {
	backend := newReactorGateServer(t)
	value := strings.Repeat("x", 32*1024)
	backend.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte(value)) },
		nil,
	)

	router := newReactorTestRouter(t, backend.Addr(), func(c *Config) {
		c.SessionMaxPipeline = 4096
	})
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)

	// A client that never reads: the reactor keeps producing 32 KiB replies until
	// the socket and the write buffer hit the high-water mark.
	c := dialReactorTest(t, addr)
	const send = 256
	for i := 0; i < send; i++ {
		c.send("GET", "big")
	}
	waitFor(t, "write high-water", 10*time.Second, func() bool {
		st := clientState(t, rt, c.remoteAddr())
		return st.found && st.writePaused && !st.readInterest
	})
	st := clientState(t, rt, c.remoteAddr())
	if st.outBytes > 4<<20 {
		t.Fatalf("write buffer grew to %d bytes past the high-water mark", st.outBytes)
	}

	// Drain and verify the interest returns.
	go func() {
		for i := 0; i < send; i++ {
			if _, err := c.dec.Decode(); err != nil {
				return
			}
		}
	}()
	waitFor(t, "write interest cleared", 15*time.Second, func() bool {
		st := clientState(t, rt, c.remoteAddr())
		return st.found && !st.writePaused && st.readInterest
	})
}

// ---------------------------------------------------------------------------
// (c) slow-client isolation and session_send_timeout

// TestReactorSlowClientIsolation blocks one client's socket, checks that another
// client on the same core is unaffected, and that the blocked client is closed
// after session_send_timeout with its buffers reclaimed.
func TestReactorSlowClientIsolation(t *testing.T) {
	backend := newReactorGateServer(t)
	value := strings.Repeat("y", 64*1024)
	backend.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte(value)) },
		nil,
	)

	const sendTimeout = 120 * time.Millisecond
	router := newReactorTestRouter(t, backend.Addr(), func(c *Config) {
		c.SessionMaxPipeline = 16
		c.SessionSendTimeout.Set(sendTimeout)
	})
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)

	blocked := dialReactorTest(t, addr)
	for i := 0; i < 128; i++ {
		blocked.send("GET", "big")
	}
	waitFor(t, "blocked client", 5*time.Second, func() bool {
		st := clientState(t, rt, blocked.remoteAddr())
		return st.found && (st.blocked || st.writePaused)
	})

	// Another client on the same core keeps getting answers while the first one
	// is write-blocked, and answers them promptly.
	fast := dialReactorTest(t, addr)
	var served int
	func() {
		for {
			start := time.Now()
			fast.send("PING")
			if resp := fast.reply(); resp == nil {
				t.Fatal("nil ping reply")
			}
			served++
			if d := time.Since(start); d > time.Second {
				t.Fatalf("fast client round trip took %s", d)
			}
			if st := clientState(t, rt, blocked.remoteAddr()); !st.found {
				return // the slow client was closed
			}
		}
	}()
	if served < 2 {
		t.Fatalf("only %d round trips completed while the slow client was blocked", served)
	}

	// The slow client must be closed and its buffers released. The test client
	// never reads, so a closed connection surfaces as a read error.
	_ = blocked.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := blocked.c.Read(make([]byte, 64)); err == nil {
		for err == nil {
			_, err = blocked.c.Read(make([]byte, 64))
		}
	}
	waitFor(t, "slow client closed", 5*time.Second, func() bool {
		return !clientState(t, rt, blocked.remoteAddr()).found
	})
	if n := clientCount(t, rt); n != 1 {
		t.Fatalf("reactor holds %d clients, want only the fast one", n)
	}

	// The fast client is still healthy on the same core and backend.
	fast.send("PING")
	if resp := fast.reply(); resp == nil {
		t.Fatal("fast client died with the slow one")
	}
}

// TestReactorSlowClientIsolationManyClients hammers the same core with a mix of
// stalled and healthy clients to show the stall cannot spread.
func TestReactorSlowClientIsolationManyClients(t *testing.T) {
	backend := newReactorGateServer(t)
	value := strings.Repeat("z", 48*1024)
	backend.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte(value)) },
		nil,
	)
	router := newReactorTestRouter(t, backend.Addr(), func(c *Config) {
		c.SessionMaxPipeline = 32
		c.SessionSendTimeout.Set(200 * time.Millisecond)
	})
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)

	healthy := dialReactorTest(t, addr)
	var stalled []*reactorTestConn
	for i := 0; i < 3; i++ {
		c := dialReactorTest(t, addr)
		for j := 0; j < 64; j++ {
			c.send("GET", "big")
		}
		stalled = append(stalled, c)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		start := time.Now()
		healthy.send("PING")
		if resp := healthy.reply(); resp == nil || resp.IsError() {
			t.Fatalf("healthy client reply = %v", resp)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("healthy client round trip took %s", d)
		}
	}
	for i, c := range stalled {
		waitFor(t, fmt.Sprintf("stalled client %d closed", i), 5*time.Second, func() bool {
			return !clientState(t, rt, c.remoteAddr()).found
		})
	}
	if n := clientCount(t, rt); n != 1 {
		t.Fatalf("reactor holds %d clients, want 1", n)
	}
}

// ---------------------------------------------------------------------------
// (e) slow-path offload

// TestReactorSlowPathOffloadPausesOnlyOneClient drives a synchronous SLOTSMGRT
// wrapper (semi-async slot) whose reply is held by the backend: only that
// client's EPOLLIN may be paused, a second client on the same core must keep
// working, and the reply must arrive in order once the wrapper completes.
func TestReactorSlowPathOffloadPausesOnlyOneClient(t *testing.T) {
	source := newReactorGateServer(t)
	target := newReactorGateServer(t)

	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()

	source.set(
		func(args []string) *redis.Resp {
			// "2" means: not migrated, answer inline with the wrapped reply.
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

	router := newReactorTestRouter(t, target.Addr(), nil)
	key := "mig:1"
	slot := int(Hash([]byte(key)) % MaxSlotNum)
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

	slow := dialReactorTest(t, addr)
	slow.send("GET", key)
	waitFor(t, "slow path in flight", 5*time.Second, func() bool {
		st := clientState(t, rt, slow.remoteAddr())
		return st.found && st.slowInFlight && !st.readInterest
	})
	slow.assertNothingReceived(100*time.Millisecond, "slow path answered before the wrapper")

	// A second client on the same core, on a non-migrating slot, is served.
	other := dialReactorTest(t, addr)
	start := time.Now()
	other.send("GET", "plain")
	if got, want := other.replyValue(), "v:plain"; got != want {
		t.Fatalf("other client reply = %q, want %q", got, want)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("other client round trip took %s", d)
	}

	// The slow client must not be readable again until the wrapper completes,
	// and its reply must be the wrapped one.
	unlock()
	if got, want := slow.replyValue(), "wrapped:"+key; got != want {
		t.Fatalf("slow reply = %q, want %q", got, want)
	}
	waitFor(t, "read interest restored", 5*time.Second, func() bool {
		st := clientState(t, rt, slow.remoteAddr())
		return st.found && st.readInterest && !st.slowInFlight
	})

	// Nothing reached the migration target: the wrapper answered inline.
	for _, cmd := range target.commands() {
		if strings.EqualFold(cmd[0], "GET") && len(cmd) > 1 && cmd[1] == key {
			t.Fatal("request leaked to the target backend after an inline wrapper answer")
		}
	}
	// ... and the wrapper really went to the migration source.
	found := false
	for _, cmd := range source.commands() {
		if strings.EqualFold(cmd[0], "SLOTSMGRT-EXEC-WRAPPER") {
			found = true
		}
	}
	if !found {
		t.Fatal("migration source never saw the SLOTSMGRT-EXEC-WRAPPER")
	}
}
