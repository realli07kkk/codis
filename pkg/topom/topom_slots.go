// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"cmp"
	"crypto/sha256"
	"fmt"
	"slices"
	"sort"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

func (s *Topom) SlotCreateAction(sid int, gid int) error {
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
	if len(g.Servers) == 0 {
		return errors.Errorf("group-[%d] is empty", gid)
	}

	m, err := ctx.getSlotMapping(sid)
	if err != nil {
		return err
	}
	if m.Action.State != models.ActionNothing {
		return errors.Errorf("slot-[%d] action already exists", sid)
	}
	if m.GroupId == gid {
		return errors.Errorf("slot-[%d] already in group-[%d]", sid, gid)
	}
	defer s.dirtySlotsCache(m.Id)

	m.Action.State = models.ActionPending
	m.Action.Index = ctx.maxSlotActionIndex() + 1
	m.Action.TargetId = g.Id
	return s.storeUpdateSlotMapping(m)
}

func (s *Topom) SlotCreateActionSome(groupFrom, groupTo int, numSlots int) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	g, err := ctx.getGroup(groupTo)
	if err != nil {
		return err
	}
	if len(g.Servers) == 0 {
		return errors.Errorf("group-[%d] is empty", g.Id)
	}

	pending, err := s.selectActionSlots(ctx, groupFrom, groupTo, numSlots)
	if err != nil {
		return err
	}

	// maxSlotActionIndex() used to be recomputed for every pending slot, which is
	// O(len(pending) * MaxSlotNum). Each iteration assigns Index = max + 1, which
	// strictly raises the maximum by exactly one, so the sequence of assigned
	// indexes is identical to computing the maximum once and incrementing it.
	// The mappings are collected in ascending slot order and written in one
	// batch: UpdateBatch sorts the keys, and slot-%04d sorts numerically, so the
	// etcd write order is unchanged.
	nextIndex := ctx.maxSlotActionIndex() + 1
	changed := make([]*models.SlotMapping, 0, len(pending))
	for _, sid := range pending {
		m, err := ctx.getSlotMapping(sid)
		if err != nil {
			s.markSlotsDirty(changed)
			return err
		}

		m.Action.State = models.ActionPending
		m.Action.Index = nextIndex
		nextIndex++
		m.Action.TargetId = g.Id
		changed = append(changed, m)
	}
	if err := s.storeUpdateSlotMappings(changed); err != nil {
		return err
	}
	return s.store.Client().Delete(models.SlotSelectionPath(s.config.ProductName))
}

func (s *Topom) SlotCreateActionRange(beg, end int, gid int, must bool) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	if !(beg >= 0 && beg <= end && end < MaxSlotNum) {
		return errors.Errorf("invalid slot range [%d,%d]", beg, end)
	}

	g, err := ctx.getGroup(gid)
	if err != nil {
		return err
	}
	if len(g.Servers) == 0 {
		return errors.Errorf("group-[%d] is empty", g.Id)
	}

	var pending []int
	for sid := beg; sid <= end; sid++ {
		m, err := ctx.getSlotMapping(sid)
		if err != nil {
			return err
		}
		if m.Action.State != models.ActionNothing {
			if !must {
				continue
			}
			return errors.Errorf("slot-[%d] action already exists", sid)
		}
		if m.GroupId == g.Id {
			if !must {
				continue
			}
			return errors.Errorf("slot-[%d] already in group-[%d]", sid, g.Id)
		}
		pending = append(pending, m.Id)
	}

	// See SlotCreateActionSome: computing the maximum once and incrementing it
	// yields the same index sequence as recomputing it per slot, and the
	// collected mappings are written in ascending slot order in one batch.
	nextIndex := ctx.maxSlotActionIndex() + 1
	changed := make([]*models.SlotMapping, 0, len(pending))
	for _, sid := range pending {
		m, err := ctx.getSlotMapping(sid)
		if err != nil {
			s.markSlotsDirty(changed)
			return err
		}

		m.Action.State = models.ActionPending
		m.Action.Index = nextIndex
		nextIndex++
		m.Action.TargetId = g.Id
		changed = append(changed, m)
	}
	return s.storeUpdateSlotMappings(changed)
}

