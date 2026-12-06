// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"fmt"
	"net"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// openFDs counts the process descriptors (darwin and linux both expose /dev/fd).
func openFDs(tb testing.TB) int {
	tb.Helper()
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		tb.Skipf("cannot count descriptors: %v", err)
	}
	return len(entries)
}

// TestReactorSoakNoLeaks drives many short-lived clients over several rounds of
// pipelined fast-path and offloaded commands, abandons one request mid-flight,
// and then checks that no goroutine, descriptor or reactor-side structure
// survives the teardown.
func TestReactorSoakNoLeaks(t *testing.T) {
	backend := newReactorGateServer(t)
	backend.set(func(args []string) *redis.Resp {
		switch args[0] {
		case "MGET":
			items := make([]*redis.Resp, 0, len(args)-1)
			for _, key := range args[1:] {
				items = append(items, redis.NewBulkBytes([]byte("v:"+key)))
			}
			return redis.NewArray(items)
		case "GET":
			return redis.NewBulkBytes([]byte("v:" + args[1]))
		case "SET":
			return redis.NewString([]byte("OK"))
		}
		return redis.NewBulkBytes([]byte("ok"))
	}, nil)

	// One more backend whose replies the test holds, so a request can be
	// abandoned while it is in flight. It is created before the baseline so the
	// descriptor accounting only covers what the engine creates.
	held := newReactorGateServer(t)
	release := make(chan struct{})
	held.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("late")) },
		func(args []string) <-chan struct{} { return release },
	)

	router := newReactorTestRouter(t, backend.Addr(), func(c *Config) {
		c.SessionMaxPipeline = 64
		c.BackendRecvTimeout.Set(10 * time.Second)
	})

	baseGoroutines := runtime.NumGoroutine()
	baseFDs := openFDs(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	engine, err := newReactorEngine(router.config, router, nil, reactorOptions{
		reactors:    1,
		listeners:   []net.Listener{ln},
		slowWorkers: 4,
		poller:      func() (reactorPoller, error) { return newProbePoller(), nil },
	})
	if err != nil {
		ln.Close()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- engine.serve() }()
	addr := ln.Addr().String()
	rt := reactorOf(t, engine)

	const (
		clients   = 8
		rounds    = 40
		batchSize = 8
	)
	for round := 0; round < rounds; round++ {
		var errc = make(chan error, clients)
		for i := 0; i < clients; i++ {
			go func(i int) {
				errc <- soakClient(addr, i, batchSize)
			}(i)
		}
		for i := 0; i < clients; i++ {
			if err := <-errc; err != nil {
				t.Logf("backend commands=%d replies=%d", len(backend.commands()), backend.repliesCount())
				t.Fatalf("round %d: %v", round, err)
			}
		}
	}
	waitFor(t, "clients closed", 10*time.Second, func() bool {
		return clientCount(t, rt) == 0
	})

	// One abandoned request: the reply must be dropped and its buffer released.
	fillReactorSlot(t, router, held.Addr(), "abandon:k")
	abandoned := dialReactorTest(t, addr)
	abandoned.send("GET", "abandon:k")
	waitFor(t, "abandoned request reached the backend", 5*time.Second, func() bool {
		return len(held.commands()) == 1
	})
	abandoned.c.Close()
	waitFor(t, "abandoned client closed", 5*time.Second, func() bool {
		return clientCount(t, rt) == 0
	})
	close(release)

	// The reactor must still serve a fresh client after the abandonment.
	after := dialReactorTest(t, addr)
	after.send("GET", "after:k")
	if got, want := after.replyValue(), "v:after:k"; got != want {
		t.Fatalf("reply after abandonment = %q, want %q", got, want)
	}
	after.c.Close()
	waitFor(t, "clients closed again", 5*time.Second, func() bool {
		return clientCount(t, rt) == 0
	})

	// Tear the engine down explicitly so the leak checks run after shutdown.
	engine.Close()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("engine did not stop")
	}
	if n := backendCount(t, rt); n != 0 {
		t.Fatalf("%d in-core backend connections survived shutdown", n)
	}

	// Descriptors and goroutines must come back to the baseline.
	waitFor(t, "descriptors released", 10*time.Second, func() bool {
		if got := openFDs(t); got <= baseFDs+2 {
			return true
		} else {
			t.Logf("open descriptors = %d, baseline = %d", got, baseFDs)
			return false
		}
	})
	waitFor(t, "goroutines released", 10*time.Second, func() bool {
		return runtime.NumGoroutine() <= baseGoroutines+4
	})
}

// soakClient runs one short-lived client that pipelines a mix of fast-path and
// offloaded commands and verifies every reply decodes.
func soakClient(addr string, id, batch int) error {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		return err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(60 * time.Second)); err != nil {
		return err
	}
	dec := redis.NewDecoder(c)
	for i := 0; i < 8; i++ {
		var payload []byte
		want := make([]string, 0, batch)
		for j := 0; j < batch; j++ {
			key := fmt.Sprintf("soak:%d:%d:%d", id, i, j)
			switch j % 4 {
			case 0:
				payload = append(payload, rawRespCommand("GET", key)...)
				want = append(want, "v:"+key)
			case 1:
				payload = append(payload, rawRespCommand("SET", key, "v")...)
				want = append(want, "OK")
			case 2:
				payload = append(payload, rawRespCommand("PING")...)
				want = append(want, "")
			case 3:
				payload = append(payload, rawRespCommand("SELECT", "0")...)
				want = append(want, "OK")
			}
		}
		if _, err := c.Write(payload); err != nil {
			return err
		}
		for _, w := range want {
			resp, err := dec.Decode()
			if err != nil {
				return err
			}
			if w != "" && string(resp.Value) != w {
				return fmt.Errorf("reply = %q, want %q", resp.Value, w)
			}
			if resp.IsError() {
				return fmt.Errorf("unexpected error reply: %q", resp.Value)
			}
		}
	}
	return nil
}
