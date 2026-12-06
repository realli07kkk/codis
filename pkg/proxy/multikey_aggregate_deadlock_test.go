// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// newLockSafeRouter builds a full router without registering a cleanup, so a
// test that detects a regression can stop without trying to take a Router.mu
// that a deadlocked commit still owns.
func newLockSafeRouter(t *testing.T, cfg *Config, addrs []string) (*Router, func()) {
	t.Helper()
	router := NewRouter(cfg)
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   addrs[i%len(addrs)],
			ForwardMethod: models.ForwardSync,
		}); err != nil {
			t.Fatal(err)
		}
	}
	router.Start()
	var once sync.Once
	return router, func() { once.Do(func() { router.Close() }) }
}

type roundTripResult struct {
	resp *redis.Resp
	err  error
}

// loopClient is a wire client whose round trip can be bounded by a timeout, so
// a regression fails the test instead of hanging the whole package.
type loopClient struct {
	conn net.Conn
	dec  *redis.Decoder
	sess *Session
}

func newLoopClient(t *testing.T, router *Router) (*loopClient, func()) {
	t.Helper()
	client, server := net.Pipe()
	cfg := *router.config
	s := NewSession(server, &cfg)
	s.Start(router)
	var once sync.Once
	stop := func() {
		once.Do(func() {
			s.CloseWithError(nil)
			client.Close()
			server.Close()
		})
	}
	return &loopClient{conn: client, dec: redis.NewDecoder(client), sess: s}, stop
}

// begin sends one command frame and returns a channel that receives the decoded
// reply. The write happens on the returned goroutine so a blocked handler never
// blocks the caller.
func (c *loopClient) begin(p []byte) <-chan roundTripResult {
	ch := make(chan roundTripResult, 1)
	go func() {
		if _, err := c.conn.Write(p); err != nil {
			ch <- roundTripResult{err: err}
			return
		}
		resp, err := c.dec.Decode()
		ch <- roundTripResult{resp: resp, err: err}
	}()
	return ch
}

func (c *loopClient) await(ch <-chan roundTripResult, timeout time.Duration) (*redis.Resp, error, bool) {
	select {
	case r := <-ch:
		return r.resp, r.err, true
	case <-time.After(timeout):
		return nil, nil, false
	}
}

func (c *loopClient) roundTrip(p []byte, timeout time.Duration) (*redis.Resp, error, bool) {
	return c.await(c.begin(p), timeout)
}

func sameSlotKeys(prefix string, n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = prefix + ":" + string(rune('a'+i))
	}
	return keys
}

// otherSlotKey returns a key (without a hash tag) whose slot differs from not.
func otherSlotKey(t *testing.T, prefix string, not int) string {
	t.Helper()
	for i := 0; i < 26*26; i++ {
		k := prefix + "-" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		if aggSlot(k) != not {
			return k
		}
	}
	t.Fatalf("no key with prefix %q outside slot %d", prefix, not)
	return ""
}

// parkedBackend answers every MGET only after gate is closed and reports the
// first parked command through entered.
func parkedBackend(t *testing.T, gate <-chan struct{}, entered chan<- struct{}) *redistest.Server {
	t.Helper()
	return redistest.NewServer(t, func(args []string) *redis.Resp {
		switch strings.ToUpper(args[0]) {
		case "AUTH", "SELECT":
			return redistest.OK()
		case "MGET":
			if entered != nil {
				select {
				case entered <- struct{}{}:
				default:
				}
			}
			if gate != nil {
				<-gate
			}
			items := make([]*redis.Resp, 0, len(args)-1)
			for range args[1:] {
				items = append(items, redistest.Bulk("v"))
			}
			return redis.NewArray(items)
		}
		return redistest.OK()
	})
}

// ---------------------------------------------------------------------------
// Defect 1: aggregation must never block on a slot
// ---------------------------------------------------------------------------