func (s *Topom) SlotRemoveAction(sid int) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	m, err := ctx.getSlotMapping(sid)
	if err != nil {
		return err
	}
	if m.Action.State == models.ActionNothing {
		return errors.Errorf("slot-[%d] action doesn't exist", sid)
	}
	if m.Action.State != models.ActionPending {
		return errors.Errorf("slot-[%d] action isn't pending", sid)
	}
	defer s.dirtySlotsCache(m.Id)

	m = &models.SlotMapping{
		Id:      m.Id,
		GroupId: m.GroupId,
	}
	return s.storeUpdateSlotMapping(m)
}

func (s *Topom) SlotActionPrepare() (int, bool, error) {
	return s.SlotActionPrepareFilter(nil, nil)
}

func (s *Topom) SlotActionPrepareFilter(accept, update func(m *models.SlotMapping) bool) (int, bool, error) {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()

	var minActionIndex = func(ctx *context, filter func(m *models.SlotMapping) bool) (picked *models.SlotMapping) {
		for _, m := range ctx.slots {
			if m.Action.State == models.ActionNothing {
				continue
			}
			if migrationSuspended(ctx, m) || ctx.isGroupPromoting(m.GroupId) || ctx.isGroupPromoting(m.Action.TargetId) ||
				s.checkGroupAvailable(m.GroupId) != nil || s.checkGroupAvailable(m.Action.TargetId) != nil {
				continue
			}
			if filter(m) {
				if picked != nil && picked.Action.Index < m.Action.Index {
					continue
				}
				if accept == nil || accept(m) {
					picked = m
				}
			}
		}
		return picked
	}

	// Phase 1 (Topom.mu held, no network I/O): pick the action and let the
	// caller reserve it, then capture the plain values the admission check needs.
	s.mu.Lock()
	ctx, err := s.newContext()
	if err != nil {
		s.mu.Unlock()
		return 0, false, err
	}

	if err := ctx.checkProxyRouting(); err != nil {
		s.mu.Unlock()
		return 0, false, err
	}
	var m = func() *models.SlotMapping {
		var picked = minActionIndex(ctx, func(m *models.SlotMapping) bool {
			return m.Action.State != models.ActionPending
		})
		if picked != nil {
			return picked
		}
		if s.action.disabled.IsTrue() {
			return nil
		}
		return minActionIndex(ctx, func(m *models.SlotMapping) bool {
			return m.Action.State == models.ActionPending
		})
	}()

	if m == nil {
		s.mu.Unlock()
		return 0, false, nil
	}

	if update != nil && !update(m) {
		s.mu.Unlock()
		return 0, false, nil
	}

	log.Warnf("slot-[%d] action prepare:\n%s", m.Id, m.Encode())

	var (
		sid    = m.Id
		state  = m.Action.State
		target = m.Action.TargetId
		from   = ctx.getGroupMaster(m.GroupId)
		dest   = ctx.getGroupMaster(target)
	)
	s.mu.Unlock()

	// Phase 2 (no lock): the D12 admission check is a set of real network round
	// trips, so it must not run under Topom.mu. A pending, preparing or prepared
	// action about to advance to migrating always re-checks the source and the
	// target in real time; topoWriteMu is still held, so no topology write can
	// race this decision.
	switch state {
	case models.ActionPending, models.ActionPreparing, models.ActionPrepared:
		if err := s.checkSlotActionServers(sid, from, dest, true); err != nil {
			return 0, false, err
		}
	}

	// Phase 3 (Topom.mu held again): re-read the action and drive the state
	// machine. The re-read only guards against a cache refill during phase 2;
	// topoWriteMu kept every writer out in between.
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err = s.newContext()
	if err != nil {
		return 0, false, err
	}
	m, err = ctx.getSlotMapping(sid)
	if err != nil {
		return 0, false, err
	}
	if m.Action.State != state || m.Action.TargetId != target {
		return 0, false, nil
	}

	switch state {

	case models.ActionPending:

		defer s.dirtySlotsCache(m.Id)

		m.Action.State = models.ActionPreparing
		if err := s.storeUpdateSlotMapping(m); err != nil {
			return 0, false, err
		}

		fallthrough

	case models.ActionPreparing:

		defer s.dirtySlotsCache(m.Id)

		log.Warnf("slot-[%d] resync to prepared", m.Id)

		m.Action.State = models.ActionPrepared
		if err := s.resyncSlotMappings(ctx, m); err != nil {
			log.Warnf("slot-[%d] resync-rollback to preparing", m.Id)
			m.Action.State = models.ActionPreparing
			s.resyncSlotMappings(ctx, m)
			log.Warnf("slot-[%d] resync-rollback to preparing, done", m.Id)
			return 0, false, err
		}
		if err := s.storeUpdateSlotMapping(m); err != nil {
			return 0, false, err
		}

		fallthrough

	case models.ActionPrepared:

		defer s.dirtySlotsCache(m.Id)

		log.Warnf("slot-[%d] resync to migrating", m.Id)

		m.Action.State = models.ActionMigrating
		if err := s.resyncSlotMappings(ctx, m); err != nil {
			log.Warnf("slot-[%d] resync to migrating failed", m.Id)
			return 0, false, err
		}
		if err := s.storeUpdateSlotMapping(m); err != nil {
			return 0, false, err
		}

		fallthrough

	case models.ActionMigrating:

		return m.Id, true, nil

	case models.ActionFinished:

		return m.Id, true, nil

	default:

		return 0, false, errors.Errorf("slot-[%d] action state is invalid", m.Id)

	}
}

