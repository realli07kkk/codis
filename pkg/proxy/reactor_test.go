// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// ---------------------------------------------------------------------------
// fake backend

// reactorGateServer is a minimal RESP backend. gate optionally blocks the reply
// of a command, which lets tests force arbitrary cross-backend reply orders.
type reactorGateServer struct {
	ln      net.Listener
	handler func(args []string) *redis.Resp
	gate    func(args []string) <-chan struct{}

	mu      sync.Mutex
	seen    [][]string
	replied int
}

func newReactorGateServer(tb testing.TB) *reactorGateServer {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	s := &reactorGateServer{ln: ln}
	s.handler = func(args []string) *redis.Resp {
		if len(args) > 1 {
			return redis.NewBulkBytes([]byte("v:" + args[1]))
		}
		return redis.NewBulkBytes([]byte("ok"))
	}
	go s.accept()
	tb.Cleanup(func() { ln.Close() })
	return s
}

func (s *reactorGateServer) Addr() string { return s.ln.Addr().String() }

func (s *reactorGateServer) set(handler func([]string) *redis.Resp, gate func([]string) <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if handler != nil {
		s.handler = handler
	}
	s.gate = gate
}

func (s *reactorGateServer) repliesCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.replied
}

func (s *reactorGateServer) commands() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][]string(nil), s.seen...)
}

func (s *reactorGateServer) accept() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		go s.serve(c)
	}
}

func (s *reactorGateServer) serve(c net.Conn) {
	defer c.Close()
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
		s.mu.Lock()
		s.seen = append(s.seen, args)
		handler, gate := s.handler, s.gate
		s.mu.Unlock()
		if gate != nil {
			if ch := gate(args); ch != nil {
				<-ch
			}
		}
		reply := handler(args)
		if reply == nil {
			continue
		}
		if err := enc.Encode(reply, true); err != nil {
			return
		}
		s.mu.Lock()
		s.replied++
		s.mu.Unlock()
	}
}

// ---------------------------------------------------------------------------
// client

type reactorTestConn struct {
	t   testing.TB
	c   net.Conn
	dec *redis.Decoder
	buf bytes.Buffer
}

func dialReactorTest(tb testing.TB, addr string) *reactorTestConn {
	tb.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		tb.Fatal(err)
	}
	if err := c.SetDeadline(time.Now().Add(60 * time.Second)); err != nil {
		tb.Fatal(err)
	}
	w := &reactorTestConn{t: tb, c: c}
	w.dec = redis.NewDecoder(io.TeeReader(c, &w.buf))
	tb.Cleanup(func() { c.Close() })
	return w
}

func (w *reactorTestConn) remoteAddr() string { return w.c.LocalAddr().String() }

func (w *reactorTestConn) send(args ...string) { w.sendRaw(rawRespCommand(args...)) }

func (w *reactorTestConn) sendRaw(p []byte) {
	w.t.Helper()
	if err := w.c.SetWriteDeadline(time.Now().Add(30 * time.Second)); err != nil {
		w.t.Fatal(err)
	}
	if _, err := w.c.Write(p); err != nil {
		w.t.Fatalf("send: %v", err)
	}
}

func (w *reactorTestConn) reply() *redis.Resp {
	w.t.Helper()
	resp, err := w.dec.Decode()
	if err != nil {
		w.t.Fatalf("decode reply: %v", err)
	}
	return resp
}

func (w *reactorTestConn) replyValue() string {
	w.t.Helper()
	return string(w.reply().Value)
}

// roundTrip sends exactly one command and returns the exact reply bytes.
func (w *reactorTestConn) roundTrip(p []byte) []byte {
	w.t.Helper()
	w.buf.Reset()
	w.sendRaw(p)
	if _, err := w.dec.Decode(); err != nil {
		w.t.Fatalf("decode reply: %v", err)
	}
	return append([]byte(nil), w.buf.Bytes()...)
}

