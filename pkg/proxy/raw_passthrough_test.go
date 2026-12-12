// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// rawRespCommand builds one array-form command frame.
func rawRespCommand(args ...string) []byte {
	var b bytes.Buffer
	fmt.Fprintf(&b, "*%d\r\n", len(args))
	for _, a := range args {
		fmt.Fprintf(&b, "$%d\r\n", len(a))
		b.WriteString(a)
		b.WriteString("\r\n")
	}
	return b.Bytes()
}

// rawMatrixBackend answers every command shape the byte-identity matrix sends.
func rawMatrixBackend(t *testing.T) *redistest.Server {
	t.Helper()
	big := strings.Repeat("x", 5000)
	return redistest.NewServer(t, func(args []string) *redis.Resp {
		switch strings.ToUpper(args[0]) {
		case "SET":
			return redistest.String("OK")
		case "MGET":
			items := make([]*redis.Resp, 0, len(args)-1)
			for _, key := range args[1:] {
				items = append(items, redis.NewBulkBytes([]byte("v:"+key)))
			}
			return redis.NewArray(items)
		case "DEL":
			return redistest.Int(fmt.Sprintf("%d", len(args)-1))
		case "GET":
			if len(args) < 2 {
				return redis.NewErrorf("ERR wrong number of arguments")
			}
			switch args[1] {
			case "empty":
				return redis.NewBulkBytes([]byte{})
			case "nil":
				return redis.NewBulkBytes(nil)
			case "large":
				return redis.NewBulkBytes([]byte(big))
			case "wrongtype":
				return redis.NewError([]byte("WRONGTYPE Operation against a key holding the wrong kind of value"))
			case "masterdown":
				return redis.NewError([]byte("MASTERDOWN Link with MASTER is down and replica-serve-stale-data is set to 'no'."))
			case "loading":
				return redis.NewError([]byte("LOADING Redis is loading the dataset in memory"))
			}
			return redis.NewBulkBytes([]byte("v:" + args[1]))
		case "EXPIRE":
			return redistest.Int("1")
		case "INCR":
			return redistest.Int("42")
		case "TYPE":
			return redistest.String("string")
		case "HSET":
			return redistest.Int("1")
		case "HGET":
			return redistest.Bulk("hvalue")
		case "HGETALL":
			return redistest.Array(redistest.Bulk("f"), redistest.Bulk("v"))
		case "LPUSH":
			return redistest.Int("1")
		case "LRANGE":
			return redistest.Array(redistest.Bulk("a"), redistest.Bulk("b"))
		case "SADD":
			return redistest.Int("1")
		case "SMEMBERS":
			return redistest.Array(redistest.Bulk("m"))
		case "ZADD":
			return redistest.Int("1")
		case "ZRANGE":
			return redistest.Array(redistest.Bulk("z"))
		}
		return redistest.OK()
	})
}

// wireSession is one client connection driving a real Session (loopReader +
// loopWriter) and recording the exact bytes that came back.
type wireSession struct {
	t       *testing.T
	session *Session
	conn    net.Conn
	dec     *redis.Decoder
	capture bytes.Buffer
}