func (s *Topom) SlotActionComplete(sid int) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	m, err := ctx.getSlotMapping(sid)
	if err != nil {
		return err
	}

	if err := ctx.checkProxyRouting(); err != nil {
		return err
	}
	if migrationSuspended(ctx, m) {
		return errors.New(m.Action.Blocked)
	}
	log.Warnf("slot-[%d] action complete:\n%s", m.Id, m.Encode())

	switch m.Action.State {

	case models.ActionMigrating:

		defer s.dirtySlotsCache(m.Id)

		m.Action.State = models.ActionFinished
		if err := s.storeUpdateSlotMapping(m); err != nil {
			return err
		}

		fallthrough

	case models.ActionFinished:

		log.Warnf("slot-[%d] resync to finished", m.Id)

		if err := s.resyncSlotMappings(ctx, m); err != nil {
			log.Warnf("slot-[%d] resync to finished failed", m.Id)
			return err
		}
		defer s.dirtySlotsCache(m.Id)

		m = &models.SlotMapping{
			Id:      m.Id,
			GroupId: m.Action.TargetId,
		}
		return s.storeUpdateSlotMapping(m)

	default:

		return errors.Errorf("slot-[%d] action state is invalid", m.Id)

	}
}

// newSlotActionExecutor enters the slot action once and returns a closure that
// runs a single migration batch. The batch loop in processSlotAction uses
// newSlotActionMigration directly so it can hold one reused connection and the
// current database across batches; this single-batch form is the historical
// entry point kept for callers that step a batch at a time.
func (s *Topom) newSlotActionExecutor(sid int) (func(db int) (remains int, nextdb int, err error), error) {
	m, err := s.newSlotActionMigration(sid)
	if err != nil || m == nil {
		return nil, err
	}

	return func(db int) (int, int, error) {
		defer m.close()
		if m.finished || m.from == "" {
			return 0, -1, nil
		}
		c, err := s.action.redisp.GetClient(m.from)
		if err != nil {
			serverAdmission.invalidate(m.from)
			return 0, -1, err
		}
		defer s.action.redisp.PutClient(c)
		return m.exec(c, db)
	}, nil
}

