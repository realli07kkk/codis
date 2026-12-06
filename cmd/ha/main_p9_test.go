// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package main

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy"
	"github.com/CodisLabs/codis/pkg/topom"
	"github.com/CodisLabs/codis/pkg/utils/rpc"
)

// fakeDashboard serves the dashboard API codis-ha talks to and records every
// repair call, so the tests can observe ordering, concurrency and safety.
type fakeDashboard struct {
	server *httptest.Server

	mu    sync.Mutex
	stats *topom.Stats
	// probe is the health payload returned for ?probe=1; nil falls back to a
	// payload derived from stats.
	probe *topom.Health

	delay time.Duration

	removed  []string
	deleted  []string
	promoted []string

	// paths records every request path the HA loop issued, so a test can pin
	// the steady-state endpoint and the targeted-probe query.
	paths []string

	inFlight    int
	maxInFlight int
}

func newFakeDashboard(t *testing.T, stats *topom.Stats) *fakeDashboard {
	t.Helper()
	d := &fakeDashboard{stats: stats}
	d.server = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.server.Close)
	return d
}

func (d *fakeDashboard) addr() string {
	return strings.TrimPrefix(d.server.URL, "http://")
}

func (d *fakeDashboard) client(t *testing.T) *topom.ApiClient {
	t.Helper()
	c := topom.NewApiClient(d.addr())
	c.SetXAuth("codis-demo")
	return c
}

func (d *fakeDashboard) serve(w http.ResponseWriter, req *http.Request) {
	path := req.URL.Path
	d.recordPath(req.URL.RequestURI())
	switch {
	case strings.HasPrefix(path, "/api/topom/stats/"):
		d.writeJSON(w, d.getStats())
	case strings.HasPrefix(path, "/api/topom/health/"):
		// The override models the ?probe=1 recheck; the steady-state poll
		// always sees the cached view derived from stats.
		var h *topom.Health
		if req.URL.Query().Get("probe") == "1" {
			h = d.getProbe()
		}
		if h == nil {
			h = healthFromStats(d.getStats())
		}
		d.writeJSON(w, h)
	case strings.HasPrefix(path, "/api/topom/proxy/remove/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/topom/proxy/remove/"), "/")
		d.record(&d.removed, parts[1])
		d.writeOK(w)
	case strings.HasPrefix(path, "/api/topom/group/del/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/topom/group/del/"), "/")
		d.record(&d.deleted, parts[1]+"/"+parts[2])
		d.writeOK(w)
	case strings.HasPrefix(path, "/api/topom/group/promote/"):
		parts := strings.Split(strings.TrimPrefix(path, "/api/topom/group/promote/"), "/")
		d.record(&d.promoted, parts[1]+"/"+parts[2])
		d.writeOK(w)
	default:
		http.NotFound(w, req)
	}
}

func (d *fakeDashboard) getStats() *topom.Stats {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.stats
}

func (d *fakeDashboard) setStats(s *topom.Stats) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.stats = s
}

func (d *fakeDashboard) setProbe(h *topom.Health) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.probe = h
}

func (d *fakeDashboard) getProbe() *topom.Health {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.probe
}

func (d *fakeDashboard) recordPath(uri string) {
	d.mu.Lock()
	d.paths = append(d.paths, uri)
	d.mu.Unlock()
}

func (d *fakeDashboard) requestPaths() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.paths...)
}

// record runs one simulated repair: it keeps the call in flight for d.delay so
// the tests can tell a serial repair loop from a concurrent one.
func (d *fakeDashboard) record(dst *[]string, item string) {
	d.mu.Lock()
	d.inFlight++
	if d.inFlight > d.maxInFlight {
		d.maxInFlight = d.inFlight
	}
	delay := d.delay
	d.mu.Unlock()

	if delay > 0 {
		time.Sleep(delay)
	}

	d.mu.Lock()
	*dst = append(*dst, item)
	d.inFlight--
	d.mu.Unlock()
}

func (d *fakeDashboard) summary() (removed, deleted, promoted []string, maxInFlight int) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.removed...), append([]string(nil), d.deleted...), append([]string(nil), d.promoted...), d.maxInFlight
}

