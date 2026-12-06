package shake_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/rdb"
	"github.com/CodisLabs/codis/pkg/shake/reader"
	redisc "github.com/CodisLabs/codis/pkg/utils/redis"
)

type testValkey struct {
	addr string
	dir  string
}

// startTestValkey launches bin/codis-server on a free port. It skips the test
// when the Valkey codis-server binary was not built.
func startTestValkey(t *testing.T) *testValkey {
	t.Helper()
	bin, err := filepath.Abs("../../bin/codis-server")
	if err != nil {
		t.Fatalf("resolve codis-server: %v", err)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skip("bin/codis-server not built; run `make codis-server` to enable this Valkey integration test")
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()

	dir := t.TempDir()
	cmd := exec.Command(bin,
		"--port", strconv.Itoa(port),
		"--dir", dir,
		"--save", "",
		"--appendonly", "no",
		"--daemonize", "yes",
		"--logfile", filepath.Join(dir, "server.log"),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start codis-server: %v (%s)", err, out)
	}
	s := &testValkey{addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), dir: dir}
	s.waitReady(t)
	t.Cleanup(func() {
		c, err := redisc.NewClientNoAuth(s.addr, time.Second)
		if err == nil {
			_, _ = c.Do("SHUTDOWN", "NOSAVE")
			_ = c.Close()
		}
	})
	return s
}

func (s *testValkey) waitReady(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c, err := redisc.NewClientNoAuth(s.addr, time.Second)
		if err == nil {
			_ = c.Close()
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	data, _ := os.ReadFile(filepath.Join(s.dir, "server.log"))
	t.Fatalf("codis-server %s did not become ready: %s", s.addr, data)
}

func dialTestValkey(t *testing.T, addr string) *redisc.Client {
	t.Helper()
	c, err := redisc.NewClientNoAuth(addr, time.Second*5)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func mustDo(t *testing.T, c *redisc.Client, args ...any) any {
	t.Helper()
	reply, err := c.Do(args[0].(string), args[1:]...)
	if err != nil {
		t.Fatalf("%v: %v", args, err)
	}
	return reply
}

// seedMixedValkeyDataset reproduces the dataset inside the valkey92.rdb fixture.
func seedMixedValkeyDataset(t *testing.T, c *redisc.Client) {
	t.Helper()
	mustDo(t, c, "SET", "str:plain", "hello valkey 9.2")
	mustDo(t, c, "SET", "{tag}:str:1", "tagged value")
	mustDo(t, c, "SET", "expire:seconds", "ttl-value", "EX", "604800")
	mustDo(t, c, "RPUSH", "list:small", "a", "b", "c")
	for i := 1; i <= 130; i++ {
		mustDo(t, c, "RPUSH", "list:big", "item-"+strconv.Itoa(i))
	}
	mustDo(t, c, "ZADD", "zset:small", "1", "one", "2", "two")
	for i := 1; i <= 130; i++ {
		mustDo(t, c, "ZADD", "zset:btree", strconv.Itoa(i), "member-"+strconv.Itoa(i))
	}
	mustDo(t, c, "HSET", "hash:small", "f1", "v1", "f2", "v2")
	for i := 1; i <= 130; i++ {
		mustDo(t, c, "HSET", "hash:big", "field-"+strconv.Itoa(i), "value-"+strconv.Itoa(i))
	}
	mustDo(t, c, "HSET", "hfe:fields", "persistent", "per-value", "volatile", "vol-value")
	mustDo(t, c, "HPEXPIRE", "hfe:fields", "604800000", "FIELDS", "1", "volatile")
	mustDo(t, c, "SADD", "set:small", "a", "b", "c")
	mustDo(t, c, "SADD", "set:ints", "1", "2", "3")
	for i := 1; i <= 130; i++ {
		mustDo(t, c, "SADD", "set:big", "member-"+strconv.Itoa(i))
	}
	mustDo(t, c, "PHSET", "ph:tree", "/api/v1", "FIELDS", "2", "worker", "worker-a", "generation", "1")
	mustDo(t, c, "PHSET", "ph:tree", "/api/v2", "FIELDS", "1", "worker", "worker-b")
}

// drainEntries drains ch until it is closed or limit elapses.
func drainEntries(t *testing.T, ch <-chan *entry.Entry, limit time.Duration) []*entry.Entry {
	t.Helper()
	var out []*entry.Entry
	deadline := time.After(limit)
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, e)
		case <-deadline:
			t.Fatalf("timed out after %v waiting for shake entries (got %d)", limit, len(out))
		}
	}
}

