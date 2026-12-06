// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// startRawBufferTracking resets and enables the RawBuffer liveness counter for
// one test. Every test that enables it must drain to zero before it returns.
func startRawBufferTracking(t *testing.T) {
	t.Helper()
	redis.EnableRawBufferTracking()
	t.Cleanup(redis.DisableRawBufferTracking)
}

// waitRawBuffersDrained waits until every tracked RawBuffer returned to the
// pool exactly once.
func waitRawBuffersDrained(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if n := redis.RawBuffersLive(); n == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("raw buffers still live: %d", redis.RawBuffersLive())
}

func rawTestRouter(t *testing.T, backendAddr string, mutate func(*Config)) *Router {
	t.Helper()
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	if mutate != nil {
		mutate(config)
	}
	router := NewRouter(config)
	t.Cleanup(router.Close)
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{Id: i, BackendAddr: backendAddr}); err != nil {
			t.Fatal(err)
		}
	}
	router.Start()
	return router
}

// rawBulkBackend replies with a bulk payload for GET and an error frame for
// keys prefixed with "err".
func rawBulkBackend(t *testing.T) *redistest.Server {
	t.Helper()
	return redistest.NewServer(t, func(args []string) *redis.Resp {
		if len(args) > 1 && len(args[1]) >= 3 && args[1][:3] == "err" {
			return redis.NewError([]byte("ERR backend says no"))
		}
		return redis.NewBulkBytes([]byte("ok"))
	})
}

func backendAddr(s *redistest.Server) string { return s.Addr() }

// newGarbageBackend accepts one connection, reads part of one command and
// answers with a frame the RESP2 scanner rejects.
func newGarbageBackend(t *testing.T) *garbageBackend {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &garbageBackend{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 512)
				_, _ = c.Read(buf)
				_, _ = c.Write([]byte("!not-a-resp-frame\r\n"))
				time.Sleep(10 * time.Millisecond)
			}(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return g
}

type garbageBackend struct {
	ln net.Listener
}

func (g *garbageBackend) Addr() string { return g.ln.Addr().String() }

func TestRawRefcountNormalAndErrorPaths(t *testing.T) {
	startRawBufferTracking(t)
	backend := rawBulkBackend(t)
	router := rawTestRouter(t, backendAddr(backend), nil)
	s := newWireSession(t, router, nil)

	const rounds = 40
	var burst bytes.Buffer
	for i := 0; i < rounds; i++ {
		burst.Write(rawRespCommand("GET", fmt.Sprintf("k%d", i)))
	}
	for i := 0; i < rounds; i++ {
		burst.Write(rawRespCommand("GET", fmt.Sprintf("err%d", i)))
	}
	s.send(burst.Bytes())
	s.readN(rounds * 2)
	if peak := redis.RawBuffersPeak(); peak < 2 {
		t.Fatalf("peak live raw buffers = %d, want the raw path to be exercised", peak)
	}
	waitRawBuffersDrained(t)
}

func TestRawRefcountBackendDecodeError(t *testing.T) {
	startRawBufferTracking(t)
	backend := newGarbageBackend(t)
	router := rawTestRouter(t, backend.Addr(), nil)
	s := newWireSession(t, router, nil)

	s.send(rawRespCommand("GET", "k"))
	// The session answers with the backend failure and closes the client.
	if _, err := s.dec.Decode(); err != nil {
		t.Fatalf("decode: %v", err)
	}
	waitRawBuffersDrained(t)
}

func TestRawRefcountClientCancel(t *testing.T) {
	startRawBufferTracking(t)
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		time.Sleep(150 * time.Millisecond)
		return redis.NewBulkBytes([]byte("late"))
	})
	router := rawTestRouter(t, backendAddr(backend), nil)
	s := newWireSession(t, router, nil)

	var burst bytes.Buffer
	for i := 0; i < 16; i++ {
		burst.Write(rawRespCommand("GET", fmt.Sprintf("k%d", i)))
	}
	s.send(burst.Bytes())
	// Drop the client while the backend is still working. The session writer
	// abandons the requests and the late replies release their buffers.
	s.conn.Close()
	waitRawBuffersDrained(t)
}

func TestRawRefcountBackendClose(t *testing.T) {
	startRawBufferTracking(t)
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		time.Sleep(200 * time.Millisecond)
		return redistest.String("OK")
	})
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	bc := NewBackendConn(backendAddr(backend), 0, config)
	waitUntil(t, bc.IsConnected)

	const n = 8
	reqs := make([]*Request, n)
	for i := range reqs {
		r := newRequest()
		r.rawRequest = true
		r.RawReq.Store(redis.NewRawBuffer(rawRespCommand("GET", fmt.Sprintf("k%d", i))))
		reqs[i] = r
		bc.PushBack(r)
	}
	// Closing the connection drains the queued requests; each one must release
	// its request frame.
	bc.Close()
	for _, r := range reqs {
		waitBatch(t, r)
		// Depending on the race, a request was either drained (reset) or
		// already written and answered before Close.
		if r.Err != nil && r.Err != ErrBackendConnReset {
			t.Fatalf("err = %v, want ErrBackendConnReset or success", r.Err)
		}
		if r.RawReq.Load() != nil {
			t.Fatal("RawReq was not released by the backend")
		}
		// A reply that arrived owns one frame buffer; the session writer would
		// hand it to the client and release it.
		if rb := r.RawResp.Swap(nil); rb != nil {
			rb.Release()
		}
	}
	if peak := redis.RawBuffersPeak(); peak < 2 {
		t.Fatalf("peak live raw buffers = %d, want the raw path to be exercised", peak)
	}
	waitRawBuffersDrained(t)
}

