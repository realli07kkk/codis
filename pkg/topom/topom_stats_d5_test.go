// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"encoding/json"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	proxyredis "github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
	redisutils "github.com/CodisLabs/codis/pkg/utils/redis"
	"github.com/CodisLabs/codis/pkg/utils/timesize"
)

// statsTestInfoText is the INFO reply every fake server in this file returns.
// It keeps replication fields so master_addr derivation is exercised, and it
// is static so two refreshes must produce identical stats maps.
func statsTestInfoText() string {
	return "# Replication\r\n" +
		"role:slave\r\n" +
		"master_host:127.0.0.1\r\n" +
		"master_port:6390\r\n" +
		"master_link_status:up\r\n" +
		"master_link_down_since_seconds:0\r\n" +
		"# Server\r\n" +
		"redis_version:7.2.4\r\n" +
		"valkey_version:9.2.1\r\n"
}

func statsTestHandler(args []string) *redistest.Resp {
	switch strings.ToUpper(args[0]) {
	case "AUTH", "SELECT":
		return redistest.OK()
	case "INFO":
		return redistest.Bulk(statsTestInfoText())
	case "CONFIG":
		return redistest.Array(redistest.Bulk("maxmemory"), redistest.Int("1048576"))
	}
	return redistest.OK()
}

// newStatsTestConfig returns a fresh dashboard config with its own listener so
// the stats tests do not collide on the default admin port.
func newStatsTestConfig() *Config {
	cfg := NewDefaultConfig()
	cfg.AdminAddr = "127.0.0.1:0"
	return cfg
}

func statsTestGroup(id int, addrs ...string) *models.Group {
	g := &models.Group{Id: id}
	for _, addr := range addrs {
		g.Servers = append(g.Servers, &models.GroupServer{Addr: addr})
	}
	return g
}

func refreshRedisStats(t *testing.T, tm *Topom, addr string) *RedisStats {
	t.Helper()
	w, err := tm.RefreshRedisStats(time.Second)
	if err != nil {
		t.Fatalf("RefreshRedisStats: %v", err)
	}
	st, ok := w.Wait()[addr].(*RedisStats)
	if !ok || st == nil {
		t.Fatalf("no stats for %s", addr)
	}
	return st
}

func TestStatsRefreshPeriodConfig(t *testing.T) {
	def := newStatsTestConfig()
	if got := def.StatsRefreshPeriod.Duration(); got != time.Second {
		t.Fatalf("default stats_refresh_period = %v, want 1s", got)
	}

	s := openTopomWithConfig(t, def)
	defer s.Close()
	if got := s.statsRefreshPeriod(); got != time.Second {
		t.Fatalf("statsRefreshPeriod = %v, want 1s", got)
	}
	if got := s.statsCollectTimeout(); got != time.Second {
		t.Fatalf("statsCollectTimeout = %v, want 1s", got)
	}

	fast := newStatsTestConfig()
	fast.StatsRefreshPeriod = timesize.Duration(250 * time.Millisecond)
	s2 := openTopomWithConfig(t, fast)
	defer s2.Close()
	if got := s2.statsRefreshPeriod(); got != 250*time.Millisecond {
		t.Fatalf("statsRefreshPeriod = %v, want 250ms", got)
	}
	// The collection budget is never shorter than the historic 1s, so lowering
	// the cadence cannot report a slow but healthy node as faulty.
	if got := s2.statsCollectTimeout(); got != time.Second {
		t.Fatalf("statsCollectTimeout = %v, want 1s", got)
	}

	// An old config file without the key keeps the 1s default.
	legacy := newStatsTestConfig()
	legacy.StatsRefreshPeriod = 0
	if err := legacy.Validate(); err != nil {
		t.Fatalf("validate legacy config: %v", err)
	}
	s3 := openTopomWithConfig(t, legacy)
	defer s3.Close()
	if got := s3.statsRefreshPeriod(); got != time.Second {
		t.Fatalf("statsRefreshPeriod for a config without the key = %v, want 1s", got)
	}

	invalid := newStatsTestConfig()
	invalid.StatsRefreshPeriod = timesize.Duration(-time.Second)
	if err := invalid.Validate(); err == nil {
		t.Fatal("negative stats_refresh_period was accepted")
	}

	tiny := newStatsTestConfig()
	tiny.StatsRefreshPeriod = timesize.Duration(time.Millisecond)
	s4 := openTopomWithConfig(t, tiny)
	defer s4.Close()
	if got := s4.statsRefreshPeriod(); got != statsRefreshPeriodMin {
		t.Fatalf("statsRefreshPeriod floor = %v, want %v", got, statsRefreshPeriodMin)
	}
}

