// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/bytesize"
)

// mirrorTestRequest builds a *Request the way session/request.go would after
// getOpInfo: Multi is the original argv, OpStr the command name and Database
// the selected db.
func mirrorTestRequest(opstr string, flag OpFlag, db int32, args ...string) *Request {
	all := make([]string, 0, len(args)+1)
	all = append(all, opstr)
	all = append(all, args...)
	multi := make([]*redis.Resp, len(all))
	for i := range all {
		multi[i] = redis.NewBulkBytes([]byte(all[i]))
	}
	return &Request{Multi: multi, OpStr: strings.ToUpper(opstr), OpFlag: flag, Database: db}
}

func newMirrorTestConfig(t *testing.T, addr string) *Config {
	t.Helper()
	c := NewDefaultConfig()
	c.MirrorEnabled = true
	c.MirrorAddr = addr
	c.MirrorMode = MirrorModeWrite
	c.MirrorTrigger = MirrorTriggerSuccess
	c.MirrorDialTimeout.Set(100 * time.Millisecond)
	c.MirrorIOTimeout.Set(2 * time.Second)
	c.MirrorPingPeriod.Set(0) // keep test traffic deterministic
	return c
}

func waitMirror(t *testing.T, what string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func waitMirrorDB0Connected(t *testing.T, m *mirrorSink) {
	t.Helper()
	waitMirror(t, "DB 0 ready", func() bool {
		conns := m.Stats(false).Conns
		return len(conns) > 0 && conns[0].State == "connected"
	})
}

func mirrorCmdCalls(s *MirrorStats, op string) int64 {
	for _, c := range s.Cmd {
		if c.OpStr == op {
			return c.Calls
		}
	}
	return 0
}

type mirrorTestMode int32

const (
	mirrorTestNormal mirrorTestMode = iota
	mirrorTestBlackHole
	mirrorTestCloseOnAccept
)

// mirrorTestServer is a minimal RESP server that can be paused (unreachable),
// black-holed (accept + never reply) or told to close after N commands, which
// redistest's always-OK server cannot express.
type mirrorTestServer struct {
	t    *testing.T
	ln   net.Listener
	addr string

	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	commands [][]string
	handler  func([]string) *redis.Resp
	observe  func(db string, args []string)

	mode       atomic.Int32
	closeAfter atomic.Int32
}

func newMirrorTestServer(t *testing.T) *mirrorTestServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &mirrorTestServer{
		t:     t,
		ln:    ln,
		addr:  ln.Addr().String(),
		conns: make(map[net.Conn]struct{}),
	}
	go s.acceptLoop(ln)
	t.Cleanup(s.Close)
	return s
}

func (s *mirrorTestServer) Addr() string { return s.addr }

func (s *mirrorTestServer) setHandler(h func([]string) *redis.Resp) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handler = h
}

func (s *mirrorTestServer) acceptLoop(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[c] = struct{}{}
		s.mu.Unlock()
		go s.serve(c)
	}
}

func (s *mirrorTestServer) serve(c net.Conn) {
	defer func() {
		c.Close()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()

	switch mirrorTestMode(s.mode.Load()) {
	case mirrorTestBlackHole:
		buf := make([]byte, 4096)
		for {
			if _, err := c.Read(buf); err != nil {
				return
			}
		}
	case mirrorTestCloseOnAccept:
		return
	}

	dec := redis.NewDecoder(c)
	enc := redis.NewEncoder(c)
	var n int
	db := "0"
	for {
		r, err := dec.Decode()
		if err != nil {
			return
		}
		if r.Type != redis.TypeArray || len(r.Array) == 0 {
			return
		}
		args := make([]string, len(r.Array))
		for i, a := range r.Array {
			if a == nil || !a.IsBulkBytes() {
				return
			}
			args[i] = string(a.Value)
		}
		n++
		s.mu.Lock()
		s.commands = append(s.commands, append([]string(nil), args...))
		handler, observe := s.handler, s.observe
		s.mu.Unlock()

		if ca := int(s.closeAfter.Load()); ca > 0 {
			if n >= ca {
				return
			}
			continue // never reply: keeps the reader blocked
		}
		var resp *redis.Resp
		if observe != nil {
			observe(db, args)
		}
		if handler != nil {
			resp = handler(args)
		}
		if resp == nil {
			switch {
			case args[0] == "SELECT" && len(args) == 2:
				db = args[1]
				resp = RespOK
			case len(args) == 2 && args[0] == "CLIENT" && args[1] == "INFO":
				resp = redis.NewBulkBytes([]byte("id=1 db=" + db + "\n"))
			case args[0] == "PING":
				resp = redis.NewString([]byte("PONG"))
			default:
				resp = RespOK
			}
		}
		if err := enc.Encode(resp, true); err != nil {
			return
		}
	}
}

func (s *mirrorTestServer) stopAccepting() {
	s.mu.Lock()
	if s.ln != nil {
		_ = s.ln.Close()
		s.ln = nil
	}
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
}

func (s *mirrorTestServer) startAccepting() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ln != nil {
		return
	}
	var ln net.Listener
	var err error
	for i := 0; i < 25; i++ {
		if ln, err = net.Listen("tcp", s.addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		s.t.Fatalf("re-listen on %s: %v", s.addr, err)
	}
	s.ln = ln
	go s.acceptLoop(ln)
}

func (s *mirrorTestServer) Close() {
	s.stopAccepting()
}

func (s *mirrorTestServer) Commands() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.commands))
	for i := range s.commands {
		out[i] = append([]string(nil), s.commands[i]...)
	}
	return out
}

