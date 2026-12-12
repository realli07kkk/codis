// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
	"github.com/CodisLabs/codis/pkg/utils/assert"
	redisclient "github.com/CodisLabs/codis/pkg/utils/redis"
)

// --- fake RESP server that records per-read batches -------------------------

type aclWireCommand struct {
	conn int
	// gen counts how many times the connection's socket Read returned data:
	// commands sharing a gen were received in the same client write, i.e. in
	// one pipeline round trip.
	gen  int64
	args []string
}

type aclWireServer struct {
	t       testing.TB
	ln      net.Listener
	handler func([]string) *redis.Resp

	// batchDelay simulates one network round trip per client write (request
	// batch) in benchmarks; handlers stay delay-free.
	batchDelay time.Duration

	mu       sync.Mutex
	nextConn int
	cmds     []aclWireCommand
}

func newACLWireServer(t testing.TB, handler func([]string) *redis.Resp) *aclWireServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &aclWireServer{t: t, ln: ln, handler: handler}
	go s.serve()
	t.Cleanup(func() { _ = ln.Close() })
	return s
}

func (s *aclWireServer) Addr() string { return s.ln.Addr().String() }

func (s *aclWireServer) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		id := s.nextConn
		s.nextConn++
		s.mu.Unlock()
		go s.serveConn(c, id)
	}
}

type aclReadGenConn struct {
	net.Conn
	gen atomic.Int64
}

func (c *aclReadGenConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.gen.Add(1)
	}
	return n, err
}

func (s *aclWireServer) serveConn(c net.Conn, id int) {
	defer c.Close()
	rc := &aclReadGenConn{Conn: c}
	dec := redis.NewDecoder(rc)
	enc := redis.NewEncoder(c)
	var lastGen int64 = -1
	for {
		r, err := dec.Decode()
		if err != nil {
			return
		}
		if r.Type != redis.TypeArray || len(r.Array) == 0 {
			return
		}
		args := make([]string, len(r.Array))
		for i, a := range r.Array {
			if a == nil || !a.IsBulkBytes() {
				return
			}
			args[i] = string(a.Value)
		}
		gen := rc.gen.Load()
		s.mu.Lock()
		s.cmds = append(s.cmds, aclWireCommand{conn: id, gen: gen, args: args})
		s.mu.Unlock()
		if s.batchDelay > 0 && gen != lastGen {
			lastGen = gen
			time.Sleep(s.batchDelay)
		}

		var resp *redis.Resp
		if strings.EqualFold(args[0], "HELLO") {
			resp = redistest.Error("ERR unknown command 'HELLO'")
		} else if slices.Equal(args, []string{"ACL", "USERS"}) {
			resp = redistest.Array(redistest.Bulk("default"))
		} else if s.handler != nil {
			resp = s.handler(args)
		}
		if resp == nil {
			resp = redistest.OK()
		}
		if err := enc.Encode(resp, true); err != nil {
			return
		}
	}
}

func (s *aclWireServer) Commands() []aclWireCommand {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]aclWireCommand(nil), s.cmds...)
}

func (s *aclWireServer) ACLCommands() [][]string {
	var out [][]string
	for _, c := range s.Commands() {
		if strings.EqualFold(c.args[0], "ACL") {
			out = append(out, c.args)
		}
	}
	return out
}

// --- recording store --------------------------------------------------------

type aclEventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *aclEventLog) add(event string) {
	l.mu.Lock()
	l.events = append(l.events, event)
	l.mu.Unlock()
}

func (l *aclEventLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.events...)
}

// aclRecordingClient records the etcd revision persistence (Update on the ACL
// path) so tests can prove the three-phase ordering. It embeds the concrete
// modelstest client so every optional capability (lock, batch, prefix) is still
// promoted to the store.
type aclRecordingClient struct {
	*modelstest.Client
	log     *aclEventLog
	aclPath string
}

func (c *aclRecordingClient) Update(path string, data []byte) error {
	if path == c.aclPath {
		c.log.add("etcd:persist")
	}
	return c.Client.Update(path, data)
}

func openACLTestTopom(t *testing.T, cfg *Config, client models.Client) *Topom {
	t.Helper()
	tp, err := New(client, cfg)
	assert.MustNoError(t, err)
	assert.MustNoError(t, tp.Start(false))
	return tp
}

