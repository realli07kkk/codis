// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// reactorSlowFirstDialDelay exceeds reactorSweepPeriod comfortably, so a
// healthy first connect necessarily straddles at least one sweep tick. The
// test below pins that such a dial is never pre-empted by sweep.
const reactorSlowFirstDialDelay = 5 * reactorSweepPeriod

// reactorSlowHandshakeServer accepts a connection and deliberately delays the
// handshake before answering. AUTH and SELECT get +OK, GET gets v:<key>.
type reactorSlowHandshakeServer struct {
	ln    net.Listener
	delay time.Duration

	mu    sync.Mutex
	conns int
}

func newReactorSlowHandshakeServer(tb testing.TB, delay time.Duration) *reactorSlowHandshakeServer {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s := &reactorSlowHandshakeServer{ln: ln, delay: delay}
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

func (s *reactorSlowHandshakeServer) Addr() string { return s.ln.Addr().String() }

func (s *reactorSlowHandshakeServer) connections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns
}

func (s *reactorSlowHandshakeServer) serve(c net.Conn) {
	defer c.Close()
	s.mu.Lock()
	s.conns++
	s.mu.Unlock()

	// The dial stays in flight (be.dialing == true, be.conn == nil) for this
	// whole window.
	time.Sleep(s.delay)

	dec := redis.NewDecoder(c)
	enc := redis.NewEncoder(c)
	for {
		resp, err := dec.Decode()
		if err != nil {
			return
		}
		args := make([]string, 0, len(resp.Array))
		for _, a := range resp.Array {
			args = append(args, string(a.Value))
		}
		var reply *redis.Resp
		if len(args) >= 2 && strings.EqualFold(args[0], "GET") {
			reply = redis.NewBulkBytes([]byte("v:" + args[1]))
		} else {
			reply = redis.NewString([]byte("OK"))
		}
		if err := enc.Encode(reply, true); err != nil {
			return
		}
	}
}

// TestReactorSweepDoesNotPreemptSlowFirstDial is the regression test for the
// sweep guard added with `!be.dialing`: a healthy first connect that takes
// longer than reactorSweepPeriod must not have its queued requests failed by
// a sweep tick. Before the guard, sweep's `else if be.outstanding() > 0` killed
// them with "backend conn is waiting for a reconnect" while the dial was still
// making progress.
//
// The complementary negative case (a backend genuinely parked in retry
// backoff still fails its queued request promptly) is covered by
// TestReactorSweepHandlesDisconnectedBackend in reactor_rereview_test.go.
func TestReactorSweepDoesNotPreemptSlowFirstDial(t *testing.T) {
	server := newReactorSlowHandshakeServer(t, reactorSlowFirstDialDelay)
	addr := server.Addr()

	first, second := "slowdial:k1", "slowdial:k2"

	// Auth forces one request/response round trip on the socket, so the dial
	// really is still in flight while the server sleeps.
	router := newReactorTestRouter(t, addr, func(c *Config) {
		c.SessionMaxPipeline = 64
		c.BackendAuthPassword = "secret"
	})
	engine, proxyAddr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)
	c := dialReactorTest(t, proxyAddr)

	// Both commands land while the dial is parked in its slow handshake.
	c.send("GET", first)
	c.send("GET", second)

	key := backendKey{addr: addr, db: 0}
	waitFor(t, "slow first dial with queued requests", 5*time.Second, func() bool {
		var ok bool
		inspect(t, rt, func() {
			be := rt.backends[key]
			ok = be != nil && be.conn == nil && be.dialing && be.outstanding() == 2
		})
		return ok
	})

	// Prove at least one sweep tick actually fires while the dial is still in
	// flight; otherwise the test could pass without exercising the guard.
	var tickBefore time.Time
	inspect(t, rt, func() { tickBefore = rt.sweepAt })
	var outstandingAtTick int
	var dialingAtTick bool
	waitFor(t, "a sweep tick during the slow first dial", 2*time.Second, func() bool {
		var advanced bool
		inspect(t, rt, func() {
			advanced = rt.sweepAt.After(tickBefore)
			if !advanced {
				return
			}
			be := rt.backends[key]
			if be == nil {
				return
			}
			outstandingAtTick = be.outstanding()
			dialingAtTick = be.dialing && be.conn == nil
		})
		return advanced
	})
	if !dialingAtTick {
		t.Fatal("the sweep tick did not observe an in-flight first dial; the test cannot exercise the guard")
	}
	if outstandingAtTick != 2 {
		t.Fatalf("sweep failed %d of the 2 requests queued behind a healthy first dial that was still in flight",
			2-outstandingAtTick)
	}

	// The dial finished successfully: neither request may have been failed,
	// and the two replies must come back in order.
	for _, tc := range []struct{ key, want string }{{first, "v:" + first}, {second, "v:" + second}} {
		resp := c.reply()
		if resp.IsError() {
			t.Fatalf("request queued during a healthy slow first dial was failed: %v", resp)
		}
		if got := string(resp.Value); got != tc.want {
			t.Fatalf("reply = %q, want %q", got, tc.want)
		}
	}

	waitFor(t, "slow first dial connected", 5*time.Second, func() bool {
		var connected bool
		inspect(t, rt, func() {
			be := rt.backends[key]
			connected = be != nil && be.conn != nil && !be.dialing && be.outstanding() == 0
		})
		return connected
	})
	if n := server.connections(); n == 0 {
		t.Fatal("the slow handshake server never accepted a connection")
	}
}