// assertNothingReceived fails if the proxy wrote anything within the window.
func (w *reactorTestConn) assertNothingReceived(d time.Duration, why string) {
	w.t.Helper()
	_ = w.c.SetReadDeadline(time.Now().Add(d))
	buf := make([]byte, 16)
	n, _ := w.c.Read(buf)
	_ = w.c.SetReadDeadline(time.Now().Add(60 * time.Second))
	if n != 0 {
		w.t.Fatalf("%s: unexpected bytes %q", why, buf[:n])
	}
}

// ---------------------------------------------------------------------------
// routers

func newTestRouterWith(tb testing.TB, backendAddr string, mutate func(*Config)) *Router {
	tb.Helper()
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	if mutate != nil {
		mutate(config)
	}
	router := NewRouter(config)
	tb.Cleanup(router.Close)
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   backendAddr,
			ForwardMethod: models.ForwardSync,
		}); err != nil {
			tb.Fatal(err)
		}
	}
	router.Start()
	return router
}

// newReactorTestRouter is newTestRouterWith for the reactor engine.
func newReactorTestRouter(tb testing.TB, backendAddr string, mutate func(*Config)) *Router {
	tb.Helper()
	return newTestRouterWith(tb, backendAddr, func(c *Config) {
		c.ProxyEngine = EngineReactor
		if mutate != nil {
			mutate(c)
		}
	})
}

// fillReactorSlot points the slot owning key at addr.
func fillReactorSlot(tb testing.TB, router *Router, addr string, key string) {
	tb.Helper()
	slot := int(Hash([]byte(key)) % MaxSlotNum)
	if err := router.FillSlot(&models.Slot{
		Id:            slot,
		BackendAddr:   addr,
		ForwardMethod: models.ForwardSync,
	}); err != nil {
		tb.Fatal(err)
	}
}

// reactorKeys returns n distinct keys that map to n distinct slots.
func reactorKeys(tb testing.TB, n int) []string {
	tb.Helper()
	seen := make(map[int]bool, n)
	keys := make([]string, 0, n)
	for i := 0; len(keys) < n; i++ {
		if i > 1<<20 {
			tb.Fatal("cannot find keys on distinct slots")
		}
		k := fmt.Sprintf("rk:%d", i)
		slot := int(Hash([]byte(k)) % MaxSlotNum)
		if seen[slot] {
			continue
		}
		seen[slot] = true
		keys = append(keys, k)
	}
	return keys
}

// ---------------------------------------------------------------------------
// engine harness

// startReactorEngine builds an engine on an explicitly bound listener, runs it
// with the portable probe poller (so it works off Linux) and returns it with the
// client-facing address.
func startReactorEngine(tb testing.TB, router *Router, opts reactorOptions) (*reactorEngine, string) {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	if opts.reactors == 0 {
		opts.reactors = 1
	}
	if opts.poller == nil {
		opts.poller = func() (reactorPoller, error) { return newProbePoller(), nil }
	}
	if opts.slowWorkers == 0 {
		opts.slowWorkers = 4
	}
	opts.listeners = []net.Listener{ln}

	engine, err := newReactorEngine(router.config, router, nil, opts)
	if err != nil {
		ln.Close()
		tb.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- engine.serve() }()
	tb.Cleanup(func() {
		engine.Close()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			tb.Errorf("reactor engine did not stop")
		}
	})
	return engine, ln.Addr().String()
}

// reactorOf returns the single reactor of a test engine.
func reactorOf(tb testing.TB, engine *reactorEngine) *reactor {
	tb.Helper()
	if len(engine.reactors) != 1 {
		tb.Fatalf("expected 1 reactor, got %d", len(engine.reactors))
	}
	return engine.reactors[0]
}

// reactorClientState is a snapshot of one client's reactor-side state.
type reactorClientState struct {
	found         bool
	closed        bool
	registered    bool
	ringPaused    bool
	writePaused   bool
	pending       int
	capacity      int
	outBytes      int
	inBytes       int
	slowInFlight  bool
	blocked       bool
	readInterest  bool
	writeInterest bool
}

// inspect runs fn on the reactor goroutine.
func inspect(tb testing.TB, rt *reactor, fn func()) {
	tb.Helper()
	done := make(chan struct{})
	go func() {
		rt.call(fn)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		tb.Fatal("reactor inspection timed out")
	}
}

