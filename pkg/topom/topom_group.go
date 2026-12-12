// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"net"
	"strings"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
	"github.com/CodisLabs/codis/pkg/utils/redis"
)

func (s *Topom) CreateGroup(gid int) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	if gid <= 0 || gid > models.MaxGroupId {
		return errors.Errorf("invalid group id = %d, out of range", gid)
	}
	if ctx.group[gid] != nil {
		return errors.Errorf("group-[%d] already exists", gid)
	}
	defer s.dirtyGroupCache(gid)

	g := &models.Group{
		Id:      gid,
		Servers: []*models.GroupServer{},
	}
	return s.storeCreateGroup(g)
}

func (s *Topom) RemoveGroup(gid int) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	g, err := ctx.getGroup(gid)
	if err != nil {
		return err
	}
	if len(g.Servers) != 0 {
		return errors.Errorf("group-[%d] isn't empty", gid)
	}
	defer s.dirtyGroupCache(g.Id)

	return s.storeRemoveGroup(g)
}

func (s *Topom) ResyncGroup(gid int) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	g, err := ctx.getGroup(gid)
	if err != nil {
		return err
	}

	if err := s.checkGroupAvailable(g.Id); err != nil {
		return err
	}
	if err := s.resyncSlotMappingsByGroupId(ctx, gid); err != nil {
		log.Warnf("group-[%d] resync-group failed", g.Id)
		return err
	}
	defer s.dirtyGroupCache(gid)

	g.OutOfSync = false
	return s.storeUpdateGroup(g)
}

func (s *Topom) ResyncGroupAll() error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	for _, g := range ctx.group {
		if err := s.checkGroupAvailable(g.Id); err != nil {
			return err
		}
	}
	for _, g := range ctx.group {
		if err := s.resyncSlotMappingsByGroupId(ctx, g.Id); err != nil {
			log.Warnf("group-[%d] resync-group failed", g.Id)
			return err
		}
		defer s.dirtyGroupCache(g.Id)

		g.OutOfSync = false
		if err := s.storeUpdateGroup(g); err != nil {
			return err
		}
	}
	return nil
}

// groupAddServerCheck applies the topology preconditions of GroupAddServer and
// returns the group the server would join. Callers hold Topom.mu.
func (s *Topom) groupAddServerCheck(ctx *context, gid int, addr string) (*models.Group, error) {
	if addr == "" {
		return nil, errors.Errorf("invalid server address")
	}

	for _, g := range ctx.group {
		for _, x := range g.Servers {
			if x.Addr == addr {
				return nil, errors.Errorf("server-[%s] already exists", addr)
			}
		}
	}

	g, err := ctx.getGroup(gid)
	if err != nil {
		return nil, err
	}
	if err := s.checkGroupAvailable(g.Id); err != nil {
		return nil, err
	}
	if g.Promoting.State != models.ActionNothing {
		return nil, errors.Errorf("group-[%d] is promoting", g.Id)
	}
	return g, nil
}

func (s *Topom) GroupAddServer(gid int, dc, addr string) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()

	// The topology preconditions are cheap and are checked before the admission
	// round trips, exactly like the historical ordering.
	s.mu.Lock()
	ctx, err := s.newContext()
	if err != nil {
		s.mu.Unlock()
		return err
	}
	if _, err := s.groupAddServerCheck(ctx, gid, addr); err != nil {
		s.mu.Unlock()
		return err
	}
	s.mu.Unlock()

	// Replicas take the same path: every server must be a Valkey codis-server
	// before it can join a group. Adding a server always checks it in real time
	// (D12 first line of defense), and the check runs outside Topom.mu so the
	// admission RPCs cannot block the Dashboard.
	if err := s.admitValkeyCodisServer(s.stats.redisp, addr, true); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err = s.newContext()
	if err != nil {
		return err
	}
	g, err := s.groupAddServerCheck(ctx, gid, addr)
	if err != nil {
		return err
	}

	if p := ctx.sentinel; len(p.Servers) != 0 {
		defer s.dirtySentinelCache()
		p.OutOfSync = true
		if err := s.storeUpdateSentinel(p); err != nil {
			return err
		}
	}
	defer s.dirtyGroupCache(g.Id)

	if err := s.syncACLToRedisAddr(addr, ctx.acl); err != nil {
		log.ErrorErrorf(err, "redis %s sync acl failed", addr)
		return errors.Errorf("redis %s sync acl failed", addr)
	}

	g.Servers = append(g.Servers, &models.GroupServer{Addr: addr, DataCenter: dc})
	return s.storeUpdateGroup(g)
}

