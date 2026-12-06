// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// singleKeyFrame is the exact wire form of `GET user:123`.
var singleKeyFrame = []byte("*2\r\n$3\r\nGET\r\n$8\r\nuser:123\r\n")

// repeatReader replays one request frame forever, so a Decoder/FramScanner can
// be benchmarked without IO overhead.
type repeatReader struct {
	data []byte
	off  int
}

func (r *repeatReader) Read(p []byte) (int, error) {
	n := 0
	for n < len(p) {
		c := copy(p[n:], r.data[r.off:])
		n += c
		r.off = (r.off + c) % len(r.data)
	}
	return n, nil
}

// BenchmarkRawPassthroughSingleKey measures the P6 hot loop unit: cut one frame
// out of the stream, borrow a pooled Request, hand the frame over and release
// both. The target from the design (§9 V2) is allocs/op <= 1.
func BenchmarkRawPassthroughSingleKey(b *testing.B) {
	scanner := redis.NewFrameScanner(redis.NewDecoder(&repeatReader{data: singleKeyFrame}))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f, err := scanner.Scan()
		if err != nil {
			b.Fatal(err)
		}
		r := newRequest()
		r.rawRequest = true
		r.RawKey = f.HashKey
		r.RawReq.Store(f.Raw)
		// The backend writer releases the frame after the bytes hit the socket.
		r.releaseRawReq()
		releaseRequest(r)
	}
}

// BenchmarkASTPathSingleKey is the pre-P6 cost of the same command: decode the
// full []*redis.Resp AST and re-encode it.
func BenchmarkASTPathSingleKey(b *testing.B) {
	dec := redis.NewDecoder(&repeatReader{data: singleKeyFrame})
	enc := redis.NewEncoder(io.Discard)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		multi, err := dec.DecodeMultiBulk()
		if err != nil {
			b.Fatal(err)
		}
		if err := enc.EncodeMultiBulk(multi, false); err != nil {
			b.Fatal(err)
		}
		if err := enc.Flush(); err != nil {
			b.Fatal(err)
		}
	}
}

// TestRawPassthroughAllocsPerRun asserts §9 V2: the single-key raw unit costs
// at most one allocation per request.
func TestRawPassthroughAllocsPerRun(t *testing.T) {
	scanner := redis.NewFrameScanner(redis.NewDecoder(&repeatReader{data: singleKeyFrame}))
	run := func() {
		f, err := scanner.Scan()
		if err != nil {
			t.Fatal(err)
		}
		r := newRequest()
		r.rawRequest = true
		r.RawKey = f.HashKey
		r.RawReq.Store(f.Raw)
		r.releaseRawReq()
		releaseRequest(r)
	}
	n := testing.AllocsPerRun(1000, run)
	t.Logf("raw single-key passthrough: %.2f allocs/op", n)
	if n > 1 {
		t.Fatalf("allocs/op = %.2f, want <= 1", n)
	}
}

// benchBulkBackend starts a one-command backend (`GET` -> bulk "v:user:123")
// and returns its address.
func benchBulkBackend(b *testing.B) string {
	b.Helper()
	s := redistest.NewServer(b, func(args []string) *redis.Resp {
		return redis.NewBulkBytes([]byte("v:user:123"))
	})
	return s.Addr()
}

// benchProxy is a minimal end-to-end harness: one client connection wired to a
// real Session over net.Pipe, with pre-encoded requests and allocation-free
// reply reads.
type benchProxy struct {
	client net.Conn
	reply  []byte
}

func newBenchProxy(b *testing.B, backendAddr string, raw bool) *benchProxy {
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	config.ProxyRawPassthrough = raw
	router := NewRouter(config)
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{Id: i, BackendAddr: backendAddr}); err != nil {
			b.Fatal(err)
		}
	}
	router.Start()
	b.Cleanup(router.Close)

	client, server := net.Pipe()
	s := NewSession(server, config)
	s.Start(router)
	b.Cleanup(func() {
		client.Close()
		s.CloseWithError(nil)
	})
	if err := client.SetDeadline(time.Now().Add(10 * time.Minute)); err != nil {
		b.Fatal(err)
	}
	return &benchProxy{client: client}
}

func (p *benchProxy) roundTrip(b *testing.B) {
	if _, err := p.client.Write(singleKeyFrame); err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := p.client.Read(buf)
	if err != nil {
		b.Fatal(err)
	}
	p.reply = buf[:n]
}

// benchBatch is the pipelined unit: 16 requests written back to back and 16
// identical replies read back, which amortizes the net.Pipe handoff and exposes
// the per-request CPU cost.
const benchBatch = 16

var benchBatchReply = len("$11\r\nv:user:123\r\n") * benchBatch

func (p *benchProxy) roundTripBatch(b *testing.B) {
	reqs := make([]byte, 0, len(singleKeyFrame)*benchBatch)
	for i := 0; i < benchBatch; i++ {
		reqs = append(reqs, singleKeyFrame...)
	}
	if _, err := p.client.Write(reqs); err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, benchBatchReply)
	got := 0
	for got < benchBatchReply {
		n, err := p.client.Read(buf[got:])
		if err != nil {
			b.Fatal(err)
		}
		got += n
	}
	p.reply = buf
}

// BenchmarkProxyEndToEndPipelinedRaw measures 16 single-key raw requests per
// iteration (ns/op is per batch; divide by benchBatch for the per-request cost).
func BenchmarkProxyEndToEndPipelinedRaw(b *testing.B) {
	backend := benchBulkBackend(b)
	p := newBenchProxy(b, backend, true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.roundTripBatch(b)
	}
}

func BenchmarkProxyEndToEndPipelinedAST(b *testing.B) {
	backend := benchBulkBackend(b)
	p := newBenchProxy(b, backend, false)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.roundTripBatch(b)
	}
}

// BenchmarkProxyEndToEndRaw measures a full client->proxy->backend->client
// round trip on the raw passthrough path.
func BenchmarkProxyEndToEndRaw(b *testing.B) {
	backend := benchBulkBackend(b)
	p := newBenchProxy(b, backend, true)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.roundTrip(b)
	}
}

// BenchmarkProxyEndToEndAST is the same round trip with the switch off, i.e.
// the pre-P6 path.
func BenchmarkProxyEndToEndAST(b *testing.B) {
	backend := benchBulkBackend(b)
	p := newBenchProxy(b, backend, false)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		p.roundTrip(b)
	}
}