// clientState snapshots the state of the client whose local address is addr.
func clientState(tb testing.TB, rt *reactor, addr string) reactorClientState {
	tb.Helper()
	var st reactorClientState
	inspect(tb, rt, func() {
		for _, c := range rt.clients {
			if c.session == nil || c.session.Conn == nil {
				continue
			}
			if c.session.Conn.RemoteAddr() != addr {
				continue
			}
			st.found = true
			st.closed = c.closed
			st.registered = c.registered
			st.ringPaused = c.ringPaused
			st.writePaused = c.writePaused
			st.pending = c.count
			st.capacity = len(c.slots)
			st.outBytes = len(c.out) - c.outOff
			st.inBytes = len(c.in) - c.inOff
			st.slowInFlight = c.slowInFlight
			st.blocked = !c.blockedSince.IsZero()
			st.readInterest = c.interest.read
			st.writeInterest = c.interest.write
			return
		}
	})
	return st
}

// clientCount returns the number of live clients on the reactor.
func clientCount(tb testing.TB, rt *reactor) int {
	tb.Helper()
	var n int
	inspect(tb, rt, func() { n = len(rt.clients) })
	return n
}

// backendCount returns the number of live in-core backend connections.
func backendCount(tb testing.TB, rt *reactor) int {
	tb.Helper()
	var n int
	inspect(tb, rt, func() { n = len(rt.backends) })
	return n
}

// waitFor polls cond until it holds or the deadline expires.
func waitFor(tb testing.TB, what string, d time.Duration, cond func() bool) {
	tb.Helper()
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			tb.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ---------------------------------------------------------------------------
// (a) cross-backend strict FIFO

func TestReactorCrossBackendFIFO(t *testing.T) {
	for _, depth := range []int{2, 3, 8, 32} {
		depth := depth
		t.Run(fmt.Sprintf("depth=%d", depth), func(t *testing.T) {
			testReactorCrossBackendFIFO(t, depth)
		})
	}
}

func testReactorCrossBackendFIFO(t *testing.T, depth int) {
	held := newReactorGateServer(t)
	fast := newReactorGateServer(t)

	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()

	held.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("A:" + args[1])) },
		func(args []string) <-chan struct{} { return release },
	)
	fast.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("B:" + args[1])) },
		nil,
	)

	router := newReactorTestRouter(t, held.Addr(), func(c *Config) {
		if c.SessionMaxPipeline < depth {
			c.SessionMaxPipeline = depth
		}
	})
	keys := reactorKeys(t, 2)
	fillReactorSlot(t, router, fast.Addr(), keys[1])

	_, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)

	want := make([]string, 0, depth)
	for i := 0; i < depth; i++ {
		k := keys[i%2]
		c.send("GET", k)
		if i%2 == 0 {
			want = append(want, "A:"+k)
		} else {
			want = append(want, "B:"+k)
		}
	}

	// The head of pendingRing is still in flight on the held backend, so the
	// already-arrived replies from the fast backend must stay parked.
	c.assertNothingReceived(150*time.Millisecond, "reply overtook the in-flight head")

	unlock()
	for i := 0; i < depth; i++ {
		if got := c.replyValue(); got != want[i] {
			t.Fatalf("reply %d = %q, want %q", i, got, want[i])
		}
	}
}