func (s *mirrorTestServer) CountCommand(name string) int {
	var n int
	for _, cmd := range s.Commands() {
		if strings.EqualFold(cmd[0], name) {
			n++
		}
	}
	return n
}

func (s *mirrorTestServer) CommandsNamed(name string) [][]string {
	var out [][]string
	for _, cmd := range s.Commands() {
		if strings.EqualFold(cmd[0], name) {
			out = append(out, cmd)
		}
	}
	return out
}

func TestMirrorModeFilteringAndDenylist(t *testing.T) {
	t.Run("write", func(t *testing.T) {
		target := newMirrorTestServer(t)
		config := newMirrorTestConfig(t, target.Addr())
		m := newMirrorSink(config)
		m.Start()
		defer m.Close()

		for _, op := range []string{"SET", "DEL", "INCR", "APPEND", "EVALSHA"} {
			m.Submit(mirrorTestRequest(op, FlagWrite, 0, "k"))
		}
		m.Submit(mirrorTestRequest("FOOBARUNKNOWN", FlagMayWrite, 0, "k"))
		for _, op := range []string{"GET", "MGET", "EXISTS", "HGETALL"} {
			m.Submit(mirrorTestRequest(op, 0, 0, "k"))
		}
		// Sentinel: FIFO on db 0 guarantees everything submitted above was
		// already decided by the time this one arrives.
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "sentinel"))

		waitMirror(t, "sentinel SET", func() bool { return target.CountCommand("SET") == 2 })
		for _, op := range []string{"DEL", "INCR", "APPEND", "EVALSHA", "FOOBARUNKNOWN"} {
			if n := target.CountCommand(op); n != 1 {
				t.Fatalf("%s: got %d mirrored commands, want 1", op, n)
			}
		}
		for _, op := range []string{"GET", "MGET", "EXISTS", "HGETALL"} {
			if n := target.CountCommand(op); n != 0 {
				t.Fatalf("read-only %s reached the mirror %d times", op, n)
			}
		}
	})

	t.Run("all", func(t *testing.T) {
		target := newMirrorTestServer(t)
		config := newMirrorTestConfig(t, target.Addr())
		config.MirrorMode = MirrorModeAll
		m := newMirrorSink(config)
		m.Start()
		defer m.Close()

		m.Submit(mirrorTestRequest("GET", 0, 0, "k"))
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "sentinel"))
		waitMirror(t, "GET and SETs", func() bool {
			return target.CountCommand("GET") == 1 && target.CountCommand("SET") == 2
		})
	})

	t.Run("denylist", func(t *testing.T) {
		target := newMirrorTestServer(t)
		config := newMirrorTestConfig(t, target.Addr())
		config.MirrorMode = MirrorModeAll
		m := newMirrorSink(config)
		m.Start()
		defer m.Close()

		for _, op := range mirrorDeniedOps {
			m.Submit(mirrorTestRequest(op, FlagWrite, 0, "x"))
		}
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "sentinel"))
		waitMirror(t, "sentinel SET", func() bool { return target.CountCommand("SET") == 1 })
		for _, op := range mirrorDeniedOps {
			if n := target.CountCommand(op); n != 0 {
				t.Fatalf("denylisted %s reached the mirror %d times", op, n)
			}
		}
	})
}

func TestMirrorLocallyRejectedNeverReachTarget(t *testing.T) {
	target := newMirrorTestServer(t)
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorMode = MirrorModeAll
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	m.Submit(mirrorTestRequest("SET", FlagWrite, 99, "k", "v"))
	m.Submit(mirrorTestRequest("SET", FlagWrite, -1, "k", "v"))
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "sentinel"))

	waitMirror(t, "sentinel SET", func() bool { return target.CountCommand("SET") == 1 })
	cmd := target.CommandsNamed("SET")[0]
	if stringList(cmd) != "SET sentinel" {
		t.Fatalf("unexpected command at target: %v", cmd)
	}
	s := m.Stats(true)
	if s.Dropped != 2 || s.Commands != 1 {
		t.Fatalf("dropped=%d commands=%d, want 2/1", s.Dropped, s.Commands)
	}
}

func stringList(cmd []string) string { return strings.Join(cmd, " ") }

