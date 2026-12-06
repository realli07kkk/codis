// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// hotKeyLegacyFrame is the reply a cache hit produced before the entry stored
// pre-encoded bytes: the exact encoding of the *redis.Resp the cache used to
// hand out. It is the oracle for every byte-identity assertion below.
func hotKeyLegacyFrame(t testing.TB, value []byte) []byte {
	t.Helper()
	// Same single copy the pre-change store made: append(nil, empty...) is
	// nil, which encodes as $-1\r\n.
	immutable := append([]byte(nil), value...)
	b, err := redis.EncodeToBytes(redis.NewBulkBytes(immutable))
	if err != nil {
		t.Fatalf("encode legacy frame: %v", err)
	}
	return b
}

// TestHotKeyCacheRawFrameMatchesLegacyEncoding locks the stored frame to the
// pre-change cached-hit bytes for every cached value shape.
func TestHotKeyCacheRawFrameMatchesLegacyEncoding(t *testing.T) {
	c := newShardCacheForTest(t, 8, time.Hour)
	now := int64(1)

	cases := []struct {
		name  string
		value []byte
	}{
		{"empty", []byte{}},
		{"binary", []byte{0x00, 0xff, '\r', '\n', 0x01}},
		{"text", []byte("value")},
		{"large", bytes.Repeat([]byte("x"), 32*1024)},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			k := hotKeyCacheKey{database: 0, key: "hot-" + tt.name}
			c.store(k, 0, tt.value, now)
			e, ok := c.getEntry(k, now, 0)
			if !ok {
				t.Fatal("expected a cache hit")
			}
			want := hotKeyLegacyFrame(t, tt.value)
			if got := e.raw.Bytes(); !bytes.Equal(got, want) {
				t.Fatalf("raw frame = %q, want legacy cached-hit bytes %q", got, want)
			}
			if !e.raw.Canonical || e.raw.Type != redis.TypeBulkBytes {
				t.Fatalf("raw frame flags = canonical %v type %v", e.raw.Canonical, e.raw.Type)
			}
			// The AST view must encode to the same bytes; MGET and the
			// non-raw fallback keep serving it.
			if got, want := mustEncodeResp(t, e.resp), want; !bytes.Equal(got, want) {
				t.Fatalf("resp encoding = %q, want %q", got, want)
			}
			if len(e.resp.Value) != len(tt.value) {
				t.Fatalf("resp value len = %d, want %d", len(e.resp.Value), len(tt.value))
			}
		})
	}

	// A nil value is never cached, exactly like before: $nil replies are not
	// cacheable and always reach the backend.
	nilKey := hotKeyCacheKey{database: 0, key: "hot-nil"}
	c.store(nilKey, 0, nil, now)
	if _, ok := c.getEntry(nilKey, now, 0); ok {
		t.Fatal("nil value must not be cached")
	}
}

// TestHotKeyCacheRawFrameIsImmutable mutates the caller buffer and the cached
// AST value after insertion; the served pre-encoded frame must not change.
func TestHotKeyCacheRawFrameIsImmutable(t *testing.T) {
	c := newShardCacheForTest(t, 8, time.Hour)
	k := hotKeyCacheKey{database: 0, key: "hot"}
	const now = int64(1)

	buf := []byte("v1-value")
	c.store(k, 0, buf, now)
	// A refresh releases the entry's own frame reference, so this test has to
	// own one of its own to prove the served bytes survive it.
	e, ok := c.acquireEntry(k, now, 0)
	if !ok {
		t.Fatal("expected a hit")
	}
	defer e.release()
	served := append([]byte(nil), e.raw.Bytes()...)

	buf[0] = 'X'          // caller reuses its buffer
	e.resp.Value[0] = 'Y' // AST consumers cannot corrupt the served frame
	if got := e.raw.Bytes(); !bytes.Equal(got, served) {
		t.Fatalf("served frame changed after external mutation: %q != %q", got, served)
	}

	// A refresh publishes a new immutable entry; the old frame stays valid for
	// the holders that already retained it.
	c.store(k, 0, []byte("v2-value"), now)
	e2, ok := c.getEntry(k, now, 0)
	if !ok || e2 == e {
		t.Fatal("refresh did not publish a new entry")
	}
	if got := e.raw.Bytes(); !bytes.Equal(got, served) {
		t.Fatalf("refresh mutated an already served frame: %q != %q", got, served)
	}
	if got, want := e2.raw.Bytes(), hotKeyLegacyFrame(t, []byte("v2-value")); !bytes.Equal(got, want) {
		t.Fatalf("refreshed frame = %q, want %q", got, want)
	}
}