func (d *fakeDashboard) writeJSON(w http.ResponseWriter, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (d *fakeDashboard) writeOK(w http.ResponseWriter) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`"OK"`))
}

// healthFromStats derives the steady-state health payload a real dashboard
// would return from the cached stats, for tests that do not override it. It
// mirrors pkg/topom's buildHealth, including the Missing marker for a server
// that has no collected sample.
func healthFromStats(s *topom.Stats) *topom.Health {
	h := &topom.Health{
		Proxy:   map[string]bool{},
		Servers: map[string]*topom.ServerHealth{},
		Groups:  []*topom.GroupHealth{},
		Proxies: []*topom.ProxyHealth{},
	}
	if s == nil {
		return h
	}
	for _, p := range s.Proxy.Models {
		st := s.Proxy.Stats[p.Token]
		ph := &topom.ProxyHealth{Token: p.Token, Id: p.Id, AdminAddr: p.AdminAddr, ProxyAddr: p.ProxyAddr}
		switch {
		case st == nil:
			ph.Status = topom.HealthStatusMissing
		case st.Error != nil:
			ph.Status = topom.HealthStatusError
		case st.Timeout || st.Stats == nil:
			ph.Status = topom.HealthStatusTimeout
		default:
			ph.Status = topom.HealthStatusAlive
		}
		h.Proxy[p.Token] = st != nil && st.Stats != nil && st.Stats.Online && !st.Stats.Closed
		h.Proxies = append(h.Proxies, ph)
	}
	for _, g := range s.Group.Models {
		gh := &topom.GroupHealth{Id: g.Id, Promoting: g.Promoting.State}
		for _, x := range g.Servers {
			gh.Servers = append(gh.Servers, x.Addr)
			st := s.Group.Stats[x.Addr]
			if st == nil {
				h.Servers[x.Addr] = &topom.ServerHealth{Missing: true}
				continue
			}
			sh := &topom.ServerHealth{}
			if st.Error != nil {
				sh.Error = st.Error.Cause
			}
			sh.Timeout = st.Timeout
			if st.Stats != nil {
				sh.Role = st.Stats["role"]
				sh.MasterAddr = st.Stats["master_addr"]
				sh.MasterLinkStatus = st.Stats["master_link_status"]
				n, _ := strconv.Atoi(st.Stats["master_link_down_since_seconds"])
				sh.MasterLinkDownSinceSeconds = int64(n)
			}
			h.Servers[x.Addr] = sh
		}
		h.Groups = append(h.Groups, gh)
	}
	return h
}

func haMasterStats() *topom.RedisStats {
	return &topom.RedisStats{Stats: map[string]string{"role": "master"}}
}

func haSlaveStats(master, link, down string) *topom.RedisStats {
	return &topom.RedisStats{Stats: map[string]string{
		"role":                           "slave",
		"master_addr":                    master,
		"master_link_status":             link,
		"master_link_down_since_seconds": down,
	}}
}

var (
	haTimeoutStats = &topom.RedisStats{Timeout: true}
	haErrorStats   = &topom.RedisStats{Error: rpc.NewRemoteError(fmt.Errorf("connection refused"))}
)

func haGroup(id int, servers ...string) *models.Group {
	g := &models.Group{Id: id}
	for _, addr := range servers {
		g.Servers = append(g.Servers, &models.GroupServer{Addr: addr})
	}
	return g
}

func haProxyStats(online bool) *topom.ProxyStats {
	return &topom.ProxyStats{Stats: &proxy.Stats{Online: online}}
}

