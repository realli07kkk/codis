// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package migration

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	redisc "github.com/CodisLabs/codis/pkg/utils/redis"
)

type testValkeyServer struct {
	addr string
	dir  string
}

// startTestValkeyCodisServer launches bin/codis-server on a free port. Codis
// targets carry `codis-enabled yes`, so every server of the test topology is
// started exactly like codis-dashboard starts a Codis group server. The test is
// skipped when the Valkey codis-server binary was not built.
func startTestValkeyCodisServer(t *testing.T) *testValkeyServer {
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
		"--codis-enabled", "yes",
		"--save", "",
		"--appendonly", "no",
		"--daemonize", "yes",
		"--logfile", filepath.Join(dir, "server.log"),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("start codis-server: %v (%s)", err, out)
	}
	s := &testValkeyServer{addr: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), dir: dir}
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

func (s *testValkeyServer) waitReady(t *testing.T) {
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

func dialTestServer(t *testing.T, addr string) *redisc.Client {
	t.Helper()
	c, err := redisc.NewClientNoAuth(addr, 5*time.Second)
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

// pathHashWorker reads one path hash field, returning "" when it is missing.
func pathHashWorker(t *testing.T, c *redisc.Client, key, path, field string) string {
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

// commandCalls returns how many times cmd was executed, as reported by INFO
// commandstats. It is the per-shard receive counter of the test: a broadcast
// would show the same command on both shards.
func commandCalls(t *testing.T, addr, cmd string) int {
	t.Helper()
	text, err := dialTestServer(t, addr).Do("INFO", "commandstats")
	if err != nil {
		t.Fatalf("INFO commandstats on %s: %v", addr, err)
	}
	var body string
	switch v := text.(type) {
	case string:
		body = v
	case []byte:
		body = string(v)
	default:
		t.Fatalf("INFO commandstats on %s returned %T", addr, text)
	}
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		prefix := "cmdstat_" + cmd + ":"
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		for _, part := range strings.Split(strings.TrimPrefix(line, prefix), ",") {
			if value, ok := strings.CutPrefix(part, "calls="); ok {
				n, err := strconv.Atoi(value)
				if err != nil {
					t.Fatalf("parse %q: %v", line, err)
				}
				return n
			}
		}
	}
	return 0
}

func waitFor(t *testing.T, timeout time.Duration, what string, ok func() bool) {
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

// TestRunPathHashRoutesPerShard runs the production worker (Run) against a
// two-shard Codis target and a source holding Path Hash keys in two different
// Codis slots. The seed is transferred by the full sync (RESTORE), the
// assertions are made on the incremental AOF phase, which is where PHSET
// travels exactly as a client would send it. It pins the P2 fix that CalcKeys
// must return the key of PHSET: without a key spec the filter pipeline has
// nothing to match and the static shard writer broadcasts every PHSET to both
// shards (pkg/migration/topology.go StaticClusterWriter.Write).
func TestRunPathHashRoutesPerShard(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	src := startTestValkeyCodisServer(t)
	left := startTestValkeyCodisServer(t)
	right := startTestValkeyCodisServer(t)

	const (
		keyLeft     = "{a}:ph"
		keyRight    = "{b}:ph"
		keyFiltered = "{z}:ph"
	)
	sc := dialTestServer(t, src.addr)
	mustDo(t, sc, "PHSET", keyLeft, "/api/v1", "FIELDS", "1", "worker", "worker-a")
	mustDo(t, sc, "PHSET", keyRight, "/api/v1", "FIELDS", "1", "worker", "worker-b")
	mustDo(t, sc, "PHSET", keyFiltered, "/api/v1", "FIELDS", "1", "worker", "worker-z")

	slotLeft, slotRight := CodisSlot(keyLeft), CodisSlot(keyRight)
	if slotLeft == slotRight {
		t.Fatalf("%s and %s share Codis slot %d, the test needs two slots", keyLeft, keyRight, slotLeft)
	}
	// The shard boundary sits on the lower slot, so the two keys are owned by
	// different shards whatever their absolute values are.
	boundary := slotLeft
	if slotLeft > slotRight {
		boundary = slotRight
	}
	if boundary < 0 || boundary >= models.MaxSlotNum-1 {
		t.Fatalf("boundary %d cannot split slots 0-%d", boundary, models.MaxSlotNum-1)
	}
	shards := []Shard{
		{Address: left.addr, Slots: []SlotRange{{Start: 0, End: boundary}}},
		{Address: right.addr, Slots: []SlotRange{{Start: boundary + 1, End: models.MaxSlotNum - 1}}},
	}
	servers := []*testValkeyServer{left, right}
	poll := []*redisc.Client{dialTestServer(t, left.addr), dialTestServer(t, right.addr)}
	ownerShard := func(key string) int {
		if CodisSlot(key) <= boundary {
			return 0
		}
		return 1
	}
	ownerLeft, ownerRight := ownerShard(keyLeft), ownerShard(keyRight)
	if ownerLeft == ownerRight {
		t.Fatalf("%s and %s landed on the same shard", keyLeft, keyRight)
	}

	spec := &Spec{
		ID:     "pathhash-two-shard",
		Name:   "path hash routing",
		Mode:   ModeSync,
		Source: Endpoint{Kind: EndpointStandalone, Address: src.addr},
		Target: Endpoint{Kind: EndpointStatic, Shards: shards},
		// Exclude exactly one of the three path hash keys.
		Filter:   Filter{BlockKeyPrefix: []string{"{z}"}},
		Advanced: Advanced{Dir: t.TempDir(), LogLevel: "warn", RestoreBehavior: RestoreRewrite},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- Run(ctx, spec) }()

	// Full sync settled: both path hash keys are on their shard, the filtered
	// one is nowhere.
	waitFor(t, 60*time.Second, "full sync to reach both shards", func() bool {
		return pathHashWorker(t, poll[ownerLeft], keyLeft, "/api/v1", "worker") == "worker-a" &&
			pathHashWorker(t, poll[ownerRight], keyRight, "/api/v1", "worker") == "worker-b"
	})
	for _, key := range []string{keyLeft, keyRight} {
		if got := fmt.Sprint(mustDo(t, poll[1-ownerShard(key)], "EXISTS", key)); got != "0" {
			t.Fatalf("shard %s: EXISTS %s = %s after the full sync", servers[1-ownerShard(key)].addr, key, got)
		}
	}

	// Incremental phase: the replication stream now carries PHSET commands for
	// two slots plus the filtered key.
	mustDo(t, sc, "PHSET", keyLeft, "/api/v2", "FIELDS", "1", "worker", "worker-a2")
	mustDo(t, sc, "PHSET", keyRight, "/api/v2", "FIELDS", "1", "worker", "worker-b2")
	mustDo(t, sc, "PHSET", keyFiltered, "/api/v2", "FIELDS", "1", "worker", "worker-z2")

	waitFor(t, 30*time.Second, "incremental PHSET to reach both shards", func() bool {
		return pathHashWorker(t, poll[ownerLeft], keyLeft, "/api/v2", "worker") == "worker-a2" &&
			pathHashWorker(t, poll[ownerRight], keyRight, "/api/v2", "worker") == "worker-b2"
	})

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not stop after a context cancel")
	}
	_ = os.Chdir(cwd)

	// (a) each PHSET landed only on the shard owning its key: the PHGET above
	// already proves it, EXISTS proves the mirror image.
	for shard, tc := range map[int]struct {
		key  string
		want string
	}{
		ownerLeft:  {keyLeft, "worker-a2"},
		ownerRight: {keyRight, "worker-b2"},
	} {
		if got := pathHashWorker(t, poll[shard], tc.key, "/api/v2", "worker"); got != tc.want {
			t.Fatalf("shard %s: PHGET %s = %q, want %q", servers[shard].addr, tc.key, got, tc.want)
		}
		if got := fmt.Sprint(mustDo(t, poll[1-shard], "EXISTS", tc.key)); got != "0" {
			t.Fatalf("shard %s: EXISTS %s = %s, the key was written to the wrong shard", servers[1-shard].addr, tc.key, got)
		}
	}

	// (b) the filtered key was written nowhere: no PHGET, no EXISTS.
	for i := range servers {
		if got := fmt.Sprint(mustDo(t, poll[i], "EXISTS", keyFiltered)); got != "0" {
			t.Fatalf("shard %s: filtered key %s was written", servers[i].addr, keyFiltered)
		}
	}

	// (c) no broadcast: each shard executed exactly one PHSET, the one of the
	// key it owns. A broadcast would count the same command on both shards.
	if got := commandCalls(t, left.addr, "phset"); got != 1 {
		t.Errorf("left shard received %d PHSET, want 1 (must not be broadcast)", got)
	}
	if got := commandCalls(t, right.addr, "phset"); got != 1 {
		t.Errorf("right shard received %d PHSET, want 1 (must not be broadcast)", got)
	}
	// Two of the three incremental PHSET survived the filter.
	if got := commandCalls(t, left.addr, "phset") + commandCalls(t, right.addr, "phset"); got != 2 {
		t.Errorf("total PHSET = %d, want 2 (filtered key must not be written)", got)
	}
	// The full-sync RESTORE of the two seeded path hash keys is routed the same
	// way: one per shard, and the filtered key is never restored.
	if got := commandCalls(t, left.addr, "restore"); got != 1 {
		t.Errorf("left shard received %d RESTORE, want 1", got)
	}
	if got := commandCalls(t, right.addr, "restore"); got != 1 {
		t.Errorf("right shard received %d RESTORE, want 1", got)
	}
	t.Logf("per-shard calls: left phset=%d restore=%d, right phset=%d restore=%d (filtered key dropped: %s)",
		commandCalls(t, left.addr, "phset"), commandCalls(t, left.addr, "restore"),
		commandCalls(t, right.addr, "phset"), commandCalls(t, right.addr, "restore"), keyFiltered)
}