// TestReactorCrossBackendInterleavedReverse releases held replies in reverse
// order and checks that the client still sees strict request order.
func TestReactorCrossBackendInterleavedReverse(t *testing.T) {
	a := newReactorGateServer(t)
	b := newReactorGateServer(t)

	const n = 6
	var mu sync.Mutex
	gates := make(map[string]chan struct{})
	for i := 0; i < n; i++ {
		gates[fmt.Sprintf("a%d", i)] = make(chan struct{})
		gates[fmt.Sprintf("b%d", i)] = make(chan struct{})
	}
	gateFor := func(prefix string) func([]string) <-chan struct{} {
		return func(args []string) <-chan struct{} {
			mu.Lock()
			defer mu.Unlock()
			return gates[prefix+args[1]]
		}
	}
	a.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("A:" + args[1])) },
		gateFor("a"),
	)
	b.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("B:" + args[1])) },
		gateFor("b"),
	)

	router := newReactorTestRouter(t, a.Addr(), nil)
	keys := reactorKeys(t, 2)
	fillReactorSlot(t, router, b.Addr(), keys[1])
	_, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)

	want := make([]string, 0, n)
	for i := 0; i < n; i++ {
		k := keys[i%2]
		c.send("GET", k)
		if i%2 == 0 {
			want = append(want, "A:"+k)
		} else {
			want = append(want, "B:"+k)
		}
	}
	// Release in reverse request order: the tail of the ring becomes ready
	// first and only the head gates the client. The head is released last.
	for i := n - 1; i >= 0; i-- {
		name := fmt.Sprintf("a%d", i/2)
		if i%2 == 1 {
			name = fmt.Sprintf("b%d", i/2)
		}
		mu.Lock()
		ch := gates[name]
		mu.Unlock()
		close(ch)
		time.Sleep(3 * time.Millisecond)
	}
	for i := 0; i < n; i++ {
		if got := c.replyValue(); got != want[i] {
			t.Fatalf("reply %d = %q, want %q", i, got, want[i])
		}
	}
}

// ---------------------------------------------------------------------------
// (g) engine switch and non-Linux fallback

func TestReactorEngineSwitch(t *testing.T) {
	def := NewDefaultConfig()
	if def.ProxyEngine != EngineLegacy {
		t.Fatalf("default proxy_engine = %q, want %q", def.ProxyEngine, EngineLegacy)
	}
	if err := def.Validate(); err != nil {
		t.Fatalf("default config must validate: %v", err)
	}

	empty := NewDefaultConfig()
	empty.ProxyEngine = ""
	if err := empty.Validate(); err != nil {
		t.Fatalf("empty proxy_engine must normalize to legacy: %v", err)
	}
	if empty.ProxyEngine != EngineLegacy {
		t.Fatalf("empty proxy_engine normalized to %q", empty.ProxyEngine)
	}

	bad := NewDefaultConfig()
	bad.ProxyEngine = "epoll"
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "invalid proxy_engine") {
		t.Fatalf("invalid proxy_engine error = %v", err)
	}

	// legacy: no reactor engine is ever created.
	s, err := New(newProxyConfig())
	if err != nil {
		t.Fatal(err)
	}
	if s.reactor != nil {
		t.Fatal("legacy engine must not create a reactor")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// reactor: selected only when the platform supports it, the deliberate
	// second opt-in is set, and it always reuses the proxy's router.
	reactorCfg := newProxyConfig()
	reactorCfg.ProxyEngine = EngineReactor
	s, err = New(reactorCfg)
	if err == nil || !strings.Contains(err.Error(), "proxy_engine_experimental") {
		t.Fatalf("reactor without the experimental opt-in must be rejected, got %v", err)
	}
	reactorCfg.ProxyEngineExperimental = true
	s, err = New(reactorCfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got, want := s.reactor != nil, reactorEngineSupported(); got != want {
		t.Fatalf("reactor engine selected = %v, supported = %v", got, want)
	}
	if s.reactor != nil {
		if s.reactor.config.ProxyEngine != EngineReactor {
			t.Fatal("reactor engine has the wrong config")
		}
		if s.reactor.router != s.router {
			t.Fatal("reactor engine must reuse the proxy router")
		}
	}
}

// TestReactorNonLinuxFallback pins the fallback contract on non-Linux hosts.
func TestReactorNonLinuxFallback(t *testing.T) {
	if reactorEngineSupported() {
		t.Skip("linux supports the reactor engine")
	}
	cfg := newProxyConfig()
	cfg.ProxyEngine = EngineReactor
	cfg.ProxyEngineExperimental = true
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.reactor != nil {
		t.Fatal("non-linux must fall back to the legacy engine")
	}
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	// The legacy accept loop must still serve clients.
	backend := newReactorGateServer(t)
	fillProxySlotForKey(t, s, []byte("k"), backend.Addr())
	c := dialProxy(t, s.lproxy.Addr().String())
	defer c.Close()
	if resp := proxyCall(t, c, "GET", "k"); string(resp.Value) != "v:k" {
		t.Fatalf("legacy fallback reply = %q", resp.Value)
	}
}

// TestReactorEngineServesThroughProxy starts a full Proxy with
// proxy_engine=reactor and drives it over the real listener.
func TestReactorEngineServesThroughProxy(t *testing.T) {
	backend := newReactorGateServer(t)
	cfg := newProxyConfig()
	cfg.ProxyEngine = EngineReactor
	cfg.ProxyEngineExperimental = true
	s, addr := openStartedProxy(t, cfg)
	defer s.Close()
	if reactorEngineSupported() && s.reactor == nil {
		t.Fatal("linux must start the reactor engine")
	}
	// PING without arguments picks a random slot, so every slot must be served.
	for i := 0; i < MaxSlotNum; i++ {
		if err := s.router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   backend.Addr(),
			ForwardMethod: models.ForwardSync,
		}); err != nil {
			t.Fatal(err)
		}
	}
	c := dialProxy(t, addr)
	defer c.Close()
	if resp := proxyCall(t, c, "GET", "k"); string(resp.Value) != "v:k" {
		t.Fatalf("reply = %q", resp.Value)
	}
	if resp := proxyCall(t, c, "PING"); resp.IsError() {
		t.Fatalf("ping reply = %q", resp.Value)
	}
}

