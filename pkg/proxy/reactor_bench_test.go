// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"fmt"
	"net"
	"runtime"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// The benchmarks in this file compare the two engines on this machine only. On
// darwin the reactor runs on the portable probe poller, which wakes the loop
// every probePollInterval (200 µs) instead of on epoll readiness, so the
// absolute numbers understate the production engine by design. They are still
// apples to apples against the legacy engine in the same harness, and they are
// what this host can measure without a Linux machine and a Valkey cluster.

var benchGetFrame = rawRespCommand("GET", "bench:key:0")

func BenchmarkReactorCommandScan(b *testing.B) {
	b.SetBytes(int64(len(benchGetFrame)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		cmd, err := scanCommandFrame(benchGetFrame)
		if err != nil || cmd.n != len(benchGetFrame) || cmd.key == nil {
			b.Fatalf("scan failed: %v", err)
		}
	}
}

func BenchmarkReactorReplyScan(b *testing.B) {
	frame := []byte("$128\r\n" + string(make([]byte, 128)) + "\r\n")
	b.SetBytes(int64(len(frame)))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		n, _, _, err := scanReplyFrame(frame)
		if err != nil || n != len(frame) {
			b.Fatalf("scan failed: %v", err)
		}
	}
}

func benchBackend(b testing.TB) *reactorGateServer {
	b.Helper()
	backend := newReactorGateServer(b)
	backend.set(func(args []string) *redis.Resp {
		return redis.NewBulkBytes([]byte("v:" + args[1]))
	}, nil)
	return backend
}

func benchRouter(b testing.TB, backendAddr string, engine string, mutate func(*Config)) *Router {
	b.Helper()
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	config.ProxyEngine = engine
	if mutate != nil {
		mutate(config)
	}
	router := NewRouter(config)
	b.Cleanup(router.Close)
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   backendAddr,
			ForwardMethod: models.ForwardSync,
		}); err != nil {
			b.Fatal(err)
		}
	}
	router.Start()
	return router
}

// benchReactorPipeline drives `pipeline` in-flight GETs per exchange through the
// real reactor engine (frame scan, routing, in-core backend, pendingRing).
func benchReactorPipeline(b *testing.B, pipeline int) {
	backend := benchBackend(b)
	router := benchRouter(b, backend.Addr(), EngineReactor, func(c *Config) {
		c.SessionMaxPipeline = max(pipeline, 32)
	})
	_, addr := startReactorEngine(b, router, reactorOptions{slowWorkers: 2})
	c := dialReactorTest(b, addr)

	var payload []byte
	for i := 0; i < pipeline; i++ {
		payload = append(payload, rawRespCommand("GET", fmt.Sprintf("bench:key:%d", i))...)
	}
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for done := 0; done < b.N; {
		if _, err := c.c.Write(payload); err != nil {
			b.Fatal(err)
		}
		for i := 0; i < pipeline && done < b.N; i++ {
			if _, err := c.dec.Decode(); err != nil {
				b.Fatal(err)
			}
			done++
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
}

func BenchmarkReactorPipelineDepth1(b *testing.B)  { benchReactorPipeline(b, 1) }
func BenchmarkReactorPipelineDepth32(b *testing.B) { benchReactorPipeline(b, 32) }

// benchLegacyPipeline is the same client shape against the legacy session
// (dedicated reader + writer goroutines) over a socket pair.
func benchLegacyPipeline(b *testing.B, pipeline int) {
	backend := benchBackend(b)
	router := benchRouter(b, backend.Addr(), EngineLegacy, nil)

	client, server := net.Pipe()
	if err := client.SetDeadline(time.Now().Add(60 * time.Second)); err != nil {
		b.Fatal(err)
	}
	sess := NewSession(server, router.config)
	sess.Start(router)
	defer sess.CloseWithError(nil)
	defer client.Close()
	sess.Conn.WriterTimeout = 0
	dec := redis.NewDecoder(client)

	var payload []byte
	for i := 0; i < pipeline; i++ {
		payload = append(payload, rawRespCommand("GET", fmt.Sprintf("bench:key:%d", i))...)
	}
	b.SetBytes(int64(len(payload)))
	b.ResetTimer()
	for done := 0; done < b.N; {
		if _, err := client.Write(payload); err != nil {
			b.Fatal(err)
		}
		for i := 0; i < pipeline && done < b.N; i++ {
			if _, err := dec.Decode(); err != nil {
				b.Fatal(err)
			}
			done++
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
}

func BenchmarkLegacyPipelineDepth1(b *testing.B)  { benchLegacyPipeline(b, 1) }
func BenchmarkLegacyPipelineDepth32(b *testing.B) { benchLegacyPipeline(b, 32) }

// TestReactorFootprint compares per-client goroutines and descriptors of the two
// engines with the same number of clients. The legacy engine spends two
// goroutines per client; the reactor spends none.
func TestReactorFootprint(t *testing.T) {
	const clients = 64

	backend := newReactorGateServer(t)
	backend.set(func(args []string) *redis.Resp {
		return redis.NewBulkBytes([]byte("v:" + args[1]))
	}, nil)

	measure := func(name string, dial func() func()) {
		runtime.GC()
		time.Sleep(50 * time.Millisecond)
		baseG := runtime.NumGoroutine()
		baseFD := openFDs(t)
		closers := make([]func(), 0, clients)
		for i := 0; i < clients; i++ {
			closers = append(closers, dial())
		}
		time.Sleep(300 * time.Millisecond)
		g := runtime.NumGoroutine()
		fd := openFDs(t)
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
		t.Logf("%-8s clients=%d goroutines=+%d fds=+%d", name, clients, g-baseG, fd-baseFD)
	}

	legacyConfig := newProxyConfig()
	legacyProxy, legacyAddr := openStartedProxy(t, legacyConfig)
	defer legacyProxy.Close()
	for i := 0; i < MaxSlotNum; i++ {
		if err := legacyProxy.router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   backend.Addr(),
			ForwardMethod: models.ForwardSync,
		}); err != nil {
			t.Fatal(err)
		}
	}
	measure("legacy", func() func() {
		c := dialProxy(t, legacyAddr)
		return func() { c.Close() }
	})

	router := newReactorTestRouter(t, backend.Addr(), nil)
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	measure("reactor", func() func() {
		c := dialReactorTest(t, addr)
		c.send("GET", "warm")
		c.reply()
		return func() { c.c.Close() }
	})
	waitFor(t, "clients released", 5*time.Second, func() bool {
		return clientCount(t, reactorOf(t, engine)) == 0
	})
}
