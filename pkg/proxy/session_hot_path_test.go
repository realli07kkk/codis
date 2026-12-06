// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

func newTestSession(t *testing.T, id int64) *Session {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() {
		client.Close()
		server.Close()
	})
	return &Session{
		Id:   id,
		Conn: redis.NewConn(client, 1024, 1024),
	}
}

// TestSessionRequestStateIsRaceFree runs the producers that loopReader drives
// against readers that report the session (Session.String, CLIENT LIST). Under
// -race this fails if any of Ops, LastOpUnix, database, authorized or lastOpStr
// stops being atomic.
func TestSessionRequestStateIsRaceFree(t *testing.T) {
	s := newTestSession(t, 7)
	s.stats.opmap = make(map[string]*opStats, 16)

	const rounds = 20000
	var stop atomic.Bool
	var readers sync.WaitGroup
	for i := 0; i < 4; i++ {
		readers.Add(1)
		go func(i int) {
			defer readers.Done()
			for !stop.Load() {
				_ = s.String()
				entry := s.clientListEntry(time.Now())
				if entry.DB < 0 || entry.DB >= 16 {
					t.Errorf("CLIENT LIST db = %d, want [0,16)", entry.DB)
					return
				}
				switch entry.Cmd {
				case "", "GET", "SET", "NULL":
				default:
					t.Errorf("CLIENT LIST cmd = %q", entry.Cmd)
					return
				}
				if entry.User != "default" && entry.User != "" {
					t.Errorf("CLIENT LIST user = %q", entry.User)
					return
				}
				if db := s.getDatabase(); db < 0 || db >= 16 {
					t.Errorf("database = %d, want [0,16)", db)
					return
				}
				_ = s.isAuthorized()
				_ = s.lastOpStr()
				_ = s.Ops.Load()
				_ = s.LastOpUnix.Load()
				_ = i
			}
		}(i)
	}

	before := time.Now().Add(-time.Second).Unix()
	for i := 0; i < rounds; i++ {
		now := redis.NowUnixNano()
		s.recordOperationStart(now)
		s.setLastOpStr(lastOpStrOf(i))
		s.setDatabase(int32(i % 16))
		s.setAuthorized(i%2 == 0)
	}
	stop.Store(true)
	readers.Wait()

	if got := s.Ops.Load(); got != rounds {
		t.Fatalf("Ops = %d, want %d", got, rounds)
	}
	if got := s.LastOpUnix.Load(); got < before || got > time.Now().Unix() {
		t.Fatalf("LastOpUnix = %d, want around %d", got, time.Now().Unix())
	}
	if got := s.getDatabase(); got != int32((rounds-1)%16) {
		t.Fatalf("database = %d", got)
	}
	if got := s.isAuthorized(); got != ((rounds-1)%2 == 0) {
		t.Fatalf("authorized = %v", got)
	}
	if got := s.lastOpStr(); got != lastOpStrOf(rounds-1) {
		t.Fatalf("lastOpStr = %q, want %q", got, lastOpStrOf(rounds-1))
	}
}

// lastOpStrOf is the command the concurrency test publishes for round i.
func lastOpStrOf(i int) string {
	if i%3 == 1 {
		return "SET"
	}
	return "GET"
}

// TestLastOpStrRenderingUnchanged checks the CLIENT LIST command column and the
// whole CLIENT LIST line byte for byte, including the "NULL" fallback.
func TestLastOpStrRenderingUnchanged(t *testing.T) {
	// Frozen copy of the pre-P1 rendering: the command name, or NULL.
	legacyCmd := func(lastOpStr string) string {
		cmd := "NULL"
		if lastOpStr != "" {
			cmd = lastOpStr
		}
		return cmd
	}

	for _, opstr := range []string{"", "GET", "SET", "SLOTSMAPPING", "FOO", "SLOTSMGRTTAGONE-ASYNC"} {
		s := newTestSession(t, 7)
		if opstr != "" {
			s.setLastOpStr(opstr)
		}
		s.setDatabase(0)
		now := time.Now()
		s.CreateUnix = now.Unix()
		s.LastOpUnix.Store(now.Unix())

		entry := s.clientListEntry(now)
		if want := legacyCmd(opstr); entry.Cmd != want {
			t.Fatalf("cmd = %q for lastOpStr %q, want %q", entry.Cmd, opstr, want)
		}
		want := "id=7 addr=pipe laddr=pipe name= age=0 idle=0 flags=N db=0 sub=0 psub=0 ssub=0 " +
			"multi=-1 qbuf=0 qbuf-free=0 obl=0 oll=0 omem=0 events=r cmd=" + legacyCmd(opstr) +
			" user=default redir=-1 resp=2\n"
		if got := string(formatClientList([]clientListEntry{entry})); got != want {
			t.Fatalf("CLIENT LIST line for lastOpStr %q:\n got %q\nwant %q", opstr, got, want)
		}
	}
}