func (s *Topom) GroupDelServer(gid int, addr string) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	g, err := ctx.getGroup(gid)
	if err != nil {
		return err
	}
	index, err := ctx.getGroupIndex(g, addr)
	if err != nil {
		return err
	}

	if err := s.checkGroupAvailable(g.Id); err != nil {
		return err
	}
	if g.Promoting.State != models.ActionNothing {
		return errors.Errorf("group-[%d] is promoting", g.Id)
	}

	if index == 0 {
		if len(g.Servers) != 1 || ctx.isGroupInUse(g.Id) {
			return errors.Errorf("group-[%d] can't remove master, still in use", g.Id)
		}
	}

	if p := ctx.sentinel; len(p.Servers) != 0 {
		defer s.dirtySentinelCache()
		p.OutOfSync = true
		if err := s.storeUpdateSentinel(p); err != nil {
			return err
		}
	}
	defer s.dirtyGroupCache(g.Id)

	if index != 0 && g.Servers[index].ReplicaGroup {
		g.OutOfSync = true
	}

	var slice = make([]*models.GroupServer, 0, len(g.Servers))
	for i, x := range g.Servers {
		if i != index {
			slice = append(slice, x)
		}
	}
	if len(slice) == 0 {
		g.OutOfSync = false
	}

	g.Servers = slice

	return s.storeUpdateGroup(g)
}

// 先读角色，避免崩溃恢复时再次执行含 CLIENT KILL 的升主事务。
func (s *Topom) ensureGroupMaster(addr, expectedID string) error {
	c, err := redis.NewClientWithAuthIdentity(addr, s.config.BackendAuthIdentity(), time.Second)
	if err != nil {
		return errors.Errorf("connect to promotion candidate %s: %w", addr, err)
	}
	defer c.Close()
	if expectedID != "" {
		info, err := c.InfoOnly()
		if err != nil || info["run_id"] != expectedID {
			return errors.New("promotion candidate identity changed")
		}
	}
	role, err := c.Role()
	if err != nil {
		return errors.Errorf("read role of %s: %w", addr, err)
	}
	switch role {
	case "MASTER":
		return nil
	case "SLAVE", "REPLICA":
	default:
		return errors.Errorf("unexpected role %q of %s", role, addr)
	}
	if err := c.SetMaster("NO:ONE"); err != nil {
		return errors.Errorf("promote %s: %w", addr, err)
	}
	role, err = c.Role()
	if err != nil {
		return errors.Errorf("confirm role of %s: %w", addr, err)
	}
	if role != "MASTER" {
		return errors.Errorf("promotion of %s unconfirmed, role %q", addr, role)
	}
	return nil
}

func (s *Topom) checkGroupAvailable(gid int) error {
	if gid < 0 || gid > models.MaxGroupId {
		return errors.Errorf("invalid group %d", gid)
	}
	op := &s.groupOps[gid]
	switch {
	case s.cache.group[gid] != nil && s.cache.group[gid].PitrJobID != "":
		return errors.Errorf("group-[%d] under PITR maintenance", gid)
	case op.syncing:
		return errors.Errorf("group-[%d] replication change in progress", gid)
	case op.migrating.Load() != 0:
		return errors.Errorf("group-[%d] slots-migration is running", gid)
	}
	return nil
}

