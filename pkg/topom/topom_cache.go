// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

func (s *Topom) dirtySlotsCache(sid int) {
	s.cache.hooks.PushBack(func() {
		if s.cache.slots != nil {
			s.cache.slots[sid] = nil
		}
	})
}

func (s *Topom) dirtyGroupCache(gid int) {
	s.cache.hooks.PushBack(func() {
		if s.cache.group != nil {
			s.cache.group[gid] = nil
		}
	})
}

func (s *Topom) dirtyProxyCache(token string) {
	s.cache.hooks.PushBack(func() {
		if s.cache.proxy != nil {
			s.cache.proxy[token] = nil
		}
	})
}

func (s *Topom) dirtySentinelCache() {
	s.cache.hooks.PushBack(func() {
		s.cache.sentinel = nil
	})
}

func (s *Topom) dirtyACLCache() {
	s.cache.hooks.PushBack(func() {
		s.cache.acl = nil
	})
}

func (s *Topom) dirtyProxyQPSLimitCache() {
	s.cache.hooks.PushBack(func() {
		s.cache.proxyQPSLimit = nil
	})
}

func (s *Topom) dirtyCacheAll() {
	s.cache.hooks.PushBack(func() {
		s.cache.slots = nil
		s.cache.group = nil
		s.cache.proxy = nil
		s.cache.sentinel = nil
		s.cache.acl = nil
		s.cache.proxyQPSLimit = nil
	})
}

// refillCache resolves every dirty cache entry from the coordinator. It reports
// whether it actually reloaded anything, which is exactly when the published
// read snapshot has to be rebuilt.
func (s *Topom) refillCache() (bool, error) {
	changed := s.cacheNeedsRefill()
	for i := s.cache.hooks.Len(); i != 0; i-- {
		e := s.cache.hooks.Front()
		s.cache.hooks.Remove(e).(func())()
	}
	if slots, err := s.refillCacheSlots(s.cache.slots); err != nil {
		log.ErrorErrorf(err, "store: load slots failed")
		return changed, errors.Errorf("store: load slots failed")
	} else {
		s.cache.slots = slots
	}
	if group, err := s.refillCacheGroup(s.cache.group); err != nil {
		log.ErrorErrorf(err, "store: load group failed")
		return changed, errors.Errorf("store: load group failed")
	} else {
		s.cache.group = group
	}
	if proxy, err := s.refillCacheProxy(s.cache.proxy); err != nil {
		log.ErrorErrorf(err, "store: load proxy failed")
		return changed, errors.Errorf("store: load proxy failed")
	} else {
		s.cache.proxy = proxy
	}
	if sentinel, err := s.refillCacheSentinel(s.cache.sentinel); err != nil {
		log.ErrorErrorf(err, "store: load sentinel failed")
		return changed, errors.Errorf("store: load sentinel failed")
	} else {
		s.cache.sentinel = sentinel
	}
	if acl, err := s.refillCacheACL(s.cache.acl); err != nil {
		log.ErrorErrorf(err, "store: load acl failed")
		return changed, errors.Errorf("store: load acl failed")
	} else {
		s.cache.acl = acl
	}
	if config, err := s.refillCacheProxyQPSLimit(s.cache.proxyQPSLimit); err != nil {
		log.ErrorErrorf(err, "store: load proxy qps limit failed")
		return changed, errors.Errorf("store: load proxy qps limit failed")
	} else {
		s.cache.proxyQPSLimit = config
	}
	return changed, nil
}

// cacheNeedsRefill reports whether refillCache has work to do: queued dirty
// hooks, a cache part that was never loaded, or a dirty (nil) entry.
func (s *Topom) cacheNeedsRefill() bool {
	if s.cache.hooks.Len() != 0 {
		return true
	}
	if s.cache.slots == nil || s.cache.group == nil || s.cache.proxy == nil ||
		s.cache.sentinel == nil || s.cache.acl == nil || s.cache.proxyQPSLimit == nil {
		return true
	}
	for _, m := range s.cache.slots {
		if m == nil {
			return true
		}
	}
	for _, g := range s.cache.group {
		if g == nil {
			return true
		}
	}
	for _, p := range s.cache.proxy {
		if p == nil {
			return true
		}
	}
	return false
}

func (s *Topom) refillCacheSlots(slots []*models.SlotMapping) ([]*models.SlotMapping, error) {
	if slots == nil {
		return s.store.SlotMappings()
	}
	if err := s.store.LoadSlotMappingsInto(slots); err != nil {
		return nil, err
	}
	return slots, nil
}

func (s *Topom) refillCacheGroup(group map[int]*models.Group) (map[int]*models.Group, error) {
	if group == nil {
		return s.store.ListGroup()
	}
	if err := s.store.LoadGroupsInto(group); err != nil {
		return nil, err
	}
	return group, nil
}

