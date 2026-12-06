// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// opStatCounters is the part of one per-command stats entry these tests compare.
type opStatCounters struct {
	calls        int64
	fails        int64
	redisErrType int64
}

// snapshotOpStats returns the process-wide counters of names. A name without an
// entry is reported as all-zero, so a snapshot can be compared with an
// expectation that mentions such a name.
func snapshotOpStats(names []string) map[string]opStatCounters {
	got := make(map[string]opStatCounters, len(names))
	for _, name := range names {
		got[name] = opStatCounters{}
	}
	for _, s := range GetOpStatsAll() {
		if _, ok := got[s.OpStr]; ok {
			got[s.OpStr] = opStatCounters{s.Calls, s.Fails, s.RedisErrType}
		}
	}
	return got
}

// settledOpStats returns the process-wide counters of names, the total op count
// and the total failure count once they have stopped moving. A flush still in
// flight from a session of an earlier test must not be mistaken for this
// test's work.
func settledOpStats(t *testing.T, names []string) (map[string]opStatCounters, int64, int64) {
	t.Helper()
	prev, total, fails := snapshotOpStats(names), OpTotal(), OpFails()
	deadline := time.Now().Add(5 * time.Second)
	for {
		time.Sleep(20 * time.Millisecond)
		cur, curTotal, curFails := snapshotOpStats(names), OpTotal(), OpFails()
		if maps.Equal(prev, cur) && total == curTotal && fails == curFails {
			return cur, curTotal, curFails
		}
		if time.Now().After(deadline) {
			t.Fatalf("op stats did not settle: %v/%d/%d -> %v/%d/%d", prev, total, fails, cur, curTotal, curFails)
		}
		prev, total, fails = cur, curTotal, curFails
	}
}

// diffOpStatCounters subtracts the earlier snapshot from the later one.
func diffOpStatCounters(after, before map[string]opStatCounters) map[string]opStatCounters {
	delta := make(map[string]opStatCounters, len(after))
	for name, a := range after {
		b := before[name]
		delta[name] = opStatCounters{
			calls:        a.calls - b.calls,
			fails:        a.fails - b.fails,
			redisErrType: a.redisErrType - b.redisErrType,
		}
	}
	return delta
}

// TestSessionOpStatsConcurrentReaderWriter is the regression test for the
// per-session op-stats race. loopReader records failed requests (incrOpFails:
// the QPS-rejection and handle-request error paths) while loopWriter records
// replies (incrOpStats) and flushes the session counters, so the two goroutines
// of one session touch the same op-stats table at the same time.
//
// The test is also the exactness check: every increment the two goroutines make
// must land in exactly one counter, so a cell that lost or double-counted an
// update fails here. Known commands (fixed slots), a name outside opTable (the
// mutex-guarded fallback) and the empty name a rejected frame carries are all
// covered.
func TestSessionOpStatsConcurrentReaderWriter(t *testing.T) {
	defer ResetStats()

	var names = []string{"GET", "SET", "DEL", "MGET", "PING", "", "OPSRACE.OTHER"}
	before, totalBefore, failsBefore := settledOpStats(t, names)

	s := &Session{Id: 1}
	const rounds = 20000

	// Each goroutine fills its own expectation and they are merged after the
	// wait, so the test itself takes no shared mutable state.
	var readerWant, writerWant = make(map[string]opStatCounters), make(map[string]opStatCounters)
	var wantTotal, wantSessionFails int64
	var readerWG, writerWG sync.WaitGroup

	readerWG.Add(1)
	go func() {
		defer readerWG.Done()
		for i := 0; i < rounds; i++ {
			if i%512 == 0 {
				// The session-wide failure counter: no per-command cell.
				s.incrOpFails(nil, ErrTooManyPipelinedRequests)
				wantSessionFails++
				continue
			}
			op := names[i%len(names)]
			s.incrOpFails(&Request{OpStr: op}, nil)
			c := readerWant[op]
			c.fails++
			readerWant[op] = c
		}
	}()

	writerWG.Add(1)
	go func() {
		defer writerWG.Done()
		for i := 0; i < rounds; i++ {
			op := names[(i+1)%len(names)]
			r := &Request{OpStr: op, UnixNano: redis.NowUnixNano()}
			s.incrOpTotal()
			wantTotal++
			c := writerWant[op]
			c.calls++
			switch i % 8 {
			case 0:
				// A QPS rejection is answered with an error frame that must not
				// count as a Redis error type.
				r.SkipRedisErrorStats = true
				s.incrOpStats(r, redis.TypeError)
			case 1:
				s.incrOpStats(r, redis.TypeError)
				c.redisErrType++
			default:
				s.incrOpStats(r, redis.TypeString)
			}
			writerWant[op] = c

			if i%1024 == 0 {
				// The flush walks the table while the reader is recording
				// failures: the other half of the pre-fix race.
				s.flushOpStats(true)
			}
		}
	}()

	readerWG.Wait()
	writerWG.Wait()
	s.flushOpStats(true)

	var want = make(map[string]opStatCounters, len(names))
	for _, op := range names {
		want[op] = opStatCounters{
			calls:        writerWant[op].calls,
			fails:        readerWant[op].fails,
			redisErrType: writerWant[op].redisErrType,
		}
	}

	after, totalAfter, failsAfter := settledOpStats(t, names)
	if delta := diffOpStatCounters(after, before); !maps.Equal(delta, want) {
		t.Fatalf("per-command counters = %v, want %v", delta, want)
	}
	if got := totalAfter - totalBefore; got != wantTotal {
		t.Fatalf("op total = %d, want %d", got, wantTotal)
	}
	var wantFails = wantSessionFails
	for _, c := range want {
		wantFails += c.fails
	}
	if got := failsAfter - failsBefore; got != wantFails {
		t.Fatalf("op fails = %d, want %d", got, wantFails)
	}
}

