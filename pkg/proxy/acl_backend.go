// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"math/bits"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	redisutils "github.com/CodisLabs/codis/pkg/utils/redis"
)

type RedisAuthIdentity = redisutils.RedisAuthIdentity

// SLOTSMAPPING 只在 Proxy 注册。借用后端同义的拓扑查询权限，
// 仅用于 DRYRUN，不向后端执行 CLUSTER SLOTS，也不改变原始请求。
var slotsMappingACLCommand = []*redis.Resp{
	redis.NewBulkBytes([]byte("CLUSTER")), redis.NewBulkBytes([]byte("SLOTS")),
}

func (s *Router) aclDryRunLocal(r *Request) error {
	if r == nil || r.ACLIdentity == nil {
		return nil
	}
	return s.aclDryRunAny(r)
}

func (s *Router) aclDryRunKey(r *Request, key []byte) error {
	if r == nil || r.ACLIdentity == nil {
		return nil
	}
	slot := int(Hash(key) % MaxSlotNum)
	if slot < 0 || slot >= MaxSlotNum {
		return ErrInvalidSlotId
	}
	return s.aclDryRunSlot(r, &s.slots[slot])
}

func (s *Router) aclDryRunAny(r *Request) error {
	// 本地命令没有绑定的 key。轮转起点，跳过锁定槽，优先选稳定且
	// 可服务的主库。没有更好的候选时，保留原有建连、排队语义。
	start := s.acl.nextProbe.Add(1) - 1
	var fallback *Slot
	for offset := range uint32(MaxSlotNum) {
		// 反转低 10 位，让连续划分到不同组的槽在一轮探测中交错出现。
		id := bits.Reverse32(start+offset) >> bits.LeadingZeros32(MaxSlotNum-1)
		slot := &s.slots[id]
		st := slot.state.Load()
		if st.locked || st.backendBC == nil {
			continue
		}
		st, stripe, ok := slot.tryAcquireRoutingSnapshot(r)
		if !ok {
			continue
		}
		bc := st.backendBC
		if bc == nil {
			stripe.inflight.Add(-1)
			continue
		}
		if st.migrateBC != nil || !bc.readyForACLProbe(r) {
			stripe.inflight.Add(-1)
			if fallback == nil {
				fallback = slot
			}
			continue
		}
		if offset != 0 {
			s.acl.nextProbe.CompareAndSwap(start+1, start+offset+1)
		}
		return aclDryRunAcquired(r, bc, stripe)
	}
	if fallback != nil {
		if st, stripe, ok := fallback.tryAcquireRoutingSnapshot(r); ok {
			return aclDryRunAcquired(r, st.backendBC, stripe)
		}
	}
	return ErrSlotIsNotReady
}

func (bc *sharedBackendConn) readyForACLProbe(r *Request) bool {
	// 尚未使用的 DB 可正常惰性建连。已初始化的连接优先选在线且队列未满的。
	if bc.conns[r.Database].Load() == nil {
		return true
	}
	conn := bc.BackendConn(r.Database, r.Seed16(), false)
	return conn != nil && !conn.queue.full()
}

func (s *Router) aclDryRunSlot(r *Request, slot *Slot) error {
	st, stripe := slot.acquireRoutingSnapshot(r)
	if st == nil {
		return errSlotLocked
	}
	return aclDryRunAcquired(r, st.backendBC, stripe)
}

func aclDryRunAcquired(r *Request, backend *sharedBackendConn, stripe *slotStripe) error {
	defer stripe.inflight.Add(-1)

	multi := r.Multi
	if r.OpStr == "SLOTSMAPPING" {
		multi = slotsMappingACLCommand
	}
	resp, err := aclDryRunOnBackend(backend, r.Database, r.Seed16(), r.ACLIdentity.Username, multi)
	if err != nil {
		return err
	}
	if resp != nil {
		r.Resp = resp
	}
	return nil
}

func aclDryRunOnBackend(bc *sharedBackendConn, database int32, seed uint, username string, multi []*redis.Resp) (*redis.Resp, error) {
	return (&forwardHelper{}).aclDryRunOnBackend(bc, database, seed, username, multi)
}
