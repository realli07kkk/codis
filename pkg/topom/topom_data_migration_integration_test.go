package topom

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/migration"
	"github.com/CodisLabs/codis/pkg/utils/redis"
)

// 每个实例只绑定回环地址，校验进程号后才允许写入。
type migrationRedis struct {
	t    *testing.T
	addr string
	c    *redis.Client
}

func startMigrationRedis(t *testing.T, binary string, args ...string) *migrationRedis {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	dir := t.TempDir()
	logfile := filepath.Join(dir, "server.log")
	opts := []string{"--bind", "127.0.0.1", "--port", port, "--save", "", "--appendonly", "no", "--dir", dir, "--daemonize", "no", "--logfile", logfile, "--repl-diskless-sync-delay", "0"}
	cmd := exec.Command(binary, append(opts, args...)...)
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Signal(syscall.SIGTERM); _ = cmd.Wait() })
	for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); {
		time.Sleep(40 * time.Millisecond)
		c, err := redis.NewClientNoAuth(addr, 3*time.Second)
		if err != nil {
			continue
		}
		info, err := c.Do("INFO", "server")
		if err == nil && strings.Contains(fmt.Sprintf("%s", info), fmt.Sprintf("process_id:%d\r", cmd.Process.Pid)) {
			t.Cleanup(func() { _ = c.Close() })
			return &migrationRedis{t, addr, c}
		}
		_ = c.Close()
	}
	b, _ := os.ReadFile(logfile)
	t.Fatalf("failed to start test server: %s", b)
	return nil
}

func (r *migrationRedis) do(cmd string, args ...any) any {
	r.t.Helper()
	v, err := r.c.Do(cmd, args...)
	if err != nil {
		r.t.Fatalf("%s: %v", cmd, err)
	}
	return v
}

func (r *migrationRedis) get(key string) string { return fmt.Sprint(r.do("GET", key)) }

func waitMigrationCheck(t *testing.T, check func() bool) {
	t.Helper()
	for deadline := time.Now().Add(12 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if check() {
			return
		}
	}
	t.Fatal("migration condition not met")
}

func migrationServerBinary(t *testing.T) string {
	t.Helper()
	if path := os.Getenv("CODIS_TEST_CODIS_SERVER"); path != "" {
		return path
	}
	const valkey = "../../bin/codis-server"
	if _, err := os.Stat(valkey); err != nil {
		t.Skip("make codis-server to enable integration tests")
	}
	return valkey
}