// TestStatsRefreshCadenceFollowsConfiguredPeriod pins that the background
// refresh actually uses stats_refresh_period instead of the old hard-coded 1s.
func TestStatsRefreshCadenceFollowsConfiguredPeriod(t *testing.T) {
	server := redistest.NewServer(t, statsTestHandler)

	cfg := newStatsTestConfig()
	cfg.StatsRefreshPeriod = timesize.Duration(200 * time.Millisecond)

	tm, err := New(newDiskClient(t), cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer tm.Close()

	// Populate the topology before the background tasks start, so the test
	// never mutates shared cache state concurrently with them.
	contextCreateGroup(t, tm, statsTestGroup(1, server.Addr()))

	if err := tm.Start(true); err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(750 * time.Millisecond)

	if n := server.CountCommand("INFO"); n < 3 {
		t.Fatalf("INFO refresh count = %d in 750ms at a 200ms period, want at least 3", n)
	}
	// Only the first cycle pays CONFIG GET maxmemory; the rest send INFO only.
	if n := server.CountCommand("CONFIG"); n != 1 {
		t.Fatalf("CONFIG GET count = %d, want exactly 1 within the 30s maxmemory period", n)
	}
}

// TestRedisStatsPerCycleSendsOnlyInfo pins the D5 round-trip behavior and that
// the stats map stays byte-for-byte what InfoFull used to expose.
func TestRedisStatsPerCycleSendsOnlyInfo(t *testing.T) {
	server := redistest.NewServer(t, statsTestHandler)

	tm := openTopom(t)
	defer tm.Close()
	contextCreateGroup(t, tm, statsTestGroup(1, server.Addr()))

	infoBefore := server.CountCommand("INFO")
	configBefore := server.CountCommand("CONFIG")

	first := refreshRedisStats(t, tm, server.Addr())
	second := refreshRedisStats(t, tm, server.Addr())

	if got := server.CountCommand("INFO") - infoBefore; got != 2 {
		t.Fatalf("INFO count = %d for 2 refreshes, want 2", got)
	}
	if got := server.CountCommand("CONFIG") - configBefore; got != 1 {
		t.Fatalf("CONFIG GET count = %d for 2 refreshes, want 1 (once per 30s)", got)
	}
	if !reflect.DeepEqual(first.Stats, second.Stats) {
		t.Fatalf("stats changed between an INFO+CONFIG cycle and a CONFIG-free cycle:\n%v\n%v",
			first.Stats, second.Stats)
	}

	// A direct InfoFull must yield exactly the same map, so no field lost its
	// meaning (master_addr, maxmemory, lastsave, ...).
	c, err := redisutils.NewClient(server.Addr(), config.ProductAuth, time.Second)
	if err != nil {
		t.Fatalf("redis client: %v", err)
	}
	want, err := c.InfoFull()
	c.Close()
	if err != nil {
		t.Fatalf("InfoFull: %v", err)
	}
	if !reflect.DeepEqual(second.Stats, want) {
		t.Fatalf("per-cycle stats differ from InfoFull:\ngot  %v\nwant %v", second.Stats, want)
	}
	if got := second.Stats["maxmemory"]; got != "1048576" {
		t.Fatalf("maxmemory = %q, want the cached CONFIG value", got)
	}
	if got := second.Stats["master_addr"]; got != "127.0.0.1:6390" {
		t.Fatalf("master_addr = %q, want 127.0.0.1:6390", got)
	}
	if second.RedisVersion != "7.2.4" || second.ValkeyVersion != "9.2.1" {
		t.Fatalf("version fields = %q/%q", second.RedisVersion, second.ValkeyVersion)
	}

	// Once the 30s maxmemory cache is due, the second round trip returns.
	tm.mu.Lock()
	tm.stats.maxmemory.at[server.Addr()] = time.Now().Add(-2 * statsMaxmemoryPeriod)
	tm.mu.Unlock()

	configBefore = server.CountCommand("CONFIG")
	third := refreshRedisStats(t, tm, server.Addr())
	if got := server.CountCommand("CONFIG") - configBefore; got != 1 {
		t.Fatalf("CONFIG GET count = %d after the maxmemory period expired, want 1", got)
	}
	if !reflect.DeepEqual(third.Stats, second.Stats) {
		t.Fatalf("stats changed after the maxmemory refresh:\n%v\n%v", second.Stats, third.Stats)
	}
}

// hungInfoServer answers PING/CONFIG normally and, once hanging is enabled,
// leaves INFO unanswered until the peer closes the connection. That models the
// slow node the old code leaked goroutines behind, and it also proves the
// abort really closes the connection.
type hungInfoServer struct {
	ln   net.Listener
	hang atomic.Bool

	mu    sync.Mutex
	conns []net.Conn
	once  sync.Once
}

func newHungInfoServer(t *testing.T) *hungInfoServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &hungInfoServer{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, c)
			s.mu.Unlock()
			go s.serve(c)
		}
	}()
	t.Cleanup(s.Close)
	return s
}