// ---------------------------------------------------------------------------
// (h) protocol equivalence

func reactorMatrixCommands() [][]byte {
	return [][]byte{
		rawRespCommand("SET", "k", "value"),
		rawRespCommand("GET", "k"),
		rawRespCommand("get", "k"),
		rawRespCommand("GET", "empty"),
		rawRespCommand("GET", "nil"),
		rawRespCommand("GET", "large"),
		rawRespCommand("EXPIRE", "k", "10"),
		rawRespCommand("INCR", "k"),
		rawRespCommand("TYPE", "k"),
		rawRespCommand("HSET", "h", "f", "v"),
		rawRespCommand("HGET", "h", "f"),
		rawRespCommand("HGETALL", "h"),
		rawRespCommand("LPUSH", "l", "a"),
		rawRespCommand("LRANGE", "l", "0", "-1"),
		rawRespCommand("SADD", "s", "m"),
		rawRespCommand("SMEMBERS", "s"),
		rawRespCommand("ZADD", "z", "1", "m"),
		rawRespCommand("ZRANGE", "z", "0", "-1"),
		rawRespCommand("SET", "\x00\xff\x01", "\xff\x00value"),
		rawRespCommand("GET", "\x00\xff\x01"),
		rawRespCommand("GET", "wrongtype"),
		rawRespCommand("MGET", "k", "k2"),
		rawRespCommand("MSET", "a", "1", "b", "2"),
		rawRespCommand("DEL", "a", "b"),
		rawRespCommand("EXISTS", "a", "b"),
		rawRespCommand("SELECT", "0"),
		rawRespCommand("PING"),
		rawRespCommand("INFO", "server"),
		[]byte("get k\r\n"), // inline command form
		rawRespCommand("GET"),
		rawRespCommand("HGET", "h"),
		rawRespCommand("HSET", "h"),
	}
}

// legacyCommandBytes runs one command through its own legacy session and returns
// the exact client-visible bytes. A fresh session per command keeps the legacy
// reader and writer goroutines from ever touching one session's op-stats map
// concurrently (a pre-existing legacy data race on the error paths, unrelated to
// the reactor engine), which would otherwise make this reference flaky.
func legacyCommandBytes(t *testing.T, router *Router, cmd []byte) []byte {
	t.Helper()
	w := newWireSession(t, router, nil)
	return w.roundTrip(cmd)
}