func TestMirrorHybridPayloadEncoding(t *testing.T) {
	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestBlackHole))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorIOTimeout.Set(3 * time.Second)
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	// db > 0 blocks in the handshake (black hole never answers SELECT), so the
	// queue keeps the entries and we can inspect the encoding.
	small := mirrorTestRequest("SET", FlagWrite, 1, "k", "v")
	m.Submit(small)
	mc := m.getConn(1)
	var smallEntry *mirrorEntry
	waitMirror(t, "small entry queued", func() bool {
		select {
		case e := <-mc.queue:
			smallEntry = e
			m.queuedBytes.Add(-e.size) // test-side dequeue keeps accounting exact
			return true
		default:
			return false
		}
	})
	if smallEntry.raw == nil || smallEntry.multi != nil {
		t.Fatalf("small command not pre-encoded: raw=%v multi=%v", smallEntry.raw != nil, smallEntry.multi != nil)
	}
	if smallEntry.size != int64(len(smallEntry.raw)) {
		t.Fatalf("small entry size=%d, want len(raw)=%d", smallEntry.size, len(smallEntry.raw))
	}
	decoded, err := redis.DecodeMultiBulkFromBytes(smallEntry.raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded) != 3 || string(decoded[0].Value) != "SET" || string(decoded[2].Value) != "v" {
		t.Fatalf("bad pre-encoded payload: %v", decoded)
	}

	large := mirrorTestRequest("SET", FlagWrite, 1, "k", strings.Repeat("x", 5000))
	est := mirrorEstimateSize(large.Multi)
	if est <= mirrorPreEncodeThreshold {
		t.Fatalf("estimate %d should exceed the pre-encode threshold", est)
	}
	m.Submit(large)
	var largeEntry *mirrorEntry
	waitMirror(t, "large entry queued", func() bool {
		select {
		case e := <-mc.queue:
			largeEntry = e
			m.queuedBytes.Add(-e.size)
			return true
		default:
			return false
		}
	})
	if largeEntry.raw != nil || largeEntry.multi == nil {
		t.Fatalf("large command should keep a shallow argv copy: raw=%v multi=%v", largeEntry.raw != nil, largeEntry.multi != nil)
	}
	if largeEntry.size != est {
		t.Fatalf("large entry size=%d, want est=%d", largeEntry.size, est)
	}
	if &largeEntry.multi[0] == &large.Multi[0] {
		t.Fatal("large entry reuses the original slice header")
	}
	if largeEntry.multi[0] != large.Multi[0] {
		t.Fatal("large entry should share the original *Resp pointers")
	}
	old := largeEntry.multi[0]
	large.Multi[0] = redis.NewBulkBytes([]byte("MUTATED"))
	if largeEntry.multi[0] != old {
		t.Fatal("mutating r.Multi slice structure changed the queued entry")
	}
}

func TestMirrorQueueOverflowNonBlocking(t *testing.T) {
	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestBlackHole))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorQueueSize = 1
	config.MirrorIOTimeout.Set(3 * time.Second)
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	start := time.Now()
	m.Submit(mirrorTestRequest("SET", FlagWrite, 1, "k", "v0"))
	for i := 1; i < 100; i++ {
		m.Submit(mirrorTestRequest("SET", FlagWrite, 1, "k", fmt.Sprintf("v%d", i)))
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Submit blocked: 100 calls took %s", elapsed)
	}

	s := m.Stats(false)
	if s.Commands != 1 || s.Dropped != 99 || s.Queued != 1 {
		t.Fatalf("commands=%d dropped=%d queued=%d, want 1/99/1", s.Commands, s.Dropped, s.Queued)
	}
	m.Close()
	s = m.Stats(false)
	if s.Queued != 0 || s.QueuedBytes != 0 {
		t.Fatalf("after Close queued=%d bytes=%d, want 0/0", s.Queued, s.QueuedBytes)
	}
	if s.Dropped != 100 {
		t.Fatalf("after Close dropped=%d, want 100", s.Dropped)
	}
}

func TestMirrorGlobalByteBudget(t *testing.T) {
	t.Run("drain returns bytes to zero", func(t *testing.T) {
		target := newMirrorTestServer(t)
		config := newMirrorTestConfig(t, target.Addr())
		config.MirrorQueueMaxBytes = bytesize.Int64(1024)
		m := newMirrorSink(config)
		m.Start()
		defer m.Close()

		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "big", strings.Repeat("z", 2000)))
		if s := m.Stats(false); s.Dropped != 1 || s.QueuedBytes != 0 {
			t.Fatalf("oversized command: dropped=%d bytes=%d, want 1/0", s.Dropped, s.QueuedBytes)
		}
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "small", "v"))
		waitMirror(t, "small command replied and drained", func() bool {
			s := m.Stats(false)
			return s.Replies == 1 && s.QueuedBytes == 0
		})
	})

	t.Run("second command rejected when over budget", func(t *testing.T) {
		target := newMirrorTestServer(t)
		target.mode.Store(int32(mirrorTestBlackHole))
		config := newMirrorTestConfig(t, target.Addr())
		config.MirrorQueueMaxBytes = bytesize.Int64(1024)
		config.MirrorIOTimeout.Set(3 * time.Second)
		m := newMirrorSink(config)
		m.Start()
		defer m.Close()

		value := strings.Repeat("y", 500) // ~527 bytes of RESP, two do not fit 1024
		m.Submit(mirrorTestRequest("SET", FlagWrite, 1, "k", value))
		first := m.Stats(false).QueuedBytes
		if first <= 0 {
			t.Fatalf("first command was not queued, bytes=%d", first)
		}
		m.Submit(mirrorTestRequest("SET", FlagWrite, 1, "k2", value))
		m.Submit(mirrorTestRequest("SET", FlagWrite, 1, "k3", value))
		waitMirror(t, "budget rejections", func() bool { return m.Stats(false).Dropped == 2 })
		if s := m.Stats(false); s.Commands != 1 || s.QueuedBytes != first {
			t.Fatalf("commands=%d bytes=%d, want 1/%d", s.Commands, s.QueuedBytes, first)
		}
		m.Close()
		if s := m.Stats(false); s.QueuedBytes != 0 {
			t.Fatalf("queued_bytes=%d after Close, want 0", s.QueuedBytes)
		}
	})
}

