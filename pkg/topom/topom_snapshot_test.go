// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/assert"
)

// slowTopologyClient delays every coordinator write so a test can keep a
// topology write in flight. It also records the maximum number of concurrent
// writes, which is what proves that topology writes are serialized.
type slowTopologyClient struct {
	*modelstest.Client

	delay       atomic.Int64 // time.Duration
	entered     chan struct{}
	inflight    atomic.Int32
	maxInflight atomic.Int32
}

func newSlowTopologyClient() *slowTopologyClient {
	return &slowTopologyClient{
		Client:  modelstest.NewState().NewClient(),
		entered: make(chan struct{}, 1),
	}
}

func (c *slowTopologyClient) enter() {
	if n := c.inflight.Add(1); n > c.maxInflight.Load() {
		c.maxInflight.Store(n)
	}
	select {
	case c.entered <- struct{}{}:
	default:
	}
	if d := time.Duration(c.delay.Load()); d > 0 {
		time.Sleep(d)
	}
}

func (c *slowTopologyClient) leave() {
	c.inflight.Add(-1)
}

func (c *slowTopologyClient) Update(path string, data []byte) error {
	c.enter()
	defer c.leave()
	return c.Client.Update(path, data)
}

func (c *slowTopologyClient) UpdateBatch(kvs map[string][]byte) error {
	c.enter()
	defer c.leave()
	return c.Client.UpdateBatch(kvs)
}

func (c *slowTopologyClient) resetEntered() {
	for {
		select {
		case <-c.entered:
		default:
			return
		}
	}
}

func (c *slowTopologyClient) waitEntered(t *testing.T) {
	t.Helper()
	select {
	case <-c.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the slow topology write never reached the coordinator")
	}
}

// seedSnapshotGroup creates a group through the store helper, exactly like the
// other cache tests, so it lands in the cache and in the published snapshot.
func seedSnapshotGroup(t *testing.T, s *Topom, gid int, addrs ...string) {
	t.Helper()
	g := &models.Group{Id: gid}
	for _, addr := range addrs {
		g.Servers = append(g.Servers, &models.GroupServer{Addr: addr})
	}
	contextCreateGroup(t, s, g)
}

// seedSnapshotACL stores an ACL through the same helper UpdateACL uses.
func seedSnapshotACL(t *testing.T, s *Topom, acl *models.ACL) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	assert.MustNoError(t, s.storeUpdateACL(acl))
}

func openSlowTopom(t *testing.T, client *slowTopologyClient) *Topom {
	t.Helper()
	s, err := New(client, config)
	assert.MustNoError(t, err)
	assert.MustNoError(t, s.Start(false))
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestReadAPIsDoNotBlockBehindSlowTopologyWrite is the D4 read/write split
// acceptance test: while a topology write is stuck inside a slow coordinator
// call, every read-only API must answer with a consistent snapshot, and the
// API endpoint codis-ha and codis-fe poll must stay fast.
func TestReadAPIsDoNotBlockBehindSlowTopologyWrite(t *testing.T) {
	client := newSlowTopologyClient()
	s := openSlowTopom(t, client)

	seedSnapshotGroup(t, s, 1, "10.0.0.1:6379")
	seedSnapshotGroup(t, s, 2, "10.0.0.2:6379")
	contextCreateProxy(t, s, &models.Proxy{Token: "src", AdminAddr: "10.0.0.3:11080"})
	contextCreateProxy(t, s, &models.Proxy{Token: "dst", AdminAddr: "10.0.0.4:11080"})
	seedSnapshotACL(t, s, &models.ACL{
		Revision: 7,
		Enabled:  true,
		Users: []*models.ACLUser{{
			Name: "app", Enabled: true, Rules: []string{"~app:*", "+@read"},
		}},
	})
	assert.MustNoError(t, s.storeUpdateSlotMappings(slotRange(0, MaxSlotNum-1, 1)))

	// Baseline: every read API answers immediately while nothing happens.
	start := time.Now()
	assertLockFreeReads(t, s, 2, 1)
	assert.Must(t, time.Since(start) < time.Second)

	// Now keep a topology write in the coordinator for 500ms.
	client.delay.Store(int64(500 * time.Millisecond))
	client.resetEntered()
	writeDone := make(chan error, 1)
	go func() { writeDone <- s.CreateGroup(3) }()
	client.waitEntered(t)

	// Health is lock-free too (D4/D5): even with the probe disabled it used to
	// take the state mutex, so it blocked behind the slow write. It must now
	// answer from the published snapshot.
	healthDone := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		_, _ = s.Health(nil, false)
		healthDone <- time.Since(start)
	}()
	select {
	case d := <-healthDone:
		t.Logf("Health(probe=false) returned in %v while a slow topology write was in flight", d)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("Health (probe=false) blocked behind the slow topology write")
	}

	// The read-only APIs are not: they answer from the immutable snapshot.
	start = time.Now()
	stats, slots, targets, topo := assertLockFreeReads(t, s, 2, 1)
	elapsed := time.Since(start)
	if elapsed > 150*time.Millisecond {
		t.Fatalf("read APIs took %v while a slow write was in flight", elapsed)
	}
	// ... and they all see the same, still-old, consistent topology.
	if len(stats.Group.Models) != 2 {
		t.Fatalf("Stats saw %d groups while group 3 was still uncommitted", len(stats.Group.Models))
	}
	if len(topo.groups) != 1 || len(topo.byGroup[1]) != MaxSlotNum {
		t.Fatalf("codisTopologySnapshot = %+v while group 3 was still uncommitted", topo)
	}
	if slots[100].BackendAddrGroupId != 1 {
		t.Fatalf("slot 100 maps to group %d, want 1", slots[100].BackendAddrGroupId)
	}
	if len(targets) != 1 || targets[0].Token != "dst" {
		t.Fatalf("hot key cache targets = %+v, want [dst]", targets)
	}

	// The dashboard endpoint codis-fe and codis-ha poll stays fast as well.
	start = time.Now()
	rsp, err := http.Get("http://" + s.model.AdminAddr + "/topom/stats")
	assert.MustNoError(t, err)
	_, _ = io.Copy(io.Discard, rsp.Body)
	assert.MustNoError(t, rsp.Body.Close())
	if code := rsp.StatusCode; code != http.StatusOK {
		t.Fatalf("/topom/stats status = %d", code)
	}
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Fatalf("/topom/stats took %v while a slow write was in flight", d)
	}

	assert.MustNoError(t, <-writeDone)
	client.delay.Store(0)

	// After the commit the very next read sees the new, complete topology.
	stats, _, _, _ = assertLockFreeReads(t, s, 3, 1)
	if len(stats.Group.Models) != 3 {
		t.Fatalf("Stats sees %d groups after the commit, want 3", len(stats.Group.Models))
	}
}