func (s *hungInfoServer) Addr() string { return s.ln.Addr().String() }

// setHanging turns the INFO hang on or off.
func (s *hungInfoServer) setHanging(v bool) { s.hang.Store(v) }

func (s *hungInfoServer) Close() {
	s.once.Do(func() {
		_ = s.ln.Close()
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, c := range s.conns {
			_ = c.Close()
		}
	})
}

// CountOpenConns reports the connections the server still holds open.
func (s *hungInfoServer) CountOpenConns() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conns)
}

func (s *hungInfoServer) serve(c net.Conn) {
	defer func() {
		s.mu.Lock()
		for i, x := range s.conns {
			if x == c {
				s.conns = append(s.conns[:i], s.conns[i+1:]...)
				break
			}
		}
		s.mu.Unlock()
		_ = c.Close()
	}()
	dec := proxyredis.NewDecoder(c)
	enc := proxyredis.NewEncoder(c)
	for {
		r, err := dec.Decode()
		if err != nil {
			return
		}
		if r.Type != proxyredis.TypeArray || len(r.Array) == 0 {
			return
		}
		cmd := strings.ToUpper(string(r.Array[0].Value))
		var resp *proxyredis.Resp
		switch cmd {
		case "HELLO":
			resp = proxyredis.NewError([]byte("ERR unknown command 'HELLO'"))
		case "INFO":
			if s.hang.Load() {
				// Hang until the peer closes the connection.
				var buf [1]byte
				_, _ = c.Read(buf[:])
				return
			}
			resp = proxyredis.NewBulkBytes([]byte(statsTestInfoText()))
		case "CONFIG":
			resp = proxyredis.NewArray([]*proxyredis.Resp{
				proxyredis.NewBulkBytes([]byte("maxmemory")),
				proxyredis.NewInt([]byte("1048576")),
			})
		default:
			resp = proxyredis.NewString([]byte("PONG"))
		}
		if err := enc.Encode(resp, true); err != nil {
			return
		}
	}
}