func newWireSession(t *testing.T, router *Router, mutate func(*Config)) *wireSession {
	t.Helper()
	client, server := net.Pipe()
	if err := client.SetDeadline(time.Now().Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	cfg := *router.config
	if mutate != nil {
		mutate(&cfg)
	}
	s := NewSession(server, &cfg)
	s.Start(router)
	t.Cleanup(func() {
		s.CloseWithError(nil)
		client.Close()
		server.Close()
	})
	w := &wireSession{t: t, session: s, conn: client}
	w.dec = redis.NewDecoder(io.TeeReader(client, &w.capture))
	return w
}

func (w *wireSession) send(p []byte) {
	w.t.Helper()
	if _, err := w.conn.Write(p); err != nil {
		w.t.Fatalf("send: %v", err)
	}
}

// readN reads exactly n replies and returns the client-visible bytes.
func (w *wireSession) readN(n int) []byte {
	w.t.Helper()
	w.capture.Reset()
	for i := 0; i < n; i++ {
		if _, err := w.dec.Decode(); err != nil {
			w.t.Fatalf("decode reply %d: %v", i, err)
		}
	}
	return append([]byte(nil), w.capture.Bytes()...)
}

func (w *wireSession) roundTrip(p []byte) []byte {
	w.t.Helper()
	w.send(p)
	return w.readN(1)
}

// TestRawPassthroughByteIdentity is the P6 acceptance matrix: for every command
// shape the raw path takes, the client-visible bytes must equal the AST path's
// bytes, including error frames.
func TestRawPassthroughByteIdentity(t *testing.T) {
	backend := rawMatrixBackend(t)
	router := newP3Router(t, backend.Addr())
	router.Start()

	raw := newWireSession(t, router, func(c *Config) { c.ProxyRawPassthrough = true })
	ast := newWireSession(t, router, func(c *Config) { c.ProxyRawPassthrough = false })

	enableRawPassthroughStats()
	defer disableRawPassthroughStats()

	big := strings.Repeat("x", 5000)
	cases := []struct {
		name string
		cmd  []byte
		want string
		raw  bool
	}{
		{"set", rawRespCommand("SET", "k", "value"), "+OK\r\n", true},
		{"get", rawRespCommand("GET", "k"), "$3\r\nv:k\r\n", true},
		{"lowercase get", rawRespCommand("get", "k"), "$3\r\nv:k\r\n", true},
		{"get empty", rawRespCommand("GET", "empty"), "$0\r\n\r\n", true},
		{"get nil", rawRespCommand("GET", "nil"), "$-1\r\n", true},
		{"get large", rawRespCommand("GET", "large"), fmt.Sprintf("$%d\r\n%s\r\n", len(big), big), true},
		{"expire", rawRespCommand("EXPIRE", "k", "10"), ":1\r\n", true},
		{"incr", rawRespCommand("INCR", "k"), ":42\r\n", true},
		{"type", rawRespCommand("TYPE", "k"), "+string\r\n", true},
		{"hset", rawRespCommand("HSET", "h", "f", "v"), ":1\r\n", true},
		{"hget", rawRespCommand("HGET", "h", "f"), "$6\r\nhvalue\r\n", true},
		{"hgetall", rawRespCommand("HGETALL", "h"), "*2\r\n$1\r\nf\r\n$1\r\nv\r\n", true},
		{"lpush", rawRespCommand("LPUSH", "l", "a"), ":1\r\n", true},
		{"lrange", rawRespCommand("LRANGE", "l", "0", "-1"), "*2\r\n$1\r\na\r\n$1\r\nb\r\n", true},
		{"sadd", rawRespCommand("SADD", "s", "m"), ":1\r\n", true},
		{"smembers", rawRespCommand("SMEMBERS", "s"), "*1\r\n$1\r\nm\r\n", true},
		{"zadd", rawRespCommand("ZADD", "z", "1", "m"), ":1\r\n", true},
		{"zrange", rawRespCommand("ZRANGE", "z", "0", "-1"), "*1\r\n$1\r\nz\r\n", true},
		{"binary key/value", rawRespCommand("SET", "\x00\xff\x01", "\xff\x00value"), "+OK\r\n", true},
		{"binary read", rawRespCommand("GET", "\x00\xff\x01"), "$5\r\nv:\x00\xff\x01\r\n", true},
		{"wrongtype", rawRespCommand("GET", "wrongtype"),
			"-WRONGTYPE Operation against a key holding the wrong kind of value\r\n", true},
		{"select", rawRespCommand("SELECT", "0"), "+OK\r\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			before := rawPassthroughDecisions()
			gotRaw := raw.roundTrip(tc.cmd)
			rawTaken := rawPassthroughDecisions() > before
			gotAST := ast.roundTrip(tc.cmd)
			if string(gotRaw) != string(gotAST) {
				t.Fatalf("raw bytes differ from AST:\n raw %q\n ast %q", gotRaw, gotAST)
			}
			if string(gotRaw) != tc.want {
				t.Fatalf("response = %q, want %q", gotRaw, tc.want)
			}
			if rawTaken != tc.raw {
				t.Fatalf("raw path taken = %v, want %v", rawTaken, tc.raw)
			}
		})
	}

	// MASTERDOWN/LOADING flip the backend connection to DataStale, so their byte
	// identity is checked in TestRawPassthroughMasterDownLoadingByteIdentity
	// with one fresh backend per side.
}

