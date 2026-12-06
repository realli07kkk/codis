package status

import (
	"runtime"
	"sync"
	"testing"
)

// The benchmark compares the sharded atomic counters with a frozen copy of the
// pre-K1 implementation: every Add allocated a closure and pushed it into a
// single global channel drained by one goroutine.

var legacyBench = struct {
	once sync.Once
	ch   chan func()
	stat *Stat
}{
	ch: make(chan func(), 1000),
}

func startLegacyBenchPipeline() {
	legacyBench.once.Do(func() {
		legacyBench.stat = &Stat{PerCmdEntriesCount: make(map[string]EntryCount)}
		go func() {
			for f := range legacyBench.ch {
				f()
			}
		}()
	})
}

func legacyAddReadCount(cmd string) {
	legacyBench.ch <- func() {
		cmdEntryCount, ok := legacyBench.stat.PerCmdEntriesCount[cmd]
		if !ok {
			cmdEntryCount = EntryCount{}
			legacyBench.stat.PerCmdEntriesCount[cmd] = cmdEntryCount
		}
		legacyBench.stat.TotalEntriesCount.ReadCount += 1
		cmdEntryCount.ReadCount += 1
		legacyBench.stat.PerCmdEntriesCount[cmd] = cmdEntryCount
	}
}

func legacyAddWriteCount(cmd string) {
	legacyBench.ch <- func() {
		cmdEntryCount, ok := legacyBench.stat.PerCmdEntriesCount[cmd]
		if !ok {
			cmdEntryCount = EntryCount{}
			legacyBench.stat.PerCmdEntriesCount[cmd] = cmdEntryCount
		}
		legacyBench.stat.TotalEntriesCount.WriteCount += 1
		cmdEntryCount.WriteCount += 1
		legacyBench.stat.PerCmdEntriesCount[cmd] = cmdEntryCount
	}
}

func BenchmarkAddReadCount(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		AddReadCount("SET")
	}
}

func BenchmarkAddWriteCount(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		AddWriteCount("RESTORE")
	}
}

func BenchmarkAddReadCountUnknown(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		AddReadCount("BENCH-UNKNOWN-CMD")
	}
}

func BenchmarkAddReadCountParallel(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			AddReadCount("SET")
		}
	})
}

func BenchmarkAddWriteCountParallel(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			AddWriteCount("RESTORE")
		}
	})
}

func BenchmarkAddReadCountParallelUnknown(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			AddReadCount("BENCH-UNKNOWN-CMD")
		}
	})
}

// BenchmarkAddReadCountParallelSharded spreads each worker over a distinct
// slice of the fixed table, like real traffic where different shards migrate
// different key spaces. It splits b.N up front instead of using b.RunParallel,
// whose shared iteration counter would dominate the measurement of a ~8ns
// operation and hide the scaling. The legacy pipeline is command agnostic, so
// its sharded run costs the same as BenchmarkLegacyAddReadCountParallel.
func BenchmarkAddReadCountParallelSharded(b *testing.B) {
	benchAddReadCountParallelSharded(b, AddReadCount)
}

func BenchmarkLegacyAddReadCountParallelSharded(b *testing.B) {
	startLegacyBenchPipeline()
	benchAddReadCountParallelSharded(b, legacyAddReadCount)
}

func benchAddReadCountParallelSharded(b *testing.B, add func(string)) {
	b.ReportAllocs()
	workers := runtime.GOMAXPROCS(0)
	perWorker := b.N / workers
	var wg sync.WaitGroup
	wg.Add(workers)
	for w := 0; w < workers; w++ {
		go func(w int) {
			defer wg.Done()
			// 16 counters = 128 bytes, one cache line on Apple silicon, so
			// workers do not false-share a counter line.
			cmds := fixedCmdNames[w*16%fixedCmdCount:]
			for i := 0; i < perWorker; i++ {
				add(cmds[i&15])
			}
		}(w)
	}
	wg.Wait()
}

func BenchmarkLegacyAddReadCount(b *testing.B) {
	startLegacyBenchPipeline()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		legacyAddReadCount("SET")
	}
}

func BenchmarkLegacyAddWriteCount(b *testing.B) {
	startLegacyBenchPipeline()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		legacyAddWriteCount("RESTORE")
	}
}

func BenchmarkLegacyAddReadCountParallel(b *testing.B) {
	startLegacyBenchPipeline()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			legacyAddReadCount("SET")
		}
	})
}

func BenchmarkLegacyAddWriteCountParallel(b *testing.B) {
	startLegacyBenchPipeline()
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			legacyAddWriteCount("RESTORE")
		}
	})
}

func BenchmarkBuildStat(b *testing.B) {
	AddReadCount("SET")
	AddWriteCount("SET")
	AddReadCount("BENCH-UNKNOWN-CMD")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = buildStat()
	}
}