// assertLockFreeReads runs every read-only API and returns its results. groups
// is the number of groups Stats must render and topoGroups the number of groups
// that own at least one slot.
func assertLockFreeReads(t *testing.T, s *Topom, groups, topoGroups int) (*Stats, []*models.Slot, []*models.Proxy, *codisTopologySnapshot) {
	t.Helper()
	stats, err := s.Stats()
	assert.MustNoError(t, err)
	if stats == nil || len(stats.Slots) != MaxSlotNum {
		t.Fatalf("Stats slots = %d", len(stats.Slots))
	}
	if len(stats.Group.Models) != groups {
		t.Fatalf("Stats groups = %d, want %d", len(stats.Group.Models), groups)
	}
	overview, err := s.Overview()
	assert.MustNoError(t, err)
	if overview == nil || overview.Stats == nil {
		t.Fatal("Overview returned no stats")
	}
	slots, err := s.Slots()
	assert.MustNoError(t, err)
	if len(slots) != MaxSlotNum {
		t.Fatalf("Slots = %d", len(slots))
	}
	acl, err := s.GetACL()
	assert.MustNoError(t, err)
	if acl == nil || acl.Revision != 7 || acl.SyncStatus != "unknown" {
		t.Fatalf("GetACL = %+v", acl)
	}
	targets, err := s.hotKeyCacheFanoutTargets("src")
	assert.MustNoError(t, err)
	topo, err := s.codisTopologySnapshot()
	assert.MustNoError(t, err)
	if topo == nil || len(topo.groups) != topoGroups {
		t.Fatalf("codisTopologySnapshot groups = %d, want %d", len(topo.groups), topoGroups)
	}
	// Health is the endpoint codis-ha polls; it must stay lock-free too.
	health, err := s.Health(nil, false)
	assert.MustNoError(t, err)
	if health == nil || len(health.Groups) != groups {
		t.Fatalf("Health groups = %d, want %d", len(health.Groups), groups)
	}
	if len(health.Proxies) != 2 {
		t.Fatalf("Health proxies = %d, want 2", len(health.Proxies))
	}
	return stats, slots, targets, topo
}