func (s *Topom) refillCacheProxy(proxy map[string]*models.Proxy) (map[string]*models.Proxy, error) {
	if proxy == nil {
		return s.store.ListProxy()
	}
	if err := s.store.LoadProxiesInto(proxy); err != nil {
		return nil, err
	}
	return proxy, nil
}

func (s *Topom) refillCacheSentinel(sentinel *models.Sentinel) (*models.Sentinel, error) {
	if sentinel != nil {
		return sentinel, nil
	}
	p, err := s.store.LoadSentinel(false)
	if err != nil {
		return nil, err
	}
	if p != nil {
		return p, nil
	}
	return &models.Sentinel{}, nil
}

func (s *Topom) refillCacheACL(acl *models.ACL) (*models.ACL, error) {
	if acl != nil {
		return acl, nil
	}
	p, err := s.store.LoadACL(false)
	if err != nil {
		return nil, err
	}
	if p != nil {
		return p, nil
	}
	return &models.ACL{}, nil
}

func (s *Topom) refillCacheProxyQPSLimit(config *models.ProxyQPSLimit) (*models.ProxyQPSLimit, error) {
	if config != nil {
		return config, nil
	}
	p, err := s.store.LoadProxyQPSLimit(false)
	if err != nil {
		return nil, err
	}
	if p != nil {
		return p, nil
	}
	return &models.ProxyQPSLimit{}, nil
}

func (s *Topom) storeUpdateSlotMapping(m *models.SlotMapping) error {
	log.Warnf("update slot-[%d]:\n%s", m.Id, m.Encode())
	if err := s.store.UpdateSlotMapping(m); err != nil {
		log.ErrorErrorf(err, "store: update slot-[%d] failed", m.Id)
		return errors.Errorf("store: update slot-[%d] failed", m.Id)
	}
	s.cacheSlotMapping(m)
	s.publishTopoSnapshot()
	return nil
}

// cacheSlotMapping writes a committed slot mapping through to the local cache.
// Callers hold mu. The cache keeps its own copy so a later mutation of the
// caller's object cannot leak into the snapshot before it is committed.
func (s *Topom) cacheSlotMapping(m *models.SlotMapping) {
	if m == nil || m.Id < 0 || m.Id >= len(s.cache.slots) {
		return
	}
	if s.cache.slots[m.Id] != m {
		cp := *m
		s.cache.slots[m.Id] = &cp
	}
}

// markSlotsDirty reports every slot of a failed batch write as stale, so the
// next linearizable prefix re-read reconciles the local cache with whatever
// etcd actually committed.
func (s *Topom) markSlotsDirty(slots []*models.SlotMapping) {
	for _, m := range slots {
		s.dirtySlotsCache(m.Id)
	}
}

// storeUpdateSlotMappings writes the collected slot mappings in one batched
// call and only then reconciles the local cache: after every batch succeeds the
// new values are written through, so the next context does not re-read them;
// on any batch failure or unknown result nothing is written through and every
// involved slot is marked dirty instead, so a partially committed multi-batch
// write converges through a linearizable re-read. A failure here cannot name a
// single slot, because one transaction covers up to maxTxnOps of them.
func (s *Topom) storeUpdateSlotMappings(slots []*models.SlotMapping) error {
	if len(slots) == 0 {
		return nil
	}
	for _, m := range slots {
		log.Warnf("update slot-[%d]:\n%s", m.Id, m.Encode())
	}
	if err := s.store.UpdateSlotMappings(slots); err != nil {
		s.markSlotsDirty(slots)
		log.ErrorErrorf(err, "store: update slots failed")
		return errors.Errorf("store: update slots failed")
	}
	for _, m := range slots {
		if m.Id < 0 || m.Id >= len(s.cache.slots) {
			continue
		}
		if s.cache.slots[m.Id] != m {
			cp := *m
			s.cache.slots[m.Id] = &cp
		}
	}
	s.publishTopoSnapshot()
	return nil
}

// cacheGroup writes a committed group through to the local cache. Callers hold
// mu. A group that is not in the cache yet (it was just created) is added, so
// the published snapshot reflects the commit immediately.
func (s *Topom) cacheGroup(g *models.Group) {
	if g == nil || s.cache.group == nil {
		return
	}
	if s.cache.group[g.Id] != g {
		cp := *g
		s.cache.group[g.Id] = &cp
	}
}

func (s *Topom) forgetGroup(gid int) {
	if s.cache.group != nil {
		delete(s.cache.group, gid)
	}
}