func (s *Topom) SlotsAssignGroup(slots []*models.SlotMapping) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	if err := ctx.checkProxyRouting(); err != nil {
		return err
	}
	for _, m := range slots {
		old, err := ctx.getSlotMapping(m.Id)
		if err != nil {
			return err
		}
		if err := s.checkSlotMaintenance(old); err != nil {
			return err
		}
		if err := s.checkSlotMaintenance(m); err != nil {
			return err
		}
		for _, gid := range []int{old.GroupId, old.Action.TargetId, m.GroupId} {
			if err := s.checkGroupAvailable(gid); err != nil {
				return err
			}
			if ctx.isGroupPromoting(gid) {
				return errors.Errorf("group-[%d] is promoting", gid)
			}
		}
		if old.Action.Blocked != "" {
			return errors.New("unconfirmed slot migration is suspended")
		}
		g, err := ctx.getGroup(m.GroupId)
		if err != nil {
			return err
		}
		if len(g.Servers) == 0 {
			return errors.Errorf("group-[%d] is empty", g.Id)
		}
		if m.Action.State != models.ActionNothing {
			return errors.Errorf("invalid slot-[%d] action = %s", m.Id, m.Action.State)
		}
	}

	for i, m := range slots {
		if g := ctx.group[m.GroupId]; !g.OutOfSync {
			defer s.dirtyGroupCache(g.Id)
			g.OutOfSync = true
			if err := s.storeUpdateGroup(g); err != nil {
				return err
			}
		}
		slots[i] = &models.SlotMapping{
			Id: m.Id, GroupId: m.GroupId,
		}
	}

	for _, m := range slots {
		log.Warnf("slot-[%d] will be mapped to group-[%d]", m.Id, m.GroupId)
	}
	return s.assignAndSync(ctx, slots)
}

func (s *Topom) SlotsAssignOffline(slots []*models.SlotMapping) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	if err := ctx.checkProxyRouting(); err != nil {
		return err
	}
	for _, m := range slots {
		old, err := ctx.getSlotMapping(m.Id)
		if err != nil {
			return err
		}
		if err := s.checkSlotMaintenance(old); err != nil {
			return err
		}
		if err := s.checkSlotMaintenance(m); err != nil {
			return err
		}
		for _, gid := range []int{old.GroupId, old.Action.TargetId, m.GroupId} {
			if err := s.checkGroupAvailable(gid); err != nil {
				return err
			}
			if ctx.isGroupPromoting(gid) {
				return errors.Errorf("group-[%d] is promoting", gid)
			}
		}
		if old.Action.Blocked != "" {
			return errors.New("unconfirmed slot migration is suspended")
		}
		if m.GroupId != 0 {
			return errors.Errorf("group of slot-[%d] should be 0", m.Id)
		}
	}

	for i, m := range slots {
		slots[i] = &models.SlotMapping{
			Id: m.Id,
		}
	}

	for _, m := range slots {
		log.Warnf("slot-[%d] will be mapped to group-[%d] (offline)", m.Id, m.GroupId)
	}
	return s.assignAndSync(ctx, slots)
}

func (s *Topom) SlotsRebalance(confirm bool) (map[int]int, error) {
	return s.slotsRebalance(confirm, "")
}

