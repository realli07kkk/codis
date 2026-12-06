// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/assert"
)

// admissionFakeServer is a codis-server stand-in whose engine identity, run_id
// and migration batches are controllable, and which counts the admission RPCs
// it receives so a test can prove the admission cache does (or does not) skip
// them. infoGate lets a test block the admission INFO to observe which locks the
// caller holds while the RPC is in flight.
type admissionFakeServer struct {
	*fakeServer

	mu         sync.Mutex
	serverName string
	runID      string
	batch      func(n int64) *redis.Resp
	keyspace   func(n int64) *redis.Resp
	infoGate   func()

	infoRPCs      atomic.Int64
	slotsInfoRPCs atomic.Int64
	batchRPCs     atomic.Int64
	keyspaceRPCs  atomic.Int64
}

func newAdmissionFakeServer(t *testing.T, serverName, runID string) *admissionFakeServer {
	s := &admissionFakeServer{serverName: serverName, runID: runID}
	s.fakeServer = newFakeServerWithHandler(t, func(args []string) *redis.Resp {
		switch strings.ToUpper(args[0]) {
		case "INFO":
			if len(args) == 2 && strings.EqualFold(args[1], "keyspace") {
				n := s.keyspaceRPCs.Add(1)
				if h := s.keyspaceHandler(); h != nil {
					return h(n)
				}
				return redis.NewBulkBytes([]byte("# Keyspace\r\n"))
			}
			s.infoRPCs.Add(1)
			if g := s.infoGateHandler(); g != nil {
				g()
			}
			name, runID := s.identity()
			return redis.NewBulkBytes([]byte("# Server\r\nserver_name:" + name +
				"\r\nvalkey_version:9.2.1\r\nredis_version:7.2.4\r\nrun_id:" + runID + "\r\n"))
		case "SLOTSINFO":
			s.slotsInfoRPCs.Add(1)
			return redis.NewArray([]*redis.Resp{})
		case "SLOTSMGRTTAGSLOT-ASYNC", "SLOTSMGRTTAGSLOT":
			n := s.batchRPCs.Add(1)
			if h := s.batchHandler(); h != nil {
				return h(n)
			}
			return redis.NewArray([]*redis.Resp{
				redis.NewInt([]byte("0")),
				redis.NewInt([]byte("0")),
			})
		}
		return nil
	})
	return s
}

func (s *admissionFakeServer) identity() (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.serverName, s.runID
}

func (s *admissionFakeServer) setIdentity(serverName, runID string) {
	s.mu.Lock()
	s.serverName, s.runID = serverName, runID
	s.mu.Unlock()
}

func (s *admissionFakeServer) setBatch(fn func(n int64) *redis.Resp) {
	s.mu.Lock()
	s.batch = fn
	s.mu.Unlock()
}

func (s *admissionFakeServer) batchHandler() func(int64) *redis.Resp {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.batch
}

func (s *admissionFakeServer) setKeyspace(fn func(n int64) *redis.Resp) {
	s.mu.Lock()
	s.keyspace = fn
	s.mu.Unlock()
}

func (s *admissionFakeServer) keyspaceHandler() func(int64) *redis.Resp {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.keyspace
}

func (s *admissionFakeServer) setInfoGate(fn func()) {
	s.mu.Lock()
	s.infoGate = fn
	s.mu.Unlock()
}

func (s *admissionFakeServer) infoGateHandler() func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.infoGate
}

func (s *admissionFakeServer) counts() (info, slotsInfo, batches int64) {
	return s.infoRPCs.Load(), s.slotsInfoRPCs.Load(), s.batchRPCs.Load()
}

// batchRemaining makes the fake source answer each async migration batch with
// one migrated key and the remaining counter, and report an empty slot once the
// counter is drained.
func batchRemaining(srv *admissionFakeServer, remaining *atomic.Int64) {
	srv.setBatch(func(n int64) *redis.Resp {
		left := remaining.Add(-1)
		if left <= 0 {
			return redis.NewArray([]*redis.Resp{redis.NewInt([]byte("0")), redis.NewInt([]byte("0"))})
		}
		return redis.NewArray([]*redis.Resp{
			redis.NewInt([]byte("1")),
			redis.NewInt([]byte(strconv.FormatInt(left, 10))),
		})
	})
}