func TestMirrorMultiDBRouting(t *testing.T) {
	target := newMirrorTestServer(t)
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorMode = MirrorModeAll
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k0", "v0"))
	m.Submit(mirrorTestRequest("SET", FlagWrite, 2, "k2", "v2"))
	m.Submit(mirrorTestRequest("GET", 0, 1, "k1"))

	waitMirror(t, "two SETs, one GET and two SELECTs", func() bool {
		return target.CountCommand("SET") == 2 && target.CountCommand("GET") == 1 &&
			target.CountCommand("SELECT") == 2
	})
	selects := target.CommandsNamed("SELECT")
	seen := make(map[string]bool)
	for _, cmd := range selects {
		if len(cmd) != 2 {
			t.Fatalf("bad SELECT argv: %v", cmd)
		}
		seen[cmd[1]] = true
		if cmd[1] == "0" {
			t.Fatal("db 0 must not send SELECT 0")
		}
	}
	if !seen["1"] || !seen["2"] {
		t.Fatalf("SELECT dbs = %v, want 1 and 2", seen)
	}
	if n := target.CountCommand("AUTH"); n != 0 {
		t.Fatalf("AUTH sent without credentials: %d", n)
	}
	if n := target.CountCommand("HELLO"); n != 0 {
		t.Fatalf("HELLO must never be sent: %d", n)
	}
}

func TestMirrorAuthVariants(t *testing.T) {
	t.Run("password only", func(t *testing.T) {
		target := newMirrorTestServer(t)
		config := newMirrorTestConfig(t, target.Addr())
		config.MirrorPassword = "secretpw"
		m := newMirrorSink(config)
		m.Start()
		defer m.Close()

		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
		waitMirror(t, "SET after AUTH", func() bool { return target.CountCommand("SET") == 1 })
		auth := target.CommandsNamed("AUTH")
		if len(auth) != 1 || stringList(auth[0]) != "AUTH secretpw" {
			t.Fatalf("AUTH argv = %v", auth)
		}
		if n := target.CountCommand("HELLO"); n != 0 {
			t.Fatalf("HELLO sent: %d", n)
		}
	})

	t.Run("username and password", func(t *testing.T) {
		target := newMirrorTestServer(t)
		config := newMirrorTestConfig(t, target.Addr())
		config.MirrorUsername = "mirroruser"
		config.MirrorPassword = "secretpw"
		m := newMirrorSink(config)
		m.Start()
		defer m.Close()

		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
		waitMirror(t, "SET after AUTH user", func() bool { return target.CountCommand("SET") == 1 })
		auth := target.CommandsNamed("AUTH")
		if len(auth) != 1 || stringList(auth[0]) != "AUTH mirroruser secretpw" {
			t.Fatalf("AUTH argv = %v", auth)
		}
	})
}

func TestMirrorConnectErrorsAndReconnects(t *testing.T) {
	target := newMirrorTestServer(t)
	config := newMirrorTestConfig(t, target.Addr())
	// Idle keepalive is how an idle mirror connection notices that the target
	// went away; without it the sink only discovers the death on the next
	// write. 200ms keeps the test fast.
	config.MirrorPingPeriod.Set(200 * time.Millisecond)
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "a", "1"))
	waitMirror(t, "first SET", func() bool {
		return target.CountCommand("SET") == 1 && m.Stats(false).Replies == 1
	})

	target.stopAccepting()
	waitMirror(t, "three connect errors", func() bool { return m.Stats(false).ConnectErrors >= 3 })
	if s := m.Stats(false); s.LastError == "" || s.LastErrorAt == "" {
		t.Fatalf("missing last_error/last_error_at: %q %q", s.LastError, s.LastErrorAt)
	}

	target.startAccepting()
	waitMirrorDB0Connected(t, m)
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "b", "2"))
	waitMirror(t, "reconnected SET", func() bool {
		return target.CountCommand("SET") == 2 && m.Stats(false).Replies >= 2
	})
	s := m.Stats(false)
	if s.Reconnects < 1 {
		t.Fatalf("reconnects=%d, want >= 1", s.Reconnects)
	}
	if s.ConnectErrors < 3 {
		t.Fatalf("connect_errors=%d, want >= 3", s.ConnectErrors)
	}
}

func TestMirrorBlackHoleCloseIsPrompt(t *testing.T) {
	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestBlackHole))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorIOTimeout.Set(10 * time.Second)
	m := newMirrorSink(config)

	baseline := runtime.NumGoroutine()
	m.Start()
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
	waitMirror(t, "connected and queued", func() bool {
		s := m.Stats(false)
		return s.Commands == 1 && len(s.Conns) == 1 && s.Conns[0].State == "connected"
	})

	start := time.Now()
	m.Close()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close took %s with a black-hole target", elapsed)
	}
	start = time.Now()
	m.Close() // idempotent
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("second Close took %s", elapsed)
	}
	if s := m.Stats(false); s.Queued != 0 || s.QueuedBytes != 0 {
		t.Fatalf("after Close queued=%d bytes=%d", s.Queued, s.QueuedBytes)
	}

	waitMirror(t, "goroutines to drain", func() bool {
		return runtime.NumGoroutine() <= baseline+2
	})
}

func TestMirrorInflightSaturationEOFNoDeadlock(t *testing.T) {
	target := newMirrorTestServer(t)
	target.closeAfter.Store(4)
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorMaxPipeline = 4
	config.MirrorIOTimeout.Set(500 * time.Millisecond)
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	for i := 0; i < 20; i++ {
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, fmt.Sprintf("k%d", i), "v"))
	}
	waitMirror(t, "pump reconnects after EOF", func() bool { return m.Stats(false).Reconnects >= 1 })

	// The in-flight window saturated and the remote closed under it. The
	// pump must have handled the reader death, drained its lost tokens and
	// reconnected. A fresh command must now flow end to end.
	target.closeAfter.Store(0)
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "fresh", "after-eof"))
	waitMirror(t, "fresh command delivered", func() bool {
		for _, cmd := range target.CommandsNamed("SET") {
			if stringList(cmd) == "SET fresh after-eof" {
				return true
			}
		}
		return false
	})
	waitMirror(t, "quiescent", func() bool {
		s := m.Stats(false)
		return s.Commands == 21 && s.Written == 21 && s.Inflight == 0 &&
			s.Replies+s.Lost == s.Written
	})
	s := m.Stats(false)
	if s.Lost < 1 {
		t.Fatalf("lost=%d, want >= 1 in-flight token on EOF", s.Lost)
	}

	start := time.Now()
	m.Close()
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("Close took %s after EOF churn", elapsed)
	}
}

