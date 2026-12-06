// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/assert"
)

// legacyAssignActionIndexes replays the pre-optimization behavior of the batch
// slot-action creation loops: for every slot in order, recompute the maximum
// action index over all slots whose action state is not ActionNothing, then
// assign max+1. It is the reference oracle for the "compute once, then
// increment" optimization.
func legacyAssignActionIndexes(slots []models.SlotMapping, order []int, targetOf func(sid int) int) {
	for _, sid := range order {
		var maxIndex int
		for _, m := range slots {
			if m.Action.State != models.ActionNothing {
				maxIndex = max(maxIndex, m.Action.Index)
			}
		}
		slots[sid].Action.State = models.ActionPending
		slots[sid].Action.Index = maxIndex + 1
		slots[sid].Action.TargetId = targetOf(sid)
	}
}

func snapshotSlots(t *testing.T, topom *Topom) []models.SlotMapping {
	t.Helper()
	ctx, err := topom.newContext()
	assert.MustNoError(t, err)
	assert.Must(t, len(ctx.slots) == MaxSlotNum)

	snapshot := make([]models.SlotMapping, len(ctx.slots))
	for i, m := range ctx.slots {
		snapshot[i] = *m
	}
	return snapshot
}

func assertActionIndexesMatchLegacy(t *testing.T, topom *Topom, legacy []models.SlotMapping, order []int) {
	t.Helper()
	for _, sid := range order {
		m := getSlotMapping(t, topom, sid)
		assert.Must(t, m.Action.State == legacy[sid].Action.State)
		assert.Must(t, m.Action.Index == legacy[sid].Action.Index)
		assert.Must(t, m.Action.TargetId == legacy[sid].Action.TargetId)
	}
}

func TestSlotCreateActionRangeIndexesMatchLegacyRecompute(t *testing.T) {
	topom := openTopom(t)
	defer topom.Close()

	const gid = 200
	contextCreateGroup(t, topom, &models.Group{Id: gid, Servers: []*models.GroupServer{
		{Addr: "server"},
	}})

	// Pre-existing actions with non-contiguous indexes pin a non-trivial base.
	seed := func(sid, index int) {
		m := &models.SlotMapping{Id: sid}
		m.Action.State = models.ActionPending
		m.Action.Index = index
		m.Action.TargetId = gid
		contextUpdateSlotMapping(t, topom, m)
	}
	seed(0, 7)
	seed(5, 42)

	const beg, end = 10, 600

	// SlotsRebalance/SlotCreateActionRange mutate the cached slot mappings in
	// place, so capture the pre-call state first.
	before := snapshotSlots(t, topom)

	assert.MustNoError(t, topom.SlotCreateActionRange(beg, end, gid, false))

	order := make([]int, 0, end-beg+1)
	for sid := beg; sid <= end; sid++ {
		order = append(order, sid)
	}
	legacyAssignActionIndexes(before, order, func(int) int { return gid })

	assertActionIndexesMatchLegacy(t, topom, before, order)

	// The assigned indexes must be strictly increasing in ascending slot order.
	prev := 0
	for _, sid := range order {
		m := getSlotMapping(t, topom, sid)
		assert.Must(t, m.Action.State == models.ActionPending)
		assert.Must(t, m.Action.Index > prev)
		prev = m.Action.Index
	}
}

func TestSlotsRebalanceIndexesMatchLegacyRecompute(t *testing.T) {
	topom := openTopom(t)
	defer topom.Close()

	g1 := &models.Group{Id: 100, Servers: []*models.GroupServer{{Addr: "server1"}}}
	contextCreateGroup(t, topom, g1)
	g2 := &models.Group{Id: 200, Servers: []*models.GroupServer{{Addr: "server2"}}}
	contextCreateGroup(t, topom, g2)

	// A dry run does not mutate any slot, so it yields the plan the confirmed
	// run executes, over the same slot state.
	plans, err := topom.SlotsRebalance(false)
	assert.MustNoError(t, err)
	assert.Must(t, len(plans) > 1)

	order := make([]int, 0, len(plans))
	for sid := range plans {
		order = append(order, sid)
	}
	// SlotsRebalance writes in ascending slot id order.
	for i := 1; i < len(order); i++ {
		for j := i; j > 0 && order[j] < order[j-1]; j-- {
			order[j], order[j-1] = order[j-1], order[j]
		}
	}

	before := snapshotSlots(t, topom)
	legacyAssignActionIndexes(before, order, func(sid int) int { return plans[sid] })

	confirmed, err := topom.SlotsRebalance(true)
	assert.MustNoError(t, err)
	assert.Must(t, len(confirmed) == len(plans))

	assertActionIndexesMatchLegacy(t, topom, before, order)
}

func BenchmarkSlotActionIndexSequence(b *testing.B) {
	base := make([]models.SlotMapping, MaxSlotNum)
	for i := range base {
		base[i].Id = i
		if i%97 == 0 {
			base[i].Action.State = models.ActionPending
			base[i].Action.Index = i
		}
	}
	order := make([]int, 0, MaxSlotNum)
	for i := 0; i < MaxSlotNum; i++ {
		order = append(order, i)
	}
	slots := make([]models.SlotMapping, MaxSlotNum)

	b.Run("legacy-recompute-per-slot", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			copy(slots, base)
			legacyAssignActionIndexes(slots, order, func(int) int { return 1 })
		}
	})
	b.Run("compute-once-then-increment", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			copy(slots, base)
			var maxIndex int
			for _, m := range slots {
				if m.Action.State != models.ActionNothing {
					maxIndex = max(maxIndex, m.Action.Index)
				}
			}
			next := maxIndex + 1
			for _, sid := range order {
				slots[sid].Action.State = models.ActionPending
				slots[sid].Action.Index = next
				next++
			}
		}
	})
}