// seedAdmissionStats publishes the run_id the stats collector would have
// observed for addr, which is the live identity signal the admission cache
// compares a warm verdict against.
func seedAdmissionStats(t *testing.T, s *Topom, addr, runID string) {
	t.Helper()
	s.mu.Lock()
	s.stats.servers[addr] = &RedisStats{
		Stats:    map[string]string{"run_id": runID, "server_name": "valkey"},
		UnixTime: time.Now().Unix(),
	}
	s.publishStatsView()
	s.mu.Unlock()
}

// seedAdmissionDisconnect publishes an unreachable stats sample for addr, which
// is what the collector reports when the node is down or its INFO failed.
func seedAdmissionDisconnect(t *testing.T, s *Topom, addr string) {
	t.Helper()
	s.mu.Lock()
	s.stats.servers[addr] = &RedisStats{Timeout: true, UnixTime: time.Now().Unix()}
	s.publishStatsView()
	s.mu.Unlock()
}

func mustAdmit(t *testing.T, s *Topom, addr string, force bool) {
	t.Helper()
	if err := s.admitValkeyCodisServer(s.action.redisp, addr, force); err != nil {
		t.Fatalf("admit %s (force=%t): %v", addr, force, err)
	}
}

// TestGroupAddServerForcesAdmission: adding a server always validates it in real
// time, even when a warm admission verdict exists, so the D12 first line of
// defense never relies on the cache.
func TestGroupAddServerForcesAdmission(t *testing.T) {
	serverAdmission.reset()
	s := openTopom(t)
	defer s.Close()

	srv := newAdmissionFakeServer(t, "valkey", "run-add")
	defer srv.Close()

	seedAdmissionStats(t, s, srv.Addr, "run-add")
	mustAdmit(t, s, srv.Addr, false)
	info, slotsInfo, _ := srv.counts()
	if info == 0 || slotsInfo == 0 {
		t.Fatalf("the first admission check issued no RPCs: info=%d slotsinfo=%d", info, slotsInfo)
	}

	// The same non-forced check is now a cache hit.
	mustAdmit(t, s, srv.Addr, false)
	if got, gotSlots, _ := srv.counts(); got != info || gotSlots != slotsInfo {
		t.Fatalf("a warm verdict still issued RPCs: info %d->%d, slotsinfo %d->%d",
			info, got, slotsInfo, gotSlots)
	}

	assert.MustNoError(t, s.CreateGroup(1))
	assert.MustNoError(t, s.GroupAddServer(1, "", srv.Addr))
	if got, gotSlots, _ := srv.counts(); got <= info || gotSlots <= slotsInfo {
		t.Fatalf("GroupAddServer reused the warm verdict instead of validating: info %d->%d, slotsinfo %d->%d",
			info, got, slotsInfo, gotSlots)
	}
}

// TestSlotActionPrepareForcesAdmission: starting a pending action always
// re-validates the source and the target in real time (D12 second line of
// defense), while the migration loop that follows reuses the warm verdict.
func TestSlotActionPrepareForcesAdmission(t *testing.T) {
	serverAdmission.reset()
	s := openTopom(t)
	defer s.Close()

	src := newAdmissionFakeServer(t, "valkey", "run-src")
	defer src.Close()
	dst := newAdmissionFakeServer(t, "valkey", "run-dst")
	defer dst.Close()

	contextUpdateGroup(t, s, &models.Group{Id: 200, Servers: []*models.GroupServer{{Addr: src.Addr}}})
	contextUpdateGroup(t, s, &models.Group{Id: 300, Servers: []*models.GroupServer{{Addr: dst.Addr}}})
	m := &models.SlotMapping{Id: 100, GroupId: 200}
	m.Action.State = models.ActionPending
	m.Action.TargetId = 300
	contextUpdateSlotMapping(t, s, m)

	seedAdmissionStats(t, s, src.Addr, "run-src")
	seedAdmissionStats(t, s, dst.Addr, "run-dst")
	mustAdmit(t, s, src.Addr, false)
	mustAdmit(t, s, dst.Addr, false)
	srcInfo, srcSlots, _ := src.counts()
	dstInfo, dstSlots, _ := dst.counts()

	sid, ok, err := s.SlotActionPrepare()
	assert.MustNoError(t, err)
	assert.Must(t, ok && sid == 100)

	if got, gotSlots, _ := src.counts(); got <= srcInfo || gotSlots <= srcSlots {
		t.Fatalf("source was not re-validated by SlotActionPrepare: info %d->%d, slotsinfo %d->%d",
			srcInfo, got, srcSlots, gotSlots)
	}
	if got, gotSlots, _ := dst.counts(); got <= dstInfo || gotSlots <= dstSlots {
		t.Fatalf("target was not re-validated by SlotActionPrepare: info %d->%d, slotsinfo %d->%d",
			dstInfo, got, dstSlots, gotSlots)
	}

	// The action advanced to migrating, exactly as before.
	if m := getSlotMapping(t, s, 100); m.Action.State != models.ActionMigrating {
		t.Fatalf("slot action state = %s, want %s", m.Action.State, models.ActionMigrating)
	}
}