// TestTopologySnapshotNeverExposesPartialMultiSlotWrite stresses a multi-slot
// topology change against concurrent readers: every snapshot must be internally
// consistent (all slots of the batch in one group), never a mix of the old and
// the new assignment.
func TestTopologySnapshotNeverExposesPartialMultiSlotWrite(t *testing.T) {
	s := openTopom(t)
	defer s.Close()

	seedSnapshotGroup(t, s, 1, "10.0.0.1:6379")
	seedSnapshotGroup(t, s, 2, "10.0.0.2:6379")
	assert.MustNoError(t, s.SlotsAssignGroup(slotRange(0, MaxSlotNum-1, 1)))

	const batchEnd = 511
	stop := make(chan struct{})
	errs := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			gid := 1
			if i%2 == 1 {
				gid = 2
			}
			if err := s.SlotsAssignGroup(slotRange(0, batchEnd, gid)); err != nil {
				select {
				case errs <- err:
				default:
				}
				return
			}
		}
	}()

	deadline := time.Now().Add(500 * time.Millisecond)
	reads := 0
	for time.Now().Before(deadline) {
		select {
		case err := <-errs:
			t.Fatalf("writer failed: %v", err)
		default:
		}
		slots, err := s.Slots()
		assert.MustNoError(t, err)
		if len(slots) != MaxSlotNum {
			t.Fatalf("Slots = %d", len(slots))
		}
		first := slots[0].BackendAddrGroupId
		if first != 1 && first != 2 {
			t.Fatalf("slot 0 maps to group %d", first)
		}
		for sid := 0; sid <= batchEnd; sid++ {
			if gid := slots[sid].BackendAddrGroupId; gid != first {
				t.Fatalf("partial snapshot: slot %d maps to group %d while slot 0 maps to %d", sid, gid, first)
			}
		}
		// The tail of the slot space was never part of the batch.
		if gid := slots[batchEnd+1].BackendAddrGroupId; gid != 1 {
			t.Fatalf("slot %d maps to group %d, want the untouched 1", batchEnd+1, gid)
		}
		stats, err := s.Stats()
		assert.MustNoError(t, err)
		if len(stats.Group.Models) != 2 {
			t.Fatalf("Stats groups = %d", len(stats.Group.Models))
		}
		reads++
	}
	close(stop)
	wg.Wait()
	if reads < 2 {
		t.Fatalf("only %d concurrent reads ran", reads)
	}
}

// TestTopologyWritesAreSerialized checks the other half of the split: slot,
// group and proxy topology writes never run at the same time, and no update is
// lost when they run concurrently.
func TestTopologyWritesAreSerialized(t *testing.T) {
	client := newSlowTopologyClient()
	s := openSlowTopom(t, client)

	seedSnapshotGroup(t, s, 1, "10.0.0.1:6379")
	client.delay.Store(int64(2 * time.Millisecond))

	const writers = 8
	const groupsPerWriter = 4
	var wg sync.WaitGroup
	errs := make(chan error, writers*3)
	record := func(err error) {
		if err != nil {
			select {
			case errs <- err:
			default:
			}
		}
	}

	for i := 0; i < writers; i++ {
		gid := 100 + i
		sid := i
		wg.Add(3)
		go func() {
			defer wg.Done()
			record(s.CreateGroup(gid))
		}()
		go func() {
			defer wg.Done()
			record(s.SlotCreateAction(sid, 1))
		}()
		go func() {
			defer wg.Done()
			m := &models.SlotMapping{Id: 500 + sid, GroupId: 1}
			record(s.SlotsAssignGroup([]*models.SlotMapping{m}))
		}()
	}
	// A second batch of group writes, all with distinct ids.
	for i := 0; i < groupsPerWriter; i++ {
		gid := 200 + i
		wg.Add(1)
		go func() {
			defer wg.Done()
			record(s.CreateGroup(gid))
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent topology write failed: %v", err)
	}

	if n := client.maxInflight.Load(); n != 1 {
		t.Fatalf("%d topology writes reached the coordinator at once, want 1", n)
	}

	stats, err := s.Stats()
	assert.MustNoError(t, err)
	seen := make(map[int]bool)
	for _, g := range stats.Group.Models {
		seen[g.Id] = true
	}
	for _, gid := range append([]int{1}, append(rangeInts(100, writers), rangeInts(200, groupsPerWriter)...)...) {
		if !seen[gid] {
			t.Fatalf("group %d disappeared from the published topology", gid)
		}
	}
	for i := 0; i < writers; i++ {
		if m := stats.Slots[500+i]; m == nil || m.GroupId != 1 {
			t.Fatalf("slot %d in the published topology = %+v, want group 1", 500+i, m)
		}
		if m := stats.Slots[i]; m == nil || m.Action.State != models.ActionPending || m.Action.TargetId != 1 {
			t.Fatalf("slot %d action in the published topology = %+v, want a pending action to group 1", i, m)
		}
	}
}

func rangeInts(from, n int) []int {
	out := make([]int, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, from+i)
	}
	return out
}

