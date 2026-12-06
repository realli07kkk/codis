// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// legacyMirrorDenied is the pre-P5 denylist scan. It is the reference the
// FlagMirrorDeny bit path must match for every possible command name.
func legacyMirrorDenied(opstr string) bool {
	for _, deny := range mirrorDeniedOps {
		if len(opstr) == len(deny) && strings.EqualFold(opstr, deny) {
			return true
		}
	}
	return false
}

// legacyMirrorOps is the pre-P5 per-command counter map guarded by one mutex.
type legacyMirrorOps struct {
	mu    sync.Mutex
	opmap map[string]*atomic.Int64
}

func newLegacyMirrorOps() *legacyMirrorOps {
	return &legacyMirrorOps{opmap: make(map[string]*atomic.Int64)}
}

func (l *legacyMirrorOps) recordOp(opstr string) {
	if opstr == "" {
		opstr = mirrorOtherOp
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if c := l.opmap[opstr]; c != nil {
		c.Add(1)
		return
	}
	if opstr != mirrorOtherOp {
		realOps := len(l.opmap)
		if _, ok := l.opmap[mirrorOtherOp]; ok {
			realOps--
		}
		if realOps >= mirrorMaxOps {
			opstr = mirrorOtherOp
		}
	}
	c := l.opmap[opstr]
	if c == nil {
		c = new(atomic.Int64)
		l.opmap[opstr] = c
	}
	c.Add(1)
}

func (l *legacyMirrorOps) entries() []*MirrorOpStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]*MirrorOpStats, 0, len(l.opmap))
	for opstr, c := range l.opmap {
		out = append(out, &MirrorOpStats{OpStr: opstr, Calls: c.Load()})
	}
	slices.SortFunc(out, func(a, b *MirrorOpStats) int {
		return strings.Compare(a.OpStr, b.OpStr)
	})
	return out
}

// TestMirrorDenyDecisionsMatchLegacyForEveryKnownCommand compares the O(1) bit
// decision with the old map-scan for the whole known-command table.
func TestMirrorDenyDecisionsMatchLegacyForEveryKnownCommand(t *testing.T) {
	if len(mirrorKnownOps) < 100 {
		t.Fatalf("known command table has only %d entries", len(mirrorKnownOps))
	}
	denied := 0
	for _, name := range mirrorKnownOps {
		info := opTable[name]
		want := legacyMirrorDenied(name)
		if want {
			denied++
		}
		if gotBit := info.Flag&FlagMirrorDeny != 0; gotBit != want {
			t.Fatalf("%s: FlagMirrorDeny = %t, legacy denied = %t (flag=%d)", name, gotBit, want, info.Flag)
		}
		if _, got := mirrorDenied(name, info.Flag); got != want {
			t.Fatalf("%s: mirrorDenied = %t, legacy = %t", name, got, want)
		}
		if _, got := mirrorDenied(strings.ToLower(name), info.Flag); got != want {
			t.Fatalf("%s: mirrorDenied(lower) = %t, legacy = %t", strings.ToLower(name), got, want)
		}
	}
	if denied == 0 {
		t.Fatal("no known command is denied; the denylist lookup found nothing")
	}
}

func TestMirrorDenyDecisionsMatchLegacyForUnknownCommands(t *testing.T) {
	for _, name := range mirrorDeniedOps {
		if _, got := mirrorDenied(name, FlagMayWrite); !got {
			t.Fatalf("%s: unknown-command slow path did not deny", name)
		}
		if _, got := mirrorDenied(strings.ToLower(name), FlagMayWrite); !got {
			t.Fatalf("%s: slow path is case sensitive", strings.ToLower(name))
		}
	}
	for _, name := range []string{"", "XUNKNOWN", "SET", "get", "SETX", "BLMOVE2", "WAITX"} {
		if _, got := mirrorDenied(name, FlagMayWrite); got {
			t.Fatalf("%q was denied", name)
		}
	}
}

// TestMirrorDenyDecisionsMatchRealOpFlags runs the denylist through getOpInfo,
// which is what a real session request carries, so the bit path is exercised
// with production flags.
func TestMirrorDenyDecisionsMatchRealOpFlags(t *testing.T) {
	for _, deny := range mirrorDeniedOps {
		opstr, flag, err := getOpInfo(redisMultiBulk(strings.ToLower(deny)))
		if err != nil {
			t.Fatalf("%s: %v", deny, err)
		}
		if _, got := mirrorDenied(opstr, flag); !got {
			t.Fatalf("%s (opstr=%s flag=%d) was not denied", deny, opstr, flag)
		}
	}
	for _, name := range []string{"set", "get", "xadd", "phset", "del", "incr"} {
		opstr, flag, err := getOpInfo(redisMultiBulk(name, "k", "v"))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, got := mirrorDenied(opstr, flag); got {
			t.Fatalf("%s (opstr=%s flag=%d) was denied", name, opstr, flag)
		}
	}
}