func TestRawRefcountSessionClose(t *testing.T) {
	startRawBufferTracking(t)
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		time.Sleep(150 * time.Millisecond)
		return redis.NewBulkBytes([]byte("late"))
	})
	router := rawTestRouter(t, backendAddr(backend), nil)
	s := newWireSession(t, router, nil)

	var burst bytes.Buffer
	for i := 0; i < 16; i++ {
		burst.Write(rawRespCommand("GET", fmt.Sprintf("k%d", i)))
	}
	s.send(burst.Bytes())
	s.session.CloseWithError(nil)
	waitRawBuffersDrained(t)
}

func TestRawRefcountProxyShutdown(t *testing.T) {
	startRawBufferTracking(t)
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		time.Sleep(150 * time.Millisecond)
		return redis.NewBulkBytes([]byte("late"))
	})

	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	p, addr := openStartedProxy(t, config)
	defer p.Close()
	if err := p.FillSlot(&models.Slot{Id: 0, BackendAddr: backendAddr(backend)}); err != nil {
		t.Fatal(err)
	}
	c := dialProxy(t, addr)
	defer c.Close()
	for i := 0; i < 16; i++ {
		if err := c.EncodeMultiBulk(redisMultiBulk("GET", fmt.Sprintf("k%d", i)), false); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Flush(); err != nil {
		t.Fatal(err)
	}
	p.Close()
	waitRawBuffersDrained(t)
}

func TestRawRefcountMirror(t *testing.T) {
	startRawBufferTracking(t)
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		return redis.NewBulkBytes([]byte("ok"))
	})

	for _, tc := range []struct {
		name  string
		queue int
	}{
		{"disabled", 0},
		{"dropping", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := rawTestRouter(t, backendAddr(backend), func(c *Config) {
				if tc.queue == 0 {
					return
				}
				c.MirrorEnabled = true
				c.MirrorAddr = "127.0.0.1:1" // nothing listens: the sink drops
				c.MirrorMode = MirrorModeAll
				c.MirrorTrigger = MirrorTriggerSuccess
				c.MirrorQueueSize = tc.queue
			})
			s := newWireSession(t, router, nil)

			var burst bytes.Buffer
			for i := 0; i < 32; i++ {
				burst.Write(rawRespCommand("SET", fmt.Sprintf("k%d", i), "v"))
			}
			s.send(burst.Bytes())
			s.readN(32)
			waitRawBuffersDrained(t)
		})
	}
}

// TestRawRefcountStress drives several concurrent sessions with mixed raw and
// AST commands and checks every buffer comes back.
func TestRawRefcountStress(t *testing.T) {
	startRawBufferTracking(t)
	backend := rawBulkBackend(t)
	router := rawTestRouter(t, backendAddr(backend), nil)

	const clients = 8
	const rounds = 60
	var wg sync.WaitGroup
	for c := 0; c < clients; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			client, server := net.Pipe()
			defer client.Close()
			defer server.Close()
			if err := client.SetDeadline(time.Now().Add(60 * time.Second)); err != nil {
				t.Error(err)
				return
			}
			cfg := *router.config
			s := NewSession(server, &cfg)
			s.Start(router)
			defer s.CloseWithError(nil)
			conn := redis.NewConn(client, 64*1024, 4096)
			var burst bytes.Buffer
			for i := 0; i < rounds; i++ {
				switch i % 4 {
				case 0:
					burst.Write(rawRespCommand("GET", fmt.Sprintf("c%d-k%d", c, i)))
				case 1:
					burst.Write(rawRespCommand("SET", fmt.Sprintf("c%d-k%d", c, i), "v"))
				case 2:
					burst.Write(rawRespCommand("MGET", fmt.Sprintf("c%d-k%d", c, i), fmt.Sprintf("c%d-j%d", c, i)))
				default:
					burst.Write(rawRespCommand("INCR", fmt.Sprintf("c%d-k%d", c, i)))
				}
			}
			// Write the burst directly: the client-side encoder is not used.
			if _, err := client.Write(burst.Bytes()); err != nil {
				t.Error(err)
				return
			}
			for i := 0; i < rounds; i++ {
				if _, err := conn.Decode(); err != nil {
					t.Errorf("client %d decode %d: %v", c, i, err)
					return
				}
			}
		}(c)
	}
	wg.Wait()
	waitRawBuffersDrained(t)
}