// migratingSlot installs a migrating slot between two fake servers and returns
// a helper that starts the migration loop.
func migratingSlot(t *testing.T, s *Topom, src, dst *admissionFakeServer) func() <-chan error {
	t.Helper()
	contextUpdateGroup(t, s, &models.Group{Id: 200, Servers: []*models.GroupServer{{Addr: src.Addr}}})
	contextUpdateGroup(t, s, &models.Group{Id: 300, Servers: []*models.GroupServer{{Addr: dst.Addr}}})
	m := &models.SlotMapping{Id: 100, GroupId: 200}
	m.Action.State = models.ActionMigrating
	m.Action.TargetId = 300
	contextUpdateSlotMapping(t, s, m)

	seedAdmissionStats(t, s, src.Addr, src.runID)
	seedAdmissionStats(t, s, dst.Addr, dst.runID)

	return func() <-chan error {
		done := make(chan error, 1)
		go func() { done <- s.processSlotAction(100) }()
		return done
	}
}

func waitBatches(t *testing.T, srv *admissionFakeServer, n int64, d time.Duration, what string) {
	t.Helper()
	deadline := time.Now().Add(d)
	for srv.batchRPCs.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s: %d/%d batches", what, srv.batchRPCs.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func waitDone(t *testing.T, done <-chan error, d time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		t.Fatalf("the slot action loop did not finish within %s", d)
		return nil
	}
}

// TestMigrationLoopUsesAdmissionCache counts the admission RPCs of a full
// migration run: the loop must issue none of them, and the completed action must
// still end in the historical state.
func TestMigrationLoopUsesAdmissionCache(t *testing.T) {
	serverAdmission.reset()
	s := openTopom(t)
	defer s.Close()

	src := newAdmissionFakeServer(t, "valkey", "run-src")
	defer src.Close()
	dst := newAdmissionFakeServer(t, "valkey", "run-dst")
	defer dst.Close()

	var remaining atomic.Int64
	remaining.Store(4)
	batchRemaining(src, &remaining)

	start := migratingSlot(t, s, src, dst)

	// A plain admission check warms the verdicts; from here on the loop must
	// find them in the cache.
	mustAdmit(t, s, src.Addr, false)
	mustAdmit(t, s, dst.Addr, false)
	info, slotsInfo, _ := src.counts()
	dstInfo, dstSlots, _ := dst.counts()

	assert.MustNoError(t, waitDone(t, start(), 10*time.Second))

	if got, gotSlots, batches := src.counts(); got != info || gotSlots != slotsInfo {
		t.Fatalf("the migration loop issued %d INFO and %d SLOTSINFO admission RPCs, want none",
			got-info, gotSlots-slotsInfo)
	} else if batches < 4 {
		t.Fatalf("migration batches = %d, want at least 4", batches)
	}
	if got, gotSlots, _ := dst.counts(); got != dstInfo || gotSlots != dstSlots {
		t.Fatalf("the migration loop issued %d INFO and %d SLOTSINFO RPCs to the target, want none",
			got-dstInfo, gotSlots-dstSlots)
	}

	m := getSlotMapping(t, s, 100)
	if m.GroupId != 300 || m.Action.State != models.ActionNothing {
		t.Fatalf("final slot mapping = %+v, want group 300 with no action", m)
	}
}