// 只重试持久化的原候选。重新加锁后再次核对，避免把已完成的旧任务当作新升主。
func (s *Topom) resumePromotions() {
	snap, err := s.readTopoSnapshot()
	if err != nil {
		return
	}
	for gid, g := range snap.group {
		i := g.Promoting.Index
		if g.Promoting.State == models.ActionNothing || i < 0 || i >= len(g.Servers) {
			continue
		}
		if err := s.promoteServer(gid, g.Servers[i].Addr, g.Promoting.State, nil); err != nil {
			log.WarnErrorf(err, "resume promotion of group-[%d]", gid)
		}
	}
}

func (s *Topom) GroupPromoteServer(gid int, addr string) error {
	return s.promoteServer(gid, addr, "", nil)
}

func (s *Topom) promoteServer(gid int, addr, resumeState string, guard *promotionGuard) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	g, err := ctx.getGroup(gid)
	if err != nil {
		return err
	}
	index, err := ctx.getGroupIndex(g, addr)
	if err != nil {
		return err
	}

	if g.Promoting.State != models.ActionNothing {
		if index != g.Promoting.Index {
			return errors.Errorf("group-[%d] is promoting index = %d", g.Id, g.Promoting.Index)
		}
	} else {
		if index == 0 {
			return errors.Errorf("group-[%d] can't promote master", g.Id)
		}
	}
	if resumeState != "" && g.Promoting.State != resumeState {
		return nil
	}
	if err := s.checkGroupAvailable(gid); err != nil {
		return err
	}

	if err := ctx.checkProxyRouting(); err != nil {
		return err
	}
	if guard != nil {
		if g.Promoting.State != "" || g.Servers[0].Addr != guard.master || len(ctx.sentinel.Servers) > 0 {
			return errors.New("stale HA promotion")
		}
		for _, x := range g.Servers {
			if x.Action.State == models.ActionSyncing || x.Action.State == models.ActionPending {
				return errors.New("replication action in progress")
			}
		}
		g.Promoting.RunID, g.Promoting.ReplID, g.Promoting.MaxDown = guard.runID, guard.replID, guard.maxDown
		if err := s.verifyPromotion(g, addr, false); err != nil {
			s.dirtyGroupCache(gid)
			return err
		}
	}
	resumingFinished := g.Promoting.State == models.ActionFinished
	switch g.Promoting.State {

	case models.ActionNothing:

		defer s.dirtyGroupCache(g.Id)

		log.Warnf("group-[%d] will promote index = %d", g.Id, index)

		g.Promoting.Index = index
		g.Promoting.State = models.ActionPreparing
		if err := s.storeUpdateGroup(g); err != nil {
			return err
		}

		fallthrough

	case models.ActionPreparing:

		defer s.dirtyGroupCache(g.Id)

		log.Warnf("group-[%d] resync to prepared", g.Id)

		slots := ctx.getSlotMappingsByGroupId(g.Id)

		g.Promoting.State = models.ActionPrepared
		if err := s.resyncSlotMappings(ctx, slots...); err != nil {
			log.Warnf("group-[%d] resync-rollback to preparing", g.Id)
			g.Promoting.State = models.ActionPreparing
			s.resyncSlotMappings(ctx, slots...)
			log.Warnf("group-[%d] resync-rollback to preparing, done", g.Id)
			return err
		}
		if err := s.storeUpdateGroup(g); err != nil {
			return err
		}

		fallthrough

	case models.ActionPrepared:

		if p := ctx.sentinel; len(p.Servers) != 0 {
			defer s.dirtySentinelCache()
			p.OutOfSync = true
			if err := s.storeUpdateSentinel(p); err != nil {
				return err
			}
			groupIds := map[int]bool{g.Id: true}
			sentinel := redis.NewSentinelWithAuthIdentity(s.config.ProductName, s.config.BackendAuthIdentity())
			if err := sentinel.RemoveGroups(p.Servers, s.config.SentinelClientTimeout.Duration(), groupIds); err != nil {
				return errors.Errorf("group-[%d] remove sentinels failed: %w", g.Id, err)
			}
			if s.ha.masters != nil {
				delete(s.ha.masters, gid)
				s.publishStatsView()
			}
		}

		defer s.dirtyGroupCache(g.Id)

		var index = g.Promoting.Index
		if g.Promoting.RunID != "" {
			if err := s.verifyPromotion(g, addr, guard == nil); err != nil {
				return err
			}
		}
		// prepared 仍会锁住所有相关槽。角色确认之前不发布新的主节点顺序。
		if err := s.ensureGroupMaster(g.Servers[index].Addr, g.Promoting.RunID); err != nil {
			return err
		}
		var slice = make([]*models.GroupServer, 0, len(g.Servers))
		slice = append(slice, g.Servers[index])
		for i, x := range g.Servers {
			if i != index && i != 0 {
				slice = append(slice, x)
			}
		}
		slice = append(slice, g.Servers[0])

		next := ctx.maxSyncActionIndex() + 1
		for i, x := range slice {
			clearSyncAction(x)
			// 自动升主后，仅重挂可证明仍属于旧复制链的其他副本。
			// 旧主可能有独立写入，需要人工核对。
			if g.Promoting.RunID != "" && i > 0 {
				x.ReplicaGroup = false
				if i < len(slice)-1 {
					x.Action.Index = next
					next++
					x.Action.State = models.ActionPending
					x.Action.PreviousMaster = g.Servers[0].Addr
					x.Action.ReplID = g.Promoting.ReplID
					x.Action.MasterRunID = g.Promoting.RunID
				}
			}
		}

		g.Servers = slice
		g.Promoting.Index = 0
		g.Promoting.State = models.ActionFinished
		if err := s.storeUpdateGroup(g); err != nil {
			return err
		}

		fallthrough

	case models.ActionFinished:
		// 兼容旧版本在真正升主前写入的 finished，以及确认后丢应答的重试。
		if resumingFinished {
			if g.Promoting.RunID != "" {
				if err := s.verifyPromotion(g, addr, true); err != nil {
					return err
				}
			}
			if err := s.ensureGroupMaster(g.Servers[0].Addr, g.Promoting.RunID); err != nil {
				return err
			}
		}
		ctx.confirmedMasterGroup = g.Id

		log.Warnf("group-[%d] resync to finished", g.Id)

		slots := ctx.getSlotMappingsByGroupId(g.Id)

		if err := s.resyncSlotMappings(ctx, slots...); err != nil {
			log.Warnf("group-[%d] resync to finished failed", g.Id)
			return err
		}
		defer s.dirtyGroupCache(g.Id)

		g = &models.Group{
			Id:      g.Id,
			Servers: g.Servers,
		}
		return s.storeUpdateGroup(g)

	default:

		return errors.Errorf("group-[%d] action state is invalid", gid)

	}
}

