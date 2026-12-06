// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"testing"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// legacySessionOpStats is a frozen copy of the pre-fix per-session op-stats
// table. loopReader and loopWriter read and wrote this plain map at the same
// time, which is the race the fixed-slot table removes. It is the "before"
// side of the op-stats benchmarks and the reference implementation of the
// stats-semantics test.
type legacySessionOpStats struct {
	opmap map[string]*opStats
	flush struct {
		n    uint
		nano int64
	}
}

func newLegacySessionOpStats() *legacySessionOpStats {
	return &legacySessionOpStats{opmap: make(map[string]*opStats, 16)}
}

func (l *legacySessionOpStats) getOpStats(opstr string) *opStats {
	if l.opmap == nil {
		l.opmap = make(map[string]*opStats, 16)
	}
	e := l.opmap[opstr]
	if e == nil {
		e = &opStats{opstr: opstr}
		l.opmap[opstr] = e
	}
	return e
}

func (l *legacySessionOpStats) incrOpStats(r *Request, t redis.RespType) {
	e := l.getOpStats(r.OpStr)
	e.calls.Incr()
	if d := redis.NowUnixNano() - r.UnixNano; d > 0 {
		e.nsecs.Add(d)
	}
	if t == redis.TypeError && !r.SkipRedisErrorStats {
		e.redis.errors.Incr()
	}
}

func (l *legacySessionOpStats) incrOpFails(r *Request) {
	if r != nil {
		l.getOpStats(r.OpStr).fails.Incr()
	}
}

// flushOpStats is the legacy flush: swap every non-empty cell into the
// process-wide counters and recycle the map at the historical point.
func (l *legacySessionOpStats) flushOpStats() {
	for _, e := range l.opmap {
		if e.calls.Int64() != 0 || e.fails.Int64() != 0 {
			incrOpStats(e)
		}
	}
	l.flush.n++
	if len(l.opmap) <= 32 {
		return
	}
	if (l.flush.n % 16384) == 0 {
		l.opmap = make(map[string]*opStats, 32)
	}
}

// BenchmarkSessionOpStatsHotPath measures the steady-state accounting of one
// known command through the fixed-slot table: the common success path.
func BenchmarkSessionOpStatsHotPath(b *testing.B) {
	defer publishBenchCoarseClock(b)()
	s := &Session{}
	r := &Request{OpStr: "GET", UnixNano: redis.NowUnixNano()}
	s.incrOpStats(r, redis.TypeString)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.incrOpStats(r, redis.TypeString)
	}
}

// BenchmarkSessionOpStatsFailPath measures the failure accounting of one known
// command, the path a QPS rejection or a handle-request error takes.
func BenchmarkSessionOpStatsFailPath(b *testing.B) {
	s := &Session{}
	r := &Request{OpStr: "GET"}
	s.incrOpFails(r, nil)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.incrOpFails(r, nil)
	}
}

// BenchmarkSessionOpStatsOtherName measures a command name outside opTable,
// which takes the session's stats lock.
func BenchmarkSessionOpStatsOtherName(b *testing.B) {
	defer publishBenchCoarseClock(b)()
	s := &Session{}
	r := &Request{OpStr: "MODULE.CMD", UnixNano: redis.NowUnixNano()}
	s.incrOpStats(r, redis.TypeString)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.incrOpStats(r, redis.TypeString)
	}
}

// BenchmarkLegacySessionOpStatsHotPath is the frozen pre-fix hot path.
func BenchmarkLegacySessionOpStatsHotPath(b *testing.B) {
	defer publishBenchCoarseClock(b)()
	l := newLegacySessionOpStats()
	r := &Request{OpStr: "GET", UnixNano: redis.NowUnixNano()}
	l.incrOpStats(r, redis.TypeString)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.incrOpStats(r, redis.TypeString)
	}
}

// BenchmarkLegacySessionOpStatsFailPath is the frozen pre-fix failure path.
func BenchmarkLegacySessionOpStatsFailPath(b *testing.B) {
	l := newLegacySessionOpStats()
	r := &Request{OpStr: "GET"}
	l.incrOpFails(r)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.incrOpFails(r)
	}
}