// TestAdmissionCacheTTLExpiry proves a verdict older than the TTL is not reused,
// so the admission check is paid again.
func TestAdmissionCacheTTLExpiry(t *testing.T) {
	serverAdmission.reset()
	s := openTopom(t)
	defer s.Close()

	srv := newAdmissionFakeServer(t, "valkey", "run-ttl")
	defer srv.Close()

	seedAdmissionStats(t, s, srv.Addr, "run-ttl")
	mustAdmit(t, s, srv.Addr, false)
	info, slotsInfo, _ := srv.counts()

	serverAdmission.mu.Lock()
	serverAdmission.entries[srv.Addr] = serverAdmissionEntry{
		verifiedAt: time.Now().Add(-serverAdmissionTTL - time.Second),
		runID:      "run-ttl",
	}
	serverAdmission.mu.Unlock()

	mustAdmit(t, s, srv.Addr, false)
	if got, gotSlots, _ := srv.counts(); got <= info || gotSlots <= slotsInfo {
		t.Fatalf("an expired verdict was reused: info %d->%d, slotsinfo %d->%d",
			info, got, slotsInfo, gotSlots)
	}
}

// TestAdmissionCacheRestartAndDisconnect proves a stale-but-in-TTL verdict never
// lets a restarted node through: a changed run_id re-checks the node, a node
// that now serves another engine is rejected, and a disconnect drops the verdict
// immediately.
func TestAdmissionCacheRestartAndDisconnect(t *testing.T) {
	serverAdmission.reset()
	s := openTopom(t)
	defer s.Close()

	srv := newAdmissionFakeServer(t, "valkey", "run-1")
	defer srv.Close()

	seedAdmissionStats(t, s, srv.Addr, "run-1")
	mustAdmit(t, s, srv.Addr, false)
	info, _, _ := srv.counts()

	// The node restarted: a new run_id reported by INFO and by the collector.
	// The verdict is still within its TTL but must not be reused.
	srv.setIdentity("valkey", "run-2")
	seedAdmissionStats(t, s, srv.Addr, "run-2")
	mustAdmit(t, s, srv.Addr, false)
	if got, _, _ := srv.counts(); got <= info {
		t.Fatalf("a restarted node (new run_id) reused the old verdict: info %d->%d", info, got)
	}

	// Another restart, this time into a stock Redis. The run-2 verdict is still
	// warm, but the run_id changed again, so the node is checked and rejected.
	srv.setIdentity("redis", "run-3")
	seedAdmissionStats(t, s, srv.Addr, "run-3")
	before, _, _ := srv.counts()
	err := s.admitValkeyCodisServer(s.action.redisp, srv.Addr, false)
	if err == nil || !strings.Contains(err.Error(), `not a Valkey codis-server (server_name="redis")`) {
		t.Fatalf("admission of a restarted stock Redis error = %v, want the D12 rejection", err)
	}
	if got, _, _ := srv.counts(); got <= before {
		t.Fatalf("the restarted node was not re-checked: info %d->%d", before, got)
	}

	// A disconnect reported by the stats collector must also re-check.
	srv.setIdentity("valkey", "run-4")
	seedAdmissionStats(t, s, srv.Addr, "run-4")
	mustAdmit(t, s, srv.Addr, false)
	seedAdmissionDisconnect(t, s, srv.Addr)
	reconnect, _, _ := srv.counts()
	mustAdmit(t, s, srv.Addr, false)
	if got, _, _ := srv.counts(); got <= reconnect {
		t.Fatalf("a node reported unreachable reused its verdict: info %d->%d", reconnect, got)
	}

	// A node that is not reachable at all fails with the historical error.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.MustNoError(t, err)
	closedAddr := l.Addr().String()
	_ = l.Close()
	err = s.admitValkeyCodisServer(s.action.redisp, closedAddr, false)
	if err == nil || !strings.Contains(err.Error(), "is not reachable to verify it is a Valkey codis-server") {
		t.Fatalf("admission of a closed address error = %v, want the unreachable error", err)
	}
}