func (s *Topom) trySwitchGroupMaster(gid int, master string, cache *redis.InfoCache) error {
	ctx, err := s.newContext()
	if err != nil {
		return err
	}
	g, err := ctx.getGroup(gid)
	if err != nil {
		return err
	}

	var index = func() int {
		for i, x := range g.Servers {
			if x.Addr == master {
				return i
			}
		}
		for i, x := range g.Servers {
			rid1 := cache.GetRunId(master)
			rid2 := cache.GetRunId(x.Addr)
			if rid1 != "" && rid1 == rid2 {
				return i
			}
		}
		return -1
	}()
	if index == -1 {
		return errors.Errorf("group-[%d] doesn't have server %s with runid = '%s'", g.Id, master, cache.GetRunId(master))
	}
	if index == 0 {
		return nil
	}
	defer s.dirtyGroupCache(g.Id)

	log.Warnf("group-[%d] will switch master to server[%d] = %s", g.Id, index, g.Servers[index].Addr)

	if err := s.checkGroupAvailable(gid); err != nil {
		return err
	}
	if g.Promoting.State != models.ActionNothing {
		return errors.Errorf("group-[%d] is promoting", gid)
	}
	for _, server := range g.Servers {
		clearSyncAction(server)
	}
	g.Servers[0], g.Servers[index] = g.Servers[index], g.Servers[0]
	g.OutOfSync = true
	return s.storeUpdateGroup(g)
}

