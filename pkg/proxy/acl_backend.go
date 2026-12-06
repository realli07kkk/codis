// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	redisutils "github.com/CodisLabs/codis/pkg/utils/redis"
)

type RedisAuthIdentity = redisutils.RedisAuthIdentity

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
	for i := range s.slots {
		if s.slots[i].state.Load().backendBC != nil {
			return s.aclDryRunSlot(r, &s.slots[i])
		}
	}
	return ErrSlotIsNotReady
}

func (s *Router) aclDryRunSlot(r *Request, slot *Slot) error {
	// Account the dry-run on the routing stripe so a concurrent fillSlot
	// cannot release the backend connection while the probe is in flight.
	st, stripe := slot.acquireRoutingSnapshot(r)
	defer stripe.inflight.Add(-1)

	resp, err := aclDryRunOnBackend(st.backendBC, r.Database, r.Seed16(), r.ACLIdentity.Username, r.Multi)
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