// TestHABlackHoleShutdownDoesNotStallMaintains pins the O2 fix for the 30
// minute stall: offlining a faulty slave must return immediately and run the
// SHUTDOWN asynchronously with a short timeout.
func TestHABlackHoleShutdownDoesNotStallMaintains(t *testing.T) {
	stats := &topom.Stats{}
	stats.Group.Models = []*models.Group{
		haGroup(1, "127.0.0.1:7000", "10.255.255.1:7000"),
	}
	stats.Group.Stats = map[string]*topom.RedisStats{
		"127.0.0.1:7000":    haMasterStats(),
		"10.255.255.1:7000": haErrorStats,
	}
	d := newFakeDashboard(t, stats)
	client := d.client(t)
	hc := newHealthyChecker(client)

	release := make(chan struct{})
	var calls int32
	orig := shutdownServerFunc
	shutdownServerFunc = func(addr, auth string) {
		atomic.AddInt32(&calls, 1)
		<-release
	}
	defer func() {
		close(release)
		shutdownServerFunc = orig
	}()

	start := time.Now()
	hc.Maintains(client, 50, "auth")
	elapsed := time.Since(start)
	t.Logf("Maintains with a black-holed SHUTDOWN returned in %v (old code waited up to %v)", elapsed, 30*time.Minute)
	if elapsed > time.Second {
		t.Fatalf("Maintains blocked for %v on a black-holed slave, want milliseconds", elapsed)
	}
	if _, deleted, _, _ := d.summary(); len(deleted) != 1 {
		t.Fatalf("deleted = %v, want the faulty slave", deleted)
	}

	deadline := time.Now().Add(time.Second)
	for atomic.LoadInt32(&calls) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("asynchronous SHUTDOWN calls = %d, want 1", got)
	}

	// The loop keeps cycling while the SHUTDOWN is still running.
	d.setStats(&topom.Stats{})
	start = time.Now()
	hc2 := newHealthyChecker(client)
	hc2.Maintains(client, 50, "auth")
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("the next HA cycle blocked for %v while a SHUTDOWN was still in flight", elapsed)
	}
}

// TestHAShutdownServerTimeout pins the short timeout of the real SHUTDOWN path
// against an address that accepts the connection but never answers.
func TestHAShutdownServerTimeout(t *testing.T) {
	if shutdownServerTimeout != 2*time.Second {
		t.Fatalf("shutdownServerTimeout = %v, want 2s", shutdownServerTimeout)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			// Hold the connection open without answering: a black hole.
			go func(c net.Conn) { <-time.After(10 * time.Second); c.Close() }(c)
		}
	}()

	start := time.Now()
	shutdownServer(ln.Addr().String(), "")
	elapsed := time.Since(start)
	t.Logf("SHUTDOWN against a black-holed address returned after %v (bounded by %v)", elapsed, shutdownServerTimeout)
	if elapsed > shutdownServerTimeout+time.Second {
		t.Fatalf("SHUTDOWN took %v, want it bounded by %v", elapsed, shutdownServerTimeout)
	}
	if elapsed < shutdownServerTimeout/2 {
		t.Fatalf("SHUTDOWN returned after %v: the black hole was not actually exercised", elapsed)
	}
}

// TestHAMultipleFaultsRepairedConcurrently pins that one Maintains pass repairs
// every independent fault, in parallel.
func TestHAMultipleFaultsRepairedConcurrently(t *testing.T) {
	stats := &topom.Stats{}
	stats.Proxy.Models = []*models.Proxy{
		{Token: "proxy-a", Id: 1, AdminAddr: "127.0.0.1:19001"},
		{Token: "proxy-b", Id: 2, AdminAddr: "127.0.0.1:19002"},
		{Token: "proxy-c", Id: 3, AdminAddr: "127.0.0.1:19003"},
	}
	stats.Proxy.Stats = map[string]*topom.ProxyStats{
		"proxy-a": {Error: rpc.NewRemoteError(fmt.Errorf("boom"))},
		"proxy-b": haProxyStats(true),
		"proxy-c": {Timeout: true},
	}

	stats.Group.Models = []*models.Group{
		haGroup(1, "127.0.0.1:7000", "127.0.0.1:7001"),
		haGroup(2, "127.0.0.1:7010", "127.0.0.1:7011"),
		haGroup(3, "127.0.0.1:7020", "127.0.0.1:7021"),
	}
	stats.Group.Stats = map[string]*topom.RedisStats{
		"127.0.0.1:7000": haMasterStats(),
		"127.0.0.1:7001": haErrorStats,
		"127.0.0.1:7010": haMasterStats(),
		"127.0.0.1:7011": haTimeoutStats,
		"127.0.0.1:7020": haMasterStats(),
		"127.0.0.1:7021": haSlaveStats("127.0.0.1:7020", "up", "0"),
	}
	d := newFakeDashboard(t, stats)
	d.delay = 100 * time.Millisecond
	client := d.client(t)
	hc := newHealthyChecker(client)

	orig := shutdownServerFunc
	shutdownServerFunc = func(addr, auth string) {}
	defer func() { shutdownServerFunc = orig }()

	start := time.Now()
	hc.Maintains(client, 50, "auth")
	elapsed := time.Since(start)

	removed, deleted, promoted, maxInFlight := d.summary()
	t.Logf("5 independent faults repaired in one cycle in %v (max concurrent RPCs = %d); "+
		"the old one-repair-per-cycle loop needed 5 cycles", elapsed, maxInFlight)

	if len(removed) != 2 || removed[0] == removed[1] {
		t.Fatalf("removed proxies = %v, want proxy-a and proxy-c", removed)
	}
	if len(deleted) != 2 {
		t.Fatalf("deleted servers = %v, want two faulty slaves in different groups", deleted)
	}
	for _, want := range []string{"1/127.0.0.1:7001", "2/127.0.0.1:7011"} {
		found := false
		for _, got := range deleted {
			if got == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("deleted = %v, missing %s", deleted, want)
		}
	}
	if len(promoted) != 0 {
		t.Fatalf("promoted = %v, want none", promoted)
	}
	if maxInFlight < 3 {
		t.Fatalf("max concurrent repair RPCs = %d, want the faults repaired concurrently", maxInFlight)
	}
	// Serial execution of 4 repairs at 100ms each would take >= 400ms.
	if elapsed > 350*time.Millisecond {
		t.Fatalf("repairs took %v, want them overlapped (serial would be ~400ms)", elapsed)
	}
}