// TestSessionOpStatsConcurrentNewCommands drives both goroutines with command
// names neither of them has seen yet, so every request creates a cell. Before
// the fix this was a concurrent map write on a plain map, which the runtime and
// the race detector both report, and it must still count every command exactly
// once.
func TestSessionOpStatsConcurrentNewCommands(t *testing.T) {
	defer ResetStats()
	ResetStats()

	s := &Session{Id: 2}
	const rounds = 2000
	var wg sync.WaitGroup

	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < rounds; i++ {
			s.incrOpFails(&Request{OpStr: fmt.Sprintf("OPSRACE.R%d", i)}, nil)
		}
	}()
	go func() {
		defer wg.Done()
		base := redis.NowUnixNano()
		for i := 0; i < rounds; i++ {
			s.incrOpStats(&Request{OpStr: fmt.Sprintf("OPSRACE.W%d", i), UnixNano: base}, redis.TypeString)
		}
	}()
	wg.Wait()
	s.flushOpStats(true)

	got := make(map[string]opStatCounters, 2*rounds)
	for _, st := range GetOpStatsAll() {
		got[st.OpStr] = opStatCounters{st.Calls, st.Fails, st.RedisErrType}
	}
	for i := 0; i < rounds; i++ {
		if c := got[fmt.Sprintf("OPSRACE.R%d", i)]; c != (opStatCounters{fails: 1}) {
			t.Fatalf("reader command %d counters = %+v, want exactly one failure", i, c)
		}
		if c := got[fmt.Sprintf("OPSRACE.W%d", i)]; c != (opStatCounters{calls: 1}) {
			t.Fatalf("writer command %d counters = %+v, want exactly one call", i, c)
		}
	}
}

// TestSessionOpStatsQPSRejectionEndToEnd runs the real legacy engine (loopReader
// plus loopWriter over a socket) with a QPS limit that rejects almost every
// request, so the reader records a failure while the writer records the reply
// of the same session.
func TestSessionOpStatsQPSRejectionEndToEnd(t *testing.T) {
	backend := rawMatrixBackend(t)
	router := newTestRouterWith(t, backend.Addr(), func(c *Config) { c.ProxyQPSLimit = 1 })
	w := newWireSession(t, router, nil)

	// Burst 1: one known command, so the fixed slots carry the traffic. The
	// limiter is the ground truth for how many requests the reader rejected.
	const burst = 64
	var payload bytes.Buffer
	for i := 0; i < burst; i++ {
		payload.Write(rawRespCommand("APPEND", "k", "v"))
	}
	lim := router.qpsLimiter.Stats()
	w.send(payload.Bytes())
	w.readN(burst)
	lim2 := router.qpsLimiter.Stats()

	var rejected = lim2.Rejected - lim.Rejected
	if rejected == 0 {
		t.Fatal("the burst produced no QPS rejection, so the failing path was not covered")
	}
	got := waitOpStats(t, w.session, []string{"APPEND"}, func(g map[string]opStatCounters) bool {
		return g["APPEND"].calls == burst
	})
	if want := (opStatCounters{calls: burst, fails: rejected}); got["APPEND"] != want {
		t.Fatalf("APPEND counters = %+v, want %+v", got["APPEND"], want)
	}

	// Burst 2: names outside opTable. Both goroutines create the cell of every
	// one of them, which is the concurrent-insert half of the pre-fix race.
	const other = 16
	var otherNames = make([]string, other)
	payload.Reset()
	lim = router.qpsLimiter.Stats()
	for i := 0; i < other; i++ {
		otherNames[i] = fmt.Sprintf("OPSRACE.E2E%d", i)
		payload.Write(rawRespCommand(otherNames[i], "k"))
	}
	if _, ok := opTable[otherNames[0]]; ok {
		t.Fatalf("%s must stay outside opTable for this test", otherNames[0])
	}
	w.send(payload.Bytes())
	w.readN(other)
	lim2 = router.qpsLimiter.Stats()

	got = waitOpStats(t, w.session, otherNames, func(g map[string]opStatCounters) bool {
		for _, name := range otherNames {
			if g[name].calls != 1 {
				return false
			}
		}
		return true
	})
	var gotFails, wantFails = int64(0), lim2.Rejected - lim.Rejected
	for _, name := range otherNames {
		c := got[name]
		if c.fails > 1 || c.redisErrType != 0 {
			t.Fatalf("%s counters = %+v, want at most one failure and no redis error type", name, c)
		}
		gotFails += c.fails
	}
	if gotFails != wantFails {
		t.Fatalf("rejected commands = %d, want %d (counters %v)", gotFails, wantFails, got)
	}
}