// TestMigrationRejectsRestartedNodeWithCachedVerdict is the migration-loop half
// of the restart test: a stale, in-TTL verdict for a source that restarted as a
// stock Redis cannot let a batch through, and the error text is unchanged.
func TestMigrationRejectsRestartedNodeWithCachedVerdict(t *testing.T) {
	serverAdmission.reset()
	s := openTopom(t)
	defer s.Close()

	src := newAdmissionFakeServer(t, "valkey", "run-1")
	defer src.Close()
	dst := newAdmissionFakeServer(t, "valkey", "run-dst")
	defer dst.Close()

	_ = migratingSlot(t, s, src, dst)
	seedAdmissionStats(t, s, src.Addr, "run-1")
	mustAdmit(t, s, src.Addr, false)

	src.setIdentity("redis", "run-2")
	seedAdmissionStats(t, s, src.Addr, "run-2")

	exec, err := s.newSlotActionExecutor(100)
	if err == nil || exec != nil {
		t.Fatalf("executor = %t, %v; want the D12 rejection", exec != nil, err)
	}
	if !strings.Contains(err.Error(), "slot-[100] rejected:") ||
		!strings.Contains(err.Error(), `server_name="redis"`) {
		t.Fatalf("rejection error = %v, want the historical slot-rejected text", err)
	}
	if _, _, batches := src.counts(); batches != 0 {
		t.Fatalf("%d migration batches reached a node that failed admission", batches)
	}
}

// TestAdmissionValidationRunsOutsideTopomMu proves the admission RPCs of both
// forced entry points do not run while Topom.mu is held: the fake INFO blocks,
// and the test must still be able to acquire the lock.
func TestAdmissionValidationRunsOutsideTopomMu(t *testing.T) {
	acquireWithin := func(t *testing.T, s *Topom, d time.Duration) {
		t.Helper()
		acquired := make(chan struct{})
		go func() {
			s.mu.Lock()
			close(acquired)
			s.mu.Unlock()
		}()
		select {
		case <-acquired:
		case <-time.After(d):
			t.Fatal("Topom.mu was held for the whole admission RPC")
		}
	}

	t.Run("GroupAddServer", func(t *testing.T) {
		serverAdmission.reset()
		s := openTopom(t)
		defer s.Close()
		assert.MustNoError(t, s.CreateGroup(1))

		release := make(chan struct{})
		entered := make(chan struct{}, 1)
		srv := newAdmissionFakeServer(t, "valkey", "run-add")
		defer srv.Close()
		srv.setInfoGate(func() {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		})

		done := make(chan error, 1)
		go func() { done <- s.GroupAddServer(1, "", srv.Addr) }()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("GroupAddServer never reached the admission INFO")
		}
		acquireWithin(t, s, time.Second)
		close(release)
		if err := waitDone(t, done, 5*time.Second); err != nil {
			t.Fatalf("GroupAddServer: %v", err)
		}
	})

	t.Run("SlotActionPrepare", func(t *testing.T) {
		serverAdmission.reset()
		s := openTopom(t)
		defer s.Close()

		release := make(chan struct{})
		entered := make(chan struct{}, 1)
		src := newAdmissionFakeServer(t, "valkey", "run-src")
		defer src.Close()
		src.setInfoGate(func() {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		})
		dst := newAdmissionFakeServer(t, "valkey", "run-dst")
		defer dst.Close()

		contextUpdateGroup(t, s, &models.Group{Id: 200, Servers: []*models.GroupServer{{Addr: src.Addr}}})
		contextUpdateGroup(t, s, &models.Group{Id: 300, Servers: []*models.GroupServer{{Addr: dst.Addr}}})
		m := &models.SlotMapping{Id: 100, GroupId: 200}
		m.Action.State = models.ActionPending
		m.Action.TargetId = 300
		contextUpdateSlotMapping(t, s, m)

		done := make(chan error, 1)
		go func() {
			_, _, err := s.SlotActionPrepare()
			done <- err
		}()

		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("SlotActionPrepare never reached the admission INFO")
		}
		acquireWithin(t, s, time.Second)
		close(release)
		if err := waitDone(t, done, 5*time.Second); err != nil {
			t.Fatalf("SlotActionPrepare: %v", err)
		}
	})
}