// TestHAConcurrentPromotionsInDifferentGroups pins that several groups with a
// down master are promoted in the same cycle.
func TestHAConcurrentPromotionsInDifferentGroups(t *testing.T) {
	stats := &topom.Stats{}
	stats.Group.Models = []*models.Group{
		haGroup(1, "127.0.0.1:7000", "127.0.0.1:7001"),
		haGroup(2, "127.0.0.1:7010", "127.0.0.1:7011"),
	}
	stats.Group.Stats = map[string]*topom.RedisStats{
		"127.0.0.1:7000": haTimeoutStats,
		"127.0.0.1:7001": haSlaveStats("127.0.0.1:7000", "down", "3"),
		"127.0.0.1:7010": haErrorStats,
		"127.0.0.1:7011": haSlaveStats("127.0.0.1:7010", "down", "3"),
	}
	d := newFakeDashboard(t, stats)
	d.delay = 100 * time.Millisecond
	client := d.client(t)
	hc := newHealthyChecker(client)

	start := time.Now()
	hc.Maintains(client, 50, "auth")
	elapsed := time.Since(start)

	_, _, promoted, maxInFlight := d.summary()
	if len(promoted) != 2 {
		t.Fatalf("promoted = %v, want one promotion per group", promoted)
	}
	if maxInFlight < 2 {
		t.Fatalf("max concurrent RPCs = %d, want both promotions in flight", maxInFlight)
	}
	if elapsed > 350*time.Millisecond {
		t.Fatalf("promotions took %v, want them overlapped", elapsed)
	}
	if len(d.removedSnapshot()) != 0 {
		t.Fatalf("promoted groups must not have their slaves deleted")
	}
}

func (d *fakeDashboard) removedSnapshot() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.removed...)
}