// cacheProxy writes a committed proxy through to the local cache; a proxy that
// is not cached yet (it was just created) is added. Callers hold mu.
func (s *Topom) cacheProxy(p *models.Proxy) {
	if p == nil || s.cache.proxy == nil {
		return
	}
	if s.cache.proxy[p.Token] != p {
		cp := *p
		s.cache.proxy[p.Token] = &cp
	}
}

func (s *Topom) forgetProxy(token string) {
	if s.cache.proxy != nil {
		delete(s.cache.proxy, token)
	}
}

func (s *Topom) storeCreateGroup(g *models.Group) error {
	log.Warnf("create group-[%d]:\n%s", g.Id, g.Encode())
	if err := s.store.UpdateGroup(g); err != nil {
		log.ErrorErrorf(err, "store: create group-[%d] failed", g.Id)
		return errors.Errorf("store: create group-[%d] failed", g.Id)
	}
	s.cacheGroup(g)
	s.publishTopoSnapshot()
	return nil
}

func (s *Topom) storeUpdateGroup(g *models.Group) error {
	log.Warnf("update group-[%d]:\n%s", g.Id, g.Encode())
	if err := s.store.UpdateGroup(g); err != nil {
		log.ErrorErrorf(err, "store: update group-[%d] failed", g.Id)
		return errors.Errorf("store: update group-[%d] failed", g.Id)
	}
	s.cacheGroup(g)
	s.publishTopoSnapshot()
	return nil
}

func (s *Topom) storeRemoveGroup(g *models.Group) error {
	log.Warnf("remove group-[%d]:\n%s", g.Id, g.Encode())
	if err := s.store.DeleteGroup(g.Id); err != nil {
		log.ErrorErrorf(err, "store: remove group-[%d] failed", g.Id)
		return errors.Errorf("store: remove group-[%d] failed", g.Id)
	}
	s.forgetGroup(g.Id)
	s.publishTopoSnapshot()
	return nil
}

func (s *Topom) storeCreateProxy(p *models.Proxy) error {
	log.Warnf("create proxy-[%s]:\n%s", p.Token, p.Encode())
	if err := s.store.UpdateProxy(p); err != nil {
		log.ErrorErrorf(err, "store: create proxy-[%s] failed", p.Token)
		return errors.Errorf("store: create proxy-[%s] failed", p.Token)
	}
	s.cacheProxy(p)
	s.publishTopoSnapshot()
	return nil
}

func (s *Topom) storeUpdateProxy(p *models.Proxy) error {
	log.Warnf("update proxy-[%s]:\n%s", p.Token, p.Encode())
	if err := s.store.UpdateProxy(p); err != nil {
		log.ErrorErrorf(err, "store: update proxy-[%s] failed", p.Token)
		return errors.Errorf("store: update proxy-[%s] failed", p.Token)
	}
	s.cacheProxy(p)
	s.publishTopoSnapshot()
	return nil
}

func (s *Topom) storeRemoveProxy(p *models.Proxy) error {
	log.Warnf("remove proxy-[%s]:\n%s", p.Token, p.Encode())
	if err := s.store.DeleteProxy(p.Token); err != nil {
		log.ErrorErrorf(err, "store: remove proxy-[%s] failed", p.Token)
		return errors.Errorf("store: remove proxy-[%s] failed", p.Token)
	}
	s.forgetProxy(p.Token)
	s.publishTopoSnapshot()
	return nil
}

func (s *Topom) storeUpdateSentinel(p *models.Sentinel) error {
	log.Warnf("update sentinel:\n%s", p.Encode())
	if err := s.store.UpdateSentinel(p); err != nil {
		log.ErrorErrorf(err, "store: update sentinel failed")
		return errors.Errorf("store: update sentinel failed")
	}
	s.cache.sentinel = p
	s.publishTopoSnapshot()
	return nil
}

func (s *Topom) storeUpdateACL(acl *models.ACL) error {
	log.Warnf("update acl revision-[%d]", acl.Revision)
	if err := s.store.UpdateACL(acl); err != nil {
		log.ErrorErrorf(err, "store: update acl failed")
		return errors.Errorf("store: update acl failed")
	}
	// Write the new ACL through: the commit succeeded, and both GetACL and the
	// following proxy fan-out must see it without waiting for a refill.
	s.cache.acl = acl
	s.publishTopoSnapshot()
	return nil
}

func (s *Topom) storeUpdateProxyQPSLimit(config *models.ProxyQPSLimit) error {
	log.Warnf("update proxy qps limit revision-[%d], limit-[%d]", config.Revision, config.Limit)
	if err := s.store.UpdateProxyQPSLimit(config); err != nil {
		log.ErrorErrorf(err, "store: update proxy qps limit failed")
		return errors.Errorf("store: update proxy qps limit failed")
	}
	s.cache.proxyQPSLimit = config
	s.publishTopoSnapshot()
	return nil
}