// applyEntries replays shake entries against a live target.
func applyEntries(t *testing.T, addr string, entries []*entry.Entry) {
	t.Helper()
	c := dialTestValkey(t, addr)
	nowDB := 0
	for _, e := range entries {
		if len(e.Argv) == 0 {
			continue
		}
		if e.DbId != nowDB {
			mustDo(t, c, "SELECT", strconv.Itoa(e.DbId))
			nowDB = e.DbId
		}
		if _, err := c.Do(e.Argv[0], stringSliceToAny(e.Argv[1:])...); err != nil {
			t.Fatalf("apply %v: %v", e.Argv[0], err)
		}
	}
}

func stringSliceToAny(in []string) []any {
	out := make([]any, len(in))
	for i := range in {
		out[i] = in[i]
	}
	return out
}

// snapshotTarget summarizes observable state, so source and target can be compared.
func snapshotTarget(t *testing.T, addr string) map[string]string {
	t.Helper()
	c := dialTestValkey(t, addr)
	out := map[string]string{}
	out["dbsize"] = fmt.Sprint(mustDo(t, c, "DBSIZE"))
	keys, err := c.Do("KEYS", "*")
	if err != nil {
		t.Fatalf("KEYS *: %v", err)
	}
	for _, k := range keys.([]any) {
		key := fmt.Sprint(k)
		typ := fmt.Sprint(mustDo(t, c, "TYPE", key))
		out["type:"+key] = typ
		if typ == "string" {
			out["strlen:"+key] = fmt.Sprint(mustDo(t, c, "STRLEN", key))
		}
	}
	out["zcard:zset:btree"] = fmt.Sprint(mustDo(t, c, "ZCARD", "zset:btree"))
	out["llen:list:big"] = fmt.Sprint(mustDo(t, c, "LLEN", "list:big"))
	out["scard:set:big"] = fmt.Sprint(mustDo(t, c, "SCARD", "set:big"))
	out["hlen:hash:big"] = fmt.Sprint(mustDo(t, c, "HLEN", "hash:big"))
	out["phget:ph:tree"] = fmt.Sprint(mustDo(t, c, "PHGET", "ph:tree", "/api/v1", "FIELDS", "2", "worker", "generation"))
	out["phget2:ph:tree"] = fmt.Sprint(mustDo(t, c, "PHGET", "ph:tree", "/api/v2", "FIELDS", "1", "worker"))
	out["pttl:expire:seconds"] = ttlState(mustDo(t, c, "PTTL", "expire:seconds"))
	ttl, err := c.Do("HPTTL", "hfe:fields", "FIELDS", "2", "persistent", "volatile")
	if err != nil {
		t.Fatalf("HPTTL: %v", err)
	}
	out["hpttl:hfe:fields"] = hfeState(ttl)
	return out
}

// ttlState normalizes a TTL reply so two live servers can be compared: the
// absolute value drifts by design, only "has a TTL" is meaningful.
func ttlState(reply any) string {
	n, ok := reply.(int64)
	if !ok {
		return fmt.Sprint(reply)
	}
	return normalizeTTL(n)
}

