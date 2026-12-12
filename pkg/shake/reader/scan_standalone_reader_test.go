package reader

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/mcuadros/go-defaults"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/client/proto"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// ---------------------------------------------------------------------------
// Fake SCAN / DUMP / PTTL source
// ---------------------------------------------------------------------------

type fakeScanValue struct {
	payload string
	pttl    int64
	typ     string
}

type fakeScanServer struct {
	ln net.Listener

	mu        sync.Mutex
	data      map[int]map[string]fakeScanValue
	scanArgs  []int
	dumps     int
	pttls     int
	dumpConns map[net.Conn]struct{}
	conns     []net.Conn

	// dumpDelay slows every DUMP reply down so parallel dump connections
	// overlap. scanDelay models a cursor round trip on a real network. Both are
	// atomic because tests set them after the server started listening.
	dumpDelayNanos atomic.Int64
	scanDelayNanos atomic.Int64

	wg sync.WaitGroup
}

func (s *fakeScanServer) setDumpDelay(d time.Duration) { s.dumpDelayNanos.Store(int64(d)) }

func (s *fakeScanServer) setScanDelay(d time.Duration) { s.scanDelayNanos.Store(int64(d)) }

func startFakeScanServer(t *testing.T) *fakeScanServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeScanServer{
		ln:        ln,
		data:      map[int]map[string]fakeScanValue{},
		dumpConns: map[net.Conn]struct{}{},
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			s.wg.Add(1)
			go func() {
				defer s.wg.Done()
				defer conn.Close()
				s.serve(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
	return s
}

func (s *fakeScanServer) addr() string { return s.ln.Addr().String() }

func (s *fakeScanServer) set(db int, key, payload string, pttl int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data[db] == nil {
		s.data[db] = map[string]fakeScanValue{}
	}
	s.data[db][key] = fakeScanValue{payload: payload, pttl: pttl, typ: "string"}
}

func (s *fakeScanServer) del(db int, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data[db], key)
}

func (s *fakeScanServer) lookup(db int, key string) (fakeScanValue, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[db][key]
	return v, ok
}

func (s *fakeScanServer) snapshotKeys(db int) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.data[db]))
	for key := range s.data[db] {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// stats returns the DUMP count, the PTTL count, the number of connections that
// issued at least one DUMP and every SCAN COUNT the server was asked for.
func (s *fakeScanServer) stats() (dumps, pttls, dumpConns int, scanCounts []int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dumps, s.pttls, len(s.dumpConns), append([]int(nil), s.scanArgs...)
}

func respScanBulk(v string) []byte {
	return []byte(fmt.Sprintf("$%d\r\n%s\r\n", len(v), v))
}

func respScanInt(n int64) []byte {
	return []byte(fmt.Sprintf(":%d\r\n", n))
}

func respScanReply(cursor string, keys []string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "*2\r\n$%d\r\n%s\r\n*%d\r\n", len(cursor), cursor, len(keys))
	for _, key := range keys {
		fmt.Fprintf(&b, "$%d\r\n%s\r\n", len(key), key)
	}
	return []byte(b.String())
}