func aclTestConfig(product string) *Config {
	cfg := NewDefaultConfig()
	cfg.AdminAddr = "127.0.0.1:0"
	cfg.ProductName = product
	cfg.ProductAuth = "topom_auth"
	return cfg
}

func aclTestUser(name, password string) *models.ACLUser {
	return &models.ACLUser{
		Name:           name,
		Enabled:        true,
		PasswordHashes: []string{models.ACLPasswordHash([]byte(password))},
		Rules:          []string{"~app:*", "+@read"},
	}
}

func aclTestUpdate(name string) *ACLUserUpdate {
	return &ACLUserUpdate{
		Name: name, Enabled: true, NewPassword: "secret", Rules: []string{"~app:*", "+@read"},
	}
}

// --- (a) three-phase ordering ----------------------------------------------

// TestACLPublishPreservesThreePhaseOrder proves no etcd revision write happens
// before every Redis node succeeded, and no proxy push happens before the
// revision is persisted.
func TestACLPublishPreservesThreePhaseOrder(t *testing.T) {
	events := &aclEventLog{}
	cfg := aclTestConfig("topom_acl_order_test")
	base := newDiskClient(t)
	client := &aclRecordingClient{Client: base, log: events, aclPath: models.ACLPath(cfg.ProductName)}
	tp := openACLTestTopom(t, cfg, client)
	defer tp.Close()

	var servers []*aclWireServer
	for i := 0; i < 2; i++ {
		idx := i
		srv := newACLWireServer(t, func(args []string) *redis.Resp {
			if strings.EqualFold(args[0], "ACL") {
				events.add(fmt.Sprintf("redis:node%d", idx))
			}
			return redistest.OK()
		})
		servers = append(servers, srv)
	}
	for i, srv := range servers {
		g := &models.Group{Id: i + 1, Servers: []*models.GroupServer{{Addr: srv.Addr()}}}
		tp.dirtyGroupCache(g.Id)
		assert.MustNoError(t, tp.storeCreateGroup(g))
	}

	proxyEvents := make(chan string, 8)
	for _, token := range []string{"p1", "p2"} {
		token := token
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/proxy/acl/") {
				proxyEvents <- "proxy:" + token
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		assert.MustNoError(t, err)
		contextCreateProxy(t, tp, &models.Proxy{Token: token, AdminAddr: u.Host})
	}

	_, err := tp.UpdateACL(&ACLUpdateRequest{Enabled: true, Users: []*ACLUserUpdate{aclTestUpdate("u1")}})
	assert.MustNoError(t, err)

	close(proxyEvents)
	var got []string
	for e := range proxyEvents {
		got = append(got, e)
	}
	snapshot := append(events.snapshot(), got...)

	firstEtcd := slices.Index(snapshot, "etcd:persist")
	if firstEtcd < 0 {
		t.Fatalf("no etcd revision write recorded: %v", snapshot)
	}
	for i, e := range snapshot {
		switch {
		case strings.HasPrefix(e, "redis:") && i > firstEtcd:
			t.Fatalf("redis event %q at %d happened after etcd persist at %d\n%v", e, i, firstEtcd, snapshot)
		case strings.HasPrefix(e, "proxy:") && i < firstEtcd:
			t.Fatalf("proxy event %q at %d happened before etcd persist at %d\n%v", e, i, firstEtcd, snapshot)
		}
	}
	for i := range servers {
		if !slices.Contains(snapshot, fmt.Sprintf("redis:node%d", i)) {
			t.Fatalf("node%d never synced: %v", i, snapshot)
		}
	}
	for _, token := range []string{"p1", "p2"} {
		if !slices.Contains(snapshot, "proxy:"+token) {
			t.Fatalf("proxy %s never synced: %v", token, snapshot)
		}
	}
}