// TestMirrorRecordOpMatchesLegacyMap drives the fixed counter array and the
// old map-with-mutex with the same sequence and compares the reported stats.
func TestMirrorRecordOpMatchesLegacyMap(t *testing.T) {
	sink := newMirrorSink(nil)
	legacy := newLegacyMirrorOps()

	record := func(opstr string) {
		info, denied := mirrorDenied(opstr, opTable[opstr].Flag)
		if denied {
			return
		}
		sink.recordOp(opstr, info)
		legacy.recordOp(opstr)
	}

	for i := 0; i < 50; i++ {
		for _, name := range []string{"SET", "GET", "INCR", "XADD", "PHSET", "DEL"} {
			record(name)
		}
	}
	for i := 0; i < 40; i++ {
		record(fmt.Sprintf("XOP%03d", i))
	}
	record("")
	record("blmove") // unknown and lower case: getOpInfo would upper-case it

	got, want := sink.Stats(true).Cmd, legacy.entries()
	if len(got) != len(want) {
		t.Fatalf("cmd entries = %d, legacy = %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if got[i].OpStr != want[i].OpStr || got[i].Calls != want[i].Calls {
			t.Fatalf("cmd[%d] = %+v, legacy = %+v", i, got[i], want[i])
		}
	}
}

// TestMirrorRecordOpCapMatchesLegacy keeps the historical mirrorMaxOps cap
// (known slots and unknown names share one budget) byte for byte.
func TestMirrorRecordOpCapMatchesLegacy(t *testing.T) {
	sink := newMirrorSink(nil)
	legacy := newLegacyMirrorOps()
	record := func(opstr string) {
		info, _ := mirrorDenied(opstr, opTable[opstr].Flag)
		sink.recordOp(opstr, info)
		legacy.recordOp(opstr)
	}

	for _, name := range []string{"SET", "GET", "INCR", "DEL"} {
		record(name)
	}
	for i := 0; i < 400; i++ {
		record(fmt.Sprintf("XOP%03d", i))
	}

	got, want := sink.Stats(true).Cmd, legacy.entries()
	if len(got) != len(want) {
		t.Fatalf("cmd entries = %d, legacy = %d", len(got), len(want))
	}
	for i := range want {
		if got[i].OpStr != want[i].OpStr || got[i].Calls != want[i].Calls {
			t.Fatalf("cmd[%d] = %+v, legacy = %+v", i, got[i], want[i])
		}
	}
	if mirrorCmdCalls(sink.Stats(true), mirrorOtherOp) == 0 {
		t.Fatal("cap did not merge overflow names into <OTHER>")
	}
}

func TestMirrorRecordOpResetClearsFixedSlots(t *testing.T) {
	sink := newMirrorSink(nil)
	info, _ := mirrorDenied("SET", FlagWrite)
	for i := 0; i < 5; i++ {
		sink.recordOp("SET", info)
	}
	sink.recordOp("XOP", nil)
	if stats := sink.Stats(true); len(stats.Cmd) != 2 {
		t.Fatalf("cmd before reset = %v", stats.Cmd)
	}
	sink.ResetStats()
	if stats := sink.Stats(true); len(stats.Cmd) != 0 {
		t.Fatalf("cmd after reset = %v", stats.Cmd)
	}
	// The fixed slots still work after a reset.
	getInfo, _ := mirrorDenied("GET", FlagWrite)
	sink.recordOp("GET", getInfo)
	if calls := mirrorCmdCalls(sink.Stats(true), "GET"); calls != 1 {
		t.Fatalf("GET calls = %d, want 1", calls)
	}
}

func TestMirrorConnBuffersAre128KB(t *testing.T) {
	if mirrorConnReadBuffer != 128*1024 {
		t.Fatalf("mirrorConnReadBuffer = %d, want %d", mirrorConnReadBuffer, 128*1024)
	}
	if mirrorConnWriteBuffer != 128*1024 {
		t.Fatalf("mirrorConnWriteBuffer = %d, want %d", mirrorConnWriteBuffer, 128*1024)
	}
}

func TestMirrorRecordOpConcurrent(t *testing.T) {
	sink := newMirrorSink(nil)

	const goroutines = 8
	const iterations = 500
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				info, denied := mirrorDenied("SET", FlagWrite)
				if denied {
					t.Error("SET was denied")
					return
				}
				sink.recordOp("SET", info)

				if _, denied := mirrorDenied("BLMOVE", FlagMayWrite); !denied {
					t.Error("BLMOVE was not denied")
					return
				}
				if _, denied := mirrorDenied("XOP", FlagMayWrite); denied {
					t.Error("unknown command was denied")
					return
				}
				sink.recordOp(fmt.Sprintf("XOP%d", j%16), nil)
			}
		}()
	}
	wg.Wait()

	stats := sink.Stats(true)
	if calls := mirrorCmdCalls(stats, "SET"); calls != goroutines*iterations {
		t.Fatalf("SET calls = %d, want %d", calls, goroutines*iterations)
	}
	if calls := mirrorCmdCalls(stats, mirrorOtherOp); calls != 0 {
		t.Fatalf("<OTHER> calls = %d, want 0", calls)
	}
}