// TestHADoesNotDoublePromote pins the safety rule that a group the dashboard
// already reports as promoting is left alone.
func TestHADoesNotDoublePromote(t *testing.T) {
	stats := &topom.Stats{}
	stats.Group.Models = []*models.Group{
		haGroup(1, "127.0.0.1:7000", "127.0.0.1:7001"),
	}
	stats.Group.Stats = map[string]*topom.RedisStats{
		"127.0.0.1:7000": haTimeoutStats,
		"127.0.0.1:7001": haSlaveStats("127.0.0.1:7000", "down", "3"),
	}
	d := newFakeDashboard(t, stats)
	client := d.client(t)

	// The dashboard reports the group is already being promoted.
	stats.Group.Models[0].Promoting.State = "promoting"
	newHealthyChecker(client).Maintains(client, 50, "auth")
	if _, _, promoted, _ := d.summary(); len(promoted) != 0 {
		t.Fatalf("promoted = %v, want none while the group is already promoting", promoted)
	}

	// Not promoting yet: exactly one promotion.
	stats.Group.Models[0].Promoting.State = ""
	newHealthyChecker(client).Maintains(client, 50, "auth")
	_, _, promoted, _ := d.summary()
	if len(promoted) != 1 || promoted[0] != "1/127.0.0.1:7001" {
		t.Fatalf("promoted = %v, want the synced slave exactly once", promoted)
	}

	// The dashboard now reports the promotion in progress; a later cycle must
	// not promote a second time.
	stats.Group.Models[0].Promoting.State = "promoting"
	newHealthyChecker(client).Maintains(client, 50, "auth")
	_, _, promoted, _ = d.summary()
	if len(promoted) != 1 {
		t.Fatalf("promoted = %v after the group reported promoting, want exactly one promotion", promoted)
	}
}

// TestHANeverPromotesUnhealthySlave pins the slave selection rules.
func TestHANeverPromotesUnhealthySlave(t *testing.T) {
	t.Run("skips faulty slaves", func(t *testing.T) {
		stats := &topom.Stats{}
		stats.Group.Models = []*models.Group{
			haGroup(1, "127.0.0.1:7000", "127.0.0.1:7001", "127.0.0.1:7002"),
		}
		stats.Group.Stats = map[string]*topom.RedisStats{
			"127.0.0.1:7000": haTimeoutStats,
			"127.0.0.1:7001": haErrorStats,
			"127.0.0.1:7002": haSlaveStats("127.0.0.1:7000", "down", "3"),
		}
		d := newFakeDashboard(t, stats)
		client := d.client(t)
		hc := newHealthyChecker(client)
		hc.Maintains(client, 50, "auth")

		_, _, promoted, _ := d.summary()
		if len(promoted) != 1 || promoted[0] != "1/127.0.0.1:7002" {
			t.Fatalf("promoted = %v, want only the healthy slave 127.0.0.1:7002", promoted)
		}
	})

	t.Run("gives up when every slave is faulty", func(t *testing.T) {
		stats := &topom.Stats{}
		stats.Group.Models = []*models.Group{
			haGroup(1, "127.0.0.1:7000", "127.0.0.1:7001"),
		}
		stats.Group.Stats = map[string]*topom.RedisStats{
			"127.0.0.1:7000": haTimeoutStats,
			"127.0.0.1:7001": haErrorStats,
		}
		d := newFakeDashboard(t, stats)
		client := d.client(t)
		hc := newHealthyChecker(client)
		hc.Maintains(client, 50, "auth")
		if _, _, promoted, _ := d.summary(); len(promoted) != 0 {
			t.Fatalf("promoted = %v, want none", promoted)
		}
	})
}