// TestACLPublishStage1FailureStopsBeforeEtcdAndProxies pins the failure path: a
// single failing backend node must abort before the etcd revision is written
// and before any proxy receives the snapshot.
func TestACLPublishStage1FailureStopsBeforeEtcdAndProxies(t *testing.T) {
	events := &aclEventLog{}
	cfg := aclTestConfig("topom_acl_order_fail_test")
	base := newDiskClient(t)
	client := &aclRecordingClient{Client: base, log: events, aclPath: models.ACLPath(cfg.ProductName)}
	tp := openACLTestTopom(t, cfg, client)
	defer tp.Close()

	ok := newACLWireServer(t, func(args []string) *redis.Resp { return redistest.OK() })
	bad := newACLWireServer(t, func(args []string) *redis.Resp {
		if strings.EqualFold(args[0], "ACL") {
			return redistest.Error("ERR acl failed")
		}
		return redistest.OK()
	})
	for i, srv := range []*aclWireServer{ok, bad} {
		g := &models.Group{Id: i + 1, Servers: []*models.GroupServer{{Addr: srv.Addr()}}}
		tp.dirtyGroupCache(g.Id)
		assert.MustNoError(t, tp.storeCreateGroup(g))
	}

	var proxyHits atomic.Int64
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/proxy/acl/") {
			proxyHits.Add(1)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer proxySrv.Close()
	u, err := url.Parse(proxySrv.URL)
	assert.MustNoError(t, err)
	contextCreateProxy(t, tp, &models.Proxy{Token: "p1", AdminAddr: u.Host})

	_, err = tp.UpdateACL(&ACLUpdateRequest{Enabled: true, Users: []*ACLUserUpdate{aclTestUpdate("u1")}})
	if err == nil {
		t.Fatal("expected stage-1 failure")
	}
	if !strings.Contains(err.Error(), "redis "+bad.Addr()+" sync acl failed") {
		t.Fatalf("error must name the failed node: %v", err)
	}
	if !strings.Contains(err.Error(), "ACL SETUSER u1") {
		t.Fatalf("error must name the failing command: %v", err)
	}
	if slices.Contains(events.snapshot(), "etcd:persist") {
		t.Fatalf("etcd revision written after stage-1 failure: %v", events.snapshot())
	}
	if n := proxyHits.Load(); n != 0 {
		t.Fatalf("proxies pushed after stage-1 failure: %d hits", n)
	}
	acl, err := tp.store.LoadACL(false)
	assert.MustNoError(t, err)
	if acl != nil {
		t.Fatalf("stored ACL revision after failure: %+v", acl)
	}
}

// --- (b) one pipeline round trip per node ----------------------------------

// TestACLStage1PipelineIsSingleRoundTripPerNode proves every command for one
// node is delivered in a single write (one read batch) rather than one round
// trip per command.
func TestACLStage1PipelineIsSingleRoundTripPerNode(t *testing.T) {
	cfg := aclTestConfig("topom_acl_pipeline_test")
	cfg.BackendAuthUsername = "svc"
	cfg.BackendAuthPassword = "backend-secret"
	tp := openACLTestTopom(t, cfg, newDiskClient(t))
	defer tp.Close()

	srv := newACLWireServer(t, func(args []string) *redis.Resp { return redistest.OK() })

	acl := &models.ACL{
		Revision: 2,
		Enabled:  true,
		Users: []*models.ACLUser{
			aclTestUser("u1", "p1"),
			aclTestUser("u2", "p2"),
			aclTestUser("u3", "p3"),
		},
	}
	current := &models.ACL{Revision: 1, Users: []*models.ACLUser{aclTestUser("u1", "p1"), aclTestUser("gone", "px")}}

	assert.MustNoError(t, tp.syncACLToRedisAddrs([]string{srv.Addr()}, acl, current, 1))

	cmds := srv.Commands()
	var aclCmds []aclWireCommand
	for _, c := range cmds {
		if strings.EqualFold(c.args[0], "ACL") {
			aclCmds = append(aclCmds, c)
		}
	}
	want := [][]string{
		{"ACL", "SETUSER", "svc", "reset", "on", "#" + models.ACLPasswordHash([]byte("backend-secret")), "+@all", "~*"},
		{"ACL", "SETUSER", "u1", "reset", "on", "#" + models.ACLPasswordHash([]byte("p1")), "~app:*", "+@read"},
		{"ACL", "SETUSER", "u2", "reset", "on", "#" + models.ACLPasswordHash([]byte("p2")), "~app:*", "+@read"},
		{"ACL", "SETUSER", "u3", "reset", "on", "#" + models.ACLPasswordHash([]byte("p3")), "~app:*", "+@read"},
		{"ACL", "DELUSER", "gone"},
	}
	if len(aclCmds) != len(want) {
		t.Fatalf("got %d ACL commands, want %d: %v", len(aclCmds), len(want), srv.ACLCommands())
	}
	for i := range want {
		if !slices.Equal(aclCmds[i].args, want[i]) {
			t.Fatalf("command[%d] = %v, want %v", i, aclCmds[i].args, want[i])
		}
	}
	// All ACL commands must share one read batch = one pipeline round trip.
	gen := aclCmds[0].gen
	for _, c := range aclCmds {
		if c.gen != gen {
			t.Fatalf("ACL commands split across read batches %v instead of one pipeline", gens(aclCmds))
		}
	}
	if n := countCommandsInGen(cmds, gen); n != len(want) {
		t.Fatalf("batch gen %d carries %d commands, want %d", gen, n, len(want))
	}

	// The executor itself reports exactly one round trip for the batch.
	c, err := redisclient.NewClientNoAuth(srv.Addr(), aclRedisSyncTimeout)
	assert.MustNoError(t, err)
	defer c.Close()
	roundTrips, flushed, err := executeACLPipeline(c, tp.aclServerCommands(acl, current))
	assert.MustNoError(t, err)
	if roundTrips != 1 || !flushed {
		t.Fatalf("executeACLPipeline roundTrips = %d flushed = %v, want 1/true", roundTrips, flushed)
	}
}