// TestRedisStatsTimeoutDoesNotStackGoroutines pins that the collection deadline
// also aborts the underlying request: a hung INFO must not leave one goroutine
// per refresh cycle behind, and the connection must be closed.
func TestRedisStatsTimeoutDoesNotStackGoroutines(t *testing.T) {
	server := newHungInfoServer(t)

	tm := openTopom(t)
	defer tm.Close()
	contextCreateGroup(t, tm, statsTestGroup(1, server.Addr()))

	// Warm the pool so the cycles below exercise a live connection whose INFO
	// hangs (the reported slow-node case), not a fresh dial.
	refreshRedisStats(t, tm, server.Addr())
	server.setHanging(true)

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	deadline := 150 * time.Millisecond
	for i := 0; i < 5; i++ {
		w, err := tm.RefreshRedisStats(deadline)
		if err != nil {
			t.Fatalf("RefreshRedisStats: %v", err)
		}
		st, ok := w.Wait()[server.Addr()].(*RedisStats)
		if !ok || st == nil {
			t.Fatalf("no stats for %s", server.Addr())
		}
		if !st.Timeout {
			t.Fatalf("cycle %d: stats = %+v, want timeout", i, st)
		}
	}

	var got int
	within := time.Now().Add(2 * time.Second)
	for {
		runtime.GC()
		got = runtime.NumGoroutine()
		if got <= baseline+2 || time.Now().After(within) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got > baseline+2 {
		t.Fatalf("goroutines after 5 timed-out cycles = %d, baseline = %d: collection goroutines are stacking",
			got, baseline)
	}

	open := server.CountOpenConns()
	for within := time.Now().Add(time.Second); open != 0 && time.Now().Before(within); {
		time.Sleep(10 * time.Millisecond)
		open = server.CountOpenConns()
	}
	if open != 0 {
		t.Fatalf("%d hung connections are still open after the aborts, want 0", open)
	}
}

// TestProxyStatsTimeoutCancelsRequest pins that a hung proxy request is
// actually aborted by the deadline.
func TestProxyStatsTimeoutCancelsRequest(t *testing.T) {
	canceled := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		select {
		case <-req.Context().Done():
			select {
			case canceled <- struct{}{}:
			default:
			}
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()

	tm := openTopom(t)
	defer tm.Close()

	p := &models.Proxy{Token: "proxy-hung", AdminAddr: strings.TrimPrefix(srv.URL, "http://")}
	contextCreateProxy(t, tm, p)

	runtime.GC()
	time.Sleep(50 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < 3; i++ {
		w, err := tm.RefreshProxyStats(150 * time.Millisecond)
		if err != nil {
			t.Fatalf("RefreshProxyStats: %v", err)
		}
		st, ok := w.Wait()[p.Token].(*ProxyStats)
		if !ok || st == nil {
			t.Fatalf("no stats for %s", p.Token)
		}
		if !st.Timeout {
			t.Fatalf("cycle %d: stats = %+v, want timeout", i, st)
		}
	}

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("the proxy request was not canceled by the stats deadline")
	}

	var got int
	within := time.Now().Add(2 * time.Second)
	for {
		runtime.GC()
		got = runtime.NumGoroutine()
		if got <= baseline+2 || time.Now().After(within) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got > baseline+2 {
		t.Fatalf("goroutines after 3 timed-out proxy cycles = %d, baseline = %d", got, baseline)
	}
}

func decodeHealthBody(t *testing.T, body string) (map[string]json.RawMessage, map[string]map[string]any) {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &top); err != nil {
		t.Fatalf("decode health: %v (%s)", err, body)
	}
	var servers map[string]map[string]any
	if raw, ok := top["servers"]; ok {
		if err := json.Unmarshal(raw, &servers); err != nil {
			t.Fatalf("decode servers: %v", err)
		}
	}
	return top, servers
}

func TestTopomHealthEndpoint(t *testing.T) {
	server := redistest.NewServer(t, statsTestHandler)

	s, h, xauth := newTopomContractServer(t)

	// A failed probe must be observable: the listener is closed, so a fresh
	// connection gets refused immediately.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	deadAddr := deadLn.Addr().String()
	deadLn.Close()

	contextCreateGroup(t, s, statsTestGroup(1, server.Addr()))
	contextCreateGroup(t, s, statsTestGroup(2, deadAddr, server.Addr()))
	contextCreateProxy(t, s, &models.Proxy{Token: "proxy-1", AdminAddr: deadAddr})

	for _, addr := range []string{server.Addr(), deadAddr} {
		refreshRedisStats(t, s, addr)
	}
	refreshProxyStats(t, s)

	rec := serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/health/" + xauth})
	requireTopomAPIStatus(t, rec, http.StatusOK)

	top, servers := decodeHealthBody(t, rec.Body.String())
	// The health payload grew from proxy+servers to also carry the compact
	// group and proxy topology the failover decision needs, but it must still
	// never render the heavy stats fields (notably the 1024 slots).
	for _, key := range []string{"proxy", "servers", "groups", "proxies"} {
		if _, ok := top[key]; !ok {
			t.Fatalf("health has no %s field: %v", key, top)
		}
	}
	if len(top) != 4 {
		t.Fatalf("health carries %d top-level fields, want proxy/servers/groups/proxies: %v", len(top), top)
	}
	if _, ok := top["slots"]; ok {
		t.Fatalf("health must not render the full slot table: %v", top)
	}

	wantKeys := map[string]bool{
		"role": true, "master_addr": true, "master_link_status": true,
		"master_link_down_since_seconds": true, "error": true, "timeout": true,
	}
	if len(servers) != 2 {
		t.Fatalf("health servers = %d, want 2: %v", len(servers), servers)
	}
	for addr, fields := range servers {
		// 精确限定新字段，缺失的同步和加载状态不得产生可升主的样本。
		wantKeys := maps.Clone(wantKeys)
		wantKeys["sampled_at"], wantKeys["repl_offset"] = true, true
		if addr == server.Addr() {
			wantKeys["loading"], wantKeys["syncing"] = true, true
		}
		if len(fields) != len(wantKeys) || fields["sampled_at"] == nil || fields["repl_offset"] != float64(-1) {
			t.Fatalf("%s unexpected health fields: %v", addr, fields)
		}
		for key := range fields {
			if !wantKeys[key] {
				t.Fatalf("%s carries an undocumented field %q: %v", addr, key, fields)
			}
		}
	}

	live := servers[server.Addr()]
	if live["role"] != "slave" || live["master_addr"] != "127.0.0.1:6390" ||
		live["master_link_status"] != "up" || live["error"] != "" || live["timeout"] != false {
		t.Fatalf("live server health = %v", live)
	}
	if got := live["master_link_down_since_seconds"]; got != float64(0) {
		t.Fatalf("master_link_down_since_seconds = %v, want 0", got)
	}

	dead := servers[deadAddr]
	if dead["error"] == "" || dead["role"] != "" {
		t.Fatalf("dead server health = %v, want a reported error", dead)
	}

	// Payload size: the health view must be far smaller than Stats().
	recStats := serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/stats/" + xauth})
	requireTopomAPIStatus(t, recStats, http.StatusOK)
	healthSize, statsSize := rec.Body.Len(), recStats.Body.Len()
	ratio := float64(healthSize) / float64(statsSize)
	t.Logf("health payload = %d bytes, stats payload = %d bytes, ratio = %.2f%% (%.1fx smaller)",
		healthSize, statsSize, ratio*100, 1/ratio)
	if ratio > 0.05 {
		t.Fatalf("health payload is %.2f%% of stats, want at most 5%% (measured %d vs %d bytes)",
			ratio*100, healthSize, statsSize)
	}

	// Invalid xauth keeps the legacy 800 convention.
	rec = serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/health/not-the-xauth"})
	requireTopomAPIStatus(t, rec, 800)
	var remoteError struct{ Cause string }
	decodeTopomAPIResponse(t, rec, &remoteError)
	if !strings.Contains(remoteError.Cause, "invalid xauth") {
		t.Fatalf("error cause = %q", remoteError.Cause)
	}

	// An invalid gid is rejected through the same convention.
	rec = serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/health/" + xauth + "?probe=1&gid=abc"})
	requireTopomAPIStatus(t, rec, 800)
}

func refreshProxyStats(t *testing.T, tm *Topom) {
	t.Helper()
	w, err := tm.RefreshProxyStats(time.Second)
	if err != nil {
		t.Fatalf("RefreshProxyStats: %v", err)
	}
	w.Wait()
}

// TestTopomHealthProbeIsTargetedAndBounded pins ?probe=1: only the requested
// group is re-checked, a confirmed-down master shows up immediately, and the
// probe honors its 200ms budget instead of waiting for the next refresh.
func TestTopomHealthProbeIsTargetedAndBounded(t *testing.T) {
	healthy := redistest.NewServer(t, statsTestHandler)
	hung := newHungInfoServer(t)

	s, h, xauth := newTopomContractServer(t)
	contextCreateGroup(t, s, statsTestGroup(1, hung.Addr()))
	contextCreateGroup(t, s, statsTestGroup(2, healthy.Addr()))

	// Cached stats say both servers are alive.
	refreshRedisStats(t, s, hung.Addr())
	refreshRedisStats(t, s, healthy.Addr())
	hung.setHanging(true)

	before := healthy.CountCommand("INFO")

	rec := serveTopomAPIRequest(t, h, topomAPIRequest{
		method: "GET", path: "/api/topom/health/" + xauth + "?probe=1&gid=1",
	})
	requireTopomAPIStatus(t, rec, http.StatusOK)
	_, servers := decodeHealthBody(t, rec.Body.String())

	// The hung master is now confirmed down without any periodic refresh.
	down := servers[hung.Addr()]
	if down["timeout"] != true && down["error"] == "" {
		t.Fatalf("probed hung server = %v, want a confirmed failure", down)
	}
	// The healthy group was not probed.
	if got := healthy.CountCommand("INFO") - before; got != 0 {
		t.Fatalf("group 2 received %d INFO commands during a group-1 probe, want 0", got)
	}
	// The live server still reports its replicated state.
	live := servers[healthy.Addr()]
	if live["role"] != "slave" || live["master_addr"] != "127.0.0.1:6390" {
		t.Fatalf("live server health = %v", live)
	}

	// The 200ms budget bounds one probe; measure it directly. No release token
	// is available, so this INFO stays pending until the probe deadline.
	start := time.Now()
	rec = serveTopomAPIRequest(t, h, topomAPIRequest{
		method: "GET", path: "/api/topom/health/" + xauth + "?probe=1&gid=1",
	})
	elapsed := time.Since(start)
	requireTopomAPIStatus(t, rec, http.StatusOK)
	t.Logf("targeted probe round trip = %v (budget %v)", elapsed, statsProbeTimeout)
	if elapsed > statsProbeTimeout+2*time.Second {
		t.Fatalf("targeted probe took %v, want it bounded by %v", elapsed, statsProbeTimeout)
	}
	if elapsed < statsProbeTimeout {
		t.Fatalf("targeted probe returned in %v, before its %v budget expired: it did not wait for the probe",
			elapsed, statsProbeTimeout)
	}
	_, servers = decodeHealthBody(t, rec.Body.String())
	if got := servers[hung.Addr()]["timeout"]; got != true {
		t.Fatalf("probe result = %v, want timeout", servers[hung.Addr()])
	}
}

// TestHealthRequiresXAuth keeps the new endpoint on the existing
// authentication contract.
func TestHealthRequiresXAuth(t *testing.T) {
	_, h, xauth := newTopomContractServer(t)

	rec := serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/health/" + xauth})
	requireTopomAPIStatus(t, rec, http.StatusOK)

	rec = serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/health/"})
	requireTopomAPIStatus(t, rec, http.StatusNotFound)

	var body map[string]any
	rec = serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/health/" + xauth + "?probe=0"})
	requireTopomAPIStatus(t, rec, http.StatusOK)
	decodeTopomAPIResponse(t, rec, &body)
	if _, ok := body["servers"]; !ok {
		t.Fatalf("health body = %v", body)
	}
}

// TestHealthMasterLinkDownSinceSeconds pins the integer conversion used by the
// failover decision.
func TestHealthMasterLinkDownSinceSeconds(x *testing.T) {
	info := map[string]string{
		"role":                           "slave",
		"master_addr":                    "127.0.0.1:6390",
		"master_link_status":             "down",
		"master_link_down_since_seconds": "42",
	}
	h := newServerHealth(&RedisStats{Stats: info})
	if h.MasterLinkDownSinceSeconds != 42 {
		x.Fatalf("master_link_down_since_seconds = %d, want 42", h.MasterLinkDownSinceSeconds)
	}
	if got := strconv.FormatInt(h.MasterLinkDownSinceSeconds, 10); got != "42" {
		x.Fatalf("formatted = %q", got)
	}
	if h := newServerHealth(nil); h.Role != "" || h.Error != "" || h.Timeout {
		x.Fatalf("missing stats = %+v, want empty", h)
	}
}
