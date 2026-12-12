package topom

import (
	stdcontext "context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/assert"
)

// 先让底层完成写入，再模拟客户端丢失应答。读失败只注入一次。
type interruptedStore struct {
	*modelstest.Client
	readFailure, lostReply string
	failReadBack           string
}

type deniedConfirmation struct{}

func (deniedConfirmation) Error() string  { return "confirmation denied" }
func (deniedConfirmation) Rejected() bool { return true }

func (c *interruptedStore) Read(path string, must bool) ([]byte, error) {
	if path == c.failReadBack {
		c.failReadBack = ""
		return nil, deniedConfirmation{}
	}
	return c.Client.Read(path, must)
}

func (c *interruptedStore) ReadPrefix(path string) (map[string][]byte, error) {
	if c.readFailure == path {
		c.readFailure = ""
		return nil, stdcontext.DeadlineExceeded
	}
	return c.Client.ReadPrefix(path)
}

func (c *interruptedStore) Update(path string, data []byte) error {
	if err := c.Client.Update(path, data); err != nil {
		return err
	}
	if path == c.lostReply {
		if path == models.GroupPath(config.ProductName, 1) {
			var g models.Group
			if err := json.Unmarshal(data, &g); err != nil {
				return err
			}
			if g.Promoting.State != models.ActionFinished {
				return nil
			}
		}
		c.lostReply = ""
		return stdcontext.DeadlineExceeded
	}
	return nil
}

func TestDashboardReacquiresWithFreshTopology(t *testing.T) {
	state := modelstest.NewState()
	b := models.NewStore(state.NewClient(), config.ProductName)
	c := &interruptedStore{Client: state.NewClient(), readFailure: b.GroupDir()}
	s, e := New(c, config)
	assert.MustNoError(t, e)
	defer s.Close()
	assert.MustNoError(t, b.UpdateSlotMapping(&models.SlotMapping{Id: 7, GroupId: 1}))
	if s.Start(true) == nil || s.IsOnline() {
		t.Fatal("初始化失败后仍在线")
	}
	lock, e := b.AcquireLock(&models.Topom{})
	assert.MustNoError(t, e)
	if newApiClient(s).SetSlotActionDisabled(true) == nil || s.GetSlotActionDisabled() {
		t.Error("未上线时接受了写操作")
	}
	assert.MustNoError(t, b.UpdateSlotMapping(&models.SlotMapping{Id: 7, GroupId: 2}))
	assert.MustNoError(t, b.ReleaseLock(lock))
	assert.MustNoError(t, s.Start(true))
	view, e := s.Stats()
	assert.MustNoError(t, e)
	if view.Slots[7].GroupId != 2 {
		t.Error("接管后仍发布前一任期的槽位")
	}
}

func TestDashboardReloadFailure(t *testing.T) {
	c := &interruptedStore{Client: newDiskClient(t)}
	s := openTopomOn(t, c)
	_, err := s.Stats()
	assert.MustNoError(t, err)
	prev := s.topo.Load()
	c.readFailure = s.store.SlotDir()
	if err := s.Reload(); err == nil || s.topo.Load() != prev {
		t.Fatalf("重载失败应返回错误并保留完整快照，得到 %v", err)
	}
	assert.MustNoError(t, s.Reload())
}

func TestDashboardUnknownTargetCommit(t *testing.T) {
	c := &interruptedStore{Client: newDiskClient(t)}
	s := openTopomOn(t, c)
	c.lostReply = s.store.ACLPath()
	_, err := s.UpdateACL(&ACLUpdateRequest{Enabled: true})
	if err != nil && !errors.Is(err, stdcontext.DeadlineExceeded) {
		t.Errorf("ACL 丢失原始错误 %v", err)
	}
	av, err := s.UpdateACL(&ACLUpdateRequest{Enabled: false})
	assert.MustNoError(t, err)
	if av.Revision != 2 {
		t.Errorf("ACL revision %d", av.Revision)
	}
	c.lostReply = s.store.ProxyQPSLimitPath()
	_, err = s.UpdateProxyQPSLimit(&ProxyQPSLimitUpdateRequest{Limit: 11})
	if err != nil && !errors.Is(err, stdcontext.DeadlineExceeded) {
		t.Errorf("QPS 丢失原始错误 %v", err)
	}
	q, err := s.UpdateProxyQPSLimit(&ProxyQPSLimitUpdateRequest{Limit: 22})
	assert.MustNoError(t, err)
	if q.Revision != 2 {
		t.Errorf("QPS revision %d", q.Revision)
	}
}

