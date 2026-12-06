package writer

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// k5Writer is a started multi-lane writer with an idempotent closer.
type k5Writer struct {
	*redisStandaloneWriter
	close func()
}

func newK5Writer(t *testing.T, addr string, parallel int, mutate func(*config.ShakeOptions)) *k5Writer {
	t.Helper()
	prev := config.Opt
	opt := config.Default()
	// Unlimited by default: most ordering tests must not spend time pacing.
	opt.Advanced.TargetRedisMaxQPS = 0
	if mutate != nil {
		mutate(&opt)
	}
	config.Opt = opt

	w := NewRedisStandaloneWriter(context.Background(), &RedisWriterOptions{
		Address:        addr,
		WriterParallel: parallel,
	}).(*redisStandaloneWriter)

	ctx, cancel := context.WithCancel(context.Background())
	w.StartWrite(ctx)

	closed := false
	closeFn := func() {
		if closed {
			return
		}
		closed = true
		w.Close()
		cancel()
	}
	t.Cleanup(func() {
		closeFn()
		config.Opt = prev
	})
	return &k5Writer{redisStandaloneWriter: w, close: closeFn}
}

// k5Cmd builds a parsed entry, exactly like the worker pipeline hands it to the
// writer (ParseWithoutSlots + optional ComputeSlots).
func k5Cmd(db int, argv ...string) *entry.Entry {
	e := entry.NewEntry()
	e.DbId = db
	e.Argv = argv
	e.Parse()
	return e
}

// k5BarrierEntry builds the RDB -> AOF marker the reader emits.
func k5BarrierEntry(db int) *entry.Entry {
	e := entry.NewBarrierEntry(db)
	e.Parse()
	return e
}

// k5KeyForLane finds a key that the writer routes to lane.
func k5KeyForLane(lane, parallel int, prefix string) string {
	for i := 0; i < 1_000_000; i++ {
		key := fmt.Sprintf("%s:%d", prefix, i)
		if laneIndex(key, parallel) == lane {
			return key
		}
	}
	panic("no key hashes to the requested lane")
}