// TestMigrationLoopDoesNotNeedTopomMu holds Topom.mu while the migration runs
// and requires the batch loop to keep making progress, which it can only do if
// it never acquires that lock.
func TestMigrationLoopDoesNotNeedTopomMu(t *testing.T) {
	serverAdmission.reset()
	s := openTopom(t)
	defer s.Close()

	src := newAdmissionFakeServer(t, "valkey", "run-src")
	defer src.Close()
	dst := newAdmissionFakeServer(t, "valkey", "run-dst")
	defer dst.Close()

	var remaining atomic.Int64
	remaining.Store(1 << 20)
	batchRemaining(src, &remaining)

	start := migratingSlot(t, s, src, dst)
	mustAdmit(t, s, src.Addr, false)
	mustAdmit(t, s, dst.Addr, false)
	info, slotsInfo, _ := src.counts()

	done := start()
	waitBatches(t, src, 2, 5*time.Second, "the migration to start")

	// A slow control-plane operation holds Topom.mu; the loop must keep going.
	s.mu.Lock()
	_, _, atLock := src.counts()
	waitBatches(t, src, atLock+3, 5*time.Second, "batches while Topom.mu is held")
	if got, gotSlots, _ := src.counts(); got != info || gotSlots != slotsInfo {
		t.Fatalf("batches under the held lock issued %d INFO and %d SLOTSINFO admission RPCs",
			got-info, gotSlots-slotsInfo)
	}
	s.mu.Unlock()

	remaining.Store(1)
	assert.MustNoError(t, waitDone(t, done, 10*time.Second))

	m := getSlotMapping(t, s, 100)
	if m.GroupId != 300 || m.Action.State != models.ActionNothing {
		t.Fatalf("final slot mapping = %+v, want group 300 with no action", m)
	}
}

// TestMigrationLoopCancellation covers both stop switches: the atomic disabled
// flag and the topology-version guard. Neither may need Topom.mu.
func TestMigrationLoopCancellation(t *testing.T) {
	quiet := func(t *testing.T, srv *admissionFakeServer, settle, window time.Duration) {
		t.Helper()
		// Let the batch that was already in flight when the stop condition was
		// set finish first; only then must the loop stay silent.
		time.Sleep(settle)
		_, _, before := srv.counts()
		time.Sleep(window)
		if _, _, after := srv.counts(); after != before {
			t.Fatalf("%d migration batches were issued after the loop should have stopped", after-before)
		}
	}

	t.Run("disabled", func(t *testing.T) {
		serverAdmission.reset()
		s := openTopom(t)
		defer s.Close()

		src := newAdmissionFakeServer(t, "valkey", "run-src")
		defer src.Close()
		dst := newAdmissionFakeServer(t, "valkey", "run-dst")
		defer dst.Close()

		var remaining atomic.Int64
		remaining.Store(1 << 20)
		batchRemaining(src, &remaining)

		start := migratingSlot(t, s, src, dst)
		done := start()
		waitBatches(t, src, 3, 5*time.Second, "the migration to start")

		s.SetSlotActionDisabled(true)
		quiet(t, src, 100*time.Millisecond, 250*time.Millisecond)

		s.SetSlotActionDisabled(false)
		waitBatches(t, src, src.batchRPCs.Load()+2, 5*time.Second, "batches after re-enabling")

		remaining.Store(1)
		assert.MustNoError(t, waitDone(t, done, 10*time.Second))
	})

	t.Run("topology version stops the loop", func(t *testing.T) {
		serverAdmission.reset()
		s := openTopom(t)
		defer s.Close()

		src := newAdmissionFakeServer(t, "valkey", "run-src")
		defer src.Close()
		dst := newAdmissionFakeServer(t, "valkey", "run-dst")
		defer dst.Close()

		var remaining atomic.Int64
		remaining.Store(1 << 20)
		batchRemaining(src, &remaining)

		start := migratingSlot(t, s, src, dst)

		// The version guard is directly observable: a committed topology write
		// republishes the snapshot and invalidates the captured version.
		sess, err := s.newSlotActionMigration(100)
		assert.MustNoError(t, err)
		if sess == nil || sess.cancelled() {
			t.Fatalf("fresh migration session = %v, want an active one", sess)
		}
		contextUpdateGroup(t, s, &models.Group{Id: 200, Servers: []*models.GroupServer{{Addr: src.Addr}}})
		if !sess.cancelled() {
			t.Fatal("a committed topology write did not invalidate the captured topology version")
		}
		sess.close()

		done := start()
		waitBatches(t, src, 3, 5*time.Second, "the migration to start")

		// Finishing the action is a topology write: the running session must
		// notice the new version, stop issuing batches and let processSlotAction
		// converge on the finished state. The loop itself never takes Topom.mu.
		assert.MustNoError(t, s.SlotActionComplete(100))
		quiet(t, src, 100*time.Millisecond, 250*time.Millisecond)
		if err := waitDone(t, done, 10*time.Second); err != nil &&
			!strings.Contains(err.Error(), "slot-[100] action state is invalid") {
			t.Fatalf("loop end error = %v, want the historical invalid-state error", err)
		}

		m := getSlotMapping(t, s, 100)
		if m.GroupId != 300 || m.Action.State != models.ActionNothing {
			t.Fatalf("final slot mapping = %+v, want group 300 with no action", m)
		}
	})
}