func TestMirrorStaleQueueDrainAfterFailures(t *testing.T) {
	target := newMirrorTestServer(t)
	target.stopAccepting() // dials are refused before any connection exists

	config := newMirrorTestConfig(t, target.Addr())
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "stale", "old"))
	waitMirror(t, "stale queue drained", func() bool {
		return m.Stats(false).Dropped >= 1 && m.Stats(false).Commands == 1
	})
	if s := m.Stats(false); s.Queued != 0 || s.QueuedBytes != 0 {
		t.Fatalf("stale entry still queued: queued=%d bytes=%d", s.Queued, s.QueuedBytes)
	}
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "during-backoff", "old"))
	target.startAccepting()
	waitMirrorDB0Connected(t, m)
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "fresh", "new"))
	waitMirror(t, "fresh SET", func() bool { return target.CountCommand("SET") == 1 })
	cmd := target.CommandsNamed("SET")[0]
	if stringList(cmd) != "SET fresh new" {
		t.Fatalf("stale command replayed after recovery: %v", cmd)
	}
	waitMirror(t, "fresh reply", func() bool { return m.Stats(false).Replies == 1 })
	s := m.Stats(false)
	if s.Commands != 2 || s.Written != 1 || s.Dropped != 2 || s.Lost != 0 {
		t.Fatalf("commands=%d written=%d dropped=%d lost=%d, want 2/1/2/0",
			s.Commands, s.Written, s.Dropped, s.Lost)
	}
}

func TestMirrorStrictFIFO(t *testing.T) {
	target := newMirrorTestServer(t)
	config := newMirrorTestConfig(t, target.Addr())
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	for i := 0; i < 100; i++ {
		m.Submit(mirrorTestRequest("INCR", FlagWrite, 0, fmt.Sprintf("k%d", i)))
	}
	waitMirror(t, "100 INCRs", func() bool {
		return target.CountCommand("INCR") == 100 && m.Stats(false).Replies >= 100
	})
	cmds := target.CommandsNamed("INCR")
	for i := 0; i < 100; i++ {
		want := fmt.Sprintf("INCR k%d", i)
		if got := stringList(cmds[i]); got != want {
			t.Fatalf("order violated at %d: got %q want %q", i, got, want)
		}
	}
}

func TestMirrorRedisErrorReplies(t *testing.T) {
	target := newMirrorTestServer(t)
	target.setHandler(func(args []string) *redis.Resp {
		if strings.EqualFold(args[0], "SET") {
			return redis.NewError([]byte("ERR mirror rejected"))
		}
		return redis.NewString([]byte("OK"))
	})
	config := newMirrorTestConfig(t, target.Addr())
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
	waitMirror(t, "error reply", func() bool {
		s := m.Stats(false)
		return s.Replies == 1 && s.RedisErrors == 1
	})
	s := m.Stats(false)
	if !strings.Contains(s.LastError, "mirror redis error") {
		t.Fatalf("last_error=%q", s.LastError)
	}
	if _, err := time.Parse(time.RFC3339, s.LastErrorAt); err != nil {
		t.Fatalf("bad last_error_at %q: %v", s.LastErrorAt, err)
	}
	if s.Commands != 1 || s.Written != 1 {
		t.Fatalf("commands=%d written=%d", s.Commands, s.Written)
	}
}

func TestMirrorStatsCmdGateAndSort(t *testing.T) {
	target := newMirrorTestServer(t)
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorMode = MirrorModeAll
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
	m.Submit(mirrorTestRequest("GET", 0, 0, "k"))
	m.Submit(mirrorTestRequest("INCR", FlagWrite, 0, "k"))
	waitMirror(t, "three replies", func() bool { return m.Stats(false).Replies == 3 })

	simple := m.Stats(false)
	if simple.Cmd != nil {
		t.Fatalf("Stats(false) must omit cmd, got %v", simple.Cmd)
	}
	if !simple.Visible() {
		t.Fatal("enabled mirror with activity must be visible")
	}

	full := m.Stats(true)
	if len(full.Cmd) != 3 {
		t.Fatalf("cmd entries = %d, want 3", len(full.Cmd))
	}
	for i := 1; i < len(full.Cmd); i++ {
		if full.Cmd[i-1].OpStr > full.Cmd[i].OpStr {
			t.Fatalf("cmd not sorted: %v", []string{full.Cmd[0].OpStr, full.Cmd[1].OpStr, full.Cmd[2].OpStr})
		}
	}
	if mirrorCmdCalls(full, "SET") != 1 || mirrorCmdCalls(full, "GET") != 1 || mirrorCmdCalls(full, "INCR") != 1 {
		t.Fatalf("unexpected cmd calls: %v", full.Cmd)
	}
}