// TestAggregateTargetNeverWaitsOnLockedSlot pins the try-acquire contract: a
// key of a locked slot must be turned down immediately, even while another key
// of the same slot still holds a routing account. Waiting there is exactly the
// AB-AA deadlock: blockAndWait cannot drain the first key's account because its
// request is only queued after this call returns.
func TestAggregateTargetNeverWaitsOnLockedSlot(t *testing.T) {
	const key = "lock-safe-key"
	backend := newKVBackend().serve(t)

	cfg := newProxyConfig()
	cfg.BackendNumberDatabases = 1
	cfg.ProxyMultiKeyAggregate = true
	router, closeRouter := newLockSafeRouter(t, cfg, []string{backend.Addr()})
	poisoned := false
	defer func() {
		if !poisoned {
			closeRouter()
		}
	}()

	sid := aggSlot(key)
	slot := &router.slots[sid]

	// key1 resolved its snapshot and still holds the account.
	first := newRequest()
	first.SessionID = 1
	_, stripe, ok := slot.tryAcquireRoutingSnapshot(first)
	if !ok {
		t.Fatal("an unlocked slot refused a routing snapshot")
	}

	// A concurrent commit publishes the lock and waits for that account.
	fillDone := make(chan error, 1)
	go func() {
		fillDone <- router.FillSlot(&models.Slot{
			Id: sid, BackendAddr: backend.Addr(), ForwardMethod: models.ForwardSync,
		})
	}()
	waitSlotLocked(t, slot)

	// key2 of the same slot must not wait for the lock to be released.
	second := newRequest()
	second.SessionID = 1
	verdict := make(chan bool, 1)
	go func() {
		_, _, ok := router.aggregateTarget(second, second.Seed16(), []byte(key))
		verdict <- ok
	}()
	select {
	case ok := <-verdict:
		if ok {
			t.Fatal("aggregateTarget resolved a key on a locked slot")
		}
	case <-time.After(2 * time.Second):
		poisoned = true
		t.Fatal("DEADLOCK: aggregateTarget waited on a locked slot while another key of that slot held a routing account")
	}

	stripe.inflight.Add(-1)
	if err := <-fillDone; err != nil {
		t.Fatalf("fill after release: %v", err)
	}
	waitSlotDrained(t, slot)
}

// TestMultiKeyAggregateSameSlotConcurrentFillSlot is the end-to-end AB-AA
// reproducer: MGET of keys that all live in one slot, raced against a stream of
// commits of that same slot. It must complete every iteration, and the routing
// accounts must be back to zero at the end.
func TestMultiKeyAggregateSameSlotConcurrentFillSlot(t *testing.T) {
	backend := newKVBackend().serve(t)

	cfg := newProxyConfig()
	cfg.BackendNumberDatabases = 1
	cfg.ProxyMultiKeyAggregate = true
	router, closeRouter := newLockSafeRouter(t, cfg, []string{backend.Addr()})
	poisoned := false
	defer func() {
		if !poisoned {
			closeRouter()
		}
	}()

	client, stop := newLoopClient(t, router)
	defer stop()

	keys := sameSlotKeys("{loop}", 8)
	args := append([]string{"MGET"}, keys...)
	frame := rawRespCommand(args...)
	sid := aggSlot(keys[0])

	for i := 0; i < 200; i++ {
		stopFill := make(chan struct{})
		var fillWG sync.WaitGroup
		fillWG.Add(1)
		go func() {
			defer fillWG.Done()
			for {
				select {
				case <-stopFill:
					return
				default:
				}
				if err := router.FillSlot(&models.Slot{
					Id: sid, BackendAddr: backend.Addr(), ForwardMethod: models.ForwardSync,
				}); err != nil {
					t.Errorf("concurrent FillSlot: %v", err)
					return
				}
			}
		}()

		resp, err, ok := client.roundTrip(frame, 10*time.Second)
		close(stopFill)
		if !ok {
			// Do not wait for the fill goroutine: a deadlocked commit owns
			// Router.mu forever, and waiting for it here would hang the suite.
			poisoned = true
			t.Fatalf("iteration %d: aggregated MGET did not complete (lost reply %v)", i, err)
		}
		fillWG.Wait()
		if err != nil {
			t.Fatalf("iteration %d: %v", i, err)
		}
		if !resp.IsArray() || len(resp.Array) != len(keys) {
			t.Fatalf("iteration %d: reply = %v, want a %d-element array", i, resp, len(keys))
		}
	}

	for i := range router.slots {
		if n := router.slots[i].inflightTotal(); n != 0 {
			t.Fatalf("slot %d still has %d in-flight routing accounts", i, n)
		}
	}
}