// hotKeyDiscardConn is a net.Conn that accepts and counts every write, so the
// hit-write benchmark measures the proxy, not the kernel.
type hotKeyDiscardConn struct{ n atomic.Int64 }

type hotKeyTestAddr struct{}

func (hotKeyTestAddr) Network() string { return "test" }
func (hotKeyTestAddr) String() string  { return "test" }

func (c *hotKeyDiscardConn) Read(b []byte) (int, error)  { return 0, io.EOF }
func (c *hotKeyDiscardConn) Write(b []byte) (int, error) { c.n.Add(int64(len(b))); return len(b), nil }
func (c *hotKeyDiscardConn) Close() error                { return nil }
func (c *hotKeyDiscardConn) LocalAddr() net.Addr         { return hotKeyTestAddr{} }
func (c *hotKeyDiscardConn) RemoteAddr() net.Addr        { return hotKeyTestAddr{} }
func (c *hotKeyDiscardConn) SetDeadline(time.Time) error { return nil }
func (c *hotKeyDiscardConn) SetReadDeadline(time.Time) error {
	return nil
}
func (c *hotKeyDiscardConn) SetWriteDeadline(time.Time) error { return nil }

// hotKeyReplyHarness drives only the writer half of a Session over a socket.
type hotKeyReplyHarness struct {
	session *Session
	encoder *redis.FlushEncoder
	tasks   *RequestChan
}

func newHotKeyReplyHarness(tb testing.TB, config *Config, sock net.Conn) *hotKeyReplyHarness {
	tb.Helper()
	conn := redis.NewConn(sock, 4096, 4096)
	session := &Session{config: config, Conn: conn}
	p := conn.FlushEncoder()
	p.MaxInterval = time.Millisecond
	return &hotKeyReplyHarness{session: session, encoder: p, tasks: new(RequestChan)}
}

func (h *hotKeyReplyHarness) newGetRequest(key string) *Request {
	return &Request{
		Multi: []*redis.Resp{
			redis.NewBulkBytes([]byte("GET")),
			redis.NewBulkBytes([]byte(key)),
		},
		Batch:    &sync.WaitGroup{},
		OpStr:    "GET",
		Database: 0,
	}
}

// prime configures r exactly like the cache-hit branch of handleRequestGet.
func (h *hotKeyReplyHarness) prime(r *Request, e *hotKeyCacheEntry, raw bool) {
	r.Resp = e.resp
	if raw {
		e.raw.Retain()
		r.RawResp.Store(e.raw)
		r.rawReplyPending.Store(true)
	} else {
		r.RawResp.Store(nil)
		r.rawReplyPending.Store(false)
	}
}

func (h *hotKeyReplyHarness) write(r *Request) error {
	return h.session.writeResponse(r, nil, h.encoder, h.tasks, true, false)
}

// countingReplyConn records the bytes the writer actually produced.
type countingReplyConn struct {
	mu  sync.Mutex
	buf bytes.Buffer
	n   int
}

func (c *countingReplyConn) Read(b []byte) (int, error) { return 0, io.EOF }
func (c *countingReplyConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	return c.buf.Write(b)
}
func (c *countingReplyConn) Close() error                     { return nil }
func (c *countingReplyConn) LocalAddr() net.Addr              { return hotKeyTestAddr{} }
func (c *countingReplyConn) RemoteAddr() net.Addr             { return hotKeyTestAddr{} }
func (c *countingReplyConn) SetDeadline(time.Time) error      { return nil }
func (c *countingReplyConn) SetReadDeadline(time.Time) error  { return nil }
func (c *countingReplyConn) SetWriteDeadline(time.Time) error { return nil }

func (c *countingReplyConn) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.buf.Bytes()...)
}

// TestHotKeyCacheHitWritesPreEncodedBytes proves a cache hit takes the raw
// reply path: the bytes on the wire equal the legacy cached-hit encoding and
// the raw frame buffer is consumed (released) by the writer.
func TestHotKeyCacheHitWritesPreEncodedBytes(t *testing.T) {
	config := newHotKeyCacheTestConfig("hot")
	cache := newHotKeyCache(config)
	sock := &countingReplyConn{}
	h := newHotKeyReplyHarness(t, config, sock)

	values := [][]byte{
		[]byte("value"),
		{},
		{0x00, 0xff, '\r', '\n'},
		bytes.Repeat([]byte("z"), 16*1024),
	}
	for i, value := range values {
		k := hotKeyCacheKey{database: 0, key: fmt.Sprintf("hot-%d", i)}
		cache.store(k, i, value, time.Now().UnixNano())
		e, ok := cache.getEntry(k, time.Now().UnixNano(), 0)
		if !ok {
			t.Fatalf("case %d: expected a hit", i)
		}

		sock.mu.Lock()
		sock.buf.Reset()
		sock.n = 0
		sock.mu.Unlock()

		r := h.newGetRequest(k.key)
		h.prime(r, e, true)
		if !r.rawReplyPending.Load() {
			t.Fatalf("case %d: hit did not arm the raw reply path", i)
		}
		if err := h.write(r); err != nil {
			t.Fatalf("case %d: write: %v", i, err)
		}
		if rb := r.RawResp.Load(); rb != nil {
			t.Fatalf("case %d: the writer did not consume the raw frame", i)
		}
		want := hotKeyLegacyFrame(t, value)
		if got := sock.bytes(); !bytes.Equal(got, want) {
			t.Fatalf("case %d: wire bytes = %q, want legacy cached-hit bytes %q", i, got, want)
		}
	}
}

