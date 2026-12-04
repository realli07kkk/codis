// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
	"github.com/CodisLabs/codis/pkg/utils/redis"
	"github.com/CodisLabs/codis/pkg/utils/sync2/atomic2"
)

const MaxSlotNum = models.MaxSlotNum

type Router struct {
	mu sync.RWMutex

	pool struct {
		primary *sharedBackendConnPool
		replica *sharedBackendConnPool
	}
	userPools struct {
		mu      sync.Mutex
		primary map[userBackendPoolKey]*sharedBackendConnPool
		replica map[userBackendPoolKey]*sharedBackendConnPool
	}
	slots                [MaxSlotNum]Slot
	slotVersions         [MaxSlotNum]atomic2.Int64
	hotKeyCache          *HotKeyCache
	hotKeyCacheBroadcast *hotKeyCacheBroadcastReporter
	clusterNodes         *clusterNodesProvider
	qpsLimiter           *QPSLimiter
	mirror               *mirrorSink
	acl                  struct {
		mu       sync.RWMutex
		snapshot *ACLSnapshot
	}

	config *Config
	online bool
	closed bool
}

func NewRouter(config *Config) *Router {
	s := &Router{config: config}
	s.pool.primary = newSharedBackendConnPool(config, config.BackendPrimaryParallel, config.BackendAuthIdentity())
	s.pool.replica = newSharedBackendConnPool(config, config.BackendReplicaParallel, config.BackendAuthIdentity())
	s.userPools.primary = make(map[userBackendPoolKey]*sharedBackendConnPool)
	s.userPools.replica = make(map[userBackendPoolKey]*sharedBackendConnPool)
	s.hotKeyCache = newHotKeyCache(config)
	s.hotKeyCacheBroadcast = newHotKeyCacheBroadcastReporter(config, s.hotKeyCache)
	s.clusterNodes = newClusterNodesProvider(config, nil, nil)
	s.qpsLimiter = newQPSLimiter(config.ProxyQPSLimit)
	// The mirror sink is constructed without dialing; Router.Start brings the
	// db-0 connection up so unit tests and unmanaged proxies never connect.
	s.mirror = newMirrorSink(config)
	for i := range s.slots {
		s.slots[i].router = s
		s.slots[i].id = i
		s.slots[i].method = &forwardSync{}
	}
	return s
}

func (s *Router) Start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.online = true
	if s.clusterNodes != nil {
		s.clusterNodes.Start()
	}
	if s.mirror != nil {
		s.mirror.Start()
	}
}

func (s *Router) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	if s.clusterNodes != nil {
		s.clusterNodes.Close()
	}
	if s.hotKeyCacheBroadcast != nil {
		s.hotKeyCacheBroadcast.Close()
	}
	if s.mirror != nil {
		// Bounded: the sink closes its sockets and waits for its own
		// pump/reader goroutines only, and never calls back into the router.
		s.mirror.Close()
	}

	for i := range s.slots {
		s.fillSlot(&models.Slot{Id: i}, false, nil)
	}
}

func (s *Router) GetSlots() []*models.Slot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	slots := make([]*models.Slot, MaxSlotNum)
	for i := range s.slots {
		slots[i] = s.slots[i].snapshot()
	}
	return slots
}

func (s *Router) GetSlot(id int) *models.Slot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if id < 0 || id >= MaxSlotNum {
		return nil
	}
	slot := &s.slots[id]
	return slot.snapshot()
}

func (s *Router) HasSwitched() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.slots {
		if s.slots[i].switched {
			return true
		}
	}
	return false
}

func (s *Router) SetACL(acl *models.ACL) error {
	s.acl.mu.Lock()
	old := s.acl.snapshot
	s.acl.snapshot = NewACLSnapshot(acl)
	next := s.acl.snapshot
	s.acl.mu.Unlock()

	if old == nil || old.Revision != next.Revision || old.Enabled != next.Enabled {
		if next.Enabled {
			clientSessions.markACLStale(s.config, next.Revision)
		} else {
			clientSessions.clearACLAuthorization(s.config)
		}
		s.closeUserBackendPools()
	}
	return nil
}

func (s *Router) ACLSnapshot() *ACLSnapshot {
	s.acl.mu.RLock()
	defer s.acl.mu.RUnlock()
	return s.acl.snapshot
}

func (s *Router) aclAuthEnabled() bool {
	if !s.config.CodisACLEnabled {
		return false
	}
	snapshot := s.ACLSnapshot()
	return snapshot != nil && snapshot.Enabled
}

