package reader

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/config"
)

type scanMeasure struct {
	keys         int
	valueSize    int
	scanDelay    time.Duration
	roundTrips   int
	writeFlushes int
	entries      int
	batches      int64
	elapsed      time.Duration
	peakHeap     int64
}

// TestScanV7Measurements reports the V7 counters of the K2 SCAN reader next to a
// frozen pre-K2 emulation of the same source: SCAN COUNT=1, one DUMP connection,
// Send() (i.e. one flush) per command, dump()/restore() overlapped through a
// 1024-deep channel just like the old code. Two RTT settings are measured: a
// loopback source and a source whose SCAN reply takes 1ms (a cursor round trip
// on a real network, which is what the pre-K2 COUNT=1 chain paid per key).
//
// It is skipped by default because it moves tens of thousands of keys:
//
//	SHAKE_V7_MEASURE=1 go test -run TestScanV7Measurements -v ./pkg/shake/reader/
func TestScanV7Measurements(t *testing.T) {
	if os.Getenv("SHAKE_V7_MEASURE") == "" {
		t.Skip("set SHAKE_V7_MEASURE=1 to run the V7 measurement")
	}
	cases := []scanMeasure{
		{keys: 20000, valueSize: 256},
		{keys: 5000, valueSize: 256, scanDelay: time.Millisecond},
	}
	for _, c := range cases {
		k2 := measureK2Scan(t, c.keys, c.valueSize, c.scanDelay)
		legacy := measureLegacyScan(t, c.keys, c.valueSize, c.scanDelay)
		label := "loopback"
		if c.scanDelay > 0 {
			label = fmt.Sprintf("scan RTT %s", c.scanDelay)
		}
		if k2.entries != c.keys || legacy.entries != c.keys {
			t.Fatalf("%s: K2 restored %d / legacy restored %d keys, want %d", label, k2.entries, legacy.entries, c.keys)
		}
		t.Logf("[%s] keys=%d value=%dB", label, c.keys, c.valueSize)
		t.Logf("  BEFORE (frozen pre-K2: COUNT=1, 1 dump conn, flush per command): scan_round_trips=%d write_syscalls=%d entries=%d elapsed=%s",
			legacy.roundTrips, legacy.writeFlushes, legacy.entries, legacy.elapsed)
		t.Logf("  AFTER  (K2: COUNT=2000, dump_parallel=4, batch=256):          scan_round_trips=%d dump_write_syscalls=%d batches=%d entries=%d elapsed=%s peak_heap=%.2f MiB",
			k2.roundTrips, k2.writeFlushes, k2.batches, k2.entries, k2.elapsed, float64(k2.peakHeap)/(1<<20))
		t.Logf("  K2: round trips %.0fx fewer, write syscalls %.0fx fewer, elapsed %.1fx faster",
			float64(legacy.roundTrips)/float64(k2.roundTrips),
			float64(legacy.writeFlushes)/float64(k2.writeFlushes),
			float64(legacy.elapsed)/float64(k2.elapsed))
		if k2.elapsed >= legacy.elapsed {
			t.Fatalf("%s: K2 elapsed %s is not faster than the legacy emulation %s", label, k2.elapsed, legacy.elapsed)
		}
	}
}

func prepareScanSource(t *testing.T, keys, valueSize int, scanDelay time.Duration) *fakeScanServer {
	t.Helper()
	payload := make([]byte, valueSize)
	for i := range payload {
		payload[i] = byte('a' + i%26)
	}
	value := string(payload)
	src := startFakeScanServer(t)
	src.setScanDelay(scanDelay)
	for i := 0; i < keys; i++ {
		src.set(0, fmt.Sprintf("k:%06d", i), value, -1)
	}
	return src
}