func gens(cmds []aclWireCommand) []int64 {
	var out []int64
	for _, c := range cmds {
		out = append(out, c.gen)
	}
	return out
}

func countCommandsInGen(cmds []aclWireCommand, gen int64) int {
	n := 0
	for _, c := range cmds {
		if c.gen == gen {
			n++
		}
	}
	return n
}

// TestACLStage1FailingCommandAbortsFanOut pins both halves of requirement (b):
// the error names the node and the exact command, and no further node is
// started once a node fails.
func TestACLStage1FailingCommandAbortsFanOut(t *testing.T) {
	cfg := aclTestConfig("topom_acl_pipeline_fail_test")
	tp := openACLTestTopom(t, cfg, newDiskClient(t))
	defer tp.Close()

	first := newACLWireServer(t, func(args []string) *redis.Resp {
		if strings.EqualFold(args[0], "ACL") && len(args) > 2 && args[2] == "u2" {
			return redistest.Error("ERR invalid rule")
		}
		return redistest.OK()
	})
	second := newACLWireServer(t, func(args []string) *redis.Resp { return redistest.OK() })

	acl := &models.ACL{Revision: 1, Enabled: true, Users: []*models.ACLUser{
		aclTestUser("u1", "p1"), aclTestUser("u2", "p2"),
	}}
	// limit=1: the first addr is fully attempted before the second starts.
	addrs := []string{first.Addr(), second.Addr()}
	err := tp.syncACLToRedisAddrs(addrs, acl, nil, 1)
	if err == nil {
		t.Fatal("expected a pipeline failure")
	}
	for _, want := range []string{
		"redis " + first.Addr() + " sync acl failed",
		"ACL SETUSER u2",
		"ERR invalid rule",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error %q does not contain %q", err.Error(), want)
		}
	}
	if got := second.ACLCommands(); len(got) != 0 {
		t.Fatalf("second node must not be started after failure, got %v", got)
	}
}

// --- (c) bounded concurrency ----------------------------------------------

// TestACLStage1BoundedConcurrency asserts the fan-out never exceeds the
// configured in-flight limit while still running nodes in parallel.
func TestACLStage1BoundedConcurrency(t *testing.T) {
	tp := openACLTestTopom(t, aclTestConfig("topom_acl_concurrency_test"), newDiskClient(t))
	defer tp.Close()

	var inflight, peak atomic.Int64
	const nodes = 24
	var addrs []string
	for i := 0; i < nodes; i++ {
		srv := newACLWireServer(t, func(args []string) *redis.Resp {
			if strings.EqualFold(args[0], "ACL") {
				cur := inflight.Add(1)
				for {
					p := peak.Load()
					if cur <= p || peak.CompareAndSwap(p, cur) {
						break
					}
				}
				time.Sleep(10 * time.Millisecond)
				inflight.Add(-1)
			}
			return redistest.OK()
		})
		addrs = append(addrs, srv.Addr())
	}

	acl := &models.ACL{Revision: 1, Enabled: true, Users: []*models.ACLUser{aclTestUser("u1", "p1")}}
	const limit = 4
	assert.MustNoError(t, tp.syncACLToRedisAddrs(addrs, acl, nil, limit))

	if p := peak.Load(); p > limit {
		t.Fatalf("in-flight ACL syncs peaked at %d, limit %d", p, limit)
	}
	if p := peak.Load(); p < 2 {
		t.Fatalf("expected concurrent fan-out, peak in-flight = %d", p)
	}
}