func k5WaitFor(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func k5CountSets(target *k5Target, key string) int {
	events, _ := target.snapshot()
	n := 0
	for _, e := range events {
		if strings.EqualFold(e.argv[0], "SET") && len(e.argv) > 1 && e.argv[1] == key {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// (a) same-key FIFO through WriterParallel lanes
// ---------------------------------------------------------------------------

func TestK5SameKeyFIFO(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const (
		parallel = 4
		key      = "fifo:key"
		n        = 300
	)
	w := newK5Writer(t, target.addr(), parallel, nil)
	for i := 0; i < n; i++ {
		w.Write(k5Cmd(0, "SET", key, fmt.Sprintf("v%03d", i)))
	}
	w.close()

	events, data := target.snapshot()
	var got []string
	for _, e := range events {
		if strings.EqualFold(e.argv[0], "SET") && len(e.argv) > 1 && e.argv[1] == key {
			got = append(got, e.argv[2])
		}
	}
	if len(got) != n {
		t.Fatalf("target received %d writes for %q, want %d", len(got), key, n)
	}
	for i := range got {
		if want := fmt.Sprintf("v%03d", i); got[i] != want {
			t.Fatalf("arrival %d = %q, want %q (same-key order broken)", i, got[i], want)
		}
	}
	if v := data[0][key]; v != fmt.Sprintf("v%03d", n-1) {
		t.Fatalf("final value = %q, want the last write", v)
	}
	if !w.StatusConsistent() {
		t.Fatalf("writer still has unanswered replies after Close: %+v", w.Status())
	}
}

// ---------------------------------------------------------------------------
// (b) key-less global command barrier
// ---------------------------------------------------------------------------

func TestK5GlobalCommandBarrier(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const parallel = 4
	keys := make([]string, parallel)
	for lane := range keys {
		keys[lane] = k5KeyForLane(lane, parallel, "bar")
	}

	w := newK5Writer(t, target.addr(), parallel, nil)
	for i := 0; i < 50; i++ {
		for _, key := range keys {
			w.Write(k5Cmd(0, "SET", key, fmt.Sprintf("pre-%d", i)))
		}
	}
	w.Write(k5Cmd(0, "FLUSHALL"))
	for i := 0; i < 5; i++ {
		for _, key := range keys {
			w.Write(k5Cmd(0, "SET", key, fmt.Sprintf("post-%d", i)))
		}
	}
	w.close()

	events, data := target.snapshot()
	flushSeq, ok := k5SeqOf(events, func(e k5Event) bool { return strings.EqualFold(e.argv[0], "FLUSHALL") })
	if !ok {
		t.Fatal("FLUSHALL never reached the target")
	}
	for _, e := range events {
		if !strings.EqualFold(e.argv[0], "SET") || len(e.argv) < 3 {
			continue
		}
		switch {
		case strings.HasPrefix(e.argv[2], "pre-"):
			if e.seq > flushSeq {
				t.Fatalf("write issued before FLUSHALL was applied after it: %s (FLUSHALL #%d)", k5EventString(e), flushSeq)
			}
		case strings.HasPrefix(e.argv[2], "post-"):
			if e.seq < flushSeq {
				t.Fatalf("write issued after FLUSHALL was applied before it: %s (FLUSHALL #%d)", k5EventString(e), flushSeq)
			}
		}
	}
	for _, key := range keys {
		if v := data[0][key]; v != "post-4" {
			t.Fatalf("key %q = %q after FLUSHALL + 5 writes, want %q (a lane's earlier write survived the flush)", key, v, "post-4")
		}
	}
}

// ---------------------------------------------------------------------------
// (c) cross-lane multi-key command barrier
// ---------------------------------------------------------------------------

func TestK5CrossLaneMSET(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const parallel = 4
	a := k5KeyForLane(0, parallel, "mset-a")
	b := k5KeyForLane(1, parallel, "mset-b")

	mset := k5Cmd(0, "MSET", a, "mset-a-value", b, "mset-b-value")
	if len(mset.Keys) != 2 {
		t.Fatalf("MSET parsed %d keys, want 2: %v", len(mset.Keys), mset.Keys)
	}

	w := newK5Writer(t, target.addr(), parallel, nil)
	for i := 0; i < 40; i++ {
		w.Write(k5Cmd(0, "SET", a, fmt.Sprintf("pre-a-%d", i)))
		w.Write(k5Cmd(0, "SET", b, fmt.Sprintf("pre-b-%d", i)))
	}
	w.Write(mset)
	w.Write(k5Cmd(0, "SET", a, "post-a"))
	w.close()

	events, data := target.snapshot()
	msetSeq, ok := k5SeqOf(events, func(e k5Event) bool { return strings.EqualFold(e.argv[0], "MSET") })
	if !ok {
		t.Fatal("MSET never reached the target")
	}
	for _, e := range events {
		if len(e.argv) < 3 || !strings.EqualFold(e.argv[0], "SET") {
			continue
		}
		if e.argv[1] == a || e.argv[1] == b {
			if strings.HasPrefix(e.argv[2], "pre-") && e.seq > msetSeq {
				t.Fatalf("pre-MSET write applied after MSET: %s (MSET #%d)", k5EventString(e), msetSeq)
			}
		}
		if e.argv[1] == a && e.argv[2] == "post-a" && e.seq < msetSeq {
			t.Fatalf("post-MSET write applied before MSET: %s (MSET #%d)", k5EventString(e), msetSeq)
		}
	}
	if v := data[0][a]; v != "post-a" {
		t.Fatalf("%q = %q, want post-a", a, v)
	}
	if v := data[0][b]; v != "mset-b-value" {
		t.Fatalf("%q = %q, want mset-b-value", b, v)
	}
}

func TestK5CrossLaneDEL(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const parallel = 4
	a := k5KeyForLane(0, parallel, "del-a")
	b := k5KeyForLane(2, parallel, "del-b")

	del := k5Cmd(0, "DEL", a, b)
	if len(del.Keys) != 2 {
		t.Fatalf("DEL parsed %d keys, want 2: %v", len(del.Keys), del.Keys)
	}

	w := newK5Writer(t, target.addr(), parallel, nil)
	for i := 0; i < 30; i++ {
		w.Write(k5Cmd(0, "SET", a, "pre-a"))
		w.Write(k5Cmd(0, "SET", b, "pre-b"))
	}
	w.Write(del)
	w.Write(k5Cmd(0, "SET", a, "post-a"))
	w.close()

	events, data := target.snapshot()
	delSeq, ok := k5SeqOf(events, func(e k5Event) bool { return strings.EqualFold(e.argv[0], "DEL") })
	if !ok {
		t.Fatal("DEL never reached the target")
	}
	for _, e := range events {
		if strings.EqualFold(e.argv[0], "SET") && len(e.argv) > 2 && (e.argv[1] == a || e.argv[1] == b) {
			if strings.HasPrefix(e.argv[2], "pre-") && e.seq > delSeq {
				t.Fatalf("pre-DEL write applied after DEL: %s (DEL #%d)", k5EventString(e), delSeq)
			}
			if e.argv[1] == a && e.argv[2] == "post-a" && e.seq < delSeq {
				t.Fatalf("post-DEL write applied before DEL: %s (DEL #%d)", k5EventString(e), delSeq)
			}
		}
	}
	if v, ok := data[0][b]; ok {
		t.Fatalf("%q survived DEL with value %q", b, v)
	}
	if v := data[0][a]; v != "post-a" {
		t.Fatalf("%q = %q, want post-a", a, v)
	}
}

func TestK5CrossLaneRENAME(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const parallel = 4
	src := k5KeyForLane(1, parallel, "rename-src")
	dst := k5KeyForLane(3, parallel, "rename-dst")

	rename := k5Cmd(0, "RENAME", src, dst)
	if len(rename.Keys) != 2 {
		t.Fatalf("RENAME parsed %d keys, want 2: %v", len(rename.Keys), rename.Keys)
	}

	w := newK5Writer(t, target.addr(), parallel, nil)
	for i := 0; i < 30; i++ {
		w.Write(k5Cmd(0, "SET", src, "src-value"))
		w.Write(k5Cmd(0, "SET", dst, "dst-value"))
	}
	w.Write(rename)
	w.close()

	events, data := target.snapshot()
	renameSeq, ok := k5SeqOf(events, func(e k5Event) bool { return strings.EqualFold(e.argv[0], "RENAME") })
	if !ok {
		t.Fatal("RENAME never reached the target")
	}
	for _, e := range events {
		if strings.EqualFold(e.argv[0], "SET") && len(e.argv) > 1 && (e.argv[1] == src || e.argv[1] == dst) && e.seq > renameSeq {
			t.Fatalf("write to %q applied after RENAME: %s (RENAME #%d)", e.argv[1], k5EventString(e), renameSeq)
		}
	}
	if v := data[0][dst]; v != "src-value" {
		t.Fatalf("%q = %q after RENAME, want the renamed source value", dst, v)
	}
	if _, ok := data[0][src]; ok {
		t.Fatalf("%q still exists after RENAME", src)
	}
}

// ---------------------------------------------------------------------------
// (d) per-lane database switch
// ---------------------------------------------------------------------------

func TestK5PerLaneDatabaseSwitch(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const parallel = 4
	keys := make([]string, parallel)
	for lane := range keys {
		keys[lane] = k5KeyForLane(lane, parallel, "db")
	}

	w := newK5Writer(t, target.addr(), parallel, nil)
	for db := 0; db <= 3; db++ {
		for _, key := range keys {
			w.Write(k5Cmd(db, "SET", key, fmt.Sprintf("db%d", db)))
		}
	}
	w.close()

	_, data := target.snapshot()
	for db := 0; db <= 3; db++ {
		for _, key := range keys {
			if v := data[db][key]; v != fmt.Sprintf("db%d", db) {
				t.Fatalf("db %d key %q = %q, want %q", db, key, v, fmt.Sprintf("db%d", db))
			}
		}
	}

	// The switches must be per connection: more than one lane must have issued
	// its own SELECT, otherwise the lanes would have shared a global DB state.
	events, _ := target.snapshot()
	selectConns := map[int]bool{}
	for _, e := range events {
		if strings.EqualFold(e.argv[0], "SELECT") {
			selectConns[e.conn] = true
		}
	}
	if len(selectConns) < parallel {
		t.Fatalf("only %d connections issued SELECT, want one per lane (%d)", len(selectConns), parallel)
	}
}

// ---------------------------------------------------------------------------
// (e) RDB -> AOF phase boundary
// ---------------------------------------------------------------------------

func TestK5RDBToAOFPhaseBarrier(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const (
		parallel = 4
		n        = 200
	)
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("phase:%04d", i)
	}

	w := newK5Writer(t, target.addr(), parallel, nil)
	// Full sync: RESTORE every key with the snapshot value.
	for i, key := range keys {
		w.Write(k5Cmd(0, "RESTORE", key, "0", fmt.Sprintf("rdb-%04d", i), "REPLACE"))
	}
	// Explicit phase boundary emitted by the reader.
	w.Write(k5BarrierEntry(0))
	// Incremental replay overwrites one of the keys.
	w.Write(k5Cmd(0, "SET", keys[7], "aof-value"))
	w.close()

	events, data := target.snapshot()
	restoreSeq, ok := k5SeqOf(events, func(e k5Event) bool {
		return strings.EqualFold(e.argv[0], "RESTORE") && len(e.argv) > 1 && e.argv[1] == keys[7]
	})
	if !ok {
		t.Fatalf("RESTORE for %q never reached the target", keys[7])
	}
	setSeq, ok := k5SeqOf(events, func(e k5Event) bool {
		return strings.EqualFold(e.argv[0], "SET") && len(e.argv) > 1 && e.argv[1] == keys[7]
	})
	if !ok {
		t.Fatalf("AOF SET for %q never reached the target", keys[7])
	}
	if setSeq < restoreSeq {
		t.Fatalf("AOF SET was applied before the RDB RESTORE: %s", k5EventString(events[0]))
	}
	if v := data[0][keys[7]]; v != "aof-value" {
		t.Fatalf("key %q = %q, the old RDB value overwrote the newer AOF value", keys[7], v)
	}
	// Every other snapshot key must still be there.
	for i, key := range keys {
		if i == 7 {
			continue
		}
		if v := data[0][key]; v != fmt.Sprintf("rdb-%04d", i) {
			t.Fatalf("snapshot key %q = %q, want rdb-%04d", key, v, i)
		}
	}
}

func TestK5PhaseBarrierDoesNotReorderReverse(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const key = "phase:reverse"
	w := newK5Writer(t, target.addr(), 4, nil)
	w.Write(k5Cmd(0, "SET", key, "aof-first"))
	w.Write(k5BarrierEntry(0))
	w.Write(k5Cmd(0, "RESTORE", key, "0", "rdb-second", "REPLACE"))
	w.close()

	if v, _ := target.value(0, key); v != "rdb-second" {
		t.Fatalf("%q = %q, the later RESTORE must win", key, v)
	}
}

// ---------------------------------------------------------------------------
// (f) the QPS cap is shared, not multiplied by the lane count
// ---------------------------------------------------------------------------

func TestK5RateLimitConservedAcrossLanes(t *testing.T) {
	if testing.Short() {
		t.Skip("paced test skipped in -short mode")
	}
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const (
		qps      = 1000
		parallel = 4
		total    = 2000
	)
	w := newK5Writer(t, target.addr(), parallel, func(o *config.ShakeOptions) {
		o.Advanced.TargetRedisMaxQPS = qps
	})

	start := time.Now()
	for i := 0; i < total; i++ {
		w.Write(k5Cmd(0, "SET", fmt.Sprintf("rl:%04d", i), "v"))
	}
	w.close()
	elapsed := time.Since(start)

	events, _ := target.snapshot()
	sets := 0
	for _, e := range events {
		if strings.EqualFold(e.argv[0], "SET") {
			sets++
		}
	}
	if sets != total {
		t.Fatalf("target received %d commands, want %d", sets, total)
	}

	// A cap multiplied by the lane count would finish in ~total/(parallel*qps).
	// The shared limiter must keep the whole shard at ~qps.
	lower := time.Duration(float64(total) / qps * 0.85 * float64(time.Second))
	if elapsed < lower {
		t.Fatalf("%d commands at max_qps=%d with %d lanes took %v, want >= %v (the cap was multiplied by the lane count)", total, qps, parallel, elapsed, lower)
	}
	observed := float64(total) / elapsed.Seconds()
	if observed > qps*1.15 {
		t.Fatalf("observed %.0f commands/s, cap is %d/s", observed, qps)
	}
	t.Logf("rate-limit conservation: %d commands, %d lanes, cap %d/s, observed %.0f/s over %v", total, parallel, qps, observed, elapsed)
}

// ---------------------------------------------------------------------------
// (g) target errors still surface, CLIENT REPLY OFF is never used
// ---------------------------------------------------------------------------

func TestK5WriteErrorSurfaces(t *testing.T) {
	if os.Getenv("K5_ERROR_CHILD") == "1" {
		t.Skip("parent test; the child runs the writer")
	}
	logDir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestK5WriteErrorChild$", "-test.timeout=60s")
	cmd.Env = append(os.Environ(),
		"K5_ERROR_CHILD=1",
		"K5_ERROR_LOG_DIR="+logDir,
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("the writer did not abort on a target error reply; output:\n%s", out)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Fatalf("child exit = %v (output:\n%s), want exit code 1", err, out)
	}
	b, readErr := os.ReadFile(filepath.Join(logDir, "shake.log"))
	if readErr != nil {
		t.Fatalf("read child log: %v (output:\n%s)", readErr, out)
	}
	if !strings.Contains(string(b), "receive reply failed") {
		t.Fatalf("child log does not contain the write error report:\n%s", b)
	}
	if !strings.Contains(string(b), "simulated failure") {
		t.Fatalf("child log does not contain the target error text:\n%s", b)
	}
}

func TestK5WriteErrorChild(t *testing.T) {
	if os.Getenv("K5_ERROR_CHILD") != "1" {
		t.Skip("runs only as the subprocess started by TestK5WriteErrorSurfaces")
	}
	log.Init("info", "shake.log", os.Getenv("K5_ERROR_LOG_DIR"), false, 0, 0, 0, false)

	target := newK5Target(t)
	target.errorKey = "boom"
	target.errReply = "ERR simulated failure"

	config.Opt = config.Default()
	config.Opt.Advanced.TargetRedisMaxQPS = 0
	w := NewRedisStandaloneWriter(context.Background(), &RedisWriterOptions{
		Address:        target.addr(),
		WriterParallel: 4,
	}).(*redisStandaloneWriter)
	w.StartWrite(context.Background())
	w.Write(k5Cmd(0, "SET", "boom", "v"))

	// The reply goroutine must kill the process through the unchanged
	// log.Panicf path.
	time.Sleep(10 * time.Second)
	t.Fatal("target error reply was not surfaced")
}

func TestK5OffReplyIgnored(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	prev := config.Opt
	opt := config.Default()
	opt.Advanced.TargetRedisMaxQPS = 0
	config.Opt = opt
	t.Cleanup(func() { config.Opt = prev })

	w := NewRedisStandaloneWriter(context.Background(), &RedisWriterOptions{
		Address:        target.addr(),
		WriterParallel: 2,
		OffReply:       true,
	}).(*redisStandaloneWriter)
	w.StartWrite(context.Background())
	w.Write(k5Cmd(0, "SET", "keep", "v1"))
	w.Write(k5Cmd(0, "SET", "keep", "v2"))
	w.Close()

	if target.sawCommand(func(cmd []string) bool {
		return strings.EqualFold(cmd[0], "CLIENT") || (len(cmd) > 1 && strings.EqualFold(cmd[1], "REPLY"))
	}) {
		t.Fatal("CLIENT REPLY OFF must never be sent: it loses target write errors")
	}
	if v, ok := target.value(0, "keep"); !ok || v != "v2" {
		t.Fatalf("key = %q (present %v), want v2", v, ok)
	}
	if !w.StatusConsistent() {
		t.Fatalf("replies were not consumed: %+v", w.Status())
	}
}

// ---------------------------------------------------------------------------
// (h) graceful drain
// ---------------------------------------------------------------------------

func TestK5GracefulDrainWaitsForReplies(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)
	target.replyDelay = time.Millisecond

	const (
		parallel = 4
		n        = 160
	)
	w := newK5Writer(t, target.addr(), parallel, nil)
	for i := 0; i < n; i++ {
		w.Write(k5Cmd(0, "SET", fmt.Sprintf("drain:%03d", i), "v"))
	}
	w.Write(k5BarrierEntry(0))
	w.close()

	events, data := target.snapshot()
	sets := 0
	for _, e := range events {
		if strings.EqualFold(e.argv[0], "SET") {
			sets++
		}
	}
	if sets != n {
		t.Fatalf("target received %d of %d writes on shutdown", sets, n)
	}
	if len(data[0]) != n {
		t.Fatalf("target stores %d keys, want %d", len(data[0]), n)
	}
	if !w.StatusConsistent() {
		t.Fatalf("Close returned before every reply was received: %+v", w.Status())
	}
}

// ---------------------------------------------------------------------------
// (i) smart flush
// ---------------------------------------------------------------------------

func TestK5SmartFlushOnQueueEmpty(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	w := newK5Writer(t, target.addr(), 1, nil)
	w.Write(k5Cmd(0, "SET", "flush:one", "v"))
	k5WaitFor(t, 2*time.Second, "the single write to reach the target", func() bool {
		v, ok := target.value(0, "flush:one")
		return ok && v == "v"
	})
	if got := w.flushCount(); got != 1 {
		t.Fatalf("flushCount = %d after one isolated write, want 1 (queue-empty flush)", got)
	}
	w.close()
}

func TestK5SmartFlushEntryThreshold(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const n = 600
	w := newK5Writer(t, target.addr(), 1, nil)
	for i := 0; i < n; i++ {
		w.Write(k5Cmd(0, "SET", fmt.Sprintf("entry:%03d", i), "v"))
	}
	w.close()

	flushes := w.flushCount()
	if flushes < 2 {
		t.Fatalf("flushCount = %d, want at least the 256-entry threshold flushes", flushes)
	}
	if flushes > n/6 {
		t.Fatalf("flushCount = %d for %d pipelined commands, the 256-entry batching did not happen", flushes, n)
	}
	_, data := target.snapshot()
	if len(data[0]) != n {
		t.Fatalf("target stores %d keys, want %d", len(data[0]), n)
	}
}

func TestK5SmartFlushByteThreshold(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const (
		n       = 40
		value   = 20 * 1024
		perFlsh = flushBytesThreshold / value // ~4 commands per flush
	)
	payload := strings.Repeat("x", value)
	w := newK5Writer(t, target.addr(), 1, nil)
	for i := 0; i < n; i++ {
		w.Write(k5Cmd(0, "SET", fmt.Sprintf("bytes:%03d", i), payload))
	}
	w.close()

	flushes := w.flushCount()
	if flushes < n/(perFlsh+2) {
		t.Fatalf("flushCount = %d, want at least one flush per %d commands", flushes, perFlsh+2)
	}
	if flushes > n {
		t.Fatalf("flushCount = %d for %d commands, byte batching did not happen", flushes, n)
	}
	// The load-bearing assertion: no command was left unflushed.
	_, data := target.snapshot()
	if len(data[0]) != n {
		t.Fatalf("target stores %d keys, want %d", len(data[0]), n)
	}
}

func TestK5FlushFallbackTimer(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	// 120 tiny entries below both thresholds, paced at 20k commands/s
	// (~50us apart, ~6ms in total): the queue never drains while they are
	// enqueued, so only the 1ms fallback timer can flush mid-batch.
	const (
		n   = 120
		qps = 20000
	)
	w := newK5Writer(t, target.addr(), 1, func(o *config.ShakeOptions) {
		o.Advanced.TargetRedisMaxQPS = qps
	})
	for i := 0; i < n; i++ {
		w.Write(k5Cmd(0, "SET", fmt.Sprintf("timer:%03d", i), "v"))
	}
	w.close()

	if flushes := w.flushCount(); flushes < 2 {
		t.Fatalf("flushCount = %d, the 1ms fallback never flushed a partial batch", flushes)
	}
	_, data := target.snapshot()
	if len(data[0]) != n {
		t.Fatalf("target stores %d keys, want %d", len(data[0]), n)
	}
}

// TestK5RandomizedOrderingMatchesModel is the adversarial end-to-end check: a
// long pseudo-random mix of single-key writes, cross-lane MSET/DEL/RENAME,
// FLUSHDB, database switches and phase barriers must leave the target exactly
// like the in-memory model that applied the same sequence in source order.
func TestK5RandomizedOrderingMatchesModel(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const (
		parallel = 4
		keysN    = 12
		ops      = 2000
		dbs      = 2
	)
	keys := make([]string, keysN)
	for i := range keys {
		keys[i] = fmt.Sprintf("rand:%02d", i)
	}

	w := newK5Writer(t, target.addr(), parallel, nil)
	rng := rand.New(rand.NewSource(42))
	model := make([]map[string]string, dbs)
	for i := range model {
		model[i] = map[string]string{}
	}
	nextVal := 0
	value := func() string {
		nextVal++
		return fmt.Sprintf("v%04d", nextVal)
	}

	for i := 0; i < ops; i++ {
		db := rng.Intn(dbs)
		switch rng.Intn(10) {
		case 0, 1, 2, 3, 4: // single-key SET
			k := keys[rng.Intn(keysN)]
			v := value()
			model[db][k] = v
			w.Write(k5Cmd(db, "SET", k, v))
		case 5, 6: // cross-lane MSET
			a := keys[rng.Intn(keysN)]
			b := keys[rng.Intn(keysN)]
			va, vb := value(), value()
			model[db][a] = va
			model[db][b] = vb
			w.Write(k5Cmd(db, "MSET", a, va, b, vb))
		case 7: // DEL one or two keys
			a := keys[rng.Intn(keysN)]
			delete(model[db], a)
			if rng.Intn(2) == 0 {
				b := keys[rng.Intn(keysN)]
				delete(model[db], b)
				w.Write(k5Cmd(db, "DEL", a, b))
			} else {
				w.Write(k5Cmd(db, "DEL", a))
			}
		case 8: // RENAME only when the source exists, so the target never errors
			if len(model[db]) == 0 {
				continue
			}
			srcs := make([]string, 0, len(model[db]))
			for k := range model[db] {
				srcs = append(srcs, k)
			}
			src := srcs[rng.Intn(len(srcs))]
			dst := keys[rng.Intn(keysN)]
			if src == dst {
				continue
			}
			model[db][dst] = model[db][src]
			delete(model[db], src)
			w.Write(k5Cmd(db, "RENAME", src, dst))
		case 9: // global command or phase marker
			if rng.Intn(2) == 0 {
				model[db] = map[string]string{}
				w.Write(k5Cmd(db, "FLUSHDB"))
			} else {
				w.Write(k5BarrierEntry(db))
			}
		}
	}
	w.close()

	_, data := target.snapshot()
	for db := 0; db < dbs; db++ {
		if len(data[db]) != len(model[db]) {
			t.Fatalf("db %d has %d keys, model has %d", db, len(data[db]), len(model[db]))
		}
		for k, want := range model[db] {
			if got := data[db][k]; got != want {
				t.Fatalf("db %d key %q = %q, model says %q", db, k, got, want)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// limiter unit tests
// ---------------------------------------------------------------------------

func TestK5ShardRateLimiterDisabled(t *testing.T) {
	if newShardRateLimiter(0) != nil {
		t.Fatal("qps 0 must disable the limiter entirely")
	}
	if newShardRateLimiter(-5) != nil {
		t.Fatal("negative qps must disable the limiter entirely")
	}
}

func TestK5ShardRateLimiterSharedSchedule(t *testing.T) {
	// A high cap keeps the maximum borrow batch: slots are a few microseconds
	// apart, so a whole batch still fits inside shardRateLimiterMaxBatchSpan.
	l := newShardRateLimiter(300000)
	if l == nil {
		t.Fatal("limiter for 300000 qps must exist")
	}
	if l.batch != shardRateLimiterMaxBatch {
		t.Fatalf("batch at 300000 qps = %d, want %d", l.batch, shardRateLimiterMaxBatch)
	}
	_, first := l.reserve()
	slots, second := l.reserve()
	if slots != l.batch {
		t.Fatalf("batch = %d, want %d", slots, l.batch)
	}
	want := time.Duration(l.batch) * l.interval
	if delta := second.Sub(first); delta < want-2*time.Millisecond || delta > want+2*time.Millisecond {
		t.Fatalf("second reservation starts %v after the first, want ~%v", delta, want)
	}
}

// TestK5ShardRateLimiterBatchSizedByInterval pins defect 2: a fixed batch of 16
// makes a low-QPS lane hold seconds of budget. The batch must be 1 when slots
// are far apart and only grow when the interval is tiny.
func TestK5ShardRateLimiterBatchSizedByInterval(t *testing.T) {
	cases := []struct {
		qps  int
		want int
	}{
		{10, 1},      // 100ms slots: one slot per reservation
		{100, 1},     // 10ms slots
		{1000, 1},    // 1ms slots, still one slot
		{10000, 10},  // 100us slots -> 1ms span / 100us = 10
		{100000, 16}, // 10us slots -> 100 -> capped at shardRateLimiterMaxBatch
		{300000, 16}, // 3.3us slots, capped
	}
	for _, tc := range cases {
		l := newShardRateLimiter(tc.qps)
		if l.batch != tc.want {
			t.Fatalf("qps=%d batch=%d, want %d", tc.qps, l.batch, tc.want)
		}
		if span := time.Duration(l.batch) * l.interval; span > shardRateLimiterMaxBatchSpan && l.batch > 1 {
			t.Fatalf("qps=%d batch spans %v, want <= %v", tc.qps, span, shardRateLimiterMaxBatchSpan)
		}
	}
	if l := newShardRateLimiter(10); l.batch != 1 {
		t.Fatalf("batch at 10 qps = %d, want 1 (one batch made lanes sleep for seconds)", l.batch)
	}
}

func TestK5NormalizeWriterParallel(t *testing.T) {
	cases := map[int]int{
		0:  DefaultWriterParallel,
		-3: DefaultWriterParallel,
		1:  1,
		4:  4,
		16: 16,
		99: MaxWriterParallel,
	}
	for in, want := range cases {
		if got := normalizeWriterParallel(in); got != want {
			t.Fatalf("normalizeWriterParallel(%d) = %d, want %d", in, got, want)
		}
	}
}

// TestK5BarrierEntryShape pins the marker the reader emits.
func TestK5BarrierEntryShape(t *testing.T) {
	e := k5BarrierEntry(3)
	if !e.Barrier {
		t.Fatal("barrier entry is not marked")
	}
	if e.DbId != 3 {
		t.Fatalf("barrier db = %d, want 3", e.DbId)
	}
	if len(e.Argv) == 0 || e.CmdName == "" {
		t.Fatalf("barrier entry needs a parseable, side-effect-free argv: %+v", e)
	}
	if len(e.Keys) != 0 {
		t.Fatalf("barrier entry parsed keys %v, it must stay key-less", e.Keys)
	}
}

// TestK5LaneRouting pins the two routing rules the ordering proof relies on.
func TestK5LaneRouting(t *testing.T) {
	const parallel = 4
	w := &redisStandaloneWriter{parallel: parallel}
	for i := 0; i < parallel; i++ {
		w.lanes = append(w.lanes, &writerLane{})
	}

	// Same key / same lane, regardless of the command.
	a := k5KeyForLane(0, parallel, "route")
	if lane := w.route(k5Cmd(0, "SET", a, "v")); lane != w.lanes[0] {
		t.Fatal("single-key command did not route to hash(key)%lanes")
	}
	if lane := w.route(k5Cmd(0, "GET", a)); lane != w.lanes[0] {
		t.Fatal("a different command on the same key must use the same lane")
	}

	// Key-less commands are barriers.
	if lane := w.route(k5Cmd(0, "FLUSHALL")); lane != nil {
		t.Fatal("key-less command must be a barrier")
	}

	// Multi-key commands spanning lanes are barriers; same-lane ones are not.
	b := k5KeyForLane(1, parallel, "route")
	if lane := w.route(k5Cmd(0, "MSET", a, "1", b, "2")); lane != nil {
		t.Fatal("cross-lane multi-key command must be a barrier")
	}
	c := k5KeyForLane(0, parallel, "route2")
	if lane := w.route(k5Cmd(0, "MSET", a, "1", c, "2")); lane != w.lanes[0] {
		t.Fatal("same-lane multi-key command must use that lane")
	}
}

func TestK5StatusCountsAllLanes(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)
	target.replyDelay = 2 * time.Millisecond

	w := newK5Writer(t, target.addr(), 4, nil)
	for i := 0; i < 400; i++ {
		w.Write(k5Cmd(0, "SET", fmt.Sprintf("stat:%03d", i), "v"))
	}
	// Some replies must be outstanding while the writes are in flight.
	k5WaitFor(t, time.Second, "in-flight replies", func() bool {
		stat := w.Status().(redisStandaloneWriterStat)
		return stat.UnansweredEntries > 0
	})
	if w.StatusConsistent() {
		t.Fatal("StatusConsistent must be false while replies are outstanding")
	}
	w.close()
	stat := w.Status().(redisStandaloneWriterStat)
	if stat.UnansweredEntries != 0 || stat.UnansweredBytes != 0 {
		t.Fatalf("status after Close = %+v, want zero counters", stat)
	}
	if stat.Name != "writer_"+strings.Replace(target.addr(), ":", "_", -1) {
		t.Fatalf("status name = %q", stat.Name)
	}
}