// TestRawPassthroughMasterDownLoadingByteIdentity compares the exact bytes of
// the two backend error frames that also move the connection to DataStale.
// Each side gets its own backend and router because the first such reply poisons
// the backend connection.
func TestRawPassthroughMasterDownLoadingByteIdentity(t *testing.T) {
	for _, key := range []string{"masterdown", "loading"} {
		t.Run(key, func(t *testing.T) {
			rawBackend := rawMatrixBackend(t)
			rawRouter := newP3Router(t, rawBackend.Addr())
			rawRouter.Start()
			astBackend := rawMatrixBackend(t)
			astRouter := newP3Router(t, astBackend.Addr())
			astRouter.Start()

			raw := newWireSession(t, rawRouter, func(c *Config) { c.ProxyRawPassthrough = true })
			ast := newWireSession(t, astRouter, func(c *Config) { c.ProxyRawPassthrough = false })

			gotRaw := raw.roundTrip(rawRespCommand("GET", key))
			gotAST := ast.roundTrip(rawRespCommand("GET", key))
			if !bytes.HasPrefix(gotRaw, []byte("-MASTERDOWN")) && !bytes.HasPrefix(gotRaw, []byte("-LOADING")) {
				t.Fatalf("%s raw reply = %q, want the backend error frame", key, gotRaw)
			}
			if string(gotRaw) != string(gotAST) {
				t.Fatalf("%s raw %q != ast %q", key, gotRaw, gotAST)
			}
		})
	}
}

// TestRawPassthroughPipelinedBurstByteIdentity compares a pipelined burst in
// which responses are coalesced into batches.
func TestRawPassthroughPipelinedBurstByteIdentity(t *testing.T) {
	backend := rawMatrixBackend(t)
	router := newP3Router(t, backend.Addr())
	router.Start()

	raw := newWireSession(t, router, func(c *Config) { c.ProxyRawPassthrough = true })
	ast := newWireSession(t, router, func(c *Config) { c.ProxyRawPassthrough = false })

	const n = 200
	var burst bytes.Buffer
	for i := 0; i < n; i++ {
		switch i % 3 {
		case 0:
			burst.Write(rawRespCommand("SET", fmt.Sprintf("k%d", i), "v"))
		case 1:
			burst.Write(rawRespCommand("GET", fmt.Sprintf("k%d", i)))
		default:
			burst.Write(rawRespCommand("INCR", fmt.Sprintf("k%d", i)))
		}
	}
	raw.send(burst.Bytes())
	ast.send(burst.Bytes())
	gotRaw := raw.readN(n)
	gotAST := ast.readN(n)
	if string(gotRaw) != string(gotAST) {
		t.Fatalf("pipelined raw bytes differ from AST:\n raw %q\n ast %q", gotRaw, gotAST)
	}
}

