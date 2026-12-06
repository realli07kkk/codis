package engine

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/tools/codis-bench/internal/keyspace"
	"github.com/CodisLabs/codis/tools/codis-bench/internal/resp"
)

// fakeRedis is a fast, concurrent in-memory RESP2 server for self-check tests.
type fakeRedis struct {
	ln net.Listener

	mu               sync.RWMutex
	store            map[string]string
	config           map[string]string
	aofRewrite       atomic.Int32
	rdbBgsave        atomic.Int32
	aofRewriteStatus atomic.Value // string
	injectErrLeft    atomic.Int64
	requireUser      string
	requirePass      string
}

func newFakeRedis(t *testing.T) *fakeRedis {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeRedis{
		ln:    ln,
		store: make(map[string]string, 4096),
		config: map[string]string{
			"appendonly": "yes",
			"save":       "3600 1",
		},
	}
	f.aofRewriteStatus.Store("ok")
	go f.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return f
}

func (f *fakeRedis) addr() string { return f.ln.Addr().String() }

func (f *fakeRedis) serve() {
	for {
		c, err := f.ln.Accept()
		if err != nil {
			return
		}
		go f.handleConn(c)
	}
}

func (f *fakeRedis) handleConn(c net.Conn) {
	defer c.Close()
	br := bufio.NewReaderSize(c, 64*1024)
	bw := bufio.NewWriterSize(c, 64*1024)
	authed := (f.requirePass == "")
	for {
		args, err := readRESPArray(br)
		if err != nil {
			return
		}
		if len(args) == 0 {
			continue
		}
		cmd := strings.ToUpper(args[0])
		if cmd == "AUTH" {
			if len(args) == 3 && args[1] == f.requireUser && args[2] == f.requirePass {
				authed = true
				_, _ = bw.WriteString("+OK\r\n")
			} else if len(args) == 2 && f.requireUser == "" && args[1] == f.requirePass {
				authed = true
				_, _ = bw.WriteString("+OK\r\n")
			} else {
				_, _ = bw.WriteString("-WRONGPASS invalid credentials\r\n")
			}
			_ = bw.Flush()
			continue
		}
		if !authed {
			_, _ = bw.WriteString("-NOAUTH Authentication required.\r\n")
			_ = bw.Flush()
			continue
		}
		if cmd == "GET" || cmd == "SET" || cmd == "MGET" || cmd == "MSET" {
			if f.injectErrLeft.Add(-1) >= 0 {
				_, _ = bw.WriteString("-ERR injected failure\r\n")
				if br.Buffered() == 0 {
					_ = bw.Flush()
				}
				continue
			}
		}

		switch cmd {
		case "PING":
			_, _ = bw.WriteString("+PONG\r\n")
		case "SELECT":
			_, _ = bw.WriteString("+OK\r\n")
		case "FLUSHALL":
			f.mu.Lock()
			clear(f.store)
			f.mu.Unlock()
			_, _ = bw.WriteString("+OK\r\n")
		case "DBSIZE":
			f.mu.RLock()
			n := len(f.store)
			f.mu.RUnlock()
			fmt.Fprintf(bw, ":%d\r\n", n)
		case "SET":
			if len(args) >= 3 {
				f.mu.Lock()
				f.store[args[1]] = args[2]
				f.mu.Unlock()
				_, _ = bw.WriteString("+OK\r\n")
			} else {
				_, _ = bw.WriteString("-ERR wrong number of arguments\r\n")
			}
		case "GET":
			f.mu.RLock()
			v, ok := f.store[args[1]]
			f.mu.RUnlock()
			if !ok {
				_, _ = bw.WriteString("$-1\r\n")
			} else {
				fmt.Fprintf(bw, "$%d\r\n%s\r\n", len(v), v)
			}
		case "MSET":
			f.mu.Lock()
			for i := 1; i+1 < len(args); i += 2 {
				f.store[args[i]] = args[i+1]
			}
			f.mu.Unlock()
			_, _ = bw.WriteString("+OK\r\n")
		case "MGET":
			n := len(args) - 1
			fmt.Fprintf(bw, "*%d\r\n", n)
			f.mu.RLock()
			for _, k := range args[1:] {
				if v, ok := f.store[k]; ok {
					fmt.Fprintf(bw, "$%d\r\n%s\r\n", len(v), v)
				} else {
					_, _ = bw.WriteString("$-1\r\n")
				}
			}
			f.mu.RUnlock()
		case "EXISTS":
			f.mu.RLock()
			_, ok := f.store[args[1]]
			f.mu.RUnlock()
			if ok {
				_, _ = bw.WriteString(":1\r\n")
			} else {
				_, _ = bw.WriteString(":0\r\n")
			}
		case "SCAN":
			limit := 10
			f.mu.RLock()
			keys := make([]string, 0, limit)
			for k := range f.store {
				keys = append(keys, k)
				if len(keys) >= limit {
					break
				}
			}
			f.mu.RUnlock()
			fmt.Fprintf(bw, "*2\r\n$1\r\n0\r\n*%d\r\n", len(keys))
			for _, k := range keys {
				fmt.Fprintf(bw, "$%d\r\n%s\r\n", len(k), k)
			}
		case "SLOTSINFO":
			var counts [keyspace.MaxSlotNum]int64
			f.mu.RLock()
			for k := range f.store {
				counts[keyspace.Slot([]byte(k))]++
			}
			f.mu.RUnlock()
			nonEmpty := 0
			for _, c := range counts {
				if c > 0 {
					nonEmpty++
				}
			}
			fmt.Fprintf(bw, "*%d\r\n", nonEmpty)
			for sl, c := range counts {
				if c > 0 {
					fmt.Fprintf(bw, "*2\r\n:%d\r\n:%d\r\n", sl, c)
				}
			}
		case "CONFIG":
			if len(args) >= 3 && strings.EqualFold(args[1], "GET") {
				f.mu.RLock()
				v := f.config[strings.ToLower(args[2])]
				f.mu.RUnlock()
				fmt.Fprintf(bw, "*2\r\n$%d\r\n%s\r\n$%d\r\n%s\r\n", len(args[2]), args[2], len(v), v)
			} else if len(args) >= 4 && strings.EqualFold(args[1], "SET") {
				f.mu.Lock()
				f.config[strings.ToLower(args[2])] = args[3]
				f.mu.Unlock()
				_, _ = bw.WriteString("+OK\r\n")
			} else {
				_, _ = bw.WriteString("-ERR bad CONFIG\r\n")
			}
		case "INFO":
			statusStr, _ := f.aofRewriteStatus.Load().(string)
			body := fmt.Sprintf(
				"# Persistence\r\naof_enabled:1\r\naof_rewrite_in_progress:%d\r\nrdb_bgsave_in_progress:%d\r\naof_last_bgrewrite_status:%s\r\naof_current_size:1024\r\naof_base_size:512\r\n"+
					"# Memory\r\nused_memory:1048576\r\nused_memory_rss:2097152\r\n"+
					"# Clients\r\nconnected_clients:4\r\n"+
					"# CPU\r\nused_cpu_sys:0.10\r\nused_cpu_user:0.20\r\n",
				f.aofRewrite.Load(), f.rdbBgsave.Load(), statusStr,
			)
			fmt.Fprintf(bw, "$%d\r\n%s\r\n", len(body), body)
		default:
			_, _ = bw.WriteString("-ERR unknown command\r\n")
		}
		if br.Buffered() == 0 {
			if err := bw.Flush(); err != nil {
				return
			}
		}
	}
}