func (s *fakeScanServer) serve(conn net.Conn) {
	pr := proto.NewReader(bufio.NewReaderSize(conn, 64*1024))
	db := 0
	var scanKeys []string
	scanPos := 0
	for {
		reply, err := pr.ReadReply()
		if err != nil {
			return
		}
		cmd := client.ArrayString(reply, nil)
		if len(cmd) == 0 {
			return
		}
		var out []byte
		switch strings.ToUpper(cmd[0]) {
		case "PING":
			out = []byte("+PONG\r\n")
		case "SELECT":
			db, _ = strconv.Atoi(cmd[1])
			out = []byte("+OK\r\n")
		case "READONLY":
			out = []byte("+OK\r\n")
		case "INFO":
			out = respScanBulk("# Server\r\nredis_version:7.2.4\r\n")
		case "SCAN":
			if d := time.Duration(s.scanDelayNanos.Load()); d > 0 {
				time.Sleep(d)
			}
			cursor, _ := strconv.ParseInt(cmd[1], 10, 64)
			count := 10
			if len(cmd) >= 4 && strings.EqualFold(cmd[2], "count") {
				count, _ = strconv.Atoi(cmd[3])
			}
			s.mu.Lock()
			s.scanArgs = append(s.scanArgs, count)
			s.mu.Unlock()
			if cursor == 0 {
				scanKeys = s.snapshotKeys(db)
				scanPos = 0
			}
			end := scanPos + count
			if end > len(scanKeys) {
				end = len(scanKeys)
			}
			chunk := append([]string(nil), scanKeys[scanPos:end]...)
			scanPos = end
			next := "0"
			if scanPos < len(scanKeys) {
				next = strconv.Itoa(scanPos)
			}
			out = respScanReply(next, chunk)
		case "DUMP":
			if d := time.Duration(s.dumpDelayNanos.Load()); d > 0 {
				time.Sleep(d)
			}
			if v, ok := s.lookup(db, cmd[1]); ok {
				out = respScanBulk(v.payload)
			} else {
				out = []byte("$-1\r\n")
			}
			s.mu.Lock()
			s.dumps++
			s.dumpConns[conn] = struct{}{}
			s.mu.Unlock()
		case "PTTL":
			if v, ok := s.lookup(db, cmd[1]); ok {
				out = respScanInt(v.pttl)
			} else {
				out = respScanInt(-2)
			}
			s.mu.Lock()
			s.pttls++
			s.mu.Unlock()
		case "TYPE":
			if v, ok := s.lookup(db, cmd[1]); ok {
				out = []byte("+" + v.typ + "\r\n")
			} else {
				out = []byte("+none\r\n")
			}
		default:
			out = []byte("+OK\r\n")
		}
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func scanTestOptions(t *testing.T, addr string) *ScanReaderOptions {
	t.Helper()
	opts := new(ScanReaderOptions)
	defaults.SetDefaults(opts)
	opts.Address = addr
	opts.DBS = []int{0}
	return opts
}

// collectScanEntries starts the reader and drains its output channel until the
// reader closes it.
func collectScanEntries(t *testing.T, r Reader, timeout time.Duration) []*entry.Entry {
	t.Helper()
	ch := r.StartRead(context.Background())[0]
	return drainScanChannel(t, ch, timeout)
}

func drainScanChannel(t *testing.T, ch <-chan *entry.Entry, timeout time.Duration) []*entry.Entry {
	t.Helper()
	deadline := time.After(timeout)
	var out []*entry.Entry
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, e)
		case <-deadline:
			t.Fatalf("timed out after %d entries", len(out))
		}
	}
}

// ---------------------------------------------------------------------------
// (a) bounded, typed queue: defaults, configurability and per-shard memory
// ---------------------------------------------------------------------------

func TestScanReaderOptionsDefaults(t *testing.T) {
	opts := new(ScanReaderOptions)
	defaults.SetDefaults(opts)
	if opts.Count != 2000 {
		t.Fatalf("SCAN Count default = %d, want 2000", opts.Count)
	}
	if opts.QueueSize != 65536 {
		t.Fatalf("QueueSize default = %d, want 65536", opts.QueueSize)
	}
	if opts.DumpParallel != 4 {
		t.Fatalf("DumpParallel default = %d, want 4", opts.DumpParallel)
	}
	if got := opts.scanCount(); got != 2000 {
		t.Fatalf("scanCount() = %d, want 2000", got)
	}
	if got := opts.queueSize(); got != 65536 {
		t.Fatalf("queueSize() = %d, want 65536", got)
	}
	if got := opts.dumpParallel(); got != 4 {
		t.Fatalf("dumpParallel() = %d, want 4", got)
	}

	// Zero values (an unmarshalled config that predates K2) still fall back to
	// the K2 defaults instead of the legacy 1-key / 100M-slot settings.
	zero := new(ScanReaderOptions)
	if zero.scanCount() != DefaultScanCount || zero.queueSize() != DefaultScanQueueSize || zero.dumpParallel() != DefaultScanDumpParallel {
		t.Fatalf("zero options = (%d, %d, %d), want (%d, %d, %d)",
			zero.scanCount(), zero.queueSize(), zero.dumpParallel(),
			DefaultScanCount, DefaultScanQueueSize, DefaultScanDumpParallel)
	}
	if (&ScanReaderOptions{DumpParallel: 100}).dumpParallel() != MaxScanDumpParallel {
		t.Fatalf("DumpParallel is not clamped to %d", MaxScanDumpParallel)
	}
	if (&ScanReaderOptions{DumpParallel: -1}).dumpParallel() != DefaultScanDumpParallel {
		t.Fatalf("negative DumpParallel must fall back to the default")
	}
}

