package etcd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"

	"github.com/CodisLabs/codis/pkg/models"
)

func checkCoordinator(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationRestoreAndFence(t *testing.T) {
	srv := startEtcd(t, "http")
	srv.waitReady(t, nil)
	cfg := &Config{Endpoints: []string{srv.endpoint}}
	a, b := newTestClient(t, cfg), newTestClient(t, cfg)
	const p = "recovery"
	sa, sb := models.NewStore(a, p), models.NewStore(b, p)
	group := &models.Group{Id: 1, Servers: []*models.GroupServer{{Addr: "localhost:6379"}}}
	kvs := map[string][]byte{sa.GroupPath(1): group.Encode()}
	for i := range 260 {
		kvs[sa.SlotPath(i)] = (&models.SlotMapping{Id: i, GroupId: 1}).Encode()
	}
	held, err := sa.AcquireLock(&models.Topom{ProductName: p})
	checkCoordinator(t, err)
	if b.RestoreTopology(p, kvs) == nil {
		t.Fatal("restore ignored lock")
	}
	checkCoordinator(t, sa.ReleaseLock(held))
	checkCoordinator(t, b.Update(sa.SlotPath(4), kvs[sa.SlotPath(4)]))
	if b.RestoreTopology(p, kvs) == nil {
		t.Fatal("restore ignored orphaned slot")
	}
	checkCoordinator(t, b.Delete(sa.SlotPath(4)))
	// 模拟写完首条记录后进程退出，重启使用不同批次上限。
	data, err := json.Marshal(kvs)
	checkCoordinator(t, err)
	marker, err := json.Marshal(restoreProgress{Digest: fmt.Sprintf("%x", sha256.Sum256(data)), Done: 1})
	checkCoordinator(t, err)
	checkCoordinator(t, b.Update(restorePath(p), marker))
	if _, err := sa.AcquireLock(&models.Topom{ProductName: p}); err == nil {
		t.Fatal("dashboard started during restore")
	}
	if _, err := a.TopologySnapshot(p); err == nil {
		t.Fatal("incomplete dump")
	}
	if a.RestoreTopology(p, map[string][]byte{sa.GroupPath(1): group.Encode()}) == nil {
		t.Fatal("wrong dump resumed")
	}
	if a.RestoreTopology(p, kvs) == nil {
		t.Fatal("resumed with missing prefix")
	}
	checkCoordinator(t, sb.UpdateGroup(group))
	checkCoordinator(t, a.RestoreTopology(p, kvs))
	snap, err := b.TopologySnapshot(p)
	checkCoordinator(t, err)
	checkCoordinator(t, b.Delete(sa.SlotPath(259)))
	slots, err := models.NewStore(snap, p).SlotMappings()
	checkCoordinator(t, err)
	if slots[259].GroupId != 1 || slots[260].GroupId != 0 {
		t.Fatal("snapshot mixed revisions")
	}
	checkCoordinator(t, b.RestoreTopology("other", map[string][]byte{models.GroupPath("other", 1): group.Encode(), models.SlotPath("other", 0): kvs[sa.SlotPath(0)]}))
	held, err = sa.AcquireLock(&models.Topom{ProductName: p})
	checkCoordinator(t, err)
	a.BindDashboard(p, held.CreateRevision)
	markerKey := models.PendingSlotsPath(p)
	checkCoordinator(t, a.Update(markerKey, []byte("[1]")))
	cond, err := a.markerConditions(a.owner.Load(), markerKey)
	checkCoordinator(t, err)
	checkCoordinator(t, a.SealSlotBatch())
	if e := a.writeTxn(cond, clientv3.OpPut(sa.SlotPath(1), "late")); Classify(e) != KindRejected {
		t.Fatalf("late batch: %v", e)
	}
	if e := a.writeTxn(cond, clientv3.OpDelete(markerKey)); Classify(e) != KindRejected {
		t.Fatalf("late deletion: %v", e)
	}
	data, err = a.Read(markerKey, true)
	checkCoordinator(t, err)
	if string(data) != "[1]" {
		t.Fatal("slot IDs changed during barrier")
	}
	checkCoordinator(t, a.Delete(markerKey))
	key := models.ACLPath(p)
	checkCoordinator(t, a.Update(key, []byte(`{"revision":1}`)))
	if err := a.Update(key, []byte(`{"revision":1}`)); Classify(err) != KindRejected {
		t.Fatalf("duplicate business revision: %v", err)
	}
	checkCoordinator(t, sa.ReleaseLock(held))
	next, err := sb.AcquireLock(&models.Topom{ProductName: p})
	checkCoordinator(t, err)
	for _, err := range []error{a.Delete(key), a.Update(key, []byte(`{"revision":2}`)), a.UpdateBatch(map[string][]byte{sa.SlotPath(1): []byte("overwritten")})} {
		if Classify(err) != KindRejected {
			t.Errorf("stale owner write: %v", err)
		}
	}
	if a.CoordinatorStats().Requests == 0 {
		t.Fatal("missing rpc metrics")
	}
	checkCoordinator(t, sb.ReleaseLock(next))
}

func TestIntegrationOnlineRole(t *testing.T) {
	srv := startEtcd(t, "http", "--auth-token", "simple")
	srv.waitReady(t, nil)
	cfg := &Config{Endpoints: []string{srv.endpoint}, RequestTimeout: 3 * time.Second, DialTimeout: 2 * time.Second}
	boot := newTestClient(t, cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	key := models.OnlineProxyPath("review", "sample")
	for _, name := range []string{"root", "online_write_only", "online_rw"} {
		_, e := boot.client.UserAdd(ctx, name, "local-test-only")
		checkCoordinator(t, e)
		_, e = boot.client.RoleAdd(ctx, name)
		checkCoordinator(t, e)
		_, e = boot.client.UserGrantRole(ctx, name, name)
		checkCoordinator(t, e)
		if name != "root" {
			permission := clientv3.PermWrite
			if name == "online_rw" {
				permission = clientv3.PermReadWrite
			}
			_, e = boot.client.RoleGrantPermission(ctx, name, key, "", clientv3.PermissionType(permission))
			checkCoordinator(t, e)
		}
	}
	_, e := boot.client.AuthEnable(ctx)
	checkCoordinator(t, e)
	for _, name := range []string{"online_write_only", "online_rw"} {
		cfg.Username = name
		cfg.Password = Secret("local-test-only")
		c := newTestClient(t, cfg)
		lease, e := c.GrantLease(10)
		checkCoordinator(t, e)
		ok, e := c.PutWithLeaseIfAbsent(key, []byte("sample"), lease)
		_, _, read := c.LeaseOfKey(key)
		eno := c.RevokeLease(lease)
		checkCoordinator(t, eno)
		if name == "online_rw" {
			checkCoordinator(t, e)
			checkCoordinator(t, read)
			if !ok {
				t.Fatal("registration lost")
			}
		} else if ok || Classify(e) != KindRejected || Classify(read) != KindRejected {
			t.Fatalf("WRITE allowed or unexpected error: %v %v", e, read)
		}
	}
}

func TestIntegrationChangedDashboards(t *testing.T) {
	srv := startEtcd(t, "http")
	srv.waitReady(t, nil)
	c := newTestClient(t, &Config{Endpoints: []string{srv.endpoint}})
	checkCoordinator(t, c.Update(models.LockPath("alpha"), []byte("one")))
	_, rev, err := c.ChangedDashboards(0)
	checkCoordinator(t, err)
	checkCoordinator(t, c.Update(models.SlotPath("alpha", 1), []byte("two")))
	checkCoordinator(t, c.Update(models.LockPath("beta"), []byte("three")))
	names, newRev, err := c.ChangedDashboards(rev)
	checkCoordinator(t, err)
	if len(names) != 1 || names[0] != "beta" || newRev <= rev {
		t.Fatalf("changed names=%v rev=%d", names, newRev)
	}
	names, _, err = c.ChangedDashboards(newRev + 999)
	checkCoordinator(t, err)
	if len(names) != 2 {
		t.Fatalf("revision rollback: %v", names)
	}
}

func TestIntegrationEndpointIdentity(t *testing.T) {
	a, b := startEtcd(t, "http"), startEtcd(t, "http")
	a.waitReady(t, nil)
	b.waitReady(t, nil)
	if c, err := New(&Config{Endpoints: []string{a.endpoint, b.endpoint}}); err == nil {
		c.Close()
		t.Fatal("accepted different clusters")
	}
	absent := "http://127.0.0.1:" + freePort(t)
	start := time.Now()
	if c, err := New(&Config{Endpoints: []string{absent}, DialTimeout: 150 * time.Millisecond}); err == nil {
		c.Close()
		t.Fatal("accepted a closed port")
	}
	if time.Since(start) > time.Second {
		t.Fatal("dial timeout ignored")
	}
	c := newTestClient(t, &Config{Endpoints: []string{absent, b.endpoint}})
	if eps := c.client.Endpoints(); len(eps) != 1 || eps[0] != b.endpoint {
		t.Fatalf("unverified endpoint admitted: %v", eps)
	}
}

func TestIntegrationConcurrentRestoreAndCorruptLock(t *testing.T) {
	srv := startEtcd(t, "http")
	srv.waitReady(t, nil)
	cfg := &Config{Endpoints: []string{srv.endpoint}}
	a, b := newTestClient(t, cfg), newTestClient(t, cfg)
	const p = "contended"
	start := make(chan struct{})
	results := make(chan error, 2)
	for i, c := range []*Client{a, b} {
		go func() {
			kvs := make(map[string][]byte)
			for sid := range 258 {
				kvs[models.SlotPath(p, sid)] = (&models.SlotMapping{Id: sid, GroupId: i + 1}).Encode()
			}
			<-start
			results <- c.RestoreTopology(p, kvs)
		}()
	}
	close(start)
	one, two := <-results, <-results
	if (one == nil) == (two == nil) {
		t.Fatalf("expected a single winning restore: %v, %v", one, two)
	}
	store := models.NewStore(a, p)
	slots, err := store.SlotMappings()
	checkCoordinator(t, err)
	for _, slot := range slots[:258] {
		if slot.GroupId == 0 || slot.GroupId != slots[0].GroupId {
			t.Fatal("mixed or incomplete restore")
		}
	}
	checkCoordinator(t, b.Update(store.LockPath(), nil))
	_, rev, _, _, err := b.ReadWithRevision(store.LockPath())
	checkCoordinator(t, err)
	if lock, err := store.ShowLock(); lock != nil || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("create_revision %d", rev)) {
		t.Fatalf("empty lock with revision %d: %v, %v", rev, lock, err)
	}
	checkCoordinator(t, store.RemoveLock(rev))
}