func readRESPArray(br *bufio.Reader) ([]string, error) {
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("bad array header %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("bad array len %q", line)
	}
	args := make([]string, n)
	for i := 0; i < n; i++ {
		hlen, err := br.ReadString('\n')
		if err != nil {
			return nil, err
		}
		hlen = strings.TrimRight(hlen, "\r\n")
		if !strings.HasPrefix(hlen, "$") {
			return nil, fmt.Errorf("bad bulk header %q", hlen)
		}
		blen, err := strconv.Atoi(hlen[1:])
		if err != nil || blen < 0 {
			return nil, fmt.Errorf("bad bulk len %q", hlen)
		}
		buf := make([]byte, blen+2)
		if _, err := io.ReadFull(br, buf); err != nil {
			return nil, err
		}
		args[i] = string(buf[:blen])
	}
	return args, nil
}

func TestPrepopulateAndCleanBenchmark(t *testing.T) {
	srv := newFakeRedis(t)
	cfg := Config{
		Targets:             []string{srv.addr()},
		Masters:             []string{srv.addr()},
		Workload:            WorkloadMixed,
		ReadWeight:          9,
		WriteWeight:         1,
		KeyPrefix:           "cb:",
		Keyspace:            2048,
		ValueSize:           32,
		ValueMode:           keyspace.ValueModeRandom,
		Workers:             2,
		ConnsPerWorker:      2,
		Pipeline:            8,
		WarmupSec:           0.05,
		DurationSec:         0.15,
		Samples:             3,
		MaxRetries:          1,
		MaxExtraSamples:     0,
		MaxCV:               0.50,
		MaxGenCPU:           0.99,
		AllowFlushAll:       true,
		CheckShardBalance:   true,
		PersistenceMode:     PersistenceKeep,
		InterferencePollSec: 0.05,
	}

	prep, err := Prepopulate(context.Background(), cfg, false)
	if err != nil {
		t.Fatalf("Prepopulate failed: %v", err)
	}
	if !prep.Flushed || !prep.DBSizeMatched || prep.TotalDBSize != 2048 {
		t.Fatalf("unexpected prepopulate report: %+v", prep)
	}
	if !prep.PlaceholderCheckOK || !prep.SlotsInfoAvailable {
		t.Fatalf("expected PlaceholderCheckOK and SlotsInfoAvailable: %+v", prep)
	}
	if prep.KeySlotCoverage.CoveredSlots < 800 {
		t.Fatalf("expected wide slot coverage for 2048 keys, got %d", prep.KeySlotCoverage.CoveredSlots)
	}

	res, err := RunBenchmark(context.Background(), cfg)
	if err != nil {
		t.Fatalf("RunBenchmark failed: %v", err)
	}
	if res.AllInvalid || res.ValidSamples != 3 || res.TotalErrors != 0 {
		t.Fatalf("expected 3 valid samples with 0 errors, got valid=%d invalid=%d errs=%d",
			res.ValidSamples, res.InvalidSamples, res.TotalErrors)
	}
	if res.RPS.Median <= 0 || res.Latency.Count == 0 {
		t.Fatalf("expected positive RPS and latency samples: %+v", res)
	}
}