func TestDumpQueueCapacityConfigurable(t *testing.T) {
	if got := cap(newDumpQueue(0, false).ch); got != DefaultScanQueueSize {
		t.Fatalf("newDumpQueue(0) capacity = %d, want %d", got, DefaultScanQueueSize)
	}
	if DefaultScanQueueSize != 65536 {
		t.Fatalf("DefaultScanQueueSize = %d, want 65536", DefaultScanQueueSize)
	}
	for _, size := range []int{1, 128, 4096, 1 << 20} {
		if got := cap(newDumpQueue(size, true).ch); got != size {
			t.Fatalf("newDumpQueue(%d) capacity = %d", size, got)
		}
	}
}

// TestDumpQueuePerShardAllocation measures the heap the bounded queue allocates
// and compares it with the legacy chan interface{} preallocated for 100,000,000
// keys.
func TestDumpQueuePerShardAllocation(t *testing.T) {
	const legacyCapacity = 100000000
	legacyBytes := legacyCapacity * int(unsafe.Sizeof(interface{}(nil)))

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	q := newDumpQueue(DefaultScanQueueSize, false)
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(q)
	measured := int(after.TotalAlloc - before.TotalAlloc)
	theoretical := DefaultScanQueueSize * int(unsafe.Sizeof(dbKey{}))
	ratio := float64(legacyBytes) / float64(measured)

	t.Logf("per-shard queue: legacy %d slots x %d B = %.2f GiB; K2 %d slots x %d B = %.2f MiB (measured alloc %.2f MiB, reduction %.0fx)",
		legacyCapacity, int(unsafe.Sizeof(interface{}(nil))), float64(legacyBytes)/(1<<30),
		DefaultScanQueueSize, int(unsafe.Sizeof(dbKey{})), float64(theoretical)/(1<<20),
		float64(measured)/(1<<20), ratio)

	if measured <= 0 {
		t.Fatalf("no allocation measured")
	}
	if measured > 8<<20 {
		t.Fatalf("bounded queue allocated %d B, want < 8 MiB", measured)
	}
	if ratio < 100 {
		t.Fatalf("per-shard queue reduction = %.1fx, want > 100x", ratio)
	}
}

// ---------------------------------------------------------------------------
// (b) SCAN COUNT
// ---------------------------------------------------------------------------

func TestScanReaderUsesConfiguredScanCount(t *testing.T) {
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	src := startFakeScanServer(t)
	for i := 0; i < 20; i++ {
		src.set(0, fmt.Sprintf("k%02d", i), "v", -1)
	}
	opts := scanTestOptions(t, src.addr())
	opts.Count = 3
	r := NewScanStandaloneReader(context.Background(), opts)
	entries := collectScanEntries(t, r, 20*time.Second)
	if len(entries) != 20 {
		t.Fatalf("restored %d keys, want 20", len(entries))
	}
	_, _, _, counts := src.stats()
	if len(counts) < 2 {
		t.Fatalf("expected paged SCAN calls, got %v", counts)
	}
	for _, c := range counts {
		if c != 3 {
			t.Fatalf("SCAN COUNT = %d, want 3 (all: %v)", c, counts)
		}
	}
}

func TestScanReaderDefaultScanCountIs2000(t *testing.T) {
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	src := startFakeScanServer(t)
	for i := 0; i < 5; i++ {
		src.set(0, fmt.Sprintf("k%d", i), "v", -1)
	}
	r := NewScanStandaloneReader(context.Background(), scanTestOptions(t, src.addr()))
	entries := collectScanEntries(t, r, 20*time.Second)
	if len(entries) != 5 {
		t.Fatalf("restored %d keys, want 5", len(entries))
	}
	_, _, _, counts := src.stats()
	if len(counts) == 0 || counts[0] != DefaultScanCount {
		t.Fatalf("SCAN COUNT = %v, want %d", counts, DefaultScanCount)
	}
}

// ---------------------------------------------------------------------------
// (c) one Flush per 128..256 keys
// ---------------------------------------------------------------------------