func measureK2Scan(t *testing.T, keys, valueSize int, scanDelay time.Duration) scanMeasure {
	t.Helper()
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	src := prepareScanSource(t, keys, valueSize, scanDelay)
	beforeDumps, beforePttls, _, beforeCounts := src.stats()

	r := NewScanStandaloneReader(context.Background(), scanTestOptions(t, src.addr()))
	peakHeap, stopSampler := sampleHeap()
	start := time.Now()
	ch := r.StartRead(context.Background())[0]
	entries := 0
	for range ch {
		entries++
	}
	elapsed := time.Since(start)
	stopSampler()

	afterDumps, afterPttls, _, afterCounts := src.stats()
	stat := r.Status().(scanStandaloneReaderStat)
	if afterDumps-beforeDumps != keys || afterPttls-beforePttls != keys {
		t.Fatalf("K2 issued %d DUMP / %d PTTL, want %d", afterDumps-beforeDumps, afterPttls-beforePttls, keys)
	}
	return scanMeasure{
		keys:         keys,
		valueSize:    valueSize,
		scanDelay:    scanDelay,
		roundTrips:   len(afterCounts) - len(beforeCounts),
		writeFlushes: int(stat.DumpFlushes),
		entries:      entries,
		batches:      stat.DumpBatches,
		elapsed:      elapsed,
		peakHeap:     peakHeap(),
	}
}

func measureLegacyScan(t *testing.T, keys, valueSize int, scanDelay time.Duration) scanMeasure {
	t.Helper()
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	src := prepareScanSource(t, keys, valueSize, scanDelay)
	_, _, _, beforeCounts := src.stats()
	roundTrips, writes, applied, elapsed := runFrozenLegacyScanDump(t, src.addr())
	_, _, _, afterCounts := src.stats()
	if got := len(afterCounts) - len(beforeCounts); got != roundTrips {
		t.Fatalf("legacy round trips: %d vs %d reported", got, roundTrips)
	}
	return scanMeasure{
		keys:         keys,
		valueSize:    valueSize,
		scanDelay:    scanDelay,
		roundTrips:   roundTrips,
		writeFlushes: writes,
		entries:      applied,
		elapsed:      elapsed,
	}
}

// sampleHeap starts a goroutine that samples HeapAlloc every millisecond and
// returns the peak delta and a stop function.
func sampleHeap() (func() int64, func()) {
	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Int64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			default:
			}
			runtime.ReadMemStats(&ms)
			if delta := int64(ms.HeapAlloc) - int64(base.HeapAlloc); delta > peak.Load() {
				peak.Store(delta)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	return func() int64 { return peak.Load() }, func() { close(stop); <-done }
}

// runFrozenLegacyScanDump replays the pre-K2 dump pipeline against the fake
// source: a SCAN goroutine with COUNT=1, a dump goroutine that Send()s DUMP and
// PTTL (one flush each) and a restore goroutine that reads the replies.
func runFrozenLegacyScanDump(t *testing.T, addr string) (roundTrips int, writes int, applied int, elapsed time.Duration) {
	t.Helper()
	ctx := context.Background()
	dumpConn := client.NewRedisClient(ctx, addr, "", "", false, client.TlsConfig{}, false)
	defer dumpConn.Close()

	needDump := make(chan dbKey, 1024)
	needRestore := make(chan dbKey, 1024)
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(needDump)
		c := client.NewRedisClient(ctx, addr, "", "", false, client.TlsConfig{}, false)
		defer c.Close()
		c.Send("SELECT", "0")
		if _, err := c.Receive(); err != nil {
			t.Errorf("select: %v", err)
			return
		}
		var cursor uint64
		for {
			var keys []string
			cursor, keys = c.Scan(cursor, 1) // pre-K2 default Count
			roundTrips++
			for _, key := range keys {
				needDump <- dbKey{db: 0, key: key}
			}
			if cursor == 0 {
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(needRestore)
		for item := range needDump {
			dumpConn.Send("DUMP", item.key) // Send flushes: one write syscall
			writes++
			dumpConn.Send("PTTL", item.key)
			writes++
			needRestore <- item
		}
	}()

	start := time.Now()
	for range needRestore {
		if _, err := dumpConn.Receive(); err != nil {
			t.Errorf("dump reply: %v", err)
			break
		}
		if _, err := dumpConn.Receive(); err != nil {
			t.Errorf("pttl reply: %v", err)
			break
		}
		applied++
	}
	elapsed = time.Since(start)
	wg.Wait()
	// SCAN itself costs one write syscall per round trip.
	writes += roundTrips
	return roundTrips, writes, applied, elapsed
}