// TestHAProbeConfirmsBeforePromotion pins the two sides of the targeted probe:
// a stale "down" sample that the probe contradicts must not promote, and a
// confirmed-down master must promote in the same cycle.
func TestHAProbeConfirmsBeforePromotion(t *testing.T) {
	stats := &topom.Stats{}
	stats.Group.Models = []*models.Group{
		haGroup(1, "127.0.0.1:7000", "127.0.0.1:7001"),
	}
	stats.Group.Stats = map[string]*topom.RedisStats{
		"127.0.0.1:7000": haTimeoutStats,
		"127.0.0.1:7001": haSlaveStats("127.0.0.1:7000", "up", "0"),
	}

	t.Run("probe says the master is alive", func(t *testing.T) {
		d := newFakeDashboard(t, stats)
		d.setProbe(&topom.Health{
			Proxy: map[string]bool{},
			Servers: map[string]*topom.ServerHealth{
				"127.0.0.1:7000": {Role: "master"},
				"127.0.0.1:7001": {Role: "slave", MasterAddr: "127.0.0.1:7000", MasterLinkStatus: "up"},
			},
		})
		client := d.client(t)
		hc := newHealthyChecker(client)
		hc.Maintains(client, 50, "auth")
		if _, _, promoted, _ := d.summary(); len(promoted) != 0 {
			t.Fatalf("promoted = %v after the probe reported a live master, want none", promoted)
		}
	})

	t.Run("probe confirms the master is down", func(t *testing.T) {
		d := newFakeDashboard(t, stats)
		d.setProbe(&topom.Health{
			Proxy: map[string]bool{},
			Servers: map[string]*topom.ServerHealth{
				"127.0.0.1:7000": {Timeout: true},
				"127.0.0.1:7001": {
					Role: "slave", MasterAddr: "127.0.0.1:7000",
					MasterLinkStatus: "down", MasterLinkDownSinceSeconds: 3,
				},
			},
		})
		client := d.client(t)
		hc := newHealthyChecker(client)
		hc.Maintains(client, 50, "auth")
		_, _, promoted, _ := d.summary()
		if len(promoted) != 1 || promoted[0] != "1/127.0.0.1:7001" {
			t.Fatalf("promoted = %v, want the synced slave", promoted)
		}
	})

	t.Run("probe uses the fresh link-down age", func(t *testing.T) {
		// Cached stats say the slave has been in sync, the fresh probe reveals a
		// broken link that has only just gone down (< maxdown), so it is
		// preferred over the "ready" sample.
		d := newFakeDashboard(t, stats)
		d.setProbe(&topom.Health{
			Proxy: map[string]bool{},
			Servers: map[string]*topom.ServerHealth{
				"127.0.0.1:7000": {Timeout: true},
				"127.0.0.1:7001": {
					Role: "slave", MasterAddr: "127.0.0.1:7000",
					MasterLinkStatus: "down", MasterLinkDownSinceSeconds: 3,
				},
			},
		})
		client := d.client(t)
		hc := newHealthyChecker(client)
		hc.probeSuspectedGroups(client)
		if got := hc.sstatus["127.0.0.1:7001"]; got != CodeSyncBroken {
			t.Fatalf("probed status = %d, want CodeSyncBroken", got)
		}
		if n, err := hc.masterLinkDownSince("127.0.0.1:7001"); err != nil || n != 3 {
			t.Fatalf("master_link_down_since = %d, %v; want the probed 3", n, err)
		}
	})
}