func TestScanReaderDumpFlushesPerBatch(t *testing.T) {
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	src := startFakeScanServer(t)
	const keys = 1000
	for i := 0; i < keys; i++ {
		src.set(0, fmt.Sprintf("k%04d", i), fmt.Sprintf("payload:%d", i), int64(1000+i))
	}
	opts := scanTestOptions(t, src.addr())
	opts.DumpParallel = 1 // one connection keeps the flush arithmetic deterministic
	r := NewScanStandaloneReader(context.Background(), opts)
	entries := collectScanEntries(t, r, 20*time.Second)
	if len(entries) != keys {
		t.Fatalf("restored %d entries, want %d", len(entries), keys)
	}

	seen := make(map[string]bool, keys)
	for _, e := range entries {
		if len(e.Argv) != 6 || !strings.EqualFold(e.Argv[0], "RESTORE") || !strings.EqualFold(e.Argv[4], "ABSTTL") || !strings.EqualFold(e.Argv[5], "replace") {
			t.Fatalf("unexpected entry argv: %v", e.Argv)
		}
		if seen[e.Argv[1]] {
			t.Fatalf("key %s restored twice", e.Argv[1])
		}
		seen[e.Argv[1]] = true
	}

	stat := r.Status().(scanStandaloneReaderStat)
	if stat.DumpKeys != keys {
		t.Fatalf("dump_keys = %d, want %d", stat.DumpKeys, keys)
	}
	if stat.DumpConnections != 1 {
		t.Fatalf("dump_connections = %d, want 1", stat.DumpConnections)
	}
	// 1000 keys / 256 per batch = 4 flushes; the bound allows the queue to be
	// drained in smaller batches but still proves there is far less than one
	// write syscall per key.
	maxFlushes := int64(keys/128 + 2)
	if stat.DumpFlushes < 1 || stat.DumpFlushes > maxFlushes {
		t.Fatalf("dump_flushes = %d, want 1..%d (batches=%d keys=%d)", stat.DumpFlushes, maxFlushes, stat.DumpBatches, stat.DumpKeys)
	}
	perFlush := float64(stat.DumpKeys) / float64(stat.DumpFlushes)
	t.Logf("keys=%d flushes=%d batches=%d keys/flush=%.1f (legacy: %d flushes)", keys, stat.DumpFlushes, stat.DumpBatches, perFlush, 2*keys)
	if perFlush < 128 {
		t.Fatalf("only %.1f keys per flush, want >= 128", perFlush)
	}

	dumps, pttls, _, _ := src.stats()
	if dumps != keys || pttls != keys {
		t.Fatalf("source saw %d DUMP / %d PTTL, want %d each", dumps, pttls, keys)
	}
}

// TestScanReaderSkipUnknownTypeKeepsReplyOrder exercises the TYPE reply path with
// several connections, i.e. the extra command must stay inside the batch.
func TestScanReaderSkipUnknownTypeKeepsReplyOrder(t *testing.T) {
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	src := startFakeScanServer(t)
	const keys = 300
	for i := 0; i < keys; i++ {
		src.set(0, fmt.Sprintf("k%03d", i), "v", -1)
	}
	opts := scanTestOptions(t, src.addr())
	opts.DumpParallel = 3
	opts.SkipUnknownType = []string{"string"}
	r := NewScanStandaloneReader(context.Background(), opts)
	entries := collectScanEntries(t, r, 20*time.Second)
	if len(entries) != 0 {
		t.Fatalf("every key was skipped but %d entries were produced: %v", len(entries), entries[0].Argv)
	}
}

// ---------------------------------------------------------------------------
// (d) ScanDumpParallel
// ---------------------------------------------------------------------------

func TestScanReaderDumpParallel(t *testing.T) {
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	src := startFakeScanServer(t)
	src.setDumpDelay(time.Millisecond)
	const keys = 500
	for i := 0; i < keys; i++ {
		src.set(0, fmt.Sprintf("k%03d", i), fmt.Sprintf("payload:%d", i), -1)
	}
	opts := scanTestOptions(t, src.addr())
	opts.DumpParallel = 4
	r := NewScanStandaloneReader(context.Background(), opts)
	entries := collectScanEntries(t, r, 30*time.Second)
	if len(entries) != keys {
		t.Fatalf("restored %d entries, want %d", len(entries), keys)
	}
	seen := make(map[string]bool, keys)
	for _, e := range entries {
		key := e.Argv[1]
		if seen[key] {
			t.Fatalf("key %s restored twice", key)
		}
		seen[key] = true
		want := fmt.Sprintf("payload:%d", mustAtoi(t, strings.TrimPrefix(key, "k")))
		if e.Argv[3] != want {
			t.Fatalf("key %s restored with payload %q, want %q", key, e.Argv[3], want)
		}
	}

	stat := r.Status().(scanStandaloneReaderStat)
	if stat.DumpConnections != 4 {
		t.Fatalf("dump_connections = %d, want 4", stat.DumpConnections)
	}
	_, _, dumpConns, _ := src.stats()
	if dumpConns < 2 {
		t.Fatalf("only %d dump connections were used, want >= 2 (parallel dump)", dumpConns)
	}
	t.Logf("dump_connections=%d server_connections_with_dump=%d batches=%d", stat.DumpConnections, dumpConns, stat.DumpBatches)
}