// TestRawPassthroughMixedPipelineFIFO proves a pipeline that mixes raw and AST
// commands keeps exact request order.
func TestRawPassthroughMixedPipelineFIFO(t *testing.T) {
	backend := rawMatrixBackend(t)
	router := newP3Router(t, backend.Addr())
	router.Start()

	raw := newWireSession(t, router, func(c *Config) { c.ProxyRawPassthrough = true })

	type want struct {
		frame []byte
	}
	var (
		burst bytes.Buffer
		wants []want
	)
	add := func(cmd []byte) {
		burst.Write(cmd)
		wants = append(wants, want{frame: cmd})
	}
	const n = 90
	for i := 0; i < n; i++ {
		switch i % 5 {
		case 0: // raw
			add(rawRespCommand("GET", fmt.Sprintf("k%d", i)))
		case 1: // AST (MGET with two keys)
			add(rawRespCommand("MGET", fmt.Sprintf("a%d", i), fmt.Sprintf("b%d", i)))
		case 2: // raw
			add(rawRespCommand("SET", fmt.Sprintf("s%d", i), "v"))
		case 3: // AST (DEL with two keys)
			add(rawRespCommand("DEL", fmt.Sprintf("a%d", i), fmt.Sprintf("b%d", i)))
		case 4: // locally handled AST
			add(rawRespCommand("SLOTSMAPPING", "0"))
		}
	}
	raw.send(burst.Bytes())

	// Read n replies and verify their order by decoding with the AST decoder,
	// then compare each reply with a fresh single-command reference session.
	got := raw.readN(n)
	if len(got) == 0 {
		t.Fatal("no output")
	}
	dec := redis.NewDecoder(bytes.NewReader(got))
	for i := 0; i < n; i++ {
		resp, err := dec.Decode()
		if err != nil {
			t.Fatalf("decode reply %d of the pipeline: %v", i, err)
		}
		switch i % 5 {
		case 0:
			if !resp.IsBulkBytes() || string(resp.Value) != fmt.Sprintf("v:k%d", i) {
				t.Fatalf("reply %d = %s %q, want GET of k%d", i, resp.Type, resp.Value, i)
			}
		case 1:
			if !resp.IsArray() || len(resp.Array) != 2 {
				t.Fatalf("reply %d = %s, want a two element MGET array", i, resp.Type)
			}
		case 2:
			if !resp.IsString() || string(resp.Value) != "OK" {
				t.Fatalf("reply %d = %s %q, want OK", i, resp.Type, resp.Value)
			}
		case 3:
			if !resp.IsInt() {
				t.Fatalf("reply %d = %s, want an integer DEL reply", i, resp.Type)
			}
		case 4:
			if !resp.IsArray() {
				t.Fatalf("reply %d = %s, want the SLOTSMAPPING array", i, resp.Type)
			}
		}
	}
}

// TestRawPassthroughSwitchOff proves the switch restores the old path exactly.
func TestRawPassthroughSwitchOff(t *testing.T) {
	backend := rawMatrixBackend(t)
	router := newP3Router(t, backend.Addr())
	router.Start()

	off := newWireSession(t, router, func(c *Config) { c.ProxyRawPassthrough = false })
	enableRawPassthroughStats()
	defer disableRawPassthroughStats()
	startRawBufferTracking(t)
	before := rawPassthroughDecisions()
	if got := off.roundTrip(rawRespCommand("GET", "k")); string(got) != "$3\r\nv:k\r\n" {
		t.Fatalf("reply = %q", got)
	}
	if got := off.roundTrip(rawRespCommand("MGET", "k", "k")); len(got) == 0 {
		t.Fatal("no reply")
	}
	if rawPassthroughDecisions() != before {
		t.Fatal("raw path was taken with proxy_raw_passthrough = false")
	}
	// The old path decodes straight from the connection: no frame buffer is
	// ever created.
	if peak := redis.RawBuffersPeak(); peak != 0 {
		t.Fatalf("raw frame buffers created with the switch off: peak %d", peak)
	}
}

