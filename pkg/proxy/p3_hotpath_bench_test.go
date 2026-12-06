// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"sync"
	"testing"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// ---------------------------------------------------------------------------
// Frozen "before" implementation: the pre-P3 RequestChan (mutex + sync.Cond).
// Kept here so the benchmark can compare the new SPSC ring against the exact
// code it replaced without resetting the working tree.
// ---------------------------------------------------------------------------

type legacyRequestChan struct {
	lock sync.Mutex
	cond *sync.Cond

	data []*Request
	buff []*Request

	waits  int
	closed bool
}

func newLegacyRequestChan(n int) *legacyRequestChan {
	if n <= 0 {
		n = 128
	}
	c := &legacyRequestChan{buff: make([]*Request, n)}
	c.cond = sync.NewCond(&c.lock)
	return c
}

func (c *legacyRequestChan) Close() {
	c.lock.Lock()
	if !c.closed {
		c.closed = true
		c.cond.Broadcast()
	}
	c.lock.Unlock()
}

func (c *legacyRequestChan) PushBack(r *Request) int {
	c.lock.Lock()
	if c.closed {
		n := len(c.data)
		c.lock.Unlock()
		return n
	}
	if c.waits != 0 {
		c.cond.Signal()
	}
	c.data = append(c.data, r)
	n := len(c.data)
	c.lock.Unlock()
	return n
}

func (c *legacyRequestChan) PopFront() (*Request, bool) {
	c.lock.Lock()
	for len(c.data) == 0 {
		if c.closed {
			c.lock.Unlock()
			return nil, false
		}
		c.data = c.buff[:0]
		c.waits++
		c.cond.Wait()
		c.waits--
	}
	r := c.data[0]
	c.data, c.data[0] = c.data[1:], nil
	c.lock.Unlock()
	return r, true
}

func (c *legacyRequestChan) PopFrontAllVoid(fn func(*Request)) {
	for {
		r, ok := c.PopFront()
		if !ok {
			return
		}
		fn(r)
	}
}

func benchmarkLegacyRequestChan(b *testing.B) {
	ch := newLegacyRequestChan(128)
	req := &Request{}
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		defer ch.Close()
		for i := 0; i < b.N; i++ {
			ch.PushBack(req)
		}
	}()
	ch.PopFrontAllVoid(func(*Request) {})
}

func BenchmarkRequestChanLegacy(b *testing.B) { benchmarkLegacyRequestChan(b) }

func benchmarkSPSCRequestChan(b *testing.B) {
	ch := NewRequestChanBuffer(128)
	req := &Request{}
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		defer ch.Close()
		for i := 0; i < b.N; i++ {
			ch.PushBack(req)
		}
	}()
	for {
		if _, ok := ch.PopFront(); !ok {
			return
		}
	}
}

func BenchmarkRequestChanSPSC(b *testing.B) { benchmarkSPSCRequestChan(b) }

func BenchmarkRequestChanSPSCBatch(b *testing.B) {
	ch := NewRequestChanBuffer(128)
	req := &Request{}
	b.ReportAllocs()
	b.ResetTimer()
	go func() {
		defer ch.Close()
		for i := 0; i < b.N; i++ {
			ch.PushBack(req)
		}
	}()
	dst := make([]*Request, sessionWriteBatchSize)
	for {
		if n := ch.PopBatch(dst); n == 0 {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Backend write path: per-request flush (the old loopWriter behavior) vs the
// batched single-flush pass. writes/op is exactly the number of flush syscalls
// the backend connection performs per request.
// ---------------------------------------------------------------------------

type countingWriter struct {
	writes int
}

func (w *countingWriter) Write(p []byte) (int, error) {
	w.writes++
	return len(p), nil
}

func benchmarkBackendWrite(b *testing.B, batchSize int) {
	multi := redisMultiBulk("GET", "benchmark-key")
	w := &countingWriter{}
	enc := redis.NewEncoder(w)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := enc.EncodeMultiBulk(multi, false); err != nil {
			b.Fatal(err)
		}
		if batchSize <= 1 || (i+1)%batchSize == 0 {
			if err := enc.Flush(); err != nil {
				b.Fatal(err)
			}
		}
	}
	b.StopTimer()
	if err := enc.Flush(); err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(w.writes)/float64(b.N), "writes/op")
}

func BenchmarkBackendWritePerRequest(b *testing.B) { benchmarkBackendWrite(b, 1) }
func BenchmarkBackendWriteBatched(b *testing.B) {
	benchmarkBackendWrite(b, backendWriteBatchSize)
}