func mustAtoi(t *testing.T, s string) int {
	t.Helper()
	n, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("atoi %q: %v", s, err)
	}
	return n
}

// ---------------------------------------------------------------------------
// (g) backpressure
// ---------------------------------------------------------------------------

func TestScanReaderBackpressureIsBounded(t *testing.T) {
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	src := startFakeScanServer(t)
	const keys = 20000
	for i := 0; i < keys; i++ {
		src.set(0, fmt.Sprintf("k%05d", i), "value", -1)
	}
	opts := scanTestOptions(t, src.addr())
	opts.QueueSize = 512
	opts.DumpParallel = 2
	opts.Count = 100
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := NewScanStandaloneReader(ctx, opts)
	ch := r.StartRead(ctx)[0]

	// Do not consume the output channel: the queue must absorb the difference and
	// stall the SCAN loop instead of growing the heap.
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	time.Sleep(300 * time.Millisecond)
	runtime.ReadMemStats(&after)
	dumps, _, _, _ := src.stats()

	// 512 queued + 1024 output + 2*256 in a batch, with generous slack.
	if dumps > 4000 {
		t.Fatalf("a stalled consumer let %d of %d DUMPs through: the queue is not bounded", dumps, keys)
	}
	if grown := int64(after.HeapAlloc) - int64(before.HeapAlloc); grown > 64<<20 {
		t.Fatalf("heap grew by %.1f MiB while the consumer was stalled", float64(grown)/(1<<20))
	}
	t.Logf("stalled consumer: %d/%d keys dumped, heap delta %.1f MiB", dumps, keys, float64(int64(after.HeapAlloc)-int64(before.HeapAlloc))/(1<<20))

	// Once the consumer drains, the reader must finish (no deadlock).
	entries := drainScanChannel(t, ch, 30*time.Second)
	seen := make(map[string]bool, keys)
	for _, e := range entries {
		seen[e.Argv[1]] = true
	}
	if len(entries) != keys || len(seen) != keys {
		t.Fatalf("restored %d entries (%d unique), want %d", len(entries), len(seen), keys)
	}
}

// ---------------------------------------------------------------------------
// (f) KSN dedup matches the frozen legacy UniqueQueue
// ---------------------------------------------------------------------------

// frozenLegacyKey / frozenLegacyPing are the item types the legacy queue stored
// as interface{} values.
type frozenLegacyKey struct {
	db  int
	key string
}

type frozenLegacyPing struct{}

// frozenLegacyQueue is pkg/shake/utils/UniqueQueue.go verbatim as it was before
// K2 (the only change is the package-level names, so the dedup program is
// identical).
type frozenLegacyQueue struct {
	innerChannel chan interface{}
	set          map[interface{}]bool
	lock         sync.Mutex
	closed       bool
	Ch           chan interface{}
}

func newFrozenLegacyQueue(size int) *frozenLegacyQueue {
	mc := new(frozenLegacyQueue)
	mc.innerChannel = make(chan interface{}, size)
	mc.Ch = make(chan interface{})
	mc.set = make(map[interface{}]bool)
	go func() {
		for item := range mc.innerChannel {
			mc.lock.Lock()
			delete(mc.set, item)
			mc.lock.Unlock()
			mc.Ch <- item
		}
		close(mc.Ch)
	}()
	return mc
}

func (mc *frozenLegacyQueue) put(item interface{}) {
	mc.lock.Lock()
	if _, ok := mc.set[item]; ok {
		mc.lock.Unlock()
		return
	} else {
		mc.set[item] = true
		mc.lock.Unlock()
		mc.innerChannel <- item
	}
}

func (mc *frozenLegacyQueue) finish() { close(mc.innerChannel) }

