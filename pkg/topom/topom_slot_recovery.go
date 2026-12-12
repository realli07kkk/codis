package topom

import (
	"encoding/json"
	"slices"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

// 仅保存需核对的槽号。每次下发都从当前拓扑重新计算，不能重放旧路由。
// 以下操作均持有 mu，涉及下发的写操作还持有 topoWriteMu。
func (s *Topom) loadPendingSlots() error {
	data, err := s.store.Client().Read(models.PendingSlotsPath(s.config.ProductName), false)
	if err != nil {
		return err
	}
	var ids []int
	if data != nil {
		if err := json.Unmarshal(data, &ids); err != nil {
			return errors.Errorf("invalid pending slots: %w", err)
		}
		for _, sid := range ids {
			if sid < 0 || sid >= MaxSlotNum {
				return errors.Errorf("invalid pending slot %d", sid)
			}
		}
	}
	s.pendingSlots = ids
	s.pendingSlotCount.Store(int64(len(ids)))
	return nil
}

func (s *Topom) assignAndSync(ctx *context, slots []*models.SlotMapping) error {
	if len(slots) == 0 {
		return nil
	}
	if len(ctx.proxy) == 0 && len(s.pendingSlots) == 0 {
		return s.storeUpdateSlotMappings(slots)
	}
	ids := slices.Clone(s.pendingSlots)
	for _, m := range slots {
		ids = append(ids, m.Id)
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	b, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	if err := s.store.Client().Update(models.PendingSlotsPath(s.config.ProductName), b); err != nil {
		return errors.Errorf("record pending slots: %w", err)
	}
	s.pendingSlots = ids
	s.pendingSlotCount.Store(int64(len(ids)))
	if err := s.storeUpdateSlotMappings(slots); err != nil {
		// 先使旧批次的条件失效，再回读、补发实际已提交的映射。
		s.slotBatchUncertain = true
		return err
	}
	return s.syncPendingSlots(ctx)
}

func (s *Topom) syncPendingSlots(ctx *context) error {
	if len(s.pendingSlots) == 0 {
		return nil
	}
	batch := make([]*models.SlotMapping, 0, len(s.pendingSlots))
	for _, id := range s.pendingSlots {
		batch = append(batch, ctx.slots[id])
	}
	if err := s.resyncSlotMappings(ctx, batch...); err != nil {
		return err
	}
	if err := s.store.Client().Delete(models.PendingSlotsPath(s.config.ProductName)); err != nil {
		return err
	}
	s.pendingSlots = nil
	s.pendingSlotCount.Store(0)
	return nil
}

func (s *Topom) retryPendingSlots() {
	if s.pendingSlotCount.Load() == 0 {
		return
	}
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || len(s.pendingSlots) == 0 {
		return
	}
	ctx, err := s.newContext()
	if err == nil {
		err = s.syncPendingSlots(ctx)
	}
	if err != nil {
		log.WarnErrorf(err, "reconcile %d pending slots", len(s.pendingSlots))
	}
}

// 按数量选择的操作仅在失败窗口保留原始槽号。相同参数续做时，
// 已开始或已完成的槽也计入原请求，不能再挑选其他槽补足数量。
type slotSelection struct {
	From  int   `json:"from"`
	To    int   `json:"to"`
	Count int   `json:"count"`
	Slots []int `json:"slots"`
}

func (s *Topom) selectActionSlots(ctx *context, from, to, count int) ([]int, error) {
	key := models.SlotSelectionPath(s.config.ProductName)
	raw, err := s.store.Client().Read(key, false)
	if err != nil {
		return nil, err
	}
	if raw != nil {
		var saved slotSelection
		if err := json.Unmarshal(raw, &saved); err != nil {
			return nil, errors.Errorf("invalid create-some selection: %w", err)
		}
		if saved.From != from || saved.To != to || saved.Count != count {
			return nil, errors.Errorf("unfinished create-some from=%d to=%d count=%d: resume this request first", saved.From, saved.To, saved.Count)
		}
		var pending []int
		for _, id := range saved.Slots {
			m, e := ctx.getSlotMapping(id)
			if e != nil {
				return nil, e
			}
			switch {
			case m.GroupId == from && m.Action.State == models.ActionNothing:
				pending = append(pending, id)
			case m.GroupId == from && m.Action.TargetId == to, m.GroupId == to:
			default:
				return nil, errors.Errorf("create-some slot %d changed during recovery", id)
			}
		}
		return pending, nil
	}
	var pending []int
	for _, m := range ctx.slots {
		if len(pending) >= count {
			break
		}
		if m.Action.State == models.ActionNothing && m.GroupId == from && m.GroupId != to {
			pending = append(pending, m.Id)
		}
	}
	if len(pending) == 0 {
		return nil, nil
	}
	data, err := json.Marshal(slotSelection{from, to, count, pending})
	if err != nil {
		return nil, err
	}
	if err := s.store.Client().Create(key, data); err != nil {
		return nil, err
	}
	return pending, nil
}