// TestMultiKeyAggregateLockedPeerDoesNotBlockCommit covers AB-BA: the command
// holds routing accounts of slot A while it waits for a locked slot B, and a
// commit of slot A must still be able to drain and finish. Pre-fix the commit
// waits forever for an account the blocked command will never release.
func TestMultiKeyAggregateLockedPeerDoesNotBlockCommit(t *testing.T) {
	backendA := newKVBackend().serve(t)
	backendB := newKVBackend().serve(t)

	cfg := newProxyConfig()
	cfg.BackendNumberDatabases = 1
	cfg.ProxyMultiKeyAggregate = true
	router, closeRouter := newLockSafeRouter(t, cfg, []string{backendA.Addr(), backendB.Addr()})
	poisoned := false
	defer func() {
		if !poisoned {
			closeRouter()
		}
	}()

	// Two keys in different slots, each with its own backend.
	keyA := "{abba}-a"
	slotA := aggSlot(keyA)
	keyB := otherSlotKey(t, "abba-peer", slotA)
	slotB := aggSlot(keyB)
	for _, s := range []struct {
		id   int
		addr string
	}{{slotA, backendA.Addr()}, {slotB, backendB.Addr()}} {
		if err := router.FillSlot(&models.Slot{Id: s.id, BackendAddr: s.addr, ForwardMethod: models.ForwardSync}); err != nil {
			t.Fatal(err)
		}
	}

	client, stop := newLoopClient(t, router)
	defer stop()

	lockB := func() {
		if err := router.FillSlot(&models.Slot{
			Id: slotB, BackendAddr: backendB.Addr(), ForwardMethod: models.ForwardSync, Locked: true,
		}); err != nil {
			t.Fatal(err)
		}
	}
	unlockB := func() {
		if err := router.FillSlot(&models.Slot{
			Id: slotB, BackendAddr: backendB.Addr(), ForwardMethod: models.ForwardSync,
		}); err != nil {
			t.Fatal(err)
		}
	}

	for _, order := range [][]string{{keyA, keyB}, {keyB, keyA}} {
		lockB()
		reply := client.begin(rawRespCommand("MGET", order[0], order[1]))
		// Give the command time to reach the locked peer.
		time.Sleep(50 * time.Millisecond)

		// The commit of the other slot must not wait for the blocked command.
		fillDone := make(chan error, 1)
		go func() {
			fillDone <- router.FillSlot(&models.Slot{
				Id: slotA, BackendAddr: backendA.Addr(), ForwardMethod: models.ForwardSync,
			})
		}()
		select {
		case err := <-fillDone:
			if err != nil {
				t.Fatalf("%v: fill of the peer slot: %v", order, err)
			}
		case <-time.After(3 * time.Second):
			poisoned = true
			t.Fatalf("AB-BA DEADLOCK: FillSlot(%d) waited for a command blocked on locked slot %d (order %v)",
				slotA, slotB, order)
		}

		// Unlocking the peer lets the command finish normally.
		unlockB()
		resp, err, ok := client.await(reply, 10*time.Second)
		if !ok {
			poisoned = true
			t.Fatalf("%v: command did not complete after the peer slot was unlocked", order)
		}
		if err != nil {
			t.Fatalf("%v: %v", order, err)
		}
		if !resp.IsArray() || len(resp.Array) != 2 {
			t.Fatalf("%v: reply = %v, want a 2-element array", order, resp)
		}
	}
}