// TestStatsAPIDuringMigration keeps the V6 latency criterion: /api/topom/stats
// must stay fast while a migration is running, even when Topom.mu is held by a
// slow control-plane operation. The dashboard read path is lock-free, and the
// migration loop no longer takes that lock at all.
func TestStatsAPIDuringMigration(t *testing.T) {
	serverAdmission.reset()
	s := openTopom(t)
	defer s.Close()

	src := newAdmissionFakeServer(t, "valkey", "run-src")
	defer src.Close()
	dst := newAdmissionFakeServer(t, "valkey", "run-dst")
	defer dst.Close()

	// Each migration batch takes ~1ms, so the loop is active during the reads.
	var remaining atomic.Int64
	remaining.Store(1 << 20)
	src.setBatch(func(n int64) *redis.Resp {
		time.Sleep(time.Millisecond)
		left := remaining.Add(-1)
		if left <= 0 {
			return redis.NewArray([]*redis.Resp{redis.NewInt([]byte("0")), redis.NewInt([]byte("0"))})
		}
		return redis.NewArray([]*redis.Resp{redis.NewInt([]byte("1")), redis.NewInt([]byte("1"))})
	})

	start := migratingSlot(t, s, src, dst)
	done := start()
	waitBatches(t, src, 2, 5*time.Second, "the migration to start")

	c := newApiClient(s)
	s.mu.Lock()
	var worst time.Duration
	for i := 0; i < 5; i++ {
		begin := time.Now()
		if _, err := c.Stats(); err != nil {
			s.mu.Unlock()
			t.Fatalf("/api/topom/stats during migration: %v", err)
		}
		if d := time.Since(begin); d > worst {
			worst = d
		}
	}
	s.mu.Unlock()
	t.Logf("/api/topom/stats worst latency during migration with Topom.mu held: %s", worst)
	if worst > 50*time.Millisecond {
		t.Fatalf("/api/topom/stats latency during migration = %s, want < 50ms", worst)
	}

	remaining.Store(1)
	assert.MustNoError(t, waitDone(t, done, 10*time.Second))
}

// TestMigrationLoopWalksDatabases keeps the historical multi-DB walk: when a
// database is drained the loop selects the next non-empty one, and the slot is
// completed only when no database is left.
func TestMigrationLoopWalksDatabases(t *testing.T) {
	serverAdmission.reset()
	s := openTopom(t)
	defer s.Close()

	src := newAdmissionFakeServer(t, "valkey", "run-src")
	defer src.Close()
	dst := newAdmissionFakeServer(t, "valkey", "run-dst")
	defer dst.Close()

	// DB 0 has data for one batch, DB 3 for another, then the slot is empty.
	src.setBatch(func(n int64) *redis.Resp {
		if n <= 2 {
			return redis.NewArray([]*redis.Resp{redis.NewInt([]byte("1")), redis.NewInt([]byte("1"))})
		}
		return redis.NewArray([]*redis.Resp{redis.NewInt([]byte("0")), redis.NewInt([]byte("0"))})
	})
	src.setKeyspace(func(n int64) *redis.Resp {
		if n == 1 {
			return redis.NewBulkBytes([]byte("# Keyspace\r\ndb3:keys=5,expires=0,avg_ttl=0\r\n"))
		}
		return redis.NewBulkBytes([]byte("# Keyspace\r\n"))
	})

	start := migratingSlot(t, s, src, dst)
	assert.MustNoError(t, waitDone(t, start(), 10*time.Second))

	m := getSlotMapping(t, s, 100)
	if m.GroupId != 300 || m.Action.State != models.ActionNothing {
		t.Fatalf("final slot mapping = %+v, want group 300 with no action", m)
	}
	if batches := src.batchRPCs.Load(); batches < 4 {
		t.Fatalf("batches = %d, want both databases drained", batches)
	}
}