func (s *Topom) EnableReplicaGroups(gid int, addr string, value bool) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	g, err := ctx.getGroup(gid)
	if err != nil {
		return err
	}
	index, err := ctx.getGroupIndex(g, addr)
	if err != nil {
		return err
	}

	if err := s.checkGroupAvailable(g.Id); err != nil {
		return err
	}
	if g.Promoting.State != models.ActionNothing {
		return errors.Errorf("group-[%d] is promoting", g.Id)
	}
	defer s.dirtyGroupCache(g.Id)

	if len(g.Servers) != 1 && ctx.isGroupInUse(g.Id) {
		g.OutOfSync = true
	}
	g.Servers[index].ReplicaGroup = value

	return s.storeUpdateGroup(g)
}

func (s *Topom) EnableReplicaGroupsAll(value bool) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	for _, g := range ctx.group {
		if err := s.checkGroupAvailable(g.Id); err != nil {
			return err
		}
	}
	for _, g := range ctx.group {
		if g.Promoting.State != models.ActionNothing {
			return errors.Errorf("group-[%d] is promoting", g.Id)
		}
		defer s.dirtyGroupCache(g.Id)

		var dirty bool
		for _, x := range g.Servers {
			if x.ReplicaGroup != value {
				x.ReplicaGroup = value
				dirty = true
			}
		}
		if !dirty {
			continue
		}
		if len(g.Servers) != 1 && ctx.isGroupInUse(g.Id) {
			g.OutOfSync = true
		}
		if err := s.storeUpdateGroup(g); err != nil {
			return err
		}
	}
	return nil
}

func clearSyncAction(x *models.GroupServer) {
	x.Action = (models.GroupServer{}).Action
}

func (s *Topom) SyncCreateAction(addr string) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	g, index, err := ctx.getGroupByServer(addr)
	if err != nil {
		return err
	}
	if err := s.checkGroupAvailable(g.Id); err != nil {
		return err
	}
	if g.Promoting.State != models.ActionNothing {
		return errors.Errorf("group-[%d] is promoting", g.Id)
	}

	if g.Servers[index].Action.State == models.ActionPending {
		return errors.Errorf("server-[%s] action already exist", addr)
	}
	defer s.dirtyGroupCache(g.Id)

	clearSyncAction(g.Servers[index])
	g.Servers[index].Action.Index = ctx.maxSyncActionIndex() + 1
	g.Servers[index].Action.State = models.ActionPending
	return s.storeUpdateGroup(g)
}

func (s *Topom) SyncRemoveAction(addr string) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	g, index, err := ctx.getGroupByServer(addr)
	if err != nil {
		return err
	}
	if err := s.checkGroupAvailable(g.Id); err != nil {
		return err
	}
	if g.Promoting.State != models.ActionNothing {
		return errors.Errorf("group-[%d] is promoting", g.Id)
	}

	if g.Servers[index].Action.State == models.ActionNothing {
		return errors.Errorf("server-[%s] action doesn't exist", addr)
	}
	defer s.dirtyGroupCache(g.Id)

	clearSyncAction(g.Servers[index])
	return s.storeUpdateGroup(g)
}

func (s *Topom) SyncActionPrepare() (string, error) {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return "", err
	}

	addr := ctx.minSyncActionIndex()
	if addr == "" {
		return "", nil
	}

	g, index, err := ctx.getGroupByServer(addr)
	if err != nil {
		return "", err
	}
	if err := s.checkGroupAvailable(g.Id); err != nil {
		return "", err
	}
	if g.Promoting.State != models.ActionNothing {
		return "", nil
	}

	if g.Servers[index].Action.State != models.ActionPending {
		return "", errors.Errorf("server-[%s] action state is invalid", addr)
	}
	defer s.dirtyGroupCache(g.Id)

	log.Warnf("server-[%s] action prepare", addr)

	g.Servers[index].Action.Index = 0
	g.Servers[index].Action.State = models.ActionSyncing
	return addr, s.storeUpdateGroup(g)
}

func (s *Topom) SyncActionComplete(addr string, failed bool) error {
	return s.completeSyncAction(addr, failed, nil)
}