// TestMultiKeyAggregateLockedSlotFallsBackToSplit pins the fallback decision
// itself: one locked unit turns the whole command into the ordinary per-key
// split, and no routing account is left behind.
func TestMultiKeyAggregateLockedSlotFallsBackToSplit(t *testing.T) {
	backend := newKVBackend().serve(t)

	cfg := newProxyConfig()
	cfg.BackendNumberDatabases = 1
	cfg.ProxyMultiKeyAggregate = true
	router, closeRouter := newLockSafeRouter(t, cfg, []string{backend.Addr()})
	poisoned := false
	defer func() {
		if !poisoned {
			closeRouter()
		}
	}()

	keys := sameSlotKeys("{locked}", 3)
	stable := otherSlotKey(t, "locked-peer", aggSlot(keys[0]))
	if err := router.FillSlot(&models.Slot{
		Id: aggSlot(stable), BackendAddr: backend.Addr(), ForwardMethod: models.ForwardSync,
	}); err != nil {
		t.Fatal(err)
	}
	if err := router.FillSlot(&models.Slot{
		Id: aggSlot(keys[0]), BackendAddr: backend.Addr(), ForwardMethod: models.ForwardSync, Locked: true,
	}); err != nil {
		t.Fatal(err)
	}

	sess := &Session{Id: 1, config: cfg}
	parent := newRequest()
	parent.SessionID = 1
	parent.Multi = redisMultiBulk(append([]string{"MGET", stable}, keys...)...)
	parent.OpStr, parent.OpFlag = "MGET", opTable["MGET"].Flag

	verdict := make(chan *multiKeyPlan, 1)
	go func() {
		verdict <- sess.resolveMultiKey(parent, router, 1+len(keys), func(i int) []byte {
			return parent.Multi[i+1].Value
		})
	}()
	select {
	case plan := <-verdict:
		if plan != nil {
			plan.release()
			t.Fatal("a plan was built although one unit's slot was locked")
		}
	case <-time.After(2 * time.Second):
		poisoned = true
		t.Fatal("DEADLOCK: planning waited on a locked slot instead of falling back to the split path")
	}
	for i := range router.slots {
		if n := router.slots[i].inflightTotal(); n != 0 {
			t.Fatalf("slot %d still has %d in-flight routing accounts after the fallback", i, n)
		}
	}
}

// ---------------------------------------------------------------------------
// Defect 2: grouping must resolve the connection that is dispatched
// ---------------------------------------------------------------------------