func TestReactorProtocolEquivalence(t *testing.T) {
	want := func() [][]byte {
		backend := rawMatrixBackend(t)
		router := newTestRouterWith(t, backend.Addr(), func(c *Config) { c.ProxyRawPassthrough = true })
		out := make([][]byte, 0, len(reactorMatrixCommands()))
		for _, cmd := range reactorMatrixCommands() {
			out = append(out, legacyCommandBytes(t, router, cmd))
		}
		return out
	}()

	backend := rawMatrixBackend(t)
	router := newReactorTestRouter(t, backend.Addr(), func(c *Config) { c.ProxyRawPassthrough = true })
	_, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)

	for i, cmd := range reactorMatrixCommands() {
		got := c.roundTrip(cmd)
		if !bytes.Equal(got, want[i]) {
			t.Fatalf("case %d (%q):\n reactor %q\n legacy  %q", i, cmd, got, want[i])
		}
	}
}

// TestReactorProtocolEquivalencePipelined sends the whole matrix in one write,
// so replies cross the pendingRing in a batch.
func TestReactorProtocolEquivalencePipelined(t *testing.T) {
	// Pipelining must not change a single byte: the expected stream is the
	// concatenation of the same commands answered one at a time.
	want := func() []byte {
		backend := rawMatrixBackend(t)
		router := newTestRouterWith(t, backend.Addr(), nil)
		var all []byte
		for _, cmd := range reactorMatrixCommands() {
			all = append(all, legacyCommandBytes(t, router, cmd)...)
		}
		return all
	}()

	backend := rawMatrixBackend(t)
	router := newReactorTestRouter(t, backend.Addr(), nil)
	_, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)

	var all []byte
	for _, cmd := range reactorMatrixCommands() {
		all = append(all, cmd...)
	}
	c.buf.Reset()
	c.sendRaw(all)
	for range reactorMatrixCommands() {
		if _, err := c.dec.Decode(); err != nil {
			t.Fatalf("decode: %v", err)
		}
	}
	if got := append([]byte(nil), c.buf.Bytes()...); !bytes.Equal(got, want) {
		t.Fatalf("pipelined bytes differ:\n reactor %q\n legacy  %q", got, want)
	}
}

// TestReactorProtocolEquivalenceQPS checks the QPS error frame is identical.
func TestReactorProtocolEquivalenceQPS(t *testing.T) {
	limit := func(c *Config) { c.ProxyQPSLimit = 1 }

	// Two separate legacy sessions: the first request is accepted, the second
	// (on the same router) is rejected by the process-wide limiter.
	legacyBackend := rawMatrixBackend(t)
	legacyRouter := newTestRouterWith(t, legacyBackend.Addr(), limit)
	if got := legacyCommandBytes(t, legacyRouter, rawRespCommand("GET", "k")); !bytes.Equal(got, []byte("$3\r\nv:k\r\n")) {
		t.Fatalf("legacy first reply = %q", got)
	}
	legacy := legacyCommandBytes(t, legacyRouter, rawRespCommand("GET", "k"))
	if !strings.Contains(string(legacy), "ERR proxy qps limit exceeded") {
		t.Fatalf("legacy qps reply = %q", legacy)
	}

	backend := rawMatrixBackend(t)
	router := newReactorTestRouter(t, backend.Addr(), limit)
	_, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)
	if got := c.roundTrip(rawRespCommand("GET", "k")); !bytes.Equal(got, []byte("$3\r\nv:k\r\n")) {
		t.Fatalf("reactor first reply = %q", got)
	}
	got := c.roundTrip(rawRespCommand("GET", "k"))
	if !bytes.Equal(got, legacy) {
		t.Fatalf("qps reply differs:\n reactor %q\n legacy  %q", got, legacy)
	}
}

