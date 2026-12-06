// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// probeTestServer is a mutable fake codis-server: the INFO text it returns
// follows the role / master fields the test sets afterwards, so a probe can be
// shown to return fresher data than the cached sample.
type probeTestServer struct {
	mu         sync.Mutex
	role       string
	masterHost string
	masterPort string
}

func (p *probeTestServer) set(role, masterHost, masterPort string) {
	p.mu.Lock()
	p.role, p.masterHost, p.masterPort = role, masterHost, masterPort
	p.mu.Unlock()
}

func (p *probeTestServer) handler(args []string) *redistest.Resp {
	switch strings.ToUpper(args[0]) {
	case "AUTH", "SELECT":
		return redistest.OK()
	case "INFO":
		p.mu.Lock()
		defer p.mu.Unlock()
		var b strings.Builder
		b.WriteString("# Replication\r\nrole:" + p.role + "\r\n")
		if p.masterHost != "" {
			b.WriteString("master_host:" + p.masterHost + "\r\n")
			b.WriteString("master_port:" + p.masterPort + "\r\n")
			b.WriteString("master_link_status:up\r\n")
			b.WriteString("master_link_down_since_seconds:0\r\n")
		}
		b.WriteString("# Server\r\nredis_version:7.2.4\r\nvalkey_version:9.2.1\r\n")
		return redistest.Bulk(b.String())
	case "CONFIG":
		return redistest.Array(redistest.Bulk("maxmemory"), redistest.Int("1048576"))
	}
	return redistest.OK()
}

// waitForStatsView waits until the asynchronous refresh has published addr in
// the immutable stats view. RefreshRedisStats returns as soon as the per-server
// collection finishes; the publication itself runs in a separate goroutine.
func waitForStatsView(t *testing.T, tm *Topom, addr string) *RedisStats {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if st := tm.readStatsView().servers[addr]; st != nil {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stats view never published %s", addr)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestHealthProbeSendsInfoOnly pins ITEM 1: a ?probe=1 recheck is exactly one
// INFO round trip. It must not fall through readRedisStats, which pays a second
// CONFIG GET maxmemory round trip whenever that cache is due.
func TestHealthProbeSendsInfoOnly(t *testing.T) {
	state := &probeTestServer{role: "master"}
	server := redistest.NewServer(t, state.handler)

	tm := openTopomWithConfig(t, newStatsTestConfig())
	defer tm.Close()
	contextCreateGroup(t, tm, statsTestGroup(1, server.Addr()))

	// One full refresh: INFO plus the CONFIG GET that seeds the maxmemory cache.
	refreshRedisStats(t, tm, server.Addr())
	waitForStatsView(t, tm, server.Addr())
	if got := server.CountCommand("CONFIG"); got != 1 {
		t.Fatalf("initial refresh sent %d CONFIG GET commands, want 1", got)
	}

	// Change what the server reports after the sample was cached.
	state.set("slave", "127.0.0.1", "6390")

	// Force the maxmemory cache due: this is the state in which the periodic
	// path (readRedisStats, the probe path before ITEM 1) sends INFO plus
	// CONFIG GET. The probe must not pay that second round trip.
	tm.mu.Lock()
	tm.stats.maxmemory.at[server.Addr()] = time.Now().Add(-2 * statsMaxmemoryPeriod)
	tm.mu.Unlock()

	infoBefore := server.CountCommand("INFO")
	configBefore := server.CountCommand("CONFIG")

	h, err := tm.Health([]int{1}, true)
	if err != nil {
		t.Fatalf("Health(probe): %v", err)
	}

	if got := server.CountCommand("INFO") - infoBefore; got != 1 {
		t.Fatalf("probe sent %d INFO commands, want exactly 1", got)
	}
	if got := server.CountCommand("CONFIG") - configBefore; got != 0 {
		t.Fatalf("probe sent %d CONFIG GET commands, want 0 (a probe must send INFO only)", got)
	}

	health := h.Servers[server.Addr()]
	if health == nil {
		t.Fatalf("health has no entry for %s: %+v", server.Addr(), h.Servers)
	}
	if health.Role != "slave" || health.MasterAddr != "127.0.0.1:6390" ||
		health.Timeout || health.Missing {
		t.Fatalf("probe result = %+v, want the freshly reported slave state", health)
	}

	// maxmemory must survive the INFO-only probe: it is merged from the cache
	// when the probe result is published.
	stats := tm.readStatsView().servers[server.Addr()]
	if stats == nil || stats.Stats == nil {
		t.Fatal("no published stats after the probe")
	}
	if got := stats.Stats["maxmemory"]; got != "1048576" {
		t.Fatalf("maxmemory after the probe = %q, want the cached 1048576", got)
	}
	if got := stats.Stats["master_addr"]; got != "127.0.0.1:6390" {
		t.Fatalf("published master_addr = %q, want the probed 127.0.0.1:6390", got)
	}
}

// TestHealthProbeRecheckIsLockFree pins the lock half of ITEM 1: the network
// recheck (dial + INFO) of ?probe=1 must not wait for Topom.mu. Only the
// in-memory publication (publishProbeStats) takes the lock, which is why the
// Health call itself is still pending while the lock is held.
func TestHealthProbeRecheckIsLockFree(t *testing.T) {
	state := &probeTestServer{role: "master"}
	server := redistest.NewServer(t, state.handler)

	tm := openTopomWithConfig(t, newStatsTestConfig())
	defer tm.Close()
	contextCreateGroup(t, tm, statsTestGroup(1, server.Addr()))
	refreshRedisStats(t, tm, server.Addr())
	waitForStatsView(t, tm, server.Addr())
	if _, err := tm.Stats(); err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if tm.topo.Load() == nil {
		t.Fatal("no topology snapshot was published")
	}

	infoBefore := server.CountCommand("INFO")

	tm.mu.Lock()
	locked := true
	defer func() {
		if locked {
			tm.mu.Unlock()
		}
	}()

	done := make(chan error, 1)
	go func() {
		_, err := tm.Health(nil, true)
		done <- err
	}()

	deadline := time.Now().Add(2 * time.Second)
	for server.CountCommand("INFO") == infoBefore {
		if time.Now().After(deadline) {
			t.Fatal("the probe did not reach the server while Topom.mu was held: the recheck is not lock-free")
		}
		time.Sleep(2 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("Health(probe) returned while Topom.mu was held (err=%v): publication must stay under the write serialization", err)
	default:
	}

	tm.mu.Unlock()
	locked = false

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Health(probe): %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Health(probe) did not finish after Topom.mu was released")
	}

	if got := server.CountCommand("CONFIG"); got != 1 {
		t.Fatalf("CONFIG GET count = %d, want only the initial refresh's 1", got)
	}
}