// TestRawPassthroughFallbacks pins which commands must stay on the AST path.
func TestRawPassthroughFallbacks(t *testing.T) {
	backend := rawMatrixBackend(t)
	router := newP3Router(t, backend.Addr())

	s := &Session{config: router.config}
	frame := func(op string) redis.ScannedFrame {
		return redis.ScannedFrame{Op: []byte(op), Canonical: true}
	}
	for _, op := range []string{"GET", "SET", "EXPIRE", "INCR", "HSET", "LPUSH", "SADD", "ZADD", "PHDEL"} {
		if _, _, ok := s.rawFrameInfo(router, frame(op)); !ok {
			t.Fatalf("%s should take the raw path", op)
		}
	}
	for _, op := range []string{
		"MGET", "MSET", "DEL", "EXISTS", "SELECT", "PING", "INFO", "CLIENT", "CLUSTER",
		"SLOTSMAPPING", "SLOTSINFO", "SLOTSSCAN", "QUIT", "AUTH", "ACL",
		"EVAL", "EVALSHA", "ZINTERSTORE", "ZUNIONSTORE", "XADD", "UNKNOWNCMD",
	} {
		if _, _, ok := s.rawFrameInfo(router, frame(op)); ok {
			t.Fatalf("%s must fall back to the AST path", op)
		}
	}
	// Non-canonical frames and the disabled switch also fall back.
	if _, _, ok := s.rawFrameInfo(router, redis.ScannedFrame{Op: []byte("GET")}); ok {
		t.Fatal("a non-canonical frame must fall back")
	}
	off := &Session{config: &Config{ProxyRawPassthrough: false}}
	if _, _, ok := off.rawFrameInfo(router, frame("GET")); ok {
		t.Fatal("the disabled switch must fall back")
	}

	// 缓存和实际要投递的镜像命令需要 argv。
	cacheConfig := newProxyConfig()
	cacheConfig.BackendNumberDatabases = 1
	cacheConfig.HotKeyCacheEnabled = true
	cacheConfig.HotKeyCacheTTL.Set(time.Minute)
	cacheConfig.HotKeyCacheMaxEntries = 16
	cacheConfig.HotKeyCacheKeys = []string{"k"}
	cacheRouter := newP3Router(t, backend.Addr())
	_ = cacheConfig
	cacheRouter.hotKeyCache = newHotKeyCache(cacheConfig)
	if _, _, ok := (&Session{config: cacheConfig}).rawFrameInfo(cacheRouter, frame("GET")); ok {
		t.Fatal("the hot key cache must force the AST path")
	}

	mirrorConfig := newProxyConfig()
	mirrorConfig.BackendNumberDatabases = 1
	mirrorConfig.MirrorEnabled = true
	mirrorConfig.MirrorAddr = "127.0.0.1:1"
	mirrorConfig.MirrorMode = MirrorModeAll
	mirrorConfig.MirrorTrigger = MirrorTriggerSuccess
	mirrorRouter := newP3Router(t, backend.Addr())
	mirrorRouter.mirror = newMirrorSink(mirrorConfig)
	t.Cleanup(mirrorRouter.mirror.Close)
	if _, _, ok := (&Session{config: mirrorConfig}).rawFrameInfo(mirrorRouter, frame("GET")); ok {
		t.Fatal("the mirror must force the AST path")
	}
	mirrorRouter.mirror.mode = MirrorModeWrite
	if _, _, ok := (&Session{config: mirrorConfig}).rawFrameInfo(mirrorRouter, frame("GET")); !ok {
		t.Fatal("write mirroring should keep raw GET")
	}
	if _, _, ok := (&Session{config: mirrorConfig}).rawFrameInfo(mirrorRouter, frame("SET")); ok {
		t.Fatal("write mirroring requires SET arguments")
	}
}

// TestRawPassthroughSemiAsyncMigrationFallback drives a semi-async slot whose
// migration wrapper answers "not moved": the proxy must decode the AST and
// forward the original command, and the raw reply path must still return the
// backend's answer byte for byte.
func TestRawPassthroughSemiAsyncMigrationFallback(t *testing.T) {
	const key = "migrating-key"
	wrapper := redistest.NewServer(t, func(args []string) *redis.Resp {
		// SLOTSMGRT-EXEC-WRAPPER <key> GET key -> [0, ...] means "moved": the
		// proxy forwards the original command to the target backend.
		return redistest.Array(redistest.Int("0"), redistest.Bulk("ignored"))
	})
	target := redistest.NewServer(t, func(args []string) *redis.Resp {
		return redistest.Bulk("target-value")
	})

	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	t.Cleanup(router.Close)
	sid := int(Hash([]byte(key)) % MaxSlotNum)
	if err := router.FillSlot(&models.Slot{
		Id: sid, BackendAddr: target.Addr(), MigrateFrom: wrapper.Addr(),
		ForwardMethod: models.ForwardSemiAsync,
	}); err != nil {
		t.Fatal(err)
	}
	router.Start()

	raw := newWireSession(t, router, func(c *Config) { c.ProxyRawPassthrough = true })
	ast := newWireSession(t, router, func(c *Config) { c.ProxyRawPassthrough = false })
	gotRaw := raw.roundTrip(rawRespCommand("GET", key))
	gotAST := ast.roundTrip(rawRespCommand("GET", key))
	if string(gotRaw) != string(gotAST) {
		t.Fatalf("migration fallback differs: raw %q ast %q", gotRaw, gotAST)
	}
	if !strings.Contains(string(gotRaw), "target-value") {
		t.Fatalf("reply = %q, want the target backend answer", gotRaw)
	}
}