func TestMirrorOpMapIsCapped(t *testing.T) {
	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestBlackHole))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorMode = MirrorModeAll
	config.MirrorIOTimeout.Set(3 * time.Second)
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	for i := 0; i < 300; i++ {
		m.Submit(mirrorTestRequest(fmt.Sprintf("XOP%03d", i), FlagWrite, 0, "k"))
	}
	waitMirror(t, "300 commands", func() bool { return m.Stats(false).Commands == 300 })

	s := m.Stats(true)
	if len(s.Cmd) != mirrorMaxOps+1 {
		t.Fatalf("cmd entries = %d, want %d", len(s.Cmd), mirrorMaxOps+1)
	}
	if calls := mirrorCmdCalls(s, mirrorOtherOp); calls != 44 {
		t.Fatalf("<OTHER> calls = %d, want 44", calls)
	}
}

func TestMirrorResetStats(t *testing.T) {
	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestBlackHole))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorMode = MirrorModeAll
	config.MirrorIOTimeout.Set(3 * time.Second)
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	m.Submit(mirrorTestRequest("SET", FlagWrite, 1, "k1", "v"))
	m.Submit(mirrorTestRequest("GET", 0, 1, "k2"))
	waitMirror(t, "two queued commands", func() bool { return m.Stats(false).Commands == 2 })
	before := m.Stats(true)
	if before.Queued != 2 || before.QueuedBytes <= 0 || len(before.Cmd) != 2 {
		t.Fatalf("unexpected pre-reset stats: queued=%d bytes=%d cmd=%v",
			before.Queued, before.QueuedBytes, before.Cmd)
	}

	m.ResetStats()
	after := m.Stats(true)
	for name, got := range map[string]int64{
		"commands":       after.Commands,
		"written":        after.Written,
		"replies":        after.Replies,
		"redis_errors":   after.RedisErrors,
		"dropped":        after.Dropped,
		"lost":           after.Lost,
		"connect_errors": after.ConnectErrors,
		"reconnects":     after.Reconnects,
	} {
		if got != 0 {
			t.Fatalf("%s=%d after ResetStats, want 0", name, got)
		}
	}
	if len(after.Cmd) != 0 {
		t.Fatalf("cmd map not cleared: %v", after.Cmd)
	}
	if after.Queued != before.Queued || after.QueuedBytes != before.QueuedBytes {
		t.Fatalf("queue state changed by ResetStats: queued %d->%d bytes %d->%d",
			before.Queued, after.Queued, before.QueuedBytes, after.QueuedBytes)
	}
}

func TestMirrorSubmitAfterClose(t *testing.T) {
	target := newMirrorTestServer(t)
	config := newMirrorTestConfig(t, target.Addr())
	m := newMirrorSink(config)
	m.Start()
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
	waitMirror(t, "first SET", func() bool { return m.Stats(false).Replies == 1 })
	m.Close()

	before := m.Stats(false)
	start := time.Now()
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "after-close"))
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Submit after Close took %s", elapsed)
	}
	after := m.Stats(false)
	if after.Commands != before.Commands {
		t.Fatalf("commands changed after Close: %d -> %d", before.Commands, after.Commands)
	}
	if after.Dropped != before.Dropped+1 {
		t.Fatalf("dropped=%d, want %d", after.Dropped, before.Dropped+1)
	}
	if after.Queued != 0 || after.QueuedBytes != 0 {
		t.Fatalf("queued state after Close: %d/%d", after.Queued, after.QueuedBytes)
	}
}

func TestMirrorVisibleAndDisabled(t *testing.T) {
	c := NewDefaultConfig()
	disabled := newMirrorSink(c)
	if disabled.Enabled() {
		t.Fatal("default config must build a disabled sink")
	}
	if s := disabled.Stats(false); s.Visible() {
		t.Fatal("disabled sink with no activity must not be visible")
	}
	disabled.Start() // no-op
	disabled.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
	disabled.Close()
	if s := disabled.Stats(false); s.Visible() || s.Dropped != 0 || s.Commands != 0 {
		t.Fatalf("disabled sink did work: visible=%v dropped=%d commands=%d",
			s.Visible(), s.Dropped, s.Commands)
	}

	enabled := newMirrorSink(&Config{MirrorEnabled: true, MirrorAddr: "127.0.0.1:1"})
	if !enabled.Enabled() {
		t.Fatal("enabled config must build an enabled sink")
	}
	if s := enabled.Stats(false); !s.Visible() {
		t.Fatal("enabled sink must be visible")
	}
	enabled.Close()
}