func TestErrorInvalidatesSampleAndRetainsAuditTrail(t *testing.T) {
	srv := newFakeRedis(t)
	cfg := Config{
		Targets:             []string{srv.addr()},
		Masters:             []string{srv.addr()},
		Workload:            WorkloadSet,
		Keyspace:            256,
		Workers:             1,
		ConnsPerWorker:      1,
		Pipeline:            4,
		WarmupSec:           0,
		Requests:            40,
		Samples:             1,
		MaxRetries:          2,
		MaxExtraSamples:     0,
		MaxGenCPU:           0.99,
		AllowFlushAll:       true,
		InterferencePollSec: 0.1,
	}
	// Inject 3 server errors so attempt 1 fails and is invalidated, then attempt 2 succeeds.
	srv.injectErrLeft.Store(3)

	res, err := RunBenchmark(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.InvalidSamples != 1 || res.ValidSamples != 1 || res.TotalAttempts != 2 {
		t.Fatalf("expected 1 invalid + 1 valid (2 attempts), got invalid=%d valid=%d total=%d",
			res.InvalidSamples, res.ValidSamples, res.TotalAttempts)
	}
	if res.Samples[0].Valid || res.Samples[0].Errors == 0 {
		t.Fatalf("attempt 1 must be retained as invalid with nonzero errors: %+v", res.Samples[0])
	}
	if res.Samples[0].ErrorTypes[string(resp.ErrKindServer)] == 0 {
		t.Fatalf("expected server_err classification, got %v", res.Samples[0].ErrorTypes)
	}
	if !res.Samples[1].Valid || res.Samples[1].Errors != 0 {
		t.Fatalf("attempt 2 must succeed cleanly: %+v", res.Samples[1])
	}
}

func TestInterferenceDetectionInvalidatesSample(t *testing.T) {
	srv := newFakeRedis(t)
	// Simulate active AOF rewrite during sample window (§11.1).
	srv.aofRewrite.Store(1)

	cfg := Config{
		Targets:             []string{srv.addr()},
		Masters:             []string{srv.addr()},
		Workload:            WorkloadSet,
		Keyspace:            128,
		Workers:             1,
		ConnsPerWorker:      1,
		Pipeline:            4,
		WarmupSec:           0,
		Requests:            40,
		Samples:             1,
		MaxRetries:          0,
		MaxExtraSamples:     0,
		MaxGenCPU:           0.99,
		InterferencePollSec: 0.05,
	}
	res, err := RunBenchmark(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !res.AllInvalid || res.ValidSamples != 0 || res.InvalidSamples != 1 {
		t.Fatalf("expected sample invalidated by aof_rewrite_in_progress, got %+v", res)
	}
	if !res.Samples[0].Interference.Detected {
		t.Fatalf("expected Interference.Detected=true")
	}

	// Also verify aof_last_bgrewrite_status != ok triggers interference.
	srv.aofRewrite.Store(0)
	srv.aofRewriteStatus.Store("err")
	snap := ProbeMasterInfo(srv.addr(), resp.Options{})
	if reasons := CheckSnapshotInterference(snap); len(reasons) == 0 {
		t.Fatalf("expected interference for aof_last_bgrewrite_status=err")
	}
}

func TestGeneratorLimitedDetection(t *testing.T) {
	srv := newFakeRedis(t)
	cfg := Config{
		Targets:              []string{srv.addr()},
		Masters:              []string{srv.addr()},
		Workload:             WorkloadSet,
		Keyspace:             256,
		Workers:              2,
		ConnsPerWorker:       1,
		Pipeline:             8,
		WarmupSec:            0,
		DurationSec:          0.1,
		Samples:              1,
		MaxRetries:           0,
		MaxExtraSamples:      0,
		MaxGenCPU:            0.99,
		CalibratedCeilingRPS: 10, // tiny ceiling forces rps > 70% * ceiling => generator_limited
		InterferencePollSec:  0.1,
	}
	res, err := RunBenchmark(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !res.GeneratorLimited || res.Verdict != "generator_limited" {
		t.Fatalf("expected generator_limited verdict, got limited=%v verdict=%q reasons=%v",
			res.GeneratorLimited, res.Verdict, res.GeneratorLimitReasons)
	}
}

func TestPersistenceDisableAndRestore(t *testing.T) {
	srv := newFakeRedis(t)
	saved, restore, err := ApplyPersistenceDisable([]string{srv.addr()}, resp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if len(saved) != 1 || saved[0].AppendOnly != "yes" || saved[0].Save != "3600 1" {
		t.Fatalf("unexpected saved persistence: %+v", saved)
	}
	cli, err := resp.Dial(srv.addr(), resp.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	if v, _ := cli.ConfigGet("appendonly"); v != "no" {
		t.Fatalf("expected appendonly=no while disabled, got %q", v)
	}
	if v, _ := cli.ConfigGet("save"); v != "" {
		t.Fatalf("expected save=\"\" while disabled, got %q", v)
	}
	if errs := restore(); len(errs) > 0 {
		t.Fatalf("restore errors: %v", errs)
	}
	if v, _ := cli.ConfigGet("appendonly"); v != "yes" {
		t.Fatalf("expected appendonly restored to yes, got %q", v)
	}
	if v, _ := cli.ConfigGet("save"); v != "3600 1" {
		t.Fatalf("expected save restored to '3600 1', got %q", v)
	}
}

func TestMultikeyCrossSlotAndSoak(t *testing.T) {
	srv := newFakeRedis(t)
	cfg := Config{
		Targets:             []string{srv.addr()},
		Masters:             []string{srv.addr()},
		Workload:            WorkloadMGet,
		Keyspace:            1024,
		MultikeyBatch:       50,
		Workers:             1,
		ConnsPerWorker:      2,
		Pipeline:            2,
		WarmupSec:           0,
		Requests:            20,
		Samples:             1,
		MaxGenCPU:           0.99,
		AllowFlushAll:       true,
		InterferencePollSec: 0.1,
	}
	if _, err := Prepopulate(context.Background(), cfg, false); err != nil {
		t.Fatal(err)
	}
	res, err := RunBenchmark(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.AllInvalid || res.TotalErrors != 0 {
		t.Fatalf("multikey MGET failed: %+v", res)
	}
	if res.Samples[0].AvgUniqueSlotsPerBatch < 40 {
		t.Fatalf("expected cross-slot batch >= 40 unique slots, got %.1f", res.Samples[0].AvgUniqueSlotsPerBatch)
	}

	// Short soak smoke check.
	soakRes, err := RunSoak(context.Background(), cfg, 300*time.Millisecond, 150*time.Millisecond, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if soakRes.TotalOps == 0 || soakRes.TotalErrors != 0 || len(soakRes.Intervals) < 1 {
		t.Fatalf("unexpected soak result: %+v", soakRes)
	}
}