// waitOpStats drives the session flush until the process-wide counters of names
// satisfy ok, and returns them. A reply is written to the client before its
// accounting, so the client can observe the last reply slightly before
// loopWriter records it; flushing is exactly what loopWriter does when it
// drains the queue.
func waitOpStats(t *testing.T, s *Session, names []string, ok func(map[string]opStatCounters) bool) map[string]opStatCounters {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.flushOpStats(true)
		got := snapshotOpStats(names)
		if ok(got) {
			return got
		}
		if time.Now().After(deadline) {
			t.Fatalf("op stats = %v, wanted condition never became true", got)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestSessionOpStatsSemanticsMatchLegacy replays one command sequence through
// the fixed-slot table and the frozen legacy map and compares the whole
// process-wide snapshot, JSON shape included: calls, usecs, usecs_percall,
// fails and redis_errtype must keep their meaning, and names outside opTable
// (including the empty name) must keep their own entry.
func TestSessionOpStatsSemanticsMatchLegacy(t *testing.T) {
	defer ResetStats()

	// A start time in the future keeps the derived duration non-positive, so
	// neither implementation credits any response time and the comparison is
	// deterministic.
	future := redis.NowUnixNano() + (1 << 40)
	type step struct {
		opstr string
		typ   redis.RespType
		skip  bool
	}
	var steps = []step{
		{"GET", redis.TypeString, false},
		{"GET", redis.TypeError, false},
		{"GET", redis.TypeError, true},
		{"SET", redis.TypeString, false},
		{"SET", redis.TypeError, true},
		{"SET", redis.TypeError, false},
		{"OPSRACE.MODULE", redis.TypeString, false},
		{"OPSRACE.MODULE", redis.TypeError, false},
		{"", redis.TypeError, false},
	}

	ResetStats()
	s := &Session{}
	for _, st := range steps {
		r := &Request{OpStr: st.opstr, UnixNano: future, SkipRedisErrorStats: st.skip}
		s.incrOpStats(r, st.typ)
	}
	s.incrOpFails(&Request{OpStr: "GET"}, nil)
	s.incrOpFails(&Request{OpStr: "OPSRACE.MODULE"}, nil)
	s.incrOpFails(nil, nil)
	s.incrOpTotal()
	s.flushOpStats(true)
	fixed, err := json.Marshal(GetOpStatsAll())
	if err != nil {
		t.Fatal(err)
	}
	fixedFails, fixedTotal := OpFails(), OpTotal()

	ResetStats()
	l := newLegacySessionOpStats()
	for _, st := range steps {
		r := &Request{OpStr: st.opstr, UnixNano: future, SkipRedisErrorStats: st.skip}
		l.incrOpStats(r, st.typ)
	}
	l.incrOpFails(&Request{OpStr: "GET"})
	l.incrOpFails(&Request{OpStr: "OPSRACE.MODULE"})
	incrOpFails(1)
	incrOpTotal(1)
	l.flushOpStats()
	legacy, err := json.Marshal(GetOpStatsAll())
	if err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(fixed, legacy) {
		t.Fatalf("op stats differ from the legacy rendering:\n fixed %s\nlegacy %s", fixed, legacy)
	}
	if fixedFails != OpFails() || fixedTotal != OpTotal() {
		t.Fatalf("global totals differ: fails %d/%d total %d/%d",
			fixedFails, OpFails(), fixedTotal, OpTotal())
	}
	if !strings.Contains(string(fixed), `"opstr":"GET"`) {
		t.Fatalf("rendered stats are missing GET: %s", fixed)
	}
}

// TestSessionOpStatsRecycleKeepsCounters pins the legacy recycle point: a
// session that touched more than 32 commands drops the idle part of its
// growable table every 16384 flushes, and recycling never discards a counter.
func TestSessionOpStatsRecycleKeepsCounters(t *testing.T) {
	defer ResetStats()
	ResetStats()

	s := &Session{}
	const names = 40
	for i := 0; i < names; i++ {
		s.incrOpFails(&Request{OpStr: fmt.Sprintf("OPSRACE.RECYCLE%d", i)}, nil)
	}
	if got := len(s.stats.opmap); got != names {
		t.Fatalf("tracked commands = %d, want %d", got, names)
	}

	for i := 0; i < 16384; i++ {
		s.flushOpStats(true)
	}
	if got := len(s.stats.opmap); got != 0 {
		t.Fatalf("idle commands after the recycle = %d, want 0", got)
	}

	var got int64
	for _, st := range GetOpStatsAll() {
		if strings.HasPrefix(st.OpStr, "OPSRACE.RECYCLE") {
			got += st.Fails
		}
	}
	if got != names {
		t.Fatalf("failure counters after the recycle = %d, want %d", got, names)
	}
}