// TestMultiKeyAggregateParallelBackendMerges pins that same-shard keys merge
// even with several parallel connections per backend. Grouping and dispatch
// share one seed, so every unit of a shard resolves to the connection the
// merged command is actually pushed on.
func TestMultiKeyAggregateParallelBackendMerges(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping parallel backend merge test in -short mode")
	}
	const nShards = 1
	keys := aggKeys(nShards, 6)
	store := newKVBackend()
	backend := store.serve(t)

	cfg := newProxyConfig()
	cfg.BackendNumberDatabases = 1
	cfg.ProxyMultiKeyAggregate = true
	cfg.BackendPrimaryParallel = 2
	router, closeRouter := newLockSafeRouter(t, cfg, []string{backend.Addr()})
	defer closeRouter()
	sess := newWireSession(t, router, nil)

	// Both parallel connections must exist and be connected before the
	// measurement: a still-dialing connection would be skipped by the rotation
	// and hide the per-unit-seed regression behind "parallel[0]".
	if shared := router.pool.primary.Get(backend.Addr()); shared != nil {
		deadline := time.Now().Add(5 * time.Second)
		for {
			conns := shared.dbConns(0)
			ready := len(conns) == 2
			for _, bc := range conns {
				ready = ready && bc.IsConnected()
			}
			if ready {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the two parallel backend connections never became connected")
			}
			time.Sleep(time.Millisecond)
		}
	}

	args := append([]string{"MGET"}, keys[0]...)
	sess.send(rawRespCommand(args...))
	reply := sess.readN(1)
	if !bytes.HasPrefix(reply, []byte("*6\r\n")) {
		t.Fatalf("MGET reply = %q, want a 6-element array", reply)
	}
	if n := backend.CountCommand("MGET"); n != 1 {
		t.Fatalf("backend MGET count = %d, want 1 merged command with backend_primary_parallel = 2", n)
	}

	// A merged command carries the whole shard, matching the split path's
	// per-key values (the in-memory store seeds nothing, so every slot is nil).
	sess.send(rawRespCommand("MSET", keys[0][0], "v0", keys[0][1], "v1", keys[0][2], "v2"))
	sess.readN(1)
	if n := backend.CountCommand("MSET"); n != 1 {
		t.Fatalf("backend MSET count = %d, want 1 merged command", n)
	}
	sess.send(rawRespCommand("MGET", keys[0][0], keys[0][1], keys[0][2]))
	if got, want := sess.readN(1), "*3\r\n$2\r\nv0\r\n$2\r\nv1\r\n$2\r\nv2\r\n"; string(got) != want {
		t.Fatalf("MGET after merged MSET = %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// Defect 4: the fast path allocates no sub-requests
// ---------------------------------------------------------------------------

// TestMultiKeyAggregateFastPathAllocatesNoSubRequest asserts the literal
// requirement: the zero-split fast path makes 0 sub-requests and installs no
// Coalesce, while a command that really splits pays exactly one sub-request per
// key.
func TestMultiKeyAggregateFastPathAllocatesNoSubRequest(t *testing.T) {
	keys := aggKeys(1, 6)
	backend := newKVBackend().serve(t)

	cfg := newProxyConfig()
	cfg.BackendNumberDatabases = 1
	cfg.ProxyMultiKeyAggregate = true
	router, closeRouter := newLockSafeRouter(t, cfg, []string{backend.Addr()})
	defer closeRouter()
	sess := newWireSession(t, router, nil)

	run := func(args ...string) *Request {
		r := newRequest()
		r.Multi = redisMultiBulk(args...)
		r.OpStr, r.OpFlag = strings.ToUpper(args[0]), opTable[strings.ToUpper(args[0])].Flag
		r.SessionID = sess.session.Id
		r.seed = 12345
		r.Broken = &sess.session.broken
		if err := sess.session.handleRequestMGet(r, router); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		r.Batch.Wait()
		if r.Coalesce != nil {
			if err := r.Coalesce(); err != nil {
				t.Fatalf("%v: coalesce: %v", args, err)
			}
		}
		return r
	}

	enableSubRequestStats()
	defer disableSubRequestStats()

	fast := run(append([]string{"MGET"}, keys[0]...)...)
	if n := subRequestsMade(); n != 0 {
		t.Fatalf("fast path allocated %d sub-requests, want 0", n)
	}
	if fast.Coalesce != nil {
		t.Fatal("fast path installed a Coalesce")
	}
	if !fast.Resp.IsArray() || len(fast.Resp.Array) != len(keys[0]) {
		t.Fatalf("fast path reply = %v, want a %d-element array", fast.Resp, len(keys[0]))
	}
	releaseRequest(fast)

	// Two backends: the command really splits, and pays one sub-request per
	// key.
	other := newKVBackend().serve(t)
	splitCfg := newProxyConfig()
	splitCfg.BackendNumberDatabases = 1
	splitCfg.ProxyMultiKeyAggregate = true
	splitRouter, closeSplit := newLockSafeRouter(t, splitCfg, []string{backend.Addr(), other.Addr()})
	defer closeSplit()
	splitSess := newWireSession(t, splitRouter, nil)
	splitKeys := aggKeys(2, 3)
	var args []string
	for i := range splitKeys {
		args = append(args, splitKeys[i]...)
	}

	enableSubRequestStats()
	r := newRequest()
	r.Multi = redisMultiBulk(append([]string{"MGET"}, args...)...)
	r.OpStr, r.OpFlag = "MGET", opTable["MGET"].Flag
	r.SessionID = splitSess.session.Id
	r.seed = 999
	r.Broken = &splitSess.session.broken
	if err := splitSess.session.handleRequestMGet(r, splitRouter); err != nil {
		t.Fatalf("split: %v", err)
	}
	r.Batch.Wait()
	if r.Coalesce == nil {
		t.Fatal("split path installed no Coalesce")
	}
	if err := r.Coalesce(); err != nil {
		t.Fatalf("split coalesce: %v", err)
	}
	if n := subRequestsMade(); n != int64(len(args)) {
		t.Fatalf("split path allocated %d sub-requests, want %d", n, len(args))
	}
	releaseRequest(r)
}

// ---------------------------------------------------------------------------
// P2 fence for aggregated commands
// ---------------------------------------------------------------------------

// TestMultiKeyAggregateFenceHoldsMergedCommand proves the P2 fence still covers
// a merged command: every key of the group holds a routing account until the
// merged reply arrives, so blockAndWait (here through FillSlot) waits for it.
func TestMultiKeyAggregateFenceHoldsMergedCommand(t *testing.T) {
	for _, tc := range []struct {
		name    string
		nshards int
	}{
		{"zero-split fast path", 1},
		{"one merged command per shard", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gate := make(chan struct{})
			entered := make(chan struct{}, 4)
			addrs := make([]string, tc.nshards)
			for i := range addrs {
				addrs[i] = parkedBackend(t, gate, entered).Addr()
			}
			cfg := newProxyConfig()
			cfg.BackendNumberDatabases = 1
			cfg.ProxyMultiKeyAggregate = true
			router, closeRouter := newLockSafeRouter(t, cfg, addrs)
			defer closeRouter()

			keys := aggKeys(tc.nshards, 2)
			nkeys := 0
			for i := range keys {
				nkeys += len(keys[i])
			}
			var args []string
			for i := range keys {
				args = append(args, keys[i]...)
			}
			sid := aggSlot(keys[0][0])

			sess := &Session{Id: 1, config: cfg}
			r := newRequest()
			r.Multi = redisMultiBulk(append([]string{"MGET"}, args...)...)
			r.OpStr, r.OpFlag = "MGET", opTable["MGET"].Flag
			r.SessionID = 1
			r.seed = 4242
			r.Broken = &sess.broken

			done := make(chan error, 1)
			go func() { done <- sess.handleRequestMGet(r, router) }()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				close(gate)
				t.Fatal("merged MGET never reached a backend")
			}
			if err := <-done; err != nil {
				close(gate)
				t.Fatalf("routing: %v", err)
			}
			total := int64(0)
			for i := range router.slots {
				total += router.slots[i].inflightTotal()
			}
			if total != int64(nkeys) {
				close(gate)
				t.Fatalf("in-flight routing accounts = %d, want %d", total, nkeys)
			}

			// The fence must wait for the merged command.
			fillDone := make(chan error, 1)
			go func() {
				fillDone <- router.FillSlot(&models.Slot{
					Id: sid, BackendAddr: addrs[sid%len(addrs)], ForwardMethod: models.ForwardSync,
				})
			}()
			select {
			case err := <-fillDone:
				close(gate)
				t.Fatalf("FillSlot completed while an aggregated command was in flight: %v", err)
			case <-time.After(100 * time.Millisecond):
			}

			close(gate)
			r.Batch.Wait()
			if err := <-fillDone; err != nil {
				t.Fatalf("fill after the merged reply: %v", err)
			}
			for i := range router.slots {
				if n := router.slots[i].inflightTotal(); n != 0 {
					t.Fatalf("slot %d still has %d in-flight routing accounts", i, n)
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// ACL / NOPERM behaviour
// ---------------------------------------------------------------------------

// TestMultiKeyAggregateACLNoPerm pins what the switch does to a multi-key
// command whose backend rejects one key with NOPERM:
//
//   - both paths fail the command and never write the rejected key;
//   - a merged command is rejected as a whole (no partial write), while the
//     split path has always applied the allowed neighbours of the rejected
//     pair (it is one command per pair);
//   - the merged path surfaces the backend's native error (exactly like a
//     single-key MGET, and exactly like the merged MSET that
//     TestMultiKeyAggregateACLRejectsMergedMSetAtomically already pins), while
//     the split path turns the backend error into the proxy-level
//     "bad mget/mset resp" failure it has always produced.
//
// The error shape and the write atomicity therefore differ on purpose; this
// test makes that explicit instead of leaving the two paths to drift silently.
func TestMultiKeyAggregateACLNoPerm(t *testing.T) {
	const noperm = "NOPERM this user has no permissions to access one of the keys used as arguments"
	keys := aggKeys(1, 3)
	denied := keys[0][1]

	newWorld := func(aggregate bool, applies *int) *wireSession {
		store := newKVBackend()
		backend := redistest.NewServer(t, func(args []string) *redis.Resp {
			switch strings.ToUpper(args[0]) {
			case "AUTH", "SELECT":
				return redistest.OK()
			case "MGET":
				for _, k := range args[1:] {
					if k == denied {
						return redistest.Error(noperm)
					}
				}
			case "MSET":
				for i := 1; i+1 < len(args); i += 2 {
					if args[i] == denied {
						return redistest.Error(noperm)
					}
				}
				if applies != nil {
					*applies++
				}
			}
			return store.handle(args)
		})
		cfg := newProxyConfig()
		cfg.BackendNumberDatabases = 1
		cfg.ProxyMultiKeyAggregate = aggregate
		router := newAggRouter(t, cfg, []string{backend.Addr()})
		return newWireSession(t, router, nil)
	}

	cmds := [][]string{
		{"MGET", keys[0][0], denied, keys[0][2]},
		{"MSET", keys[0][0], "a", denied, "b", keys[0][2], "c"},
	}
	for _, cmd := range cmds {
		offWorld, onWorld := newWorld(false, nil), newWorld(true, nil)
		offWorld.send(rawRespCommand(cmd...))
		onWorld.send(rawRespCommand(cmd...))
		off, on := offWorld.readN(1), onWorld.readN(1)
		if !bytes.HasPrefix(off, []byte("-")) {
			t.Fatalf("%v: split path reply = %q, want an error", cmd, off)
		}
		if !bytes.HasPrefix(on, []byte("-")) {
			t.Fatalf("%v: aggregated reply = %q, want an error", cmd, on)
		}
		if !strings.Contains(string(on), "NOPERM") {
			t.Fatalf("%v: aggregated reply = %q, want the backend's native NOPERM", cmd, on)
		}
		if strings.Contains(string(off), "NOPERM") {
			t.Fatalf("%v: split path reply = %q; the proxy-level error shape changed", cmd, off)
		}
	}

	// The rejected key is never written, whichever path handled the command.
	for _, aggregate := range []bool{false, true} {
		sess := newWorld(aggregate, nil)
		sess.send(rawRespCommand("EXISTS", denied))
		if got, want := string(sess.readN(1)), ":0\r\n"; got != want {
			t.Fatalf("aggregate=%v: the rejected key was written: %q", aggregate, got)
		}
	}

	// A merged MSET is all-or-nothing; the split path writes the allowed pairs.
	for _, tc := range []struct {
		aggregate  bool
		neighbours string
	}{
		{false, ":2\r\n"},
		{true, ":0\r\n"},
	} {
		applied := 0
		sess := newWorld(tc.aggregate, &applied)
		sess.send(rawRespCommand("MSET", keys[0][0], "a", denied, "b", keys[0][2], "c"))
		sess.readN(1)
		sess.send(rawRespCommand("EXISTS", keys[0][0], keys[0][2]))
		if got := string(sess.readN(1)); got != tc.neighbours {
			t.Fatalf("aggregate=%v: EXISTS of the allowed neighbours = %q, want %q", tc.aggregate, got, tc.neighbours)
		}
		if tc.aggregate && applied != 0 {
			t.Fatalf("merged MSET reached the store %d times, want 0 (rejected as a whole)", applied)
		}
	}
}