// TestMirrorHandshakeAuthAndSelectAreSeparateCommands pins the P0 regression:
// AUTH and SELECT must be written as two independent RESP commands. A single
// multi-bulk carrying AUTH + credentials + SELECT is malformed and every real
// server rejects it ("wrong number of arguments for 'auth' command").
func TestMirrorHandshakeAuthAndSelectAreSeparateCommands(t *testing.T) {
	cases := []struct {
		name     string
		username string
		password string
		authLen  int
	}{
		{"password only", "", "secretpw", 2},
		{"username and password", "mirroruser", "secretpw", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := newMirrorTestServer(t)
			config := newMirrorTestConfig(t, target.Addr())
			config.MirrorUsername = tc.username
			config.MirrorPassword = tc.password
			m := newMirrorSink(config)
			// Do not Start(): only the db-2 connection is dialed, so the
			// target sees AUTH, SELECT 2, CLIENT INFO and then SET.
			defer m.Close()

			m.Submit(mirrorTestRequest("SET", FlagWrite, 2, "k", "v"))
			waitMirror(t, "db-2 SET after handshake", func() bool {
				return target.CountCommand("SET") == 1 && m.Stats(false).Replies == 1
			})

			cmds := target.Commands()
			if len(cmds) != 4 {
				t.Fatalf("target commands = %v, want AUTH, SELECT 2, CLIENT INFO, SET", cmds)
			}
			if !strings.EqualFold(cmds[0][0], "AUTH") || len(cmds[0]) != tc.authLen {
				t.Fatalf("first command = %v, want AUTH with %d arguments", cmds[0], tc.authLen)
			}
			wantAuth := "AUTH " + tc.password
			if tc.username != "" {
				wantAuth = "AUTH " + tc.username + " " + tc.password
			}
			if got := stringList(cmds[0]); got != wantAuth {
				t.Fatalf("AUTH argv = %q, want %q", got, wantAuth)
			}
			if !strings.EqualFold(cmds[1][0], "SELECT") || len(cmds[1]) != 2 || cmds[1][1] != "2" {
				t.Fatalf("second command = %v, want SELECT 2", cmds[1])
			}
			if stringList(cmds[2]) != "CLIENT INFO" || stringList(cmds[3]) != "SET k v" {
				t.Fatalf("commands after SELECT = %v", cmds[2:])
			}
			if n := target.CountCommand("HELLO"); n != 0 {
				t.Fatalf("HELLO must never be sent: %d", n)
			}
		})
	}
}

// TestMirrorTransientOutageKeepsQueue pins the short-blip policy: fewer than
// mirrorMaxConsecutiveFailures consecutive failures must not drop entries
// queued during the outage.
func TestMirrorTransientOutageKeepsQueue(t *testing.T) {
	target := newMirrorTestServer(t)
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorQueueSize = 64
	// A keepalive is what lets an idle connection notice that the target
	// went away before the next real write.
	config.MirrorPingPeriod.Set(50 * time.Millisecond)
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "warm", "1"))
	waitMirror(t, "warm SET replied", func() bool { return m.Stats(false).Replies == 1 })

	target.stopAccepting()
	waitMirror(t, "first connect failure", func() bool {
		return m.Stats(false).ConnectErrors >= 1
	})

	// The pump is now sleeping its reconnect backoff: entries submitted here
	// stay queued until the target is reachable again.
	const n = 5
	for i := 0; i < n; i++ {
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, fmt.Sprintf("k%d", i), "v"))
	}
	target.startAccepting()

	waitMirror(t, "commands queued during the blip delivered", func() bool {
		s := m.Stats(false)
		return target.CountCommand("SET") == n+1 && s.Replies == n+1
	})
	s := m.Stats(false)
	if s.Dropped != 0 || s.Lost != 0 {
		t.Fatalf("transient outage dropped commands: dropped=%d lost=%d", s.Dropped, s.Lost)
	}
	if s.ConnectErrors >= mirrorMaxConsecutiveFailures {
		t.Fatalf("connect errors reached the drain threshold: %d", s.ConnectErrors)
	}
	if s.Commands != n+1 || s.Written != n+1 || s.Queued != 0 || s.QueuedBytes != 0 {
		t.Fatalf("commands=%d written=%d queued=%d bytes=%d, want %d/%d/0/0",
			s.Commands, s.Written, s.Queued, s.QueuedBytes, n+1, n+1)
	}

	cmds := target.CommandsNamed("SET")
	want := []string{"SET warm 1"}
	for i := 0; i < n; i++ {
		want = append(want, fmt.Sprintf("SET k%d v", i))
	}
	if len(cmds) != len(want) {
		t.Fatalf("SET commands = %v, want %v", cmds, want)
	}
	for i := range want {
		if got := stringList(cmds[i]); got != want[i] {
			t.Fatalf("order violated at %d: got %q want %q", i, got, want[i])
		}
	}
}

// TestMirrorBlackHoleReadTimeoutReconnects pins §7.1 #5: a target that accepts
// TCP but never replies must be torn down by mirror_io_timeout (a read
// timeout) and re-established, not left until Close().
func TestMirrorBlackHoleReadTimeoutReconnects(t *testing.T) {
	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestBlackHole))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorIOTimeout.Set(200 * time.Millisecond)
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
	waitMirror(t, "read timeout and reconnect", func() bool {
		s := m.Stats(false)
		return s.Lost >= 1 && s.Reconnects >= 1
	})

	s := m.Stats(false)
	if s.Written < 1 {
		t.Fatalf("written=%d, want >= 1", s.Written)
	}
	if !strings.Contains(s.LastError, "timeout") {
		t.Fatalf("last_error=%q, want a read timeout", s.LastError)
	}
	// The connection must have been re-established before Close() is called.
	waitMirror(t, "reconnected after the timeout", func() bool {
		s := m.Stats(false)
		return len(s.Conns) == 1 && s.Conns[0].State == "connected"
	})
}