// TestDumpQueueDedupMatchesFrozenLegacy feeds the same producer script to the
// frozen legacy UniqueQueue and to the K2 dumpQueue and requires an identical
// output sequence.
//
// The producer runs to completion before either consumer starts, which makes the
// legacy behaviour deterministic: its bridging goroutine can hold at most one
// item (it blocks on the unbuffered Ch), so only that first item leaves the
// dedup set while the script is running. The script therefore keeps the first
// item's key unique; every other key repeats while queued and must be dropped by
// both implementations. (K2 releases a key when a dump worker dequeues it, i.e.
// at the same point in the item's life, so the decision rule is unchanged.)
func TestDumpQueueDedupMatchesFrozenLegacy(t *testing.T) {
	const capacity = 4096
	q := newDumpQueue(capacity, true)
	legacy := newFrozenLegacyQueue(capacity)

	script := make([]dbKey, 0, 600)
	script = append(script, dbKey{db: 0, key: "unique-first-key"})
	script = append(script, dbKey{db: scanPingDB}) // one ping, never repeated
	for i := 0; i < 600; i++ {
		script = append(script, dbKey{db: i % 4, key: fmt.Sprintf("key:%d", i%37)})
	}
	for _, item := range script {
		q.put(item)
		if item.isPing() {
			legacy.put(frozenLegacyPing{})
			continue
		}
		legacy.put(frozenLegacyKey{db: item.db, key: item.key})
	}
	legacy.finish()

	var got []dbKey
	batch := make([]dbKey, 0, scanDumpBatchSize)
	for q.len() > 0 {
		var open bool
		batch, open = q.nextBatch(batch)
		got = append(got, batch...)
		if !open {
			break
		}
	}
	var want []interface{}
	for item := range legacy.Ch {
		want = append(want, item)
	}

	if len(got) != len(want) {
		t.Fatalf("K2 queue delivered %d items, legacy delivered %d", len(got), len(want))
	}
	for i := range got {
		switch v := want[i].(type) {
		case frozenLegacyPing:
			if !got[i].isPing() {
				t.Fatalf("item %d: K2 %+v, legacy ping", i, got[i])
			}
		case frozenLegacyKey:
			if got[i].isPing() || got[i].db != v.db || got[i].key != v.key {
				t.Fatalf("item %d: K2 %+v, legacy %+v", i, got[i], v)
			}
		default:
			t.Fatalf("unexpected legacy item %T", v)
		}
	}
	if len(got) >= len(script) {
		t.Fatalf("dedup did not coalesce anything: %d of %d items queued", len(got), len(script))
	}
	t.Logf("script %d items -> %d deduplicated items, identical to the frozen legacy queue", len(script), len(got))
}

func TestDumpQueueDropsDuplicatesWhileQueued(t *testing.T) {
	q := newDumpQueue(16, true)
	for i := 0; i < 5; i++ {
		q.put(dbKey{db: 1, key: "k"})
	}
	q.put(dbKey{db: 1, key: "k2"})
	if got := q.len(); got != 2 {
		t.Fatalf("queued %d items, want 2 (in-flight duplicates are coalesced)", got)
	}
	batch, open := q.nextBatch(nil)
	if !open || len(batch) != 2 {
		t.Fatalf("nextBatch = %v, open=%v", batch, open)
	}
	// After the dequeue the key may be queued again, exactly like the legacy
	// bridge deleting it from the set when it left the inner channel.
	q.put(dbKey{db: 1, key: "k"})
	if got := q.len(); got != 1 {
		t.Fatalf("requeued key was dropped, len = %d", got)
	}
}

func TestScanReaderDedupOnlyWhenNeeded(t *testing.T) {
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	opts := scanTestOptions(t, "127.0.0.1:1")
	r := NewScanStandaloneReader(context.Background(), opts).(*scanStandaloneReader)
	if r.needDumpQueue.dedupEnabled() {
		t.Fatalf("pure SCAN with RESTORE REPLACE must not keep a dedup set")
	}

	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "panic" })
	r = NewScanStandaloneReader(context.Background(), opts).(*scanStandaloneReader)
	if !r.needDumpQueue.dedupEnabled() {
		t.Fatalf("SCAN without RESTORE REPLACE must keep the dedup set")
	}

	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	ksnOpts := scanTestOptions(t, "127.0.0.1:1")
	ksnOpts.KSN = true
	r = NewScanStandaloneReader(context.Background(), ksnOpts).(*scanStandaloneReader)
	if !r.needDumpQueue.dedupEnabled() {
		t.Fatalf("KSN must keep the dedup set")
	}
}