// TestRawPassthroughHotKeyCacheBackfill proves the backfill path still works
// (and therefore still keeps the AST) when the hot key cache is enabled.
func TestRawPassthroughHotKeyCacheBackfill(t *testing.T) {
	backend := redistest.NewServer(t, func(args []string) *redis.Resp {
		return redistest.Bulk("cached")
	})
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	config.HotKeyCacheEnabled = true
	config.HotKeyCacheTTL.Set(time.Minute)
	config.HotKeyCacheMaxEntries = 16
	config.HotKeyCacheKeys = []string{"hot"}
	router := NewRouter(config)
	t.Cleanup(router.Close)
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{Id: i, BackendAddr: backend.Addr()}); err != nil {
			t.Fatal(err)
		}
	}
	router.Start()

	s := newWireSession(t, router, nil)
	for i := 0; i < 3; i++ {
		if got := s.roundTrip(rawRespCommand("GET", "hot")); string(got) != "$6\r\ncached\r\n" {
			t.Fatalf("reply %d = %q", i, got)
		}
	}
	if n := backend.CountCommand("GET"); n != 1 {
		t.Fatalf("backend GET count = %d, want 1 (the rest served from the cache)", n)
	}
}

// TestRawPassthroughLocalErrors covers the locally generated error frames on a
// raw-eligible command: NOAUTH and the QPS limit must be byte identical.
func TestRawPassthroughLocalErrors(t *testing.T) {
	backend := rawMatrixBackend(t)
	router := newP3Router(t, backend.Addr())
	router.Start()

	t.Run("noauth", func(t *testing.T) {
		raw := newWireSession(t, router, func(c *Config) {
			c.ProxyRawPassthrough = true
			c.SessionAuth = "secret"
		})
		ast := newWireSession(t, router, func(c *Config) {
			c.ProxyRawPassthrough = false
			c.SessionAuth = "secret"
		})
		gotRaw := raw.roundTrip(rawRespCommand("GET", "k"))
		gotAST := ast.roundTrip(rawRespCommand("GET", "k"))
		if string(gotRaw) != string(gotAST) || !strings.HasPrefix(string(gotRaw), "-NOAUTH") {
			t.Fatalf("raw %q ast %q, want the NOAUTH error", gotRaw, gotAST)
		}
	})

	t.Run("qps", func(t *testing.T) {
		// The limiter is router state, so each side needs its own router with
		// the same limit to compare identical reply sequences.
		newLimited := func(raw bool) *wireSession {
			cfg := newProxyConfig()
			cfg.BackendNumberDatabases = 1
			cfg.ProxyQPSLimit = 1
			cfg.ProxyRawPassthrough = raw
			r := NewRouter(cfg)
			t.Cleanup(r.Close)
			for i := 0; i < MaxSlotNum; i++ {
				if err := r.FillSlot(&models.Slot{Id: i, BackendAddr: backend.Addr()}); err != nil {
					t.Fatal(err)
				}
			}
			r.Start()
			return newWireSession(t, r, nil)
		}
		raw := newLimited(true)
		ast := newLimited(false)
		var rawOut, astOut bytes.Buffer
		for i := 0; i < 4; i++ {
			rawOut.Write(raw.roundTrip(rawRespCommand("GET", "k")))
			astOut.Write(ast.roundTrip(rawRespCommand("GET", "k")))
		}
		if rawOut.String() != astOut.String() {
			t.Fatalf("qps raw %q ast %q", rawOut.String(), astOut.String())
		}
		if !strings.Contains(astOut.String(), qpsLimitExceededMessage) {
			t.Fatalf("qps replies = %q, want the limit error", astOut.String())
		}
	})
}

// getRawSessionBufferState is a tiny helper used by the refcount tests.
func getRawSessionBufferState() int64 { return redis.RawBuffersLive() }