// --- (d) stage 3 aggregation + idempotent retry ----------------------------

// aclBarrier releases every waiter only when n requests are in flight at once,
// proving the proxy fan-out is concurrent.
type aclBarrier struct {
	mu        sync.Mutex
	remaining int
	ch        chan struct{}
}

func newACLBarrier(n int) *aclBarrier {
	return &aclBarrier{remaining: n, ch: make(chan struct{})}
}

func (b *aclBarrier) wait(timeout time.Duration) {
	b.mu.Lock()
	b.remaining--
	if b.remaining == 0 {
		close(b.ch)
	}
	ch := b.ch
	b.mu.Unlock()
	select {
	case <-ch:
	case <-time.After(timeout):
	}
}

// TestACLProxyStageAggregatesFailuresAndRetriesIdempotently drives all proxies
// concurrently, aggregates every failure into sync_status, then retries.
func TestACLProxyStageAggregatesFailuresAndRetriesIdempotently(t *testing.T) {
	tp := openACLTestTopom(t, aclTestConfig("topom_acl_proxy_stage_test"), newDiskClient(t))
	defer tp.Close()

	tokens := []string{"pa", "pb", "pc", "pd", "pe", "pf"}
	failing := map[string]bool{"pa": true, "pc": true, "pe": true}

	var stateMu sync.Mutex
	barrier := newACLBarrier(len(tokens))
	failNow := func(token string) bool {
		stateMu.Lock()
		defer stateMu.Unlock()
		return failing[token]
	}

	type delivery struct {
		token    string
		revision int64
	}
	deliveries := make(chan delivery, 32)
	for _, token := range tokens {
		token := token
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !strings.HasPrefix(r.URL.Path, "/api/proxy/acl/") {
				w.WriteHeader(http.StatusOK)
				return
			}
			stateMu.Lock()
			b := barrier
			stateMu.Unlock()
			b.wait(3 * time.Second)
			if failNow(token) {
				http.Error(w, "failed", http.StatusInternalServerError)
				return
			}
			acl := &models.ACL{}
			if err := json.NewDecoder(r.Body).Decode(acl); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			deliveries <- delivery{token: token, revision: acl.Revision}
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		u, err := url.Parse(srv.URL)
		assert.MustNoError(t, err)
		contextCreateProxy(t, tp, &models.Proxy{Token: token, AdminAddr: u.Host})
	}

	_, err := tp.UpdateACL(&ACLUpdateRequest{Enabled: true, Users: []*ACLUserUpdate{aclTestUpdate("u1")}})
	if err == nil {
		t.Fatal("expected proxy sync failure")
	}
	view, verr := tp.GetACL()
	assert.MustNoError(t, verr)
	if view.SyncStatus != "proxy_sync_failed:pa,pc,pe" {
		t.Fatalf("sync_status = %q", view.SyncStatus)
	}
	for _, token := range []string{"pa", "pc", "pe"} {
		if !strings.Contains(err.Error(), token) {
			t.Fatalf("error must carry failed token %s: %v", token, err)
		}
	}
	if view.Revision != 1 {
		t.Fatalf("revision = %d, want 1", view.Revision)
	}

	// Retry with all proxies healthy: same revision, no extra revision bump.
	stateMu.Lock()
	failing = map[string]bool{}
	barrier = newACLBarrier(len(tokens))
	stateMu.Unlock()

	view, err = tp.SyncACL()
	assert.MustNoError(t, err)
	if view.SyncStatus != "ready" {
		t.Fatalf("retry sync_status = %q", view.SyncStatus)
	}
	if view.Revision != 1 {
		t.Fatalf("retry revision = %d, want 1", view.Revision)
	}

	close(deliveries)
	seen := map[string]int64{}
	for d := range deliveries {
		seen[d.token] = d.revision
	}
	for _, token := range tokens {
		rev, ok := seen[token]
		if !ok {
			t.Fatalf("proxy %s did not receive the retried ACL", token)
		}
		if rev != 1 {
			t.Fatalf("proxy %s got revision %d, want 1", token, rev)
		}
	}
}