// TestSessionStringUnchanged keeps the session JSON of the session log and of
// the admin endpoints byte-identical.
func TestSessionStringUnchanged(t *testing.T) {
	s := newTestSession(t, 1)
	s.Ops.Store(3)
	s.CreateUnix = 100
	s.LastOpUnix.Store(200)
	if got, want := s.String(), `{"ops":3,"create":100,"lastop":200,"remote":"pipe"}`; got != want {
		t.Fatalf("Session.String() = %s, want %s", got, want)
	}
	// lastop stays omitted until the first request, exactly as before.
	empty := newTestSession(t, 1)
	empty.CreateUnix = 100
	if got, want := empty.String(), `{"ops":0,"create":100,"remote":"pipe"}`; got != want {
		t.Fatalf("Session.String() = %s, want %s", got, want)
	}
}

// TestLastOpStrIsInterned proves the published pointer is stable per command,
// so setLastOpStr does not allocate a new string header on every request.
func TestLastOpStrIsInterned(t *testing.T) {
	s := newTestSession(t, 1)
	s.setLastOpStr("GET")
	first := s.lastOp.Load()
	if first == nil || *first != "GET" {
		t.Fatalf("published lastOp = %v", first)
	}
	s.setLastOpStr("GET")
	if got := s.lastOp.Load(); got != first {
		t.Fatal("re-publishing the same command replaced the interned pointer")
	}
	s.setLastOpStr("FOO")
	if got := s.lastOpStr(); got != "FOO" {
		t.Fatalf("lastOpStr = %q, want FOO", got)
	}
	s.setLastOpStr("GET")
	if got := s.lastOp.Load(); got != first {
		t.Fatal("interned pointer changed for GET")
	}
}

// TestSessionPipelineEndToEnd drives a real Session (loopReader + loopWriter)
// over a socket: request accounting, the CLIENT LIST rendering, multi-DB
// routing and the global op stats must keep working with the coarse clock and
// the lock-free session fields.
func TestSessionPipelineEndToEnd(t *testing.T) {
	router := newSlotMappingTestRouter(t)
	router.config.BackendNumberDatabases = 2
	router.Start()

	client, server := net.Pipe()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	session := NewSession(server, router.config)
	session.Start(router)
	defer session.CloseWithError(nil)

	c := redis.NewConn(client, 4096, 4096)
	call := func(args ...string) *redis.Resp {
		t.Helper()
		multi := make([]*redis.Resp, len(args))
		for i, arg := range args {
			multi[i] = redis.NewBulkBytes([]byte(arg))
		}
		if err := c.EncodeMultiBulk(multi, true); err != nil {
			t.Fatalf("encode %v: %v", args, err)
		}
		resp, err := c.Decode()
		if err != nil {
			t.Fatalf("decode %v: %v", args, err)
		}
		return resp
	}

	const rounds = 8
	for i := 0; i < rounds; i++ {
		if resp := call("SLOTSMAPPING", "0"); !resp.IsArray() {
			t.Fatalf("SLOTSMAPPING 0 resp = %s %q", resp.Type, resp.Value)
		}
	}
	if resp := call("SELECT", "1"); !resp.IsString() || string(resp.Value) != "OK" {
		t.Fatalf("SELECT 1 resp = %s %q", resp.Type, resp.Value)
	}
	if resp := call("SLOTSMAPPING"); !resp.IsArray() {
		t.Fatalf("SLOTSMAPPING resp = %s %q", resp.Type, resp.Value)
	}
	resp := call("CLIENT", "LIST")
	if !resp.IsBulkBytes() {
		t.Fatalf("CLIENT LIST resp = %s %q", resp.Type, resp.Value)
	}
	var entry map[string]string
	for _, e := range parseClientList(resp.Value) {
		if e["id"] == strconv.FormatInt(session.Id, 10) {
			entry = e
		}
	}
	if entry == nil {
		t.Fatalf("CLIENT LIST did not include session %d: %q", session.Id, resp.Value)
	}
	if entry["cmd"] != "CLIENT" {
		t.Fatalf("CLIENT LIST cmd = %q, want CLIENT", entry["cmd"])
	}
	if entry["db"] != "1" {
		t.Fatalf("CLIENT LIST db = %q, want 1 after SELECT 1", entry["db"])
	}

	// Ops and LastOpUnix are now atomic fields; they must count exactly the
	// commands loopReader decoded.
	const commands = rounds + 3
	if got := session.Ops.Load(); got != commands {
		t.Fatalf("session ops = %d, want %d", got, commands)
	}
	if last := session.LastOpUnix.Load(); last < time.Now().Add(-time.Second).Unix() || last > time.Now().Unix() {
		t.Fatalf("session last op = %d, want the current second", last)
	}

	// The process-wide stats are published by a flush that is throttled to one
	// per 100ms. Keep the session busy across a throttle window so its counters
	// reach the global table, then check the duration stayed non-negative: it
	// is now derived from the coarse clock.
	for i := 0; i < 3; i++ {
		time.Sleep(120 * time.Millisecond)
		if resp := call("SLOTSMAPPING", "0"); !resp.IsArray() {
			t.Fatalf("SLOTSMAPPING 0 resp = %s %q", resp.Type, resp.Value)
		}
	}
	var stat *OpStats
	for _, s := range GetOpStatsAll() {
		if s.OpStr == "SLOTSMAPPING" {
			stat = s
		}
	}
	if stat == nil {
		t.Fatal("no SLOTSMAPPING entry in the process-wide op stats")
	}
	if stat.Calls < rounds+1 {
		t.Fatalf("SLOTSMAPPING calls = %d, want >= %d", stat.Calls, rounds+1)
	}
	if stat.Usecs < 0 || stat.UsecsPercall < 0 {
		t.Fatalf("SLOTSMAPPING usecs = %d percall = %d, want >= 0", stat.Usecs, stat.UsecsPercall)
	}
}