// TestLongOperationsStayOutOfTopoWriteLock proves requirement 3: none of the
// long, non-topology operations ever waits for the topology write lock. The test
// holds topoWriteMu (what a slow topology write does) and requires every one of
// them to finish anyway.
func TestLongOperationsStayOutOfTopoWriteLock(t *testing.T) {
	s := openTopom(t)
	defer s.Close()

	src := newFakeServerWithHandler(t, func(args []string) *redis.Resp {
		if strings.EqualFold(args[0], "SLOTSMGRTTAGSLOT-ASYNC") {
			return redis.NewArray([]*redis.Resp{
				redis.NewInt([]byte("1")),
				redis.NewInt([]byte("5")),
			})
		}
		return nil
	})
	defer src.Close()
	dst := newFakeServer(t)
	defer dst.Close()

	seedSnapshotGroup(t, s, 1, src.Addr)
	seedSnapshotGroup(t, s, 2, dst.Addr)
	assert.MustNoError(t, s.SlotsAssignGroup(slotRange(0, MaxSlotNum-1, 1)))
	m := &models.SlotMapping{Id: 100, GroupId: 1}
	m.Action.State = models.ActionMigrating
	m.Action.TargetId = 2
	contextUpdateSlotMapping(t, s, m)

	finished := func(name string, fn func()) {
		t.Helper()
		done := make(chan struct{})
		go func() {
			defer close(done)
			fn()
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s did not finish while topoWriteMu was held by a slow topology write", name)
		}
	}

	// A slow topology write holds the serialization lock; the long operations
	// below must not need it.
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()

	finished("stats collection", func() {
		fut, err := s.RefreshRedisStats(time.Second)
		if err != nil {
			t.Errorf("RefreshRedisStats: %v", err)
			return
		}
		if fut != nil {
			fut.Wait()
		}
	})
	finished("health endpoint", func() {
		if _, err := s.Health(nil, false); err != nil {
			t.Errorf("Health: %v", err)
		}
	})
	finished("data migration topology", func() {
		if _, err := s.dataMigration.Topology(); err != nil {
			t.Errorf("Topology: %v", err)
		}
	})
	finished("rdb analysis server lookup", func() {
		if _, err := s.verifyRDBAnalysisRemoteFetchServer(src.Addr); err != nil {
			t.Errorf("verifyRDBAnalysisRemoteFetchServer: %v", err)
		}
	})
	finished("slot migration loop entry", func() {
		exec, err := s.newSlotActionExecutor(100)
		if err != nil {
			t.Errorf("newSlotActionExecutor: %v", err)
			return
		}
		if exec == nil {
			t.Errorf("newSlotActionExecutor returned no executor")
			return
		}
		// 单批执行器持有组预留，必须执行完才能再次申请。
		_, _, _ = exec(0)
	})
	// The slot-migration loop itself (the executor it hands out) must also run
	// without the topology write lock.
	exec, err := s.newSlotActionExecutor(100)
	if err != nil || exec == nil {
		t.Fatalf("newSlotActionExecutor: %v", err)
	}
	finished("slot migration batch", func() {
		// The batch itself talks to the fake backends; only its completion
		// without the topology write lock matters here.
		_, _, _ = exec(0)
	})
	finished("pitr topology lookup", func() {
		deps := s.newPitrDeps().(*topomPitrDeps)
		if _, err := deps.GroupServers(1); err != nil {
			t.Errorf("GroupServers: %v", err)
		}
		if _, _, err := deps.GroupOfServer(src.Addr); err != nil {
			t.Errorf("GroupOfServer: %v", err)
		}
	})
}

// TestSlowStatsCollectionDoesNotBlockTopologyWrite is the converse of the test
// above: a stats collection stuck in a slow INFO must not delay a topology
// write, because the collection holds no topology lock.
func TestSlowStatsCollectionDoesNotBlockTopologyWrite(t *testing.T) {
	s := openTopom(t)
	defer s.Close()

	started := make(chan struct{}, 1)
	slow := newFakeServerWithHandler(t, func(args []string) *redis.Resp {
		if strings.EqualFold(args[0], "INFO") {
			select {
			case started <- struct{}{}:
			default:
			}
			time.Sleep(300 * time.Millisecond)
		}
		return nil
	})
	defer slow.Close()

	seedSnapshotGroup(t, s, 1, slow.Addr)

	fut, err := s.RefreshRedisStats(time.Second)
	assert.MustNoError(t, err)
	if fut == nil {
		t.Fatal("RefreshRedisStats returned no future")
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the stats collection never issued INFO")
	}

	start := time.Now()
	assert.MustNoError(t, s.CreateGroup(9))
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Fatalf("CreateGroup took %v behind a slow stats collection", d)
	}
	fut.Wait()
}