// hfeState normalizes an HPTTL reply (one element per requested field).
func hfeState(reply any) string {
	arr, ok := reply.([]any)
	if !ok {
		return fmt.Sprint(reply)
	}
	parts := make([]string, len(arr))
	for i, v := range arr {
		n, _ := v.(int64)
		parts[i] = normalizeTTL(n)
	}
	return strings.Join(parts, ",")
}

func normalizeTTL(n int64) string {
	switch {
	case n == -2:
		return "missing"
	case n == -1:
		return "none"
	case n >= 0:
		return "ttl"
	default:
		return fmt.Sprintf("other(%d)", n)
	}
}

func assertSameSnapshot(t *testing.T, want, got map[string]string) {
	t.Helper()
	if len(want) == 0 || len(got) == 0 {
		t.Fatalf("empty snapshot: want=%d got=%d", len(want), len(got))
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	for k := range got {
		if _, ok := want[k]; !ok {
			t.Errorf("unexpected %s in target", k)
		}
	}
}

// saveFreshDump asks the server to BGSAVE and returns the resulting dump.rdb.
// A freshly generated dump keeps key/field TTLs fresh, unlike a checked-in
// fixture whose expiries may have elapsed.
func saveFreshDump(t *testing.T, s *testValkey) string {
	t.Helper()
	c := dialTestValkey(t, s.addr)
	if _, err := c.Do("BGSAVE"); err != nil {
		t.Fatalf("BGSAVE: %v", err)
	}
	path := filepath.Join(s.dir, "dump.rdb")
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		info, err := c.Info()
		if err == nil && info["rdb_bgsave_in_progress"] == "0" && info["rdb_last_bgsave_status"] == "ok" {
			if fi, statErr := os.Stat(path); statErr == nil && fi.Size() > 0 {
				break
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	if _, err := os.Stat(path); err != nil {
		logData, _ := os.ReadFile(filepath.Join(s.dir, "server.log"))
		t.Fatalf("BGSAVE produced no dump: %v\n%s", err, logData)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open dump %s: %v", path, err)
	}
	defer f.Close()
	header := make([]byte, 9)
	if _, err := io.ReadFull(f, header); err != nil {
		t.Fatalf("read dump header: %v", err)
	}
	if !strings.HasPrefix(string(header), "VALKEY") {
		t.Fatalf("dump %s is not a Valkey snapshot: %q", path, header)
	}
	return path
}

// assertTTLsPresent guards the normalized snapshots against a test that passes
// only because both sides lost their expiry.
func assertTTLsPresent(t *testing.T, snap map[string]string) {
	t.Helper()
	if got := snap["hpttl:hfe:fields"]; got != "none,ttl" {
		t.Errorf("hfe:fields HPTTL = %q, want %q", got, "none,ttl")
	}
	if got := snap["pttl:expire:seconds"]; got != "ttl" {
		t.Errorf("expire:seconds PTTL = %q, want %q", got, "ttl")
	}
}

// TestShakeSyncReaderValkey92RDB BGSAVEs a live codis-server holding the mixed
// dataset, parses that fresh dump with shake's own RDB reader (pkg/shake/rdb,
// not third_party/rdb), replays the produced entries into a live target and
// compares the result with the source. This covers the sync-mode RDB phase (A8
// partial). The checked-in VALKEY081 fixture is validated separately by
// third_party/rdb/core and pkg/topom analysis tests.
func TestShakeSyncReaderValkey92RDB(t *testing.T) {
	prev := config.Opt
	config.Opt = config.Default()
	config.Opt.Advanced.RDBRestoreCommandBehavior = "rewrite"
	t.Cleanup(func() { config.Opt = prev })

	src := startTestValkey(t)
	seedMixedValkeyDataset(t, dialTestValkey(t, src.addr))
	path := saveFreshDump(t, src)
	dst := startTestValkey(t)

	ch := make(chan *entry.Entry, 1024)
	go func() {
		ld := rdb.NewLoader("sync-test", nil, path, ch)
		ld.ParseRDB(context.Background())
		close(ch)
	}()
	entries := drainEntries(t, ch, 30*time.Second)
	if len(entries) == 0 {
		t.Fatal("shake sync reader produced no entries")
	}

	applyEntries(t, dst.addr, entries)
	want := snapshotTarget(t, src.addr)
	assertTTLsPresent(t, want)
	assertSameSnapshot(t, want, snapshotTarget(t, dst.addr))
}

// TestShakeSyncStandaloneReaderIncremental covers what the BGSAVE replay test
// cannot: shake's real PSYNC reader (reader.NewSyncStandaloneReader). The
// source streams the RDB snapshot over PSYNC, then keeps streaming the write
// commands issued afterwards. Both phases must reach the target, and the
// incremental phase must carry PHSET (a path hash key created after the full
// sync), which is how path hash data arrives in production sync mode.
func TestShakeSyncStandaloneReaderIncremental(t *testing.T) {
	prev := config.Opt
	config.Opt = config.Default()
	t.Cleanup(func() { config.Opt = prev })

	src := startTestValkey(t)
	dst := startTestValkey(t)

	sc := dialTestValkey(t, src.addr)
	mustDo(t, sc, "SET", "full:sync", "v1")
	mustDo(t, sc, "PHSET", "{ph}:full", "/api/v1", "FIELDS", "1", "worker", "worker-full")

	// The sync reader keeps its state (received RDB, rotated AOF) in the
	// working directory, exactly like the codis-shake worker keeps it in the
	// job directory.
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	jobDir := t.TempDir()
	if err := os.Chdir(jobDir); err != nil {
		t.Fatalf("chdir %s: %v", jobDir, err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := reader.NewSyncStandaloneReader(ctx, &reader.SyncReaderOptions{
		Address: src.addr,
		SyncRdb: true,
		SyncAof: true,
	})
	chans := r.StartRead(ctx)
	if len(chans) != 1 {
		t.Fatalf("sync reader returned %d channels, want 1", len(chans))
	}

	dstc, err := redisc.NewClientNoAuth(dst.addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial target %s: %v", dst.addr, err)
	}
	t.Cleanup(func() { _ = dstc.Close() })

	// A redis.Client is single-goroutine: the apply goroutine below and the
	// polling test goroutine each need their own connection.
	applyc, err := redisc.NewClientNoAuth(dst.addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial target %s: %v", dst.addr, err)
	}
	t.Cleanup(func() { _ = applyc.Close() })

	var (
		mu       sync.Mutex
		applyErr error
	)
	applied := make(chan struct{})
	go func() {
		defer close(applied)
		nowDB := 0
		for e := range chans[0] {
			if len(e.Argv) == 0 {
				continue
			}
			if e.DbId != nowDB {
				_, err := applyc.Do("SELECT", strconv.Itoa(e.DbId))
				nowDB = e.DbId
				if err != nil {
					mu.Lock()
					applyErr = fmt.Errorf("select %d: %w", e.DbId, err)
					mu.Unlock()
					continue
				}
			}
			if _, err := applyc.Do(e.Argv[0], stringSliceToAny(e.Argv[1:])...); err != nil {
				mu.Lock()
				if applyErr == nil {
					applyErr = fmt.Errorf("apply %v: %w", e.Argv[0], err)
				}
				mu.Unlock()
			}
		}
	}()

	waitForCondition(t, 60*time.Second, "PSYNC full sync", func() bool {
		return fmt.Sprint(mustDoQuiet(t, dstc, "GET", "full:sync")) == "v1"
	})

	// Incremental phase: writes issued after the full sync travel through the
	// replication stream (AOF), never through the RDB snapshot.
	mustDo(t, sc, "SET", "incr:key", "v-after-full-sync")
	mustDo(t, sc, "PHSET", "{ph}:full", "/api/v2", "FIELDS", "1", "worker", "worker-incr")

	waitForCondition(t, 30*time.Second, "incremental catch-up", func() bool {
		return fmt.Sprint(mustDoQuiet(t, dstc, "GET", "incr:key")) == "v-after-full-sync" &&
			phgetField(t, dstc, "{ph}:full", "/api/v2", "worker") == "worker-incr"
	})

	cancel()
	select {
	case <-applied:
	case <-time.After(30 * time.Second):
		t.Fatal("sync reader did not stop after a context cancel")
	}
	mu.Lock()
	err = applyErr
	mu.Unlock()
	if err != nil {
		t.Fatalf("applying sync entries: %v", err)
	}

	// Both phases are visible on the target.
	if got := fmt.Sprint(mustDo(t, dstc, "GET", "full:sync")); got != "v1" {
		t.Errorf("full sync key = %q, want v1", got)
	}
	if got := phgetField(t, dstc, "{ph}:full", "/api/v1", "worker"); got != "worker-full" {
		t.Errorf("full sync path hash field = %q, want worker-full", got)
	}
	if got := fmt.Sprint(mustDo(t, dstc, "GET", "incr:key")); got != "v-after-full-sync" {
		t.Errorf("incremental string = %q, want v-after-full-sync", got)
	}
	if got := phgetField(t, dstc, "{ph}:full", "/api/v2", "worker"); got != "worker-incr" {
		t.Errorf("incremental path hash field = %q, want worker-incr", got)
	}
	if s := r.StatusString(); !strings.Contains(s, "syncing aof") {
		t.Errorf("sync reader status = %q, want the aof phase", s)
	}
}

// waitForCondition polls ok until it returns true or the timeout elapses.
func waitForCondition(t *testing.T, timeout time.Duration, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out after %v waiting for %s", timeout, what)
}

// mustDoQuiet is mustDo for polling loops: a failing command is reported as a
// nil reply instead of aborting the test.
func mustDoQuiet(t *testing.T, c *redisc.Client, args ...any) any {
	t.Helper()
	reply, err := c.Do(args[0].(string), args[1:]...)
	if err != nil {
		return nil
	}
	return reply
}

// phgetField reads one field of one path, returning "" when it is missing.
func phgetField(t *testing.T, c *redisc.Client, key, path, field string) string {
	t.Helper()
	reply, err := c.Do("PHGET", key, path, field)
	if err != nil {
		return ""
	}
	fields, ok := reply.([]any)
	if !ok || len(fields) != 1 {
		return ""
	}
	return fmt.Sprint(fields[0])
}

// TestShakeScanReaderValkey92 covers scan mode: SCAN + DUMP/PTTL + RESTORE
// against a live codis-server holding the same mixed dataset.
func TestShakeScanReaderValkey92(t *testing.T) {
	prev := config.Opt
	config.Opt = config.Default()
	config.Opt.Advanced.RDBRestoreCommandBehavior = "rewrite"
	t.Cleanup(func() { config.Opt = prev })

	src := startTestValkey(t)
	seedMixedValkeyDataset(t, dialTestValkey(t, src.addr))
	dst := startTestValkey(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	opts := &reader.ScanReaderOptions{
		Address: src.addr,
		Scan:    true,
		DBS:     []int{0},
		Count:   100,
	}
	r := reader.NewScanStandaloneReader(ctx, opts)
	chans := r.StartRead(ctx)
	if len(chans) != 1 {
		t.Fatalf("scan reader returned %d channels", len(chans))
	}
	entries := drainEntries(t, chans[0], 60*time.Second)
	if len(entries) == 0 {
		t.Fatal("scan reader produced no entries")
	}
	if !r.StatusConsistent() {
		t.Errorf("scan reader did not finish: %v", r.StatusString())
	}

	applyEntries(t, dst.addr, entries)
	want := snapshotTarget(t, src.addr)
	assertTTLsPresent(t, want)
	assertSameSnapshot(t, want, snapshotTarget(t, dst.addr))
}