// 与 FE 按 slot 编号升序计算同一摘要，不依赖 JSON 的键顺序。
func slotPlanDigest(plans map[int]int) string {
	h := sha256.New()
	for sid := 0; sid < MaxSlotNum; sid++ {
		if gid, ok := plans[sid]; ok {
			fmt.Fprintf(h, "%d=%d\n", sid, gid)
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (s *Topom) slotsRebalance(confirm bool, expected string) (map[int]int, error) {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return nil, err
	}

	var groupIds []int
	for _, g := range ctx.group {
		if len(g.Servers) != 0 {
			groupIds = append(groupIds, g.Id)
		}
	}
	// groupIds stays sorted by gid: the final assignment loop walks it and the
	// previous implementation relied on that order.
	slices.Sort(groupIds)

	if len(groupIds) == 0 {
		return nil, errors.Errorf("no valid group could be found")
	}

	var (
		assigned = make(map[int]int)
		pendings = make(map[int][]int)
		moveout  = make(map[int]int)
		docking  []int
	)
	var groupSize = func(gid int) int {
		return assigned[gid] + len(pendings[gid]) - moveout[gid]
	}
	var lessGroup = func(gid1, gid2 int) bool {
		if d := groupSize(gid1) - groupSize(gid2); d != 0 {
			return d < 0
		}
		return gid1 < gid2
	}
	active := append([]int(nil), groupIds...)
	var sortGroups = func() {
		sort.Slice(active, func(i, j int) bool {
			return lessGroup(active[i], active[j])
		})
	}

	// don't migrate slot if it's being migrated
	for _, m := range ctx.slots {
		if m.Action.State != models.ActionNothing {
			assigned[m.Action.TargetId]++
		}
	}

	var lowerBound = MaxSlotNum / len(groupIds)

	// don't migrate slot if groupSize < lowerBound
	for _, m := range ctx.slots {
		if m.Action.State != models.ActionNothing {
			continue
		}
		if m.GroupId != 0 {
			if groupSize(m.GroupId) < lowerBound {
				assigned[m.GroupId]++
			} else {
				pendings[m.GroupId] = append(pendings[m.GroupId], m.Id)
			}
		}
	}

	sortGroups()

	// active is the ordered set of groups that still participate in the
	// rebalance. groupIds stays untouched so the final assignment loop sees
	// every group in gid order, matching the previous red-black tree behaviour.
	insertActive := func(gid int) {
		i := sort.Search(len(active), func(i int) bool {
			return lessGroup(gid, active[i])
		})
		active = append(active, 0)
		copy(active[i+1:], active[i:])
		active[i] = gid
	}

	// assign offline slots to the smallest group
	for _, m := range ctx.slots {
		if m.Action.State != models.ActionNothing {
			continue
		}
		if m.GroupId != 0 {
			continue
		}
		dest := active[0]
		active = active[1:]

		docking = append(docking, m.Id)
		moveout[dest]--

		insertActive(dest)
	}

	var upperBound = (MaxSlotNum + len(groupIds) - 1) / len(groupIds)

	// rebalance between different server groups
	for len(active) >= 2 {
		from := active[len(active)-1]
		active = active[:len(active)-1]

		if len(pendings[from]) == moveout[from] {
			continue
		}
		dest := active[0]
		active = active[1:]

		var (
			fromSize = groupSize(from)
			destSize = groupSize(dest)
		)
		if fromSize <= lowerBound {
			break
		}
		if destSize >= upperBound {
			break
		}
		if d := fromSize - destSize; d <= 1 {
			break
		}
		moveout[from]++
		moveout[dest]--

		insertActive(from)
		insertActive(dest)
	}

	for gid, n := range moveout {
		if n < 0 {
			continue
		}
		if n > 0 {
			sids := pendings[gid]
			slices.SortFunc(sids, func(a, b int) int {
				return cmp.Compare(b, a)
			})

			docking = append(docking, sids[0:n]...)
			pendings[gid] = sids[n:]
		}
		delete(moveout, gid)
	}
	slices.Sort(docking)

	var plans = make(map[int]int)

	for _, gid := range groupIds {
		var in = -moveout[gid]
		for i := 0; i < in && len(docking) != 0; i++ {
			plans[docking[0]] = gid
			docking = docking[1:]
		}
	}

	if !confirm {
		return plans, nil
	}
	if expected != "" && expected != slotPlanDigest(plans) {
		return nil, errors.New("rebalance plan changed: preview again")
	}

	var slotIds []int
	for sid, _ := range plans {
		slotIds = append(slotIds, sid)
	}
	slices.Sort(slotIds)

	// See SlotCreateActionSome: computing the maximum once and incrementing it
	// yields the same index sequence as recomputing it per slot, and the
	// collected mappings are written in ascending slot order in one batch.
	nextIndex := ctx.maxSlotActionIndex() + 1
	changed := make([]*models.SlotMapping, 0, len(slotIds))
	for _, sid := range slotIds {
		m, err := ctx.getSlotMapping(sid)
		if err != nil {
			s.markSlotsDirty(changed)
			return nil, err
		}

		m.Action.State = models.ActionPending
		m.Action.Index = nextIndex
		nextIndex++
		m.Action.TargetId = plans[sid]
		changed = append(changed, m)
	}
	if err := s.storeUpdateSlotMappings(changed); err != nil {
		return nil, err
	}
	return plans, nil
}