// TestHAParseInterval pins that --interval accepts both the historical bare
// seconds and a Go duration, which is what makes sub-second polling possible.
func TestHAParseInterval(t *testing.T) {
	cases := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{"5", 5 * time.Second, false},
		{"1", time.Second, false},
		{"250ms", 250 * time.Millisecond, false},
		{"500ms", 500 * time.Millisecond, false},
		{"1s", time.Second, false},
		{"0", 0, true},
		{"-1", 0, true},
		{"-250ms", 0, true},
		{"nonsense", 0, true},
		{"", 0, true},
	}
	for _, tc := range cases {
		got, err := parseHAInterval(tc.in)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("parseHAInterval(%q) = %v, want an error", tc.in, got)
			}
			continue
		}
		if err != nil {
			t.Fatalf("parseHAInterval(%q): %v", tc.in, err)
		}
		if got != tc.want {
			t.Fatalf("parseHAInterval(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// TestHAMissingServerSampleIsNotHealthy pins DEFECT 2 on the HA side: a server
// whose stats were never collected maps to CodeMissing (never CodeSyncReady),
// so a data-less slave is never promoted.
func TestHAMissingServerSampleIsNotHealthy(t *testing.T) {
	stats := &topom.Stats{}
	stats.Group.Models = []*models.Group{
		haGroup(1, "127.0.0.1:7000", "127.0.0.1:7001"),
	}
	stats.Group.Stats = map[string]*topom.RedisStats{
		"127.0.0.1:7000": haTimeoutStats,
		// 127.0.0.1:7001 has no sample at all.
	}
	d := newFakeDashboard(t, stats)
	client := d.client(t)
	hc := newHealthyChecker(client)

	if got := hc.sstatus["127.0.0.1:7001"]; got != CodeMissing {
		t.Fatalf("data-less slave status = %d, want CodeMissing", got)
	}
	hc.Maintains(client, 50, "auth")
	if _, _, promoted, _ := d.summary(); len(promoted) != 0 {
		t.Fatalf("promoted = %v, want none: a data-less slave must never be promoted", promoted)
	}
}

// TestHAMissingMasterSampleIsNotSyncReady pins that a master whose sample is
// absent is classified CodeMissing (not the all-zero "healthy" CodeSyncReady).
func TestHAMissingMasterSampleIsNotSyncReady(t *testing.T) {
	stats := &topom.Stats{}
	stats.Group.Models = []*models.Group{
		haGroup(1, "127.0.0.1:7000", "127.0.0.1:7001"),
	}
	stats.Group.Stats = map[string]*topom.RedisStats{
		// 127.0.0.1:7000 has no sample; the slave is healthy but its link has
		// just gone down, which is what makes it a promotion candidate.
		"127.0.0.1:7001": haSlaveStats("127.0.0.1:7000", "down", "3"),
	}
	d := newFakeDashboard(t, stats)
	client := d.client(t)
	hc := newHealthyChecker(client)

	if got := hc.sstatus["127.0.0.1:7000"]; got != CodeMissing {
		t.Fatalf("data-less master status = %d, want CodeMissing (never CodeSyncReady)", got)
	}
	if !hc.masterFaulty(hc.groups[0]) {
		t.Fatal("a data-less master must be treated as faulty, not healthy")
	}
	hc.Maintains(client, 50, "auth")
	if _, _, promoted, _ := d.summary(); len(promoted) != 1 || promoted[0] != "1/127.0.0.1:7001" {
		t.Fatalf("promoted = %v, want the verified slave exactly once", promoted)
	}
}

// TestHAsteadyStatePollUsesHealthEndpoint pins DEFECT 3: the steady-state poll
// hits the lightweight /api/topom/health endpoint (never /stats), and the
// targeted ?probe=1 recheck is still used for a suspected fault.
func TestHAsteadyStatePollUsesHealthEndpoint(t *testing.T) {
	stats := &topom.Stats{}
	stats.Group.Models = []*models.Group{
		haGroup(1, "127.0.0.1:7000", "127.0.0.1:7001"),
	}
	stats.Group.Stats = map[string]*topom.RedisStats{
		"127.0.0.1:7000": haTimeoutStats,
		"127.0.0.1:7001": haSlaveStats("127.0.0.1:7000", "down", "3"),
	}
	d := newFakeDashboard(t, stats)
	client := d.client(t)

	hc := newHealthyChecker(client)
	hc.Maintains(client, 50, "auth")

	var healthSeen, probeSeen, statsSeen bool
	for _, uri := range d.requestPaths() {
		switch {
		case strings.HasPrefix(uri, "/api/topom/stats/"):
			statsSeen = true
		case strings.HasPrefix(uri, "/api/topom/health/"):
			healthSeen = true
			if strings.Contains(uri, "probe=1") {
				probeSeen = true
			}
		}
	}
	if statsSeen {
		t.Fatalf("the HA steady-state poll still pulled /api/topom/stats: %v", d.requestPaths())
	}
	if !healthSeen {
		t.Fatalf("the HA steady-state poll did not use /api/topom/health: %v", d.requestPaths())
	}
	if !probeSeen {
		t.Fatalf("a suspected fault did not trigger a ?probe=1 recheck: %v", d.requestPaths())
	}
	// Decisions are unchanged: the down slave is promoted exactly once.
	if _, _, promoted, _ := d.summary(); len(promoted) != 1 || promoted[0] != "1/127.0.0.1:7001" {
		t.Fatalf("promoted = %v, want the confirmed-down slave exactly once", promoted)
	}
}

// TestHAMaxdownSeconds pins the freshness window of the slave selection at
// different poll cadences.
func TestHAMaxdownSeconds(t *testing.T) {
	cases := []struct {
		interval time.Duration
		want     int
	}{
		{5 * time.Second, 50},
		{1 * time.Second, 10},
		{500 * time.Millisecond, 5},
		{250 * time.Millisecond, 2},
		{50 * time.Millisecond, 1},
	}
	for _, tc := range cases {
		if got := maxdownSeconds(tc.interval); got != tc.want {
			t.Fatalf("maxdownSeconds(%v) = %d, want %d", tc.interval, got, tc.want)
		}
	}
}