func TestDashboardUnknownACLReadBack(t *testing.T) {
	c := &interruptedStore{Client: newDiskClient(t)}
	s := openTopomOn(t, c)
	_, err := s.GetACL()
	assert.MustNoError(t, err)
	c.lostReply = s.store.ACLPath()
	c.failReadBack = c.lostReply
	_, err = s.UpdateACL(&ACLUpdateRequest{Enabled: true})
	if !errors.Is(err, stdcontext.DeadlineExceeded) || models.IsRejected(err) || !errors.As(err, new(deniedConfirmation)) {
		t.Fatalf("write outcome obscured by confirmation error: %v", err)
	}
	view, err := s.GetACL()
	assert.MustNoError(t, err)
	if a := view.LastApply; a == nil || a.Store != "unknown" || a.Backend != "ok" || a.Proxy != "not_attempted" {
		t.Fatalf("unexpected stage results: %+v", a)
	}
	view, err = s.UpdateACL(&ACLUpdateRequest{Enabled: false})
	assert.MustNoError(t, err)
	if view.Revision != 2 || view.LastApply.Store != "confirmed" {
		t.Fatalf("reused revision after unknown outcome: %+v", view)
	}
}

func TestAssignOfflinePartialCommitReconcilesProxy(t *testing.T) {
	c := newDiskClient(t)
	s := openTopomOn(t, c)
	backend := newFakeServer(t)
	defer backend.Close()
	seedGroup(t, s.store, 1, backend.Addr)
	p, api := openProxy(t)
	defer api.Shutdown()
	assert.MustNoError(t, s.CreateProxy(p.AdminAddr))
	assert.MustNoError(t, s.SlotsAssignGroup(slotRange(0, 128, 1)))
	c.SetUpdateBatchFault(&modelstest.UpdateBatchFault{Batch: 2})
	if s.SlotsAssignOffline(slotRange(0, 128, 0)) == nil {
		t.Fatal("应报告批次失败")
	}
	c.SetUpdateBatchFault(nil)
	assert.MustNoError(t, s.Reload())
	slots, e := api.Slots()
	assert.MustNoError(t, e)
	if slots[0].BackendAddrGroupId != 0 || slots[128].BackendAddrGroupId != 1 {
		t.Fatal("Proxy 和已提交槽位不一致")
	}
}

func TestSlotCreateSomeResume(t *testing.T) {
	c := newDiskClient(t)
	s := openTopomOn(t, c)
	seedGroup(t, s.store, 1, "src:1234")
	seedGroup(t, s.store, 2, "dst:1234")
	assert.MustNoError(t, s.store.UpdateSlotMappings(slotRange(0, 511, 1)))
	c.SetUpdateBatchFault(&modelstest.UpdateBatchFault{Batch: 2})
	if s.SlotCreateActionSome(1, 2, 129) == nil {
		t.Fatal("应报告批次失败")
	}
	c.SetUpdateBatchFault(nil)
	assert.MustNoError(t, s.SlotCreateActionSome(1, 2, 129))
	slots, e := s.store.SlotMappings()
	assert.MustNoError(t, e)
	for _, m := range slots {
		if (m.Action.State == models.ActionPending) != (m.Id < 129) {
			t.Fatalf("重试选错槽位 %d", m.Id)
		}
	}
}

func TestPromoteRecoversCommittedFinished(t *testing.T) {
	c := &interruptedStore{Client: newDiskClient(t)}
	s := openTopomOn(t, c)
	var calls atomic.Int32
	replica := newFakeServerWithHandler(t, func(args []string) *redis.Resp {
		if strings.EqualFold(strings.Join(args, " "), "SLAVEOF NO ONE") {
			calls.Add(1)
		}
		return nil
	})
	defer replica.Close()
	seedGroup(t, s.store, 1, "old:6379", replica.Addr)
	c.lostReply = s.store.GroupPath(1)
	if s.GroupPromoteServer(1, replica.Addr) == nil || calls.Load() != 1 {
		t.Fatal("必须在写入 finished 前确认升主")
	}
	assert.MustNoError(t, s.GroupPromoteServer(1, replica.Addr))
	if calls.Load() != 1 {
		t.Fatal("恢复期间不应重复升主")
	}
}