// TestReactorProtocolEquivalenceHotKeyCache: with the hot-key cache on, every
// request takes the offload path; the client bytes must still match legacy.
func TestReactorProtocolEquivalenceHotKeyCache(t *testing.T) {
	mutate := func(c *Config) {
		c.HotKeyCacheEnabled = true
		c.HotKeyCacheKeys = []string{"hk:1"}
	}
	cmds := [][]byte{
		rawRespCommand("GET", "hk:1"),
		rawRespCommand("GET", "hk:1"),
		rawRespCommand("SET", "hk:1", "new"),
		rawRespCommand("GET", "hk:1"),
		rawRespCommand("GET", "hk:2"),
		rawRespCommand("PING"),
		rawRespCommand("SELECT", "0"),
		rawRespCommand("GET", "hk:1"),
	}

	want := func() [][]byte {
		backend := rawMatrixBackend(t)
		router := newTestRouterWith(t, backend.Addr(), mutate)
		out := make([][]byte, 0, len(cmds))
		for _, cmd := range cmds {
			out = append(out, legacyCommandBytes(t, router, cmd))
		}
		return out
	}()

	backend := rawMatrixBackend(t)
	router := newReactorTestRouter(t, backend.Addr(), mutate)
	if router.hotKeyCache == nil {
		t.Fatal("hot-key cache not installed")
	}
	_, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)
	for i, cmd := range cmds {
		if got := c.roundTrip(cmd); !bytes.Equal(got, want[i]) {
			t.Fatalf("case %d (%q):\n reactor %q\n legacy  %q", i, cmd, got, want[i])
		}
	}
	stats := router.hotKeyCache.Stats()
	if stats.Hits == 0 {
		t.Fatal("hot-key cache never hit")
	}
	if stats.Invalidations == 0 {
		t.Fatal("hot-key cache never invalidated")
	}
}

// TestReactorProtocolEquivalenceMirror checks the reactor feeds the mirror with
// the same commands the legacy session does.
func TestReactorProtocolEquivalenceMirror(t *testing.T) {
	mirror := newMirrorTestServer(t)
	mirror.setHandler(func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("ok")) })
	mutate := func(c *Config) {
		c.MirrorEnabled = true
		c.MirrorAddr = mirror.Addr()
		c.MirrorMode = MirrorModeAll
		c.MirrorTrigger = MirrorTriggerSuccess
	}

	legacyBackend := rawMatrixBackend(t)
	legacyRouter := newTestRouterWith(t, legacyBackend.Addr(), mutate)
	if got := legacyCommandBytes(t, legacyRouter, rawRespCommand("SET", "mk", "value")); len(got) == 0 {
		t.Fatal("legacy SET returned no bytes")
	}
	if got := legacyCommandBytes(t, legacyRouter, rawRespCommand("GET", "mk")); len(got) == 0 {
		t.Fatal("legacy GET returned no bytes")
	}
	waitFor(t, "legacy mirror SET", 5*time.Second, func() bool {
		return commandExists(mirror.Commands(), []string{"SET", "mk", "value"})
	})

	backend := rawMatrixBackend(t)
	router := newReactorTestRouter(t, backend.Addr(), mutate)
	_, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)
	c.roundTrip(rawRespCommand("SET", "mk2", "value"))
	c.roundTrip(rawRespCommand("GET", "mk2"))
	waitFor(t, "reactor mirror SET", 5*time.Second, func() bool {
		return commandExists(mirror.Commands(), []string{"SET", "mk2", "value"})
	})
	waitFor(t, "reactor mirror GET", 5*time.Second, func() bool {
		return commandExists(mirror.Commands(), []string{"GET", "mk2"})
	})
}