func TestDataMigrationRealWorker(t *testing.T) {
	if testing.Short() {
		t.Skip("真实 worker 需要临时 Redis 进程")
	}
	valkey := migrationServerBinary(t)
	externalRedis := os.Getenv("CODIS_TEST_REDIS_SERVER")

	bin := filepath.Join(t.TempDir(), "codis-shake")
	if out, err := exec.Command("go", "build", "-mod=readonly", "-o", bin, "../../cmd/shake").CombinedOutput(); err != nil {
		t.Fatalf("build worker: %s (%v)", out, err)
	}
	manager := func(t *testing.T) *DataMigrationManager {
		cfg := NewDefaultConfig()
		cfg.DataMigrationEnabled = true
		cfg.DataMigrationShakeBin = bin
		cfg.DataMigrationWorkspace = t.TempDir()
		m := newDataMigrationManager(cfg, nil)
		m.pollInterval = 40 * time.Millisecond
		t.Cleanup(m.Close)
		return m
	}
	request := func(src, dst *migrationRedis, mode string) *DataMigrationCreateRequest {
		return &DataMigrationCreateRequest{Name: "integration", Mode: mode, Source: standaloneEndpoint(src.addr), Target: standaloneEndpoint(dst.addr)}
	}
	create := func(t *testing.T, m *DataMigrationManager, req *DataMigrationCreateRequest) string {
		t.Helper()
		job, err := m.Create(req)
		if err != nil {
			t.Fatal(err)
		}
		return job.ID
	}
	end := func(t *testing.T, m *DataMigrationManager, id, state string) *DataMigrationJob {
		t.Helper()
		j := waitForDataMigrationState(t, m, id, true)
		if j.State != state {
			t.Fatalf("state=%s want %s, %s, %s", j.State, state, j.Error, j.ConsoleTail)
		}
		return j
	}
	stop := func(t *testing.T, m *DataMigrationManager, id string) {
		t.Helper()
		if err := m.Stop(id); err != nil {
			t.Fatal(err)
		}
		j := end(t, m, id, DataMigrationStateStopped)
		if j.Error != "" || j.ExitCode == nil || *j.ExitCode != 0 || j.Stats.Stale {
			t.Fatalf("stop error %s, %s", j.Error, j.ConsoleTail)
		}
	}

	t.Run("filtered-snapshot-keeps-target", func(t *testing.T) {
		src := startMigrationRedis(t, valkey)
		dst := startMigrationRedis(t, valkey)
		m := manager(t)
		src.do("SET", "source", "one")
		dst.do("SET", "target", "keep")
		for _, mode := range []string{"scan", "rdb", "sync"} {
			r := request(src, dst, mode)
			r.EmptyDBBeforeSync = true
			r.Filter.AllowCommand = []string{"GET", "SET"}
			if _, err := m.Create(r); err == nil || !strings.Contains(err.Error(), "RESTORE") {
				t.Fatalf("%s accepted unsafe whitelist: %v", mode, err)
			}
			r.Filter = migration.Filter{AllowKeyPrefix: []string{"missing:"}}
			j := end(t, m, create(t, m, r), DataMigrationStateFailed)
			if !strings.Contains(j.ConsoleTail, "refused FLUSHALL") || dst.get("target") != "keep" {
				t.Fatalf("%s empty snapshot: %s", mode, j.ConsoleTail)
			}
		}
	})
	t.Run("cross-db-incremental", func(t *testing.T) {
		src := startMigrationRedis(t, valkey)
		dst := startMigrationRedis(t, valkey)
		m := manager(t)
		src.do("SET", "original", "value")
		r := request(src, dst, "sync")
		r.Filter.AllowDB = []int{0}
		id := create(t, m, r)
		waitDataMigrationPhase(t, m, id, "syncing aof")
		src.do("COPY", "original", "copy", "DB", 1)
		j := end(t, m, id, DataMigrationStateFailed)
		dst.do("SELECT", 1)
		if !strings.Contains(j.ConsoleTail, "DB filter boundary") || dst.do("GET", "copy") != nil || j.Stats.Consistent {
			t.Fatalf("bad cross-DB replay: %s", j.ConsoleTail)
		}
	})
	t.Run("wrong-target-shard", func(t *testing.T) {
		src := startMigrationRedis(t, valkey)
		a := startMigrationRedis(t, valkey, "--codis-enabled", "yes")
		b := startMigrationRedis(t, valkey, "--codis-enabled", "yes")
		m := manager(t)
		const key = "app:63"
		src.do("SET", key, "source")
		b.do("SET", key, "old")
		b.do("SELECT", 1)
		b.do("SET", key, "wrong-db-old")
		b.do("SELECT", 0)
		r := request(src, a, "sync")
		r.Target = DataMigrationEndpointRequest{Kind: "codis", CodisScope: "manual", Shards: []DataMigrationShardRequest{{Address: a.addr, SlotEnd: 511}, {Address: b.addr, SlotStart: 512, SlotEnd: 1023}}}
		id := create(t, m, r)
		waitMigrationCheck(t, func() bool { return a.get(key) == "source" })
		stop(t, m, id)
		j, _ := m.Get(id)
		if j.Stats.Consistent || j.Stats.ExtraKeys != 2 || j.Stats.MisplacedKeys != 2 || b.get(key) != "old" {
			t.Fatalf("unaccounted wrong shard: %+v", j.Stats)
		}
	})
	t.Run("protect-existing-db", func(t *testing.T) {
		s := startMigrationRedis(t, valkey)
		d := startMigrationRedis(t, valkey, "--databases", "1")
		m := manager(t)
		s.do("SELECT", 1)
		s.do("SET", "same", "db1")
		d.do("SET", "same", "original")
		for _, mode := range []string{"scan", "rdb"} {
			j := end(t, m, create(t, m, request(s, d, mode)), DataMigrationStateFailed)
			if d.get("same") != "original" || !strings.Contains(j.ConsoleTail, "SELECT") {
				t.Fatalf("wrong DB modified or SELECT not checked: %s", j.ConsoleTail)
			}
		}

		// 初次预检只有 DB0，增量阶段才出现 DB1。即使预检通过也必须等 SELECT 成功。
		s.do("DEL", "same")
		id := create(t, m, request(s, d, "sync"))
		waitDataMigrationPhase(t, m, id, "syncing aof")
		s.do("SET", "same", "live")
		j := end(t, m, id, DataMigrationStateFailed)
		if d.get("same") != "original" || !strings.Contains(j.ConsoleTail, "SELECT") {
			t.Fatalf("incremental write reached wrong DB: %s", j.ConsoleTail)
		}
	})
	t.Run("flush-requires-readable-snapshot", func(t *testing.T) {
		s := startMigrationRedis(t, valkey)
		d := startMigrationRedis(t, valkey)
		m := manager(t)
		s.do("SET", "sample", "one")
		d.do("SET", "original", "keep")
		s.do("ACL", "SETUSER", "migrate", "on", ">test", "~*", "+ping", "+info", "+replconf")
		req := request(s, d, "rdb")
		req.Source.Username, req.Source.Password = "migrate", "test"
		req.EmptyDBBeforeSync = true
		j := end(t, m, create(t, m, req), DataMigrationStateFailed)
		if d.get("original") != "keep" || !strings.Contains(j.ConsoleTail, "NOPERM") {
			t.Fatalf("flush before PSYNC: %s", j.ConsoleTail)
		}
		req.Source = standaloneEndpoint(s.addr)
		d.do("ACL", "SETUSER", "limited", "on", ">test", "~*", "+ping", "+info", "+flushall", "+acl|dryrun")
		req.Target.Username, req.Target.Password = "limited", "test"
		j = end(t, m, create(t, m, req), DataMigrationStateFailed)
		if d.get("original") != "keep" || !strings.Contains(j.ConsoleTail, "ACL DRYRUN") {
			t.Fatalf("cleared without RESTORE permission: %s", j.ConsoleTail)
		}
		req.Target = standaloneEndpoint(d.addr)
		end(t, m, create(t, m, req), DataMigrationStateSucceeded)
		if d.do("GET", "original") != nil || d.get("sample") != "one" {
			t.Fatal("snapshot not restored after explicit flush")
		}
	})
	t.Run("external-cancel", func(t *testing.T) {
		s := startMigrationRedis(t, valkey)
		d := startMigrationRedis(t, valkey)
		m := manager(t)
		for i := 0; i < 20; i++ {
			var args []any
			for k := 0; k < 200; k++ {
				args = append(args, fmt.Sprintf("k:%d:%d", i, k), "v")
			}
			s.do("MSET", args...)
		}
		req := request(s, d, "scan")
		req.ScanCount, req.ScanQueueSize, req.ScanDumpParallel, req.PipelineCountLimit, req.TargetRedisMaxQPS = 1, 1, 1, 1, 1000
		id := create(t, m, req)
		waitMigrationCheck(t, func() bool { return d.do("DBSIZE").(int64) > 20 })
		task, err := m.task(id)
		if err != nil {
			t.Fatal(err)
		}
		if err = task.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		j := end(t, m, id, DataMigrationStateFailed)
		if d.do("DBSIZE").(int64) >= 4000 || j.Stats.Consistent {
			t.Fatal("incomplete scan reported as complete")
		}
		// 通过 Dashboard 主动取消使用 stopped，仍然不应被判作完整快照。
		other := startMigrationRedis(t, valkey)
		req.Target = standaloneEndpoint(other.addr)
		id = create(t, m, req)
		waitMigrationCheck(t, func() bool { return other.do("DBSIZE").(int64) > 20 })
		if err := m.Stop(id); err != nil {
			t.Fatal(err)
		}
		j = end(t, m, id, DataMigrationStateStopped)
		if j.Stats.Consistent || other.do("DBSIZE").(int64) >= 4000 || j.ExitCode == nil || *j.ExitCode == 0 {
			t.Fatal("cancelled scan lost its interruption status")
		}
	})
	t.Run("offset-and-rebuild", func(t *testing.T) {
		s := startMigrationRedis(t, valkey)
		d := startMigrationRedis(t, valkey)
		m := manager(t)
		req := request(s, d, "sync")
		req.TargetRedisMaxQPS = 2
		id := create(t, m, req)
		waitDataMigrationPhase(t, m, id, "syncing aof")
		for _, key := range []string{"a", "b", "c", "d", "e", "f"} {
			s.do("SET", key, key)
		}
		waitMigrationCheck(t, func() bool {
			j, _ := m.Get(id)
			if j.Stats.WriteCount != 6 {
				return false
			}
			if d.do("DBSIZE").(int64) >= 6 {
				t.Fatal("no pending data under rate limit")
			}
			if j.Stats.Consistent || j.Stats.AofLagBytes == nil || *j.Stats.AofLagBytes == 0 {
				t.Fatalf("prematurely caught up: %+v", j.Stats)
			}
			return true
		})
		// 这个隔离源只有一个复制连接，尚未应用到目标的 offset 不能满足 WAIT。
		if n := s.do("WAIT", 1, 300); n != int64(0) {
			t.Fatalf("source WAIT acknowledged with %v / 6 keys applied", d.do("DBSIZE"))
		}
		stop(t, m, id)
		final, err := m.Get(id)
		if err != nil {
			t.Fatal(err)
		}
		var progress struct {
			Cutover int64 `json:"cutover_offset"`
			Applied int64 `json:"aof_applied_offset"`
		}
		if err := json.Unmarshal(final.Reader, &progress); err != nil || progress.Cutover == 0 || progress.Applied < progress.Cutover {
			t.Fatalf("missing source offset confirmation: %s, %v", final.Reader, err)
		}
		if d.do("DBSIZE") != int64(6) {
			t.Fatal("stop failed to drain pending entries")
		}
		s.do("DEL", "a")
		req.TargetRedisMaxQPS = 0
		id = create(t, m, req)
		j := waitDataMigrationPhase(t, m, id, "syncing aof")
		if j.Stats.Consistent || j.Stats.ExtraKeys != 1 || d.get("a") != "a" {
			t.Fatalf("silent residual or destructive reconciliation: %+v", j.Stats)
		}
		stop(t, m, id)
	})
	t.Run("filtered-incremental-and-transaction", func(t *testing.T) {
		s := startMigrationRedis(t, valkey)
		d := startMigrationRedis(t, valkey)
		m := manager(t)
		s.do("SET", "app:1", "old")
		s.do("SET", "app:2", "old")
		d.do("SET", "other", "keep")
		req := request(s, d, "sync")
		req.Filter = migration.Filter{AllowKeyPrefix: []string{"app:"}, BlockCommand: []string{"flushall", " flushdb "}}
		id := create(t, m, req)
		waitMigrationCheck(t, func() bool { return d.get("app:2") == "old" })
		s.do("MSET", "app:1", "new", "other", "unrelated")
		s.do("DEL", "app:2", "other")
		s.do("MULTI")
		s.do("SET", "app:a", "1")
		s.do("SET", "app:b", "2")
		s.do("EXEC")
		waitMigrationCheck(t, func() bool { return d.get("app:b") == "2" })
		if d.get("app:1") != "new" || d.do("GET", "app:2") != nil || d.get("other") != "keep" || d.get("app:a") != "1" {
			t.Fatal("mixed key filter lost an update")
		}
		if !strings.Contains(fmt.Sprint(d.do("INFO", "commandstats")), "cmdstat_exec:") {
			t.Fatal("transaction boundaries lost")
		}
		s.do("FLUSHDB")
		s.do("SET", "app:after", "ok")
		waitMigrationCheck(t, func() bool { return d.get("app:after") == "ok" })
		if d.get("other") != "keep" {
			t.Fatal("lowercase FLUSHDB block ineffective")
		}
		stop(t, m, id)
	})
	t.Run("codis-shard-boundaries", func(t *testing.T) {
		s := startMigrationRedis(t, valkey)
		a := startMigrationRedis(t, valkey, "--codis-enabled", "yes")
		b := startMigrationRedis(t, valkey, "--codis-enabled", "yes")
		m := manager(t)
		sharded := DataMigrationEndpointRequest{Kind: "codis", CodisScope: "manual", Shards: []DataMigrationShardRequest{
			{Address: a.addr, SlotEnd: 511}, {Address: b.addr, SlotStart: 512, SlotEnd: 1023},
		}}
		const left, right = "app:63", "app:59"
		if migration.CodisSlot(left) > 511 || migration.CodisSlot(right) < 512 {
			t.Fatal("invalid slot fixture")
		}
		req := request(s, a, "sync")
		req.Target = sharded
		id := create(t, m, req)
		waitDataMigrationPhase(t, m, id, "syncing aof")
		s.do("MULTI")
		s.do("SET", left, "left")
		s.do("SET", right, "right")
		s.do("EXEC")
		j := end(t, m, id, DataMigrationStateFailed)
		if !strings.Contains(j.ConsoleTail, "CROSSSLOT") || a.do("DBSIZE") != int64(0) || b.do("DBSIZE") != int64(0) {
			t.Fatalf("partial transaction: %s", j.ConsoleTail)
		}
		a.do("SET", right, "wrong-shard")
		req = request(a, s, "scan")
		req.Source = sharded
		j = end(t, m, create(t, m, req), DataMigrationStateFailed)
		if !strings.Contains(j.ConsoleTail, "does not own slot") || s.get(right) != "right" {
			t.Fatalf("unexpected foreign slot import: %s", j.ConsoleTail)
		}
		a.do("DEL", right)
		a.do("SET", left, "left")
		b.do("SET", right, "right")
		req.Mode = "sync"
		id = create(t, m, req)
		waitDataMigrationPhase(t, m, id, "syncing aof")
		a.do("FLUSHDB")
		j = end(t, m, id, DataMigrationStateFailed)
		if !strings.Contains(j.ConsoleTail, "unsafe global command") || s.get(right) != "right" {
			t.Fatalf("source FLUSHDB spread to another shard: %s", j.ConsoleTail)
		}
	})
	t.Run("prefer-replica", func(t *testing.T) {
		s := startMigrationRedis(t, valkey)
		host, port, _ := net.SplitHostPort(s.addr)
		replica := startMigrationRedis(t, valkey, "--replicaof", host, port)
		d := startMigrationRedis(t, valkey)
		m := manager(t)
		s.do("SET", "copy", "v")
		waitMigrationCheck(t, func() bool { return replica.get("copy") == "v" })
		req := request(s, d, "scan")
		req.Source.PreferReplica = true
		end(t, m, create(t, m, req), DataMigrationStateSucceeded)
		if d.get("copy") != "v" || !strings.Contains(fmt.Sprint(replica.do("INFO", "commandstats")), "cmdstat_dump:") {
			t.Fatal("SCAN did not use the replica")
		}
		req.Mode = "sync"
		id := create(t, m, req)
		waitMigrationCheck(t, func() bool {
			j, _ := m.Get(id)
			return j.Stats.Consistent
		})
		s.do("SET", "last", "written-on-primary")
		stop(t, m, id)
		if d.get("last") != "written-on-primary" {
			t.Fatal("replica did not reach the primary stop offset")
		}
	})
	t.Run("incremental-busykey", func(t *testing.T) {
		s := startMigrationRedis(t, valkey)
		d := startMigrationRedis(t, valkey)
		m := manager(t)
		s.do("SET", "one", "latest")
		id := create(t, m, request(s, d, "sync"))
		waitMigrationCheck(t, func() bool { return d.get("one") == "latest" })
		d.do("SET", "two", "stale")
		s.do("EVAL", "return redis.call('RESTORE',KEYS[2],0,redis.call('DUMP',KEYS[1]))", 2, "one", "two")
		j := end(t, m, id, DataMigrationStateFailed)
		if !strings.Contains(j.ConsoleTail, "BUSYKEY") || j.Stats.Consistent || strings.Contains(j.ConsoleTail, "latest") {
			t.Fatalf("unexpected RESTORE error: %s", j.ConsoleTail)
		}
	})
	for _, mode := range []string{"scan", "rdb"} {
		t.Run("ttl-"+mode, func(t *testing.T) {
			s := startMigrationRedis(t, valkey)
			d := startMigrationRedis(t, valkey)
			m := manager(t)
			for i := 0; i < 16; i++ {
				s.do("SET", i, "temp", "PX", 900)
			}
			req := request(s, d, mode)
			req.TargetRedisMaxQPS = 8
			j := end(t, m, create(t, m, req), DataMigrationStateSucceeded)
			if j.Stats.WriteCount != 16 {
				t.Fatalf("expected 16 writes: %+v", j.Stats)
			}
			for i := 0; i < 16; i++ {
				if d.do("GET", i) != nil {
					t.Fatalf("expired key %d resurrected", i)
				}
			}
		})
		for _, fromRedis := range []bool{false, true} {
			t.Run(fmt.Sprintf("cross-%s-redis-source-%t", mode, fromRedis), func(t *testing.T) {
				if externalRedis == "" {
					t.Skip("设置 CODIS_TEST_REDIS_SERVER 指向外部 redis-server 可执行文件以测试跨引擎迁移")
				}
				a, b := valkey, externalRedis
				if fromRedis {
					a, b = b, a
				}
				s := startMigrationRedis(t, a)
				d := startMigrationRedis(t, b)
				m := manager(t)
				s.do("SET", "sample", "string", "PX", 600000)
				large := strings.Repeat("\x00\xff", 4096)
				s.do("HSET", "large", "k", large, "perm", "keep")
				s.do("HPEXPIRE", "large", 500000, "FIELDS", 1, "k")
				s.do("HSET", "hash", "k", "v", "perm", "keep")
				s.do("HPEXPIRE", "hash", 600000, "FIELDS", 1, "k")
				s.do("XADD", "stream", "1-0", "f", "message")
				s.do("XGROUP", "CREATE", "stream", "g", "0")
				s.do("XREADGROUP", "GROUP", "g", "c", "STREAMS", "stream", ">")
				req := request(s, d, mode)
				end(t, m, create(t, m, req), DataMigrationStateSucceeded)
				if s.do("PEXPIRETIME", "sample") != d.do("PEXPIRETIME", "sample") {
					t.Fatal("absolute key expiration changed")
				}
				if d.get("sample") != "string" || d.do("XLEN", "stream") != int64(1) || fmt.Sprint(d.do("HGET", "hash", "k")) != "v" {
					t.Fatal("cross-engine value mismatch")
				}
				if d.do("XPENDING", "stream", "g").([]any)[0] != int64(1) {
					t.Fatal("lost stream consumer or PEL")
				}
				if fmt.Sprint(d.do("HGET", "large", "k")) != large {
					t.Fatal("large binary hash value mismatch")
				}
				for _, key := range []string{"hash", "large"} {
					if fmt.Sprint(d.do("HPEXPIRETIME", key, "FIELDS", 2, "k", "perm")) != fmt.Sprint(s.do("HPEXPIRETIME", key, "FIELDS", 2, "k", "perm")) {
						t.Fatalf("%s field expiration mismatch", key)
					}
				}
			})
		}
	}
}