func TestPromoteRequiresRoleConfirmation(t *testing.T) {
	s := openTopom(t)
	defer s.Close()
	replica := newFakeServerWithHandler(t, func(args []string) *redis.Resp {
		if strings.EqualFold(args[0], "ROLE") {
			return redis.NewArray([]*redis.Resp{redis.NewBulkBytes([]byte("slave"))})
		}
		return nil
	})
	defer replica.Close()
	seedGroup(t, s.store, 1, "old:6379", replica.Addr)
	if s.GroupPromoteServer(1, replica.Addr) == nil {
		t.Fatal("未升主也报告成功")
	}
	g, err := s.store.LoadGroup(1, true)
	assert.MustNoError(t, err)
	if g.Promoting.State != models.ActionPrepared || g.Servers[0].Addr != "old:6379" {
		t.Fatal("未升主就写入新主或解锁")
	}
}

func TestPendingAssignmentSurvivesDashboardRestart(t *testing.T) {
	state := modelstest.NewState()
	s := openTopomOn(t, state.NewClient())
	p1, a1 := openProxy(t)
	defer a1.Shutdown()
	p2, a2 := openProxy(t)
	defer a2.Shutdown()
	backend := newFakeServer(t)
	defer backend.Close()
	seedGroup(t, s.store, 1, backend.Addr)
	assert.MustNoError(t, s.CreateProxy(p1.AdminAddr))
	assert.MustNoError(t, s.CreateProxy(p2.AdminAddr))
	assert.MustNoError(t, s.SlotsAssignGroup(slotRange(0, 128, 1)))
	unreachable := *p2
	unreachable.AdminAddr = topomRefusedAddr(t)
	assert.MustNoError(t, s.store.UpdateProxy(&unreachable))
	assert.MustNoError(t, s.Reload())
	if err := s.SlotsAssignOffline(slotRange(0, 128, 0)); err == nil {
		t.Fatal("failed dispatch went unnoticed")
	}
	first, err := a1.Slots()
	assert.MustNoError(t, err)
	second, err := a2.Slots()
	assert.MustNoError(t, err)
	if first[0].BackendAddrGroupId != 0 || second[0].BackendAddrGroupId != 1 {
		t.Fatal("failed to reproduce partial delivery")
	}
	oldEpoch := s.lock.CreateRevision
	assert.MustNoError(t, s.Close())
	next := openTopomOn(t, state.NewClient())
	if next.pendingSlotCount.Load() != 129 || next.lock.CreateRevision <= oldEpoch {
		t.Fatal("lost pending repair on restart")
	}
	next.retryPendingSlots()
	if next.pendingSlotCount.Load() != 129 {
		t.Fatal("removed marker while one proxy was unreachable")
	}
	assert.MustNoError(t, next.store.UpdateProxy(p2))
	assert.MustNoError(t, next.Reload())
	first, err = a1.Slots()
	assert.MustNoError(t, err)
	second, err = a2.Slots()
	assert.MustNoError(t, err)
	for _, sid := range []int{0, 128} {
		for _, m := range []*models.Slot{first[sid], second[sid]} {
			if m.BackendAddrGroupId != 0 || m.DispatchEpoch != next.lock.CreateRevision {
				t.Fatalf("stale route: %+v", m)
			}
		}
	}
	if b, e := next.store.Client().Read(models.PendingSlotsPath(next.config.ProductName), false); e != nil || b != nil {
		t.Fatalf("marker=%s err=%v", b, e)
	}
}

func TestPromoteLegacyFinishedRemainsLocked(t *testing.T) {
	s := openTopom(t)
	defer s.Close()
	candidate := newFakeServer(t)
	defer candidate.Close()
	g := &models.Group{Id: 1, Servers: []*models.GroupServer{{Addr: candidate.Addr}, {Addr: "old:6379"}}}
	g.Promoting.State = models.ActionFinished
	assert.MustNoError(t, s.store.UpdateGroup(g))
	assert.MustNoError(t, s.store.UpdateSlotMapping(&models.SlotMapping{Id: 0, GroupId: 1}))
	p, c := openProxy(t)
	defer c.Shutdown()
	assert.MustNoError(t, s.CreateProxy(p.AdminAddr))
	slots, err := c.Slots()
	assert.MustNoError(t, err)
	if !slots[0].Locked {
		t.Fatal("legacy finished unlocked during proxy initialization")
	}
	assert.MustNoError(t, s.GroupPromoteServer(1, candidate.Addr))
	slots, err = c.Slots()
	assert.MustNoError(t, err)
	if slots[0].Locked {
		t.Fatal("confirmed master still locked")
	}
}