var (
	ErrClosedRouter  = errors.New("use of closed router")
	ErrInvalidSlotId = errors.New("use of invalid slot id")
	ErrInvalidMethod = errors.New("use of invalid forwarder method")
)

type userBackendPoolKey struct {
	username       string
	credentialHash string
	revision       int64
}

func userBackendKey(identity *SessionACLIdentity) userBackendPoolKey {
	if identity == nil {
		return userBackendPoolKey{}
	}
	return userBackendPoolKey{
		username:       identity.Username,
		credentialHash: identity.CredentialHash,
		revision:       identity.Revision,
	}
}

func (s *Router) userBackendConn(addr string, database int32, seed uint, replica bool, identity *SessionACLIdentity, must bool) *BackendConn {
	if identity == nil {
		return nil
	}
	pool := s.userBackendPool(replica, identity)
	if pool == nil {
		return nil
	}
	bc := pool.GetOrCreate(addr)
	if bc == nil {
		return nil
	}
	return bc.BackendConn(database, seed, must)
}

func (s *Router) userBackendPool(replica bool, identity *SessionACLIdentity) *sharedBackendConnPool {
	key := userBackendKey(identity)
	s.userPools.mu.Lock()
	defer s.userPools.mu.Unlock()
	if !s.aclIdentityCurrent(identity) {
		return nil
	}

	pools := s.userPools.primary
	parallel := s.config.BackendPrimaryParallel
	if replica {
		pools = s.userPools.replica
		parallel = s.config.BackendReplicaParallel
	}
	if pool := pools[key]; pool != nil {
		return pool
	}
	auth := RedisAuthIdentity{
		Username: identity.Username,
		Password: string(identity.Password),
	}
	pool := newSharedBackendConnPool(s.config, parallel, auth)
	pools[key] = pool
	return pool
}

func (s *Router) aclIdentityCurrent(identity *SessionACLIdentity) bool {
	if identity == nil || !s.config.CodisACLEnabled {
		return false
	}
	snapshot := s.ACLSnapshot()
	return snapshot != nil && snapshot.Enabled && snapshot.Revision == identity.Revision
}

func (s *Router) closeUserBackendPools() {
	s.userPools.mu.Lock()
	defer s.userPools.mu.Unlock()
	for key, pool := range s.userPools.primary {
		pool.Close()
		delete(s.userPools.primary, key)
	}
	for key, pool := range s.userPools.replica {
		pool.Close()
		delete(s.userPools.replica, key)
	}
}

func (s *Router) FillSlot(m *models.Slot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosedRouter
	}
	if m.Id < 0 || m.Id >= MaxSlotNum {
		return ErrInvalidSlotId
	}
	var method forwardMethod
	switch m.ForwardMethod {
	default:
		return ErrInvalidMethod
	case models.ForwardSync:
		method = &forwardSync{}
	case models.ForwardSemiAsync:
		method = &forwardSemiAsync{}
	}
	s.fillSlot(m, false, method)
	return nil
}

func (s *Router) KeepAlive() error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ErrClosedRouter
	}
	s.pool.primary.KeepAlive()
	s.pool.replica.KeepAlive()
	return nil
}

func (s *Router) isOnline() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.online && !s.closed
}

func (s *Router) dispatch(r *Request) error {
	hkey := getHashKey(r.Multi, r.OpStr)
	return s.dispatchByHashKey(r, hkey)
}

func (s *Router) dispatchByHashKey(r *Request, hkey []byte) error {
	var id = Hash(hkey) % MaxSlotNum
	slot := &s.slots[id]
	err := slot.forward(r, hkey)
	if err == nil {
		r.mirrorRouted = true
	}
	return err
}

func (s *Router) dispatchSlot(r *Request, id int) error {
	if id < 0 || id >= MaxSlotNum {
		return ErrInvalidSlotId
	}
	slot := &s.slots[id]
	err := slot.forward(r, nil)
	if err == nil {
		r.mirrorRouted = true
	}
	return err
}