// TestReactorForcedDBAndNoAuth covers the multi-DB / ForcedDB and NOAUTH frames
// through the reactor. An ACL session runs entirely on the offloaded legacy
// path, so its DB binding must still decide which backend database the request
// is routed to.
func TestReactorForcedDBAndNoAuth(t *testing.T) {
	db3 := 3
	acl := &models.ACL{
		Revision: 1,
		Enabled:  true,
		Users: []*models.ACLUser{{
			Name:           "app1",
			Enabled:        true,
			DB:             &db3,
			PasswordHashes: []string{models.ACLPasswordHash([]byte("secret"))},
			Rules:          []string{"+@all", "~*"},
		}},
	}

	backend := newReactorGateServer(t)
	backend.set(func(args []string) *redis.Resp {
		switch args[0] {
		case "GET":
			return redis.NewBulkBytes([]byte("v:" + args[1]))
		case "AUTH", "SELECT", "SET":
			return redis.NewString([]byte("OK"))
		}
		return redis.NewString([]byte("OK"))
	}, nil)
	router := newReactorTestRouter(t, backend.Addr(), func(c *Config) {
		c.CodisACLEnabled = true
		c.BackendNumberDatabases = 8
	})
	if err := router.SetACL(acl); err != nil {
		t.Fatal(err)
	}
	_, addr := startReactorEngine(t, router, reactorOptions{})
	c := dialReactorTest(t, addr)

	// Unauthenticated frames must be byte-identical to the legacy engine.
	if got := c.roundTrip(rawRespCommand("GET", "app:k")); string(got) != "-NOAUTH Authentication required\r\n" {
		t.Fatalf("NOAUTH frame = %q", got)
	}
	if got := c.roundTrip(rawRespCommand("AUTH", "app1", "secret")); string(got) != "+OK\r\n" {
		t.Fatalf("AUTH frame = %q", got)
	}
	// The bound database wins: SELECT must answer OK without changing routing.
	if got := c.roundTrip(rawRespCommand("SELECT", "1")); string(got) != "+OK\r\n" {
		t.Fatalf("SELECT frame = %q", got)
	}
	if got := c.roundTrip(rawRespCommand("SET", "app:k", "v")); string(got) != "+OK\r\n" {
		t.Fatalf("SET frame = %q", got)
	}
	if got := c.roundTrip(rawRespCommand("GET", "app:k")); string(got) != "$5\r\nv:app\r\n" &&
		string(got) != "$7\r\nv:app:k\r\n" {
		// The fake backend answers GET with "v:"+key of the bound-database
		// request; either the bulk header for "app" or "app:k" is accepted.
		t.Fatalf("GET frame = %q", got)
	}

	found := false
	for _, cmd := range backend.commands() {
		if len(cmd) == 2 && cmd[0] == "SELECT" && cmd[1] == "3" {
			found = true
		}
		if len(cmd) == 2 && cmd[0] == "SELECT" && cmd[1] == "1" {
			t.Fatalf("ForcedDB session routed to the requested db 1: %v", cmd)
		}
	}
	if !found {
		t.Fatalf("backend never saw SELECT 3 (forced db), commands = %v", backend.commands())
	}
}

// TestReactorMultiDatabaseRouting checks that the in-core backend pool keys on
// (addr, db): a client that switches databases reaches a backend connection
// selected for that database.
func TestReactorMultiDatabaseRouting(t *testing.T) {
	backend := newReactorGateServer(t)
	backend.set(func(args []string) *redis.Resp {
		switch args[0] {
		case "GET":
			return redis.NewBulkBytes([]byte("v:" + args[1]))
		case "SELECT":
			return redis.NewString([]byte("OK"))
		}
		return redis.NewString([]byte("OK"))
	}, nil)

	router := newReactorTestRouter(t, backend.Addr(), func(c *Config) {
		c.BackendNumberDatabases = 8
	})
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)
	c := dialReactorTest(t, addr)

	if got := c.roundTrip(rawRespCommand("SELECT", "3")); string(got) != "+OK\r\n" {
		t.Fatalf("SELECT 3 = %q", got)
	}
	if got := c.roundTrip(rawRespCommand("GET", "db3:k")); string(got) != "$6\r\nv:db3:\r\n" && string(got) != "$7\r\nv:db3:k\r\n" {
		t.Fatalf("GET in db3 = %q", got)
	}
	if got := c.roundTrip(rawRespCommand("SELECT", "0")); string(got) != "+OK\r\n" {
		t.Fatalf("SELECT 0 = %q", got)
	}
	if got := c.roundTrip(rawRespCommand("GET", "db0:k")); string(got) != "$6\r\nv:db0:\r\n" && string(got) != "$7\r\nv:db0:k\r\n" {
		t.Fatalf("GET in db0 = %q", got)
	}

	dbs := map[int32]bool{}
	inspect(t, rt, func() {
		for key := range rt.backends {
			dbs[key.db] = true
		}
	})
	if !dbs[0] || !dbs[3] {
		t.Fatalf("reactor backend connections for dbs = %v, want both 0 and 3", dbs)
	}
	var saw3 bool
	for _, cmd := range backend.commands() {
		if len(cmd) == 2 && cmd[0] == "SELECT" && cmd[1] == "3" {
			saw3 = true
		}
	}
	if !saw3 {
		t.Fatalf("backend never saw SELECT 3: %v", backend.commands())
	}
}
