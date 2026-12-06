package writer

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/config"
)

// startMeasuredRedisServer launches a throwaway redis-server on a loopback port
// for the V7 measurement. It skips when the binary or the environment is not
// available, so the normal test suite never depends on it.
func startMeasuredRedisServer(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("redis-server")
	if err != nil {
		t.Skip("redis-server not found in PATH; skipping the V7 measurement")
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
		"--bind", "127.0.0.1",
		"--dir", dir,
		"--save", "",
		"--appendonly", "no",
		"--daemonize", "no",
	)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Start(); err != nil {
		t.Skipf("start redis-server: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return addr
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Skipf("redis-server did not become ready:\n%s", out.String())
	return ""
}

// measureK5 writes n unique keys of valueSize bytes through one target shard
// with the given lane count and reports throughput plus the writer's flush
// (client write syscall) count. qps 0 disables the shared rate limiter.
func measureK5(t *testing.T, addr string, parallel, n, valueSize, qps int, tag string) {
	t.Helper()
	value := strings.Repeat("v", valueSize)
	w := newK5Writer(t, addr, parallel, func(o *config.ShakeOptions) {
		o.Advanced.TargetRedisMaxQPS = qps
	})

	start := time.Now()
	for i := 0; i < n; i++ {
		w.Write(k5Cmd(0, "SET", fmt.Sprintf("%s:%07d", tag, i), value))
	}
	w.close()
	elapsed := time.Since(start)

	ops := float64(n) / elapsed.Seconds()
	flushes := w.flushCount()
	t.Logf("K5/V7 parallel=%2d qps_cap=%6d keys=%7d value=%5dB elapsed=%9v ops/s=%10.0f flushes=%8d commands/flush=%6.2f",
		parallel, qps, n, valueSize, elapsed.Round(time.Millisecond), ops, flushes, float64(n)/float64(max64(flushes, 1)))
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// TestK5ThroughputMeasurement is the V7 comparison: one connection vs
// WriterParallel=4 against a real redis-server. Enable it with K5_MEASURE=1.
func TestK5ThroughputMeasurement(t *testing.T) {
	if os.Getenv("K5_MEASURE") != "1" {
		t.Skip("set K5_MEASURE=1 to run the V7 throughput measurement")
	}
	initLogForTest(t, "warn")
	addr := startMeasuredRedisServer(t)

	// Small values, many keys: the key count is what the pipeline moves.
	for _, parallel := range []int{1, 4} {
		measureK5(t, addr, parallel, 200000, 64, 0, fmt.Sprintf("small-p%d", parallel))
	}
	// Large values, resembling RESTORE-sized payloads.
	for _, parallel := range []int{1, 4} {
		measureK5(t, addr, parallel, 40000, 4096, 0, fmt.Sprintf("large-p%d", parallel))
	}
	// The production default cap (300000 QPS) must be conserved: the lane count
	// must not multiply it.
	for _, parallel := range []int{1, 4} {
		measureK5(t, addr, parallel, 200000, 64, 300000, fmt.Sprintf("capped-p%d", parallel))
	}
}
