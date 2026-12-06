package reader

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// startScanValkeyServer launches bin/codis-server on a free port and returns its
// address. The test is skipped when the binary was not built.
func startScanValkeyServer(t *testing.T) string {
	t.Helper()
	bin, err := filepath.Abs("../../../bin/codis-server")
	if err != nil {
		t.Fatalf("resolve codis-server: %v", err)
	}
	if _, err := os.Stat(bin); err != nil {
		t.Skip("bin/codis-server not built; run `make codis-server` to enable this integration test")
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
		"--codis-enabled", "yes",
		"--save", "",
		"--appendonly", "no",
		"--daemonize", "yes",
		"--logfile", filepath.Join(dir, "server.log"),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start codis-server: %v (%s)", err, out)
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	waitScanServerReady(t, addr, dir)
	t.Cleanup(func() { shutdownScanServer(addr) })
	return addr
}

func waitScanServerReady(t *testing.T, addr, dir string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	data, _ := os.ReadFile(filepath.Join(dir, "server.log"))
	t.Fatalf("codis-server %s did not become ready: %s", addr, data)
}

func shutdownScanServer(addr string) {
	conn, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return
	}
	_, _ = conn.Write([]byte("*2\r\n$8\r\nSHUTDOWN\r\n$6\r\nNOSAVE\r\n"))
	_ = conn.Close()
	// Wait until the daemonized server has actually released the port. Without
	// this the t.TempDir() cleanup can race with the dying process still
	// appending to its log file ("directory not empty").
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err != nil {
			return
		}
		_ = c.Close()
		time.Sleep(25 * time.Millisecond)
	}
}

func newScanTestClient(t *testing.T, addr string) *client.Redis {
	t.Helper()
	c := client.NewRedisClient(context.Background(), addr, "", "", false, client.TlsConfig{}, false)
	t.Cleanup(c.Close)
	return c
}

// applyScanEntries replays the reader entries on a real target, exactly like the
// writer does (SELECT per DB, then the command).
func applyScanEntries(t *testing.T, addr string, ch <-chan *entry.Entry) int {
	c := client.NewRedisClient(context.Background(), addr, "", "", false, client.TlsConfig{}, false)
	defer c.Close()
	db := 0
	applied := 0
	for e := range ch {
		if e.DbId != db {
			c.Do("SELECT", strconv.Itoa(e.DbId))
			db = e.DbId
		}
		args := make([]interface{}, len(e.Argv)-1)
		for i, arg := range e.Argv[1:] {
			args[i] = arg
		}
		c.Do(append([]interface{}{e.Argv[0]}, args...)...)
		applied++
	}
	return applied
}

// scanDBSnapshot reads every string key of one database together with its value
// and with the presence (not the exact value) of a TTL.
func scanDBSnapshot(t *testing.T, addr string, db int) (map[string]string, map[string]bool) {
	c := client.NewRedisClient(context.Background(), addr, "", "", false, client.TlsConfig{}, false)
	defer c.Close()
	if db != 0 {
		c.Do("SELECT", strconv.Itoa(db))
	}
	values := map[string]string{}
	hasTTL := map[string]bool{}
	var cursor uint64
	for {
		var keys []string
		cursor, keys = c.Scan(cursor, 1000)
		for _, key := range keys {
			if v, ok := c.Do("GET", key).(string); ok {
				values[key] = v
			}
			if pttl, ok := c.Do("PTTL", key).(int64); ok {
				hasTTL[key] = pttl > 0
			}
		}
		if cursor == 0 {
			return values, hasTTL
		}
	}
}

func scanStatesEqual(t *testing.T, srcAddr, dstAddr string, db int) (bool, string) {
	sv, st := scanDBSnapshot(t, srcAddr, db)
	dv, dt := scanDBSnapshot(t, dstAddr, db)
	if len(sv) != len(dv) {
		return false, fmt.Sprintf("key count source=%d target=%d", len(sv), len(dv))
	}
	for key, want := range sv {
		if got, ok := dv[key]; !ok || got != want {
			return false, fmt.Sprintf("key %s source=%q target=%q (exists=%v)", key, want, got, ok)
		}
		if st[key] != dt[key] {
			return false, fmt.Sprintf("key %s ttl source=%v target=%v", key, st[key], dt[key])
		}
	}
	for key := range dv {
		if _, ok := sv[key]; !ok {
			return false, fmt.Sprintf("target has extra key %s", key)
		}
	}
	return true, ""
}

func waitScanStatesEqual(t *testing.T, srcAddr, dstAddr string, db int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		ok, diff := scanStatesEqual(t, srcAddr, dstAddr, db)
		if ok {
			return
		}
		last = diff
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("source and target did not converge: %s", last)
}

func waitScanFinished(t *testing.T, r Reader, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if r.Status().(scanStandaloneReaderStat).ScanFinished {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("scan phase did not finish")
}

// TestScanReaderKSNConsistency is the KSN end-to-end check: a SCAN+KSN reader
// against a real server, with overwrites, deletes and new keys that are only
// visible through keyspace notifications, must converge to the exact source
// state on the target.
func TestScanReaderKSNConsistency(t *testing.T) {
	srcAddr := startScanValkeyServer(t)
	dstAddr := startScanValkeyServer(t)
	src := newScanTestClient(t, srcAddr)

	src.Do("CONFIG", "SET", "notify-keyspace-events", "KEA")

	const keys = 200
	for i := 0; i < keys; i++ {
		key := fmt.Sprintf("k:%03d", i)
		src.Do("SET", key, fmt.Sprintf("v:%d", i))
		if i%10 == 0 {
			src.Do("PEXPIRE", key, "600000")
		}
	}

	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.RDBRestoreCommandBehavior = "rewrite" })
	opts := scanTestOptions(t, srcAddr)
	opts.KSN = true
	opts.Count = 25
	opts.DumpParallel = 2
	opts.QueueSize = 256

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := NewScanStandaloneReader(ctx, opts)
	ch := r.StartRead(ctx)[0]
	appliedCh := make(chan int, 1)
	go func() { appliedCh <- applyScanEntries(t, dstAddr, ch) }()

	// Let the SCAN phase finish so every change below travels through the
	// keyspace-notification path (and its dedup) only.
	waitScanFinished(t, r, 30*time.Second)

	for i := 0; i < 40; i++ {
		src.Do("SET", fmt.Sprintf("k:%03d", i), "v2")
	}
	for i := 100; i < 105; i++ {
		src.Do("DEL", fmt.Sprintf("k:%03d", i))
	}
	for i := 0; i < 10; i++ {
		src.Do("SET", fmt.Sprintf("n:%02d", i), fmt.Sprintf("nv:%d", i))
	}
	// A burst of rewrites of one key: KSN dedup coalesces the in-flight events and
	// the last value must still win.
	for i := 0; i < 8; i++ {
		src.Do("SET", "k:150", fmt.Sprintf("burst:%d", i))
	}

	waitScanStatesEqual(t, srcAddr, dstAddr, 0, 30*time.Second)

	cancel()
	applied := <-appliedCh
	if applied == 0 {
		t.Fatalf("no entries were produced")
	}
	// The final state must still match after the reader stopped.
	waitScanStatesEqual(t, srcAddr, dstAddr, 0, 10*time.Second)
	t.Logf("applied %d entries; source and target converge", applied)
}