type syncGeneration struct {
	gid     int
	version uint64
}

func (s *Topom) completeSyncAction(addr string, failed bool, expected *syncGeneration) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	g, index, err := ctx.getGroupByServer(addr)
	if err != nil {
		return nil
	}
	if expected != nil && (expected.gid != g.Id || expected.version != s.groupOps[g.Id].version) {
		return nil
	}
	if g.Promoting.State != models.ActionNothing {
		return nil
	}

	if g.Servers[index].Action.State != models.ActionSyncing {
		return nil
	}
	defer s.dirtyGroupCache(g.Id)

	log.Warnf("server-[%s] action failed = %t", addr, failed)

	var state string
	if !failed {
		state = "synced"
	} else {
		state = "synced_failed"
	}
	g.Servers[index].Action.State = state
	return s.storeUpdateGroup(g)
}

func (s *Topom) newSyncActionExecutor(addr string) (func() error, error) {
	return s.syncExecutor(addr, nil)
}

func (s *Topom) syncExecutor(addr string, generation *syncGeneration) (func() error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return nil, err
	}

	g, index, err := ctx.getGroupByServer(addr)
	if err != nil {
		return nil, nil
	}

	if g.Servers[index].Action.State != models.ActionSyncing {
		return nil, nil
	}

	var master = "NO:ONE"
	if index != 0 {
		master = g.Servers[0].Addr
	}
	gid := g.Id
	version := s.groupOps[gid].version
	action := g.Servers[index].Action
	if generation != nil {
		*generation = syncGeneration{gid, version}
	}
	return func() error {
		s.mu.Lock()
		ctx, err := s.newContext()
		if err != nil {
			s.mu.Unlock()
			return err
		}
		current, idx, err := ctx.getGroupByServer(addr)
		op := &s.groupOps[gid]
		if err != nil || current.Id != gid || idx != index || op.version != version ||
			current.Promoting.State != models.ActionNothing || current.Servers[idx].Action.State != models.ActionSyncing ||
			(index != 0 && current.Servers[0].Addr != master) || s.checkGroupAvailable(gid) != nil {
			s.mu.Unlock()
			return errors.New("stale replication action")
		}
		op.syncing = true
		s.mu.Unlock()
		defer func() { s.mu.Lock(); op.syncing = false; s.mu.Unlock() }()
		c, err := redis.NewClientWithAuthIdentity(addr, s.config.BackendAuthIdentity(), 5*time.Second)
		if err != nil {
			log.WarnErrorf(err, "create redis client to %s failed", addr)
			return err
		}
		defer c.Close()
		if action.PreviousMaster != "" {
			if index == 0 {
				return errors.New("cannot reattach a master")
			}
			target, err := redis.NewClientWithAuthIdentity(master, s.config.BackendAuthIdentity(), time.Second)
			if err != nil {
				return err
			}
			info, err := target.InfoOnly()
			target.Close()
			if err != nil || info["role"] != "master" || info["run_id"] != action.MasterRunID || (info["master_replid2"] != action.ReplID && info["master_replid"] != action.ReplID) {
				return errors.New("new master replication identity changed")
			}
			info, err = c.InfoOnly()
			if err != nil || (info["role"] != "slave" && info["role"] != "replica") || info["loading"] != "0" || info["master_sync_in_progress"] != "0" ||
				info["master_replid"] != action.ReplID || net.JoinHostPort(info["master_host"], info["master_port"]) != action.PreviousMaster {
				return errors.New("replica no longer follows original master")
			}
		}
		if err := c.SetMaster(master); err != nil {
			log.WarnErrorf(err, "redis %s set master to %s failed", addr, master)
			return err
		}
		info, err := c.InfoOnly()
		if err != nil {
			return err
		}
		role := strings.ToLower(info["role"])
		if index == 0 {
			if role != "master" {
				return errors.New("master role unconfirmed")
			}
		} else if (role != "slave" && role != "replica") || net.JoinHostPort(info["master_host"], info["master_port"]) != master {
			return errors.New("replication upstream unconfirmed")
		}
		return nil
	}, nil
}