// legacySessionRequestState is the pre-P1 per-request session bookkeeping: it
// takes the session lock four times and reads the clock twice. It is the
// frozen "before" side of the per-request benchmarks.
type legacySessionRequestState struct {
	mu sync.RWMutex

	ops        int64
	lastOpUnix int64
	lastOpStr  string
	database   int32
	authorized bool
}

func (l *legacySessionRequestState) begin(opstr string) (start int64, db int32, authorized bool) {
	now := time.Now()
	start = now.UnixNano()

	l.mu.Lock() // recordOperationStart
	l.lastOpUnix = now.Unix()
	l.ops++
	l.mu.Unlock()

	l.mu.Lock() // setLastOpStr
	l.lastOpStr = opstr
	l.mu.Unlock()

	l.mu.RLock() // getDatabase
	db = l.database
	l.mu.RUnlock()

	l.mu.RLock() // isAuthorized
	authorized = l.authorized
	l.mu.RUnlock()
	return start, db, authorized
}

func (l *legacySessionRequestState) duration(start int64) int64 {
	return time.Now().UnixNano() - start
}

func BenchmarkLegacySessionRequestState(b *testing.B) {
	var l legacySessionRequestState
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		start, db, authorized := l.begin("GET")
		if db != 0 || authorized {
			b.Fatal("unexpected state")
		}
		_ = l.duration(start)
	}
}

// publishBenchCoarseClock publishes a coarse clock sample for the duration of a
// benchmark, so the "after" side measures the production path (atomic reads)
// instead of the time.Now() fallback.
func publishBenchCoarseClock(b *testing.B) func() {
	b.Helper()
	sample := &redis.CoarseClockSample{}
	sample.Set(time.Now())
	redis.PublishCoarseClock(sample)
	return func() { redis.PublishCoarseClock(nil) }
}

func BenchmarkSessionRequestState(b *testing.B) {
	defer publishBenchCoarseClock(b)()
	s := &Session{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now := redis.NowUnixNano()
		s.recordOperationStart(now)
		s.setLastOpStr("GET")
		if db := s.getDatabase(); db != 0 {
			b.Fatal("unexpected state")
		}
		if s.isAuthorized() {
			b.Fatal("unexpected state")
		}
		_ = redis.NowUnixNano() - now
	}
}

func BenchmarkSessionRequestStateAlternatingOps(b *testing.B) {
	defer publishBenchCoarseClock(b)()
	s := &Session{}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		now := redis.NowUnixNano()
		s.recordOperationStart(now)
		if i%2 == 0 {
			s.setLastOpStr("GET")
		} else {
			s.setLastOpStr("SET")
		}
		_ = s.getDatabase()
		_ = s.isAuthorized()
		_ = redis.NowUnixNano() - now
	}
}

func BenchmarkLegacySessionRequestStateAlternatingOps(b *testing.B) {
	var l legacySessionRequestState
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		opstr := "GET"
		if i%2 != 0 {
			opstr = "SET"
		}
		start, _, _ := l.begin(opstr)
		_ = l.duration(start)
	}
}