// TestMirrorCloseOnAcceptBackoffAndStaleDrain pins the close-on-accept policy:
// a db-0 target without a password has no handshake command to write, so an
// idle round dies with zero progress. The pump must grow its backoff and, once
// the consecutive-failure threshold is crossed, drain the queue so old writes
// are never replayed after recovery.
func TestMirrorCloseOnAcceptBackoffAndStaleDrain(t *testing.T) {
	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestCloseOnAccept))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorQueueSize = 64
	config.MirrorPingPeriod.Set(20 * time.Millisecond) // detects the dead idle conn
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	// (a) Each idle round dies after writing a keepalive only, so the backoff
	// must grow instead of reconnecting at a fixed 50ms.
	waitMirror(t, "two zero-progress reconnects", func() bool {
		return m.Stats(false).Reconnects >= 2
	})
	before := time.Now()
	waitMirror(t, "failed recovery probe after third round", func() bool {
		return m.Stats(false).ConnectErrors >= 1
	})
	if elapsed := time.Since(before); elapsed < 120*time.Millisecond {
		t.Fatalf("close-on-accept backoff did not grow: third reconnect after %s", elapsed)
	}

	// (b) The zero-progress rounds above already crossed the failure
	// threshold. A refused dial keeps the counter there, and the next failure
	// drains whatever got queued in the meantime.
	target.stopAccepting()
	waitMirror(t, "connect failure after close-on-accept", func() bool {
		return m.Stats(false).ConnectErrors >= 1
	})
	const stale = 4
	for i := 0; i < stale; i++ {
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, fmt.Sprintf("stale%d", i), "v"))
	}
	waitMirror(t, "stale queue drained", func() bool {
		return m.Stats(false).Dropped >= stale
	})
	if s := m.Stats(false); s.Queued != 0 || s.QueuedBytes != 0 {
		t.Fatalf("stale queue not drained: queued=%d bytes=%d", s.Queued, s.QueuedBytes)
	}

	// (c) A healthy target at the same address receives only the fresh write.
	target.mode.Store(int32(mirrorTestNormal))
	target.startAccepting()
	waitMirrorDB0Connected(t, m)
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "fresh", "v"))
	waitMirror(t, "fresh SET after recovery", func() bool {
		return target.CountCommand("SET") == 1
	})
	if cmd := target.CommandsNamed("SET")[0]; stringList(cmd) != "SET fresh v" {
		t.Fatalf("stale command replayed after recovery: %v", cmd)
	}
	for _, c := range target.Commands() {
		if len(c) == 2 && strings.HasPrefix(c[1], "stale") {
			t.Fatalf("stale command replayed after recovery: %v", c)
		}
	}
}

// TestMirrorCloseOnAcceptWithQueuedTrafficDrainsStaleQueue pins the same policy
// for a round that does carry traffic: writes into a socket the peer already
// closed succeed locally, so "something was written" is not progress. Without a
// reply the round must count as a failure, so the pump stops hot-looping at the
// 50ms floor and drains the stale queue instead of replaying it after recovery.
func TestMirrorCloseOnAcceptWithQueuedTrafficDrainsStaleQueue(t *testing.T) {
	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestCloseOnAccept))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorQueueSize = 256
	config.MirrorMaxPipeline = 1
	config.MirrorPingPeriod.Set(0) // no keepalive: only queued traffic drives rounds
	m := newMirrorSink(config)
	m.Start()
	defer m.Close()

	const stale = 50
	for i := 0; i < stale; i++ {
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, fmt.Sprintf("stale%d", i), "v"))
	}

	waitMirror(t, "stale queue drained without a refused dial", func() bool {
		s := m.Stats(false)
		return s.Dropped > 0 && s.QueuedBytes == 0
	})
	if s := m.Stats(false); s.Queued != 0 || s.QueuedBytes != 0 {
		t.Fatalf("stale queue not drained: queued=%d bytes=%d", s.Queued, s.QueuedBytes)
	}
	if s := m.Stats(false); s.ConnectErrors != 0 {
		t.Fatalf("connect_errors=%d, want 0: the target accepts and then closes", s.ConnectErrors)
	}

	// Recovery must not replay anything that was queued before the outage.
	target.mode.Store(int32(mirrorTestNormal))
	waitMirrorDB0Connected(t, m)
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "fresh", "v"))
	waitMirror(t, "fresh SET after recovery", func() bool {
		return target.CountCommand("SET") >= 1
	})
	for _, c := range target.Commands() {
		if len(c) >= 2 && strings.HasPrefix(c[1], "stale") {
			t.Fatalf("stale command replayed after recovery: %v", c)
		}
	}
}

// TestMirrorMetricFields pins the exact mirror_* metric set (D10): nil when
// there is no mirror block, otherwise all 11 gauges with their live values.
func TestMirrorMetricFields(t *testing.T) {
	if got := mirrorMetricFields(&Stats{}); got != nil {
		t.Fatalf("mirrorMetricFields(nil mirror) = %v, want nil", got)
	}

	m := &MirrorStats{
		Commands:      1,
		Written:       2,
		Replies:       3,
		RedisErrors:   4,
		Dropped:       5,
		Lost:          6,
		ConnectErrors: 7,
		Reconnects:    8,
		Queued:        9,
		QueuedBytes:   10,
		Inflight:      11,
	}
	got := mirrorMetricFields(&Stats{Mirror: m})
	if len(got) != 11 {
		t.Fatalf("mirror metric fields = %d, want 11: %v", len(got), got)
	}
	want := map[string]int64{
		"mirror_commands":       1,
		"mirror_written":        2,
		"mirror_replies":        3,
		"mirror_redis_errors":   4,
		"mirror_dropped":        5,
		"mirror_lost":           6,
		"mirror_connect_errors": 7,
		"mirror_reconnects":     8,
		"mirror_queued":         9,
		"mirror_queued_bytes":   10,
		"mirror_inflight":       11,
	}
	for key, value := range want {
		gotValue, ok := got[key].(int64)
		if !ok || gotValue != value {
			t.Fatalf("metric %s = %v (%T), want %d", key, got[key], got[key], value)
		}
	}
}