func (s *Router) dispatchAddr(r *Request, addr string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if pool := s.pool.primary.Get(addr); pool != nil {
		if r.ACLIdentity != nil {
			if bc := s.userBackendConn(addr, r.Database, r.Seed16(), false, r.ACLIdentity, true); bc != nil {
				bc.PushBack(r)
				r.mirrorRouted = true
				return true
			}
		} else if bc := pool.BackendConn(r.Database, r.Seed16(), false); bc != nil {
			bc.PushBack(r)
			r.mirrorRouted = true
			return true
		}
	}
	if pool := s.pool.replica.Get(addr); pool != nil {
		if r.ACLIdentity != nil {
			if bc := s.userBackendConn(addr, r.Database, r.Seed16(), true, r.ACLIdentity, true); bc != nil {
				bc.PushBack(r)
				r.mirrorRouted = true
				return true
			}
		} else if bc := pool.BackendConn(r.Database, r.Seed16(), false); bc != nil {
			bc.PushBack(r)
			r.mirrorRouted = true
			return true
		}
	}
	return false
}

func (s *Router) fillSlot(m *models.Slot, switched bool, method forwardMethod) {
	slot := &s.slots[m.Id]
	slot.blockAndWait()
	s.hotKeyCacheInvalidateSlot(m.Id)

	slot.backend.bc.Release()
	slot.backend.bc = nil
	slot.backend.id = 0
	slot.migrate.bc.Release()
	slot.migrate.bc = nil
	slot.migrate.id = 0
	for i := range slot.replicaGroups {
		for _, bc := range slot.replicaGroups[i] {
			bc.Release()
		}
	}
	slot.replicaGroups = nil

	slot.switched = switched

	if addr := m.BackendAddr; len(addr) != 0 {
		slot.backend.bc = s.pool.primary.Retain(addr)
		slot.backend.id = m.BackendAddrGroupId
		if s.mirror != nil {
			s.mirror.noteBackendAddr(addr)
		}
	}
	if from := m.MigrateFrom; len(from) != 0 {
		slot.migrate.bc = s.pool.primary.Retain(from)
		slot.migrate.id = m.MigrateFromGroupId
		if s.mirror != nil {
			s.mirror.noteBackendAddr(from)
		}
	}
	if !s.config.BackendPrimaryOnly {
		for i := range m.ReplicaGroups {
			var group []*sharedBackendConn
			for _, addr := range m.ReplicaGroups[i] {
				group = append(group, s.pool.replica.Retain(addr))
				if s.mirror != nil {
					s.mirror.noteBackendAddr(addr)
				}
			}
			if len(group) == 0 {
				continue
			}
			slot.replicaGroups = append(slot.replicaGroups, group)
		}
	}
	if method != nil {
		slot.method = method
	}

	if !m.Locked {
		slot.unblock()
	}
	if !s.closed {
		if slot.migrate.bc != nil {
			if switched {
				log.Warnf("fill slot %04d, backend.addr = %s, migrate.from = %s, locked = %t, +switched",
					slot.id, slot.backend.bc.Addr(), slot.migrate.bc.Addr(), slot.lock.hold)
			} else {
				log.Warnf("fill slot %04d, backend.addr = %s, migrate.from = %s, locked = %t",
					slot.id, slot.backend.bc.Addr(), slot.migrate.bc.Addr(), slot.lock.hold)
			}
		} else {
			if switched {
				log.Warnf("fill slot %04d, backend.addr = %s, locked = %t, +switched",
					slot.id, slot.backend.bc.Addr(), slot.lock.hold)
			} else {
				log.Warnf("fill slot %04d, backend.addr = %s, locked = %t",
					slot.id, slot.backend.bc.Addr(), slot.lock.hold)
			}
		}
	}
}

func (s *Router) SwitchMasters(masters map[int]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosedRouter
	}
	cache := &redis.InfoCache{
		AuthIdentity: s.config.BackendAuthIdentity(), Timeout: time.Millisecond * 100,
	}
	for i := range s.slots {
		s.trySwitchMaster(i, masters, cache)
	}
	return nil
}

func (s *Router) trySwitchMaster(id int, masters map[int]string, cache *redis.InfoCache) {
	var switched bool
	var m = s.slots[id].snapshot()

	hasSameRunId := func(addr1, addr2 string) bool {
		if addr1 != addr2 {
			rid1 := cache.GetRunId(addr1)
			rid2 := cache.GetRunId(addr2)
			return rid1 != "" && rid1 == rid2
		}
		return true
	}

	if addr := masters[m.BackendAddrGroupId]; addr != "" {
		if !hasSameRunId(addr, m.BackendAddr) {
			m.BackendAddr, switched = addr, true
		}
	}
	if addr := masters[m.MigrateFromGroupId]; addr != "" {
		if !hasSameRunId(addr, m.MigrateFrom) {
			m.MigrateFrom, switched = addr, true
		}
	}
	if switched {
		s.fillSlot(m, true, nil)
	}
}