// TestHotKeyCacheHitWritesPreEncodedBytesZeroAlloc is the zero-copy contract:
// serving a hit neither allocates nor re-encodes.
func TestHotKeyCacheHitWritesPreEncodedBytesZeroAlloc(t *testing.T) {
	config := newHotKeyCacheTestConfig("hot")
	cache := newHotKeyCache(config)
	sock := &hotKeyDiscardConn{}
	h := newHotKeyReplyHarness(t, config, sock)

	const valueSize = 64
	value := bytes.Repeat([]byte("v"), valueSize)
	k := hotKeyCacheKey{database: 0, key: "hot"}
	cache.store(k, 0, value, time.Now().UnixNano())
	e, ok := cache.getEntry(k, time.Now().UnixNano(), 0)
	if !ok {
		t.Fatal("expected a hit")
	}
	r := h.newGetRequest("hot")
	if err := h.write(&Request{Multi: r.Multi, Batch: r.Batch, OpStr: r.OpStr}); err != nil {
		t.Fatal(err)
	}

	allocs := testing.AllocsPerRun(1000, func() {
		e.raw.Retain()
		r.RawResp.Store(e.raw)
		r.rawReplyPending.Store(true)
		r.Resp = e.resp
		if err := h.write(r); err != nil {
			t.Fatalf("write: %v", err)
		}
	})
	if allocs != 0 {
		t.Fatalf("hot key cache hit write allocates %.2f times per hit, want 0", allocs)
	}
	if sock.n.Load() == 0 {
		t.Fatal("nothing reached the socket")
	}
}

// hotKeyWireServer serves the values of the hot keys so a real Session can
// prime the cache over the wire.
func hotKeyWireServer(t *testing.T) *redistest.Server {
	t.Helper()
	return redistest.NewServer(t, func(args []string) *redistest.Resp {
		switch strings.ToUpper(args[0]) {
		case "GET":
			switch args[1] {
			case "hot":
				return redistest.Bulk("value-hot")
			case "hot2":
				return redistest.Bulk("value-hot2")
			case "empty":
				return redis.NewBulkBytes([]byte{})
			case "binary":
				return redis.NewBulkBytes([]byte{0x00, 0xff, '\r', '\n'})
			case "large":
				return redistest.Bulk(strings.Repeat("L", 8192))
			case "nil":
				return redis.NewBulkBytes(nil)
			}
			return redistest.Bulk("value-" + args[1])
		case "MGET":
			items := make([]*redis.Resp, 0, len(args)-1)
			for _, key := range args[1:] {
				items = append(items, redis.NewBulkBytes([]byte("value-"+key)))
			}
			return redis.NewArray(items)
		default:
			t.Fatalf("unexpected command: %v", args)
			return nil
		}
	})
}

// TestHotKeyCacheHitWireBytesMatchLegacy is the end-to-end byte-identity test:
// a cached GET/MGET served by a real loopReader/loopWriter produces exactly the
// bytes the pre-change cached-hit path produced, for every value shape.
func TestHotKeyCacheHitWireBytesMatchLegacy(t *testing.T) {
	backend := hotKeyWireServer(t)
	keys := []string{"hot", "hot2", "empty", "binary", "large", "nil"}
	config := newHotKeyCacheTestConfig(keys...)
	router := newHotKeyCacheTestRouter(t, config, backend.Addr(), keys...)
	router.Start()
	defer router.Close()

	w := newWireSession(t, router, nil)

	// Prime every key through the backend, then verify the cached hit.
	cases := []struct {
		key   string
		value []byte
	}{
		{"hot", []byte("value-hot")},
		{"empty", []byte{}},
		{"binary", []byte{0x00, 0xff, '\r', '\n'}},
		{"large", []byte(strings.Repeat("L", 8192))},
	}
	for _, tc := range cases {
		_ = w.roundTrip(rawRespCommand("GET", tc.key))
		hit := w.roundTrip(rawRespCommand("GET", tc.key))
		want := hotKeyLegacyFrame(t, tc.value)
		if !bytes.Equal(hit, want) {
			t.Fatalf("GET %s cached hit bytes = %q, want %q", tc.key, hit, want)
		}
	}
	if stats := router.hotKeyCache.Stats(); stats.Hits != int64(len(cases)) || stats.Entries != len(cases) {
		t.Fatalf("cache stats after GET hits = %+v", stats)
	}

	// A cacheable MGET whose keys all hit is served locally; its bytes must
	// equal the legacy array encoding of the same values.
	_ = w.roundTrip(rawRespCommand("GET", "hot2"))
	hit := w.roundTrip(rawRespCommand("MGET", "hot", "hot2"))
	want := mustEncodeResp(t, redis.NewArray([]*redis.Resp{
		redis.NewBulkBytes([]byte("value-hot")),
		redis.NewBulkBytes([]byte("value-hot2")),
	}))
	if !bytes.Equal(hit, want) {
		t.Fatalf("MGET all-hit bytes = %q, want %q", hit, want)
	}

	// A nil value is never cached: the second GET still reaches the backend,
	// and both replies are the backend's own $-1 frame.
	_ = w.roundTrip(rawRespCommand("GET", "nil"))
	if second := w.roundTrip(rawRespCommand("GET", "nil")); !bytes.Equal(second, []byte("$-1\r\n")) {
		t.Fatalf("GET nil reply = %q, want $-1", second)
	}
}

// BenchmarkHotKeyCacheHitServeRaw measures the after state: the writer copies
// the entry's pre-encoded frame into the client buffer.
func BenchmarkHotKeyCacheHitServeRaw(b *testing.B) {
	benchmarkHotKeyHitServe(b, true)
}

// BenchmarkHotKeyCacheHitServeAST measures the before state: the same hit is
// served by walking the cached *redis.Resp through the encoder.
func BenchmarkHotKeyCacheHitServeAST(b *testing.B) {
	benchmarkHotKeyHitServe(b, false)
}

func benchmarkHotKeyHitServe(b *testing.B, raw bool) {
	config := newHotKeyCacheTestConfig("hot")
	cache := newHotKeyCache(config)
	sock := &hotKeyDiscardConn{}
	h := newHotKeyReplyHarness(b, config, sock)

	value := bytes.Repeat([]byte("v"), 64)
	k := hotKeyCacheKey{database: 0, key: "hot"}
	cache.store(k, 0, value, time.Now().UnixNano())
	e, ok := cache.getEntry(k, time.Now().UnixNano(), 0)
	if !ok {
		b.Fatal("expected a hit")
	}
	r := h.newGetRequest("hot")
	// Warm the per-session stats table and flush bookkeeping.
	h.prime(r, e, raw)
	if err := h.write(r); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.prime(r, e, raw)
		if err := h.write(r); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkHotKeyHitEncodeAST isolates the pre-change write step: the cached
// *redis.Resp is encoded into the client buffer.
func BenchmarkHotKeyHitEncodeAST(b *testing.B) {
	config := newHotKeyCacheTestConfig("hot")
	cache := newHotKeyCache(config)
	h := newHotKeyReplyHarness(b, config, &hotKeyDiscardConn{})
	cache.store(hotKeyCacheKey{key: "hot"}, 0, bytes.Repeat([]byte("v"), 64), time.Now().UnixNano())
	e, _ := cache.getEntry(hotKeyCacheKey{key: "hot"}, time.Now().UnixNano(), 0)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := h.encoder.Encode(e.resp); err != nil {
			b.Fatal(err)
		}
		if err := h.encoder.Flush(false); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkHotKeyHitEncodeRaw isolates the post-change write step: the entry's
// pre-encoded frame is appended verbatim.
func BenchmarkHotKeyHitEncodeRaw(b *testing.B) {
	config := newHotKeyCacheTestConfig("hot")
	cache := newHotKeyCache(config)
	h := newHotKeyReplyHarness(b, config, &hotKeyDiscardConn{})
	cache.store(hotKeyCacheKey{key: "hot"}, 0, bytes.Repeat([]byte("v"), 64), time.Now().UnixNano())
	e, _ := cache.getEntry(hotKeyCacheKey{key: "hot"}, time.Now().UnixNano(), 0)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := h.encoder.WriteRaw(e.raw.Bytes()); err != nil {
			b.Fatal(err)
		}
		if err := h.encoder.Flush(false); err != nil {
			b.Fatal(err)
		}
	}
}
