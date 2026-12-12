// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	proxyredis "github.com/CodisLabs/codis/pkg/proxy/redis"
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
		// mu serializes writers only; readers load the copy-on-write snapshot
		// without locking.
		mu       sync.Mutex
		snapshot atomic.Pointer[userPoolSnapshot]
	}
	slots        [MaxSlotNum]Slot
	slotVersions [MaxSlotNum]atomic2.Int64
	hotKeyCache  *HotKeyCache

	// proxyMaxEpoch is the highest Dashboard dispatch epoch (the /topom lock
	// CreateRevision of a Dashboard tenure) that has taken effect on any slot.
	// Once it is non-zero, a FillSlots carrying a lower epoch is rejected in
	// full as stale_epoch, and an unversioned FillSlots is rejected too. It is
	// only advanced by the versioned Dashboard path; the sentinel-driven
	// SwitchMasters path never changes it. Guarded by mu.
	proxyMaxEpoch int64

	// topoVersion is bumped under mu by every topology mutation that can change
	// the no-argument SLOTSMAPPING reply; slotsMappingCache is nilled in the
	// same critical section. See slotsMappingResponse / buildSlotsMapping.
	topoVersion       atomic.Uint64
	slotsMappingCache atomic.Pointer[slotsMappingCacheEntry]
	slotsMappingBuild sync.Mutex

	hotKeyCacheBroadcast *hotKeyCacheBroadcastReporter
	clusterNodes         *clusterNodesProvider
	qpsLimiter           *QPSLimiter
	mirror               *mirrorSink
	acl                  struct {
		mu        sync.Mutex
		snapshot  atomic.Pointer[ACLSnapshot]
		nextProbe atomic.Uint32
	}

	config *Config
	online bool
	closed bool
}

func NewRouter(config *Config) *Router {
	s := &Router{config: config}
	s.pool.primary = newSharedBackendConnPool(config, config.BackendPrimaryParallel, config.BackendAuthIdentity())
	s.pool.replica = newSharedBackendConnPool(config, config.BackendReplicaParallel, config.BackendAuthIdentity())
	s.userPools.snapshot.Store(newUserPoolSnapshot(nil, nil))
	s.hotKeyCache = newHotKeyCache(config)
	s.hotKeyCacheBroadcast = newHotKeyCacheBroadcastReporter(config, s.hotKeyCache)
	s.clusterNodes = newClusterNodesProvider(config, nil, nil)
	s.qpsLimiter = newQPSLimiter(config.ProxyQPSLimit)
	// The mirror sink is constructed without dialing; Router.Start brings the
	// db-0 connection up so unit tests and unmanaged proxies never connect.
	s.mirror = newMirrorSink(config)
	s.pool.primary.mirror = s.mirror
	s.pool.replica.mirror = s.mirror
	for i := range s.slots {
		s.slots[i].router = s
		s.slots[i].id = i
		s.slots[i].state.Store(&slotState{id: i, method: &forwardSync{}})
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

	// Closing resets every slot, so it invalidates every cached hot key. Fold
	// the 1024 per-slot invalidations into one bitmap scan instead of one
	// full-cache scan per slot.
	batch := s.hotKeyCacheBeginSlotsBatch()
	defer s.hotKeyCacheEndSlotsBatch(batch)
	for i := range s.slots {
		s.fillSlot(&models.Slot{Id: i}, false, nil)
	}
	s.acl.mu.Lock()
	s.acl.snapshot.Store(nil)
	s.closeUserBackendPools()
	s.acl.mu.Unlock()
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

// slotsMappingCacheEntry is an immutable snapshot of the no-argument
// SLOTSMAPPING reply: the *redis.Resp tree and its complete pre-encoded RESP2
// bytes. It is published once and must never be mutated afterwards.
type slotsMappingCacheEntry struct {
	version  uint64
	resp     *proxyredis.Resp
	rawBytes []byte
}

// bumpTopoVersion records a topology change. The caller must hold s.mu for
// writing; because every reader that publishes a rebuilt cache re-checks the
// version under s.mu, an in-flight rebuild based on the old topology can never
// write its stale result back once this returns.
func (s *Router) bumpTopoVersion() {
	s.topoVersion.Add(1)
	s.slotsMappingCache.Store(nil)
}

// slotsMappingResponse returns the cached full SLOTSMAPPING response for the
// current topology, rebuilding it on a cache miss.
func (s *Router) slotsMappingResponse() *slotsMappingCacheEntry {
	if e := s.slotsMappingCache.Load(); e != nil {
		return e
	}
	// 只串行化未命中的重建。等待者复用已发布的同版本结果，
	// 拓扑写入无需获取此锁，仍由 buildSlotsMapping 校验版本。
	s.slotsMappingBuild.Lock()
	defer s.slotsMappingBuild.Unlock()
	if e := s.slotsMappingCache.Load(); e != nil {
		return e
	}
	return s.buildSlotsMapping()
}

func (s *Router) buildSlotsMapping() *slotsMappingCacheEntry {
	// Snapshot slots and version under one read lock. fillSlot and
	// SwitchMasters mutate slots and bump topoVersion while holding the write
	// lock, so a version read here always matches the slots read here.
	s.mu.RLock()
	version := s.topoVersion.Load()
	slots := make([]*models.Slot, MaxSlotNum)
	for i := range s.slots {
		slots[i] = s.slots[i].snapshot()
	}
	s.mu.RUnlock()

	resp := marshalSlotsToResp(slots)
	entry := &slotsMappingCacheEntry{version: version, resp: resp}
	if raw, err := proxyredis.EncodeToBytes(resp); err == nil {
		entry.rawBytes = raw
	} else {
		log.WarnErrorf(err, "pre-encode SLOTSMAPPING resp failed, fall back to the encoder")
	}

	// Publish only if the topology is unchanged. The version check and the
	// store both run under s.mu, so no topology mutation can interleave
	// between them: stale backfill is impossible.
	s.mu.RLock()
	if s.topoVersion.Load() == version {
		s.slotsMappingCache.Store(entry)
	}
	s.mu.RUnlock()
	return entry
}

func (s *Router) HasSwitched() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range s.slots {
		if s.slots[i].state.Load().switched {
			return true
		}
	}
	return false
}

func (s *Router) SetACL(acl *models.ACL) error {
	// Copy-on-write: build the new immutable snapshot first, then publish it
	// with one atomic swap. Readers keep using the previous snapshot until the
	// swap and never block.
	next := NewACLSnapshot(acl)
	s.acl.mu.Lock()
	defer s.acl.mu.Unlock()
	old := s.acl.snapshot.Load()
	if next.Revision < 0 || old != nil && next.Revision < old.Revision {
		return errors.New("stale ACL revision")
	}
	if old != nil && old.Revision > 0 && next.Revision == old.Revision {
		if !reflect.DeepEqual(old, next) {
			return errors.New("conflicting ACL revision")
		}
		return nil
	}
	s.acl.snapshot.Store(next)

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
	return s.acl.snapshot.Load()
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

// Dispatch version rejections. The token before the first colon is the stable
// machine-readable prefix; the rest carries the offending values for logs.
//
// Recovery, as defined by the design doc §5 D4:
//
//  1. Protocol-level recovery (etcd snapshot restore / revision rollback).
//     (a) Fully isolate the old sender (stop/detach the old Dashboard);
//     (b) establish a tenure STRICTLY higher than every epoch the old sender
//     ever issued, by restoring the snapshot with --bump-revision so the new
//     /topom lock CreateRevision is above the old tenure ceiling;
//     (c) let the new-tenure Dashboard run a full FillSlots sync. This is a
//     protocol-level guarantee: any late request from the old tenure is
//     rejected with stale_epoch even after recovery.
//
//  2. Controlled Proxy restart (a separate operational fallback with a
//     different precondition). If the operator does NOT bump the revision and
//     instead restarts the Proxy to accept a lower recovery tenure (e.g. old
//     100 -> restored 80), the restarted Proxy no longer remembers 100. This is
//     safe ONLY under the operational precondition that the old sender and all
//     its in-flight requests have been fully isolated and drained; it is not
//     the same guarantee as path 1 and must never be treated as equivalent.
//
// The watermarks are never lowered or reset in place: keeping e.g. (100,10)
// can still be overwritten by an already-issued (100,11), and lowering it
// would let old high-version requests through. That is why there is no online
// force/override entry point.
const (
	errStaleEpochPrefix       = "stale_epoch"
	errStaleSeqPrefix         = "stale_seq"
	errDispatchConflictPrefix = "dispatch_conflict"
)

func staleEpochError(format string, args ...any) error {
	return errors.Errorf(errStaleEpochPrefix+": "+format, args...)
}

func staleSeqError(format string, args ...any) error {
	return errors.Errorf(errStaleSeqPrefix+": "+format, args...)
}

func dispatchConflictError(format string, args ...any) error {
	return errors.Errorf(errDispatchConflictPrefix+": "+format, args...)
}

type userBackendPoolKey struct {
	username       string
	credentialHash string
	revision       int64
}

// userPoolSnapshot is an immutable copy-on-write view of the ACL user backend
// pools. The maps are never mutated after publication: every change builds a
// new snapshot, which keeps the request path a lock-free map read.
type userPoolSnapshot struct {
	primary map[userBackendPoolKey]*sharedBackendConnPool
	replica map[userBackendPoolKey]*sharedBackendConnPool
}

func newUserPoolSnapshot(primary, replica map[userBackendPoolKey]*sharedBackendConnPool) *userPoolSnapshot {
	if primary == nil {
		primary = make(map[userBackendPoolKey]*sharedBackendConnPool)
	}
	if replica == nil {
		replica = make(map[userBackendPoolKey]*sharedBackendConnPool)
	}
	return &userPoolSnapshot{primary: primary, replica: replica}
}

func (s *userPoolSnapshot) pools(replica bool) map[userBackendPoolKey]*sharedBackendConnPool {
	if s == nil {
		return nil
	}
	if replica {
		return s.replica
	}
	return s.primary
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
	// Fast path: the snapshot and its maps are immutable, so no lock is
	// needed. The identity is still validated against the current ACL
	// revision because SetACL closes the pools of an outdated revision.
	if pool := s.userPools.snapshot.Load().pools(replica)[key]; pool != nil {
		if s.aclIdentityCurrent(identity) {
			return pool
		}
		return nil
	}

	s.userPools.mu.Lock()
	defer s.userPools.mu.Unlock()
	if !s.aclIdentityCurrent(identity) {
		return nil
	}

	cur := s.userPools.snapshot.Load()
	pools := cur.pools(replica)
	if pool := pools[key]; pool != nil {
		return pool
	}
	parallel := s.config.BackendPrimaryParallel
	if replica {
		parallel = s.config.BackendReplicaParallel
	}
	auth := RedisAuthIdentity{
		Username: identity.Username,
		Password: string(identity.Password),
	}
	pool := newSharedBackendConnPool(s.config, parallel, auth)
	pool.mirror = s.mirror

	next := make(map[userBackendPoolKey]*sharedBackendConnPool, len(pools)+1)
	for k, v := range pools {
		next[k] = v
	}
	next[key] = pool
	if replica {
		s.userPools.snapshot.Store(newUserPoolSnapshot(cur.primary, next))
	} else {
		s.userPools.snapshot.Store(newUserPoolSnapshot(next, cur.replica))
	}
	return pool
}

func (s *Router) aclIdentityCurrent(identity *SessionACLIdentity) bool {
	if identity == nil || !s.config.CodisACLEnabled {
		return false
	}
	snapshot := s.ACLSnapshot()
	return snapshot != nil && snapshot.Enabled && snapshot.Revision == identity.Revision
}

// 调用方持有路由写锁，整批槽切换完成后再回收，避免误关其他槽仍引用的地址。
func (s *Router) pruneUserBackendPools() {
	users := s.userPools.snapshot.Load()
	for _, replica := range []bool{false, true} {
		active := s.pool.primary
		if replica {
			active = s.pool.replica
		}
		for _, pool := range users.pools(replica) {
			pool.mu.Lock()
			for addr, bc := range pool.pool {
				if active.Get(addr) == nil {
					delete(pool.pool, addr)
					bc.closeAll()
				}
			}
			pool.mu.Unlock()
		}
	}
}

func (s *Router) closeUserBackendPools() {
	s.userPools.mu.Lock()
	old := s.userPools.snapshot.Swap(newUserPoolSnapshot(nil, nil))
	s.userPools.mu.Unlock()

	if old == nil {
		return
	}
	for _, pool := range old.primary {
		pool.Close()
	}
	for _, pool := range old.replica {
		pool.Close()
	}
}

func (s *Router) FillSlot(m *models.Slot) error {
	return s.FillSlots([]*models.Slot{m})
}

// FillSlots applies one Dashboard dispatch batch under a single write lock so
// the dispatch-version checks and the routing mutations cannot interleave with
// another batch.
//
// Validation is two-level (doc/performance_10x_optimization_design_zh.md §5 D4):
//   - Level 1 (proxy tenure, re-evaluated per slot against the live watermark):
//     a slot carrying an epoch older than proxyMaxEpoch, or an unversioned slot
//     once proxyMaxEpoch is already non-zero, is rejected as stale_epoch.
//     proxyMaxEpoch advances as earlier slots of the same batch are applied, so
//     a mixed-epoch batch such as [slot0(epoch=10), slot1(epoch=5)] applies
//     slot0 and rejects slot1 instead of letting the newer slot lower the fence
//     for the older one. A batch made only of stale slots is therefore still
//     rejected in full.
//   - Level 2 (per slot, same tenure): a lower DispatchSeq is rejected for
//     that slot as stale_seq, an equal pair is idempotent when the normalized
//     routing payload matches and a dispatch_conflict otherwise, and a higher
//     version is accepted and advances that slot's watermark.
//
// A slot rejected by level 1 or level 2 does not prevent other slots in the
// batch from being applied; the first rejection is returned after the batch.
func (s *Router) FillSlots(slots []*models.Slot) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.pruneUserBackendPools()
	if s.closed {
		return ErrClosedRouter
	}

	// One topology push invalidates the hot key cache once for the whole
	// batch: every slot invalidation below only records a bitmap bit and the
	// whole push performs exactly one cache scan, including when the batch
	// fails midway. Router.FillSlot and Proxy.FillSlot(s) all reach this
	// point, so this is the single batching choke point for slot updates.
	batch := s.hotKeyCacheBeginSlotsBatch()
	defer s.hotKeyCacheEndSlotsBatch(batch)

	// A nil entry or an out-of-range slot id is a malformed request: reject the
	// batch before anything is applied.
	for _, m := range slots {
		if m == nil {
			return ErrInvalidSlotId
		}
		if m.Id < 0 || m.Id >= MaxSlotNum {
			return ErrInvalidSlotId
		}
	}
	// Level 1 (tenure) is a whole-batch gate: when it rejects, NO slot of the
	// batch may take effect. It must therefore run before any slot is applied,
	// because applying an earlier slot raises proxyMaxEpoch and would let a
	// stale slot of the same batch through.
	if err := s.checkDispatchEpochBatch(slots); err != nil {
		return err
	}

	var firstErr error
	for _, m := range slots {
		var method forwardMethod
		switch m.ForwardMethod {
		default:
			return ErrInvalidMethod
		case models.ForwardSync:
			method = &forwardSync{}
		case models.ForwardSemiAsync:
			method = &forwardSemiAsync{}
		}
		apply, err := s.checkDispatchSeq(m)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if !apply {
			// Same epoch+seq and the same routing payload: an idempotent
			// replay. Keep the current routing (which may have been moved by
			// a sentinel failover since) and do not touch the watermarks.
			continue
		}
		s.fillSlot(m, false, method)
		s.recordDispatch(m)
	}
	return firstErr
}

// checkDispatchEpochBatch is level 1 of the D4 validation, applied to the whole
// batch before any slot is applied. A request with both version fields zero is
// the compatibility entry point: it is accepted only while no watermark exists
// (local startup --fillslots, rolling upgrade from a pre-D4 Dashboard). Once a
// versioned dispatch has taken effect, unversioned HTTP FillSlots (including
// online codis-admin --fillslots) is rejected, as is any dispatch from an older
// Dashboard tenure.
//
// The effective tenure of a push is the current watermark OR any newer tenure
// present in the batch itself, so a batch that mixes tenures -- or mixes a
// versioned slot with an unversioned one -- is rejected as a whole. This keeps
// the "reject the batch, apply nothing" contract regardless of the order the
// slots appear in.
func (s *Router) checkDispatchEpochBatch(slots []*models.Slot) error {
	effectiveEpoch := s.proxyMaxEpoch
	for _, m := range slots {
		if m.DispatchEpoch > effectiveEpoch {
			effectiveEpoch = m.DispatchEpoch
		}
	}
	for _, m := range slots {
		if m.DispatchEpoch == 0 && m.DispatchSeq == 0 {
			if effectiveEpoch > 0 {
				return staleEpochError("unversioned fillslots rejected, proxy epoch = %d", effectiveEpoch)
			}
			continue
		}
		if m.DispatchEpoch < effectiveEpoch {
			return staleEpochError("dispatch epoch %d is older than proxy epoch %d", m.DispatchEpoch, effectiveEpoch)
		}
	}
	return nil
}

// checkDispatchSeq is level 2 of the D4 validation, applied independently per
// slot. It returns apply=false with a nil error for an idempotent replay.
func (s *Router) checkDispatchSeq(m *models.Slot) (bool, error) {
	if m.DispatchEpoch == 0 && m.DispatchSeq == 0 {
		// Unversioned compatibility request; level 1 already established that
		// no watermark exists, so let it through without recording anything.
		return true, nil
	}
	slot := &s.slots[m.Id]
	switch {
	case m.DispatchEpoch > slot.lastEpoch:
		return true, nil
	case m.DispatchEpoch < slot.lastEpoch:
		// Defensive: proxyMaxEpoch is the maximum slot.lastEpoch, so level 1
		// normally rejects this first.
		return false, staleEpochError("slot %d dispatch epoch %d is older than slot epoch %d", m.Id, m.DispatchEpoch, slot.lastEpoch)
	case m.DispatchSeq < slot.lastSeq:
		return false, staleSeqError("slot %d dispatch seq %d is older than slot seq %d", m.Id, m.DispatchSeq, slot.lastSeq)
	case m.DispatchSeq == slot.lastSeq:
		if slot.lastDispatch != nil && sameRoutingPayload(m, slot.lastDispatch) {
			return false, nil
		}
		return false, dispatchConflictError("slot %d epoch %d seq %d carries a different routing payload", m.Id, m.DispatchEpoch, m.DispatchSeq)
	default:
		return true, nil
	}
}

// recordDispatch advances the watermarks after a slot's routing change has
// taken effect. It is never called from the sentinel SwitchMasters path.
func (s *Router) recordDispatch(m *models.Slot) {
	if m.DispatchEpoch == 0 && m.DispatchSeq == 0 {
		return
	}
	if m.DispatchEpoch > s.proxyMaxEpoch {
		s.proxyMaxEpoch = m.DispatchEpoch
	}
	slot := &s.slots[m.Id]
	slot.lastEpoch = m.DispatchEpoch
	slot.lastSeq = m.DispatchSeq
	last := *m
	last.ReplicaGroups = append([][]string(nil), m.ReplicaGroups...)
	slot.lastDispatch = &last
}

// sameRoutingPayload compares everything that changes routing and ignores the
// dispatch version fields.
func sameRoutingPayload(a, b *models.Slot) bool {
	if a.Id != b.Id ||
		a.Locked != b.Locked ||
		a.BackendAddr != b.BackendAddr ||
		a.BackendAddrGroupId != b.BackendAddrGroupId ||
		a.MigrateFrom != b.MigrateFrom ||
		a.MigrateFromGroupId != b.MigrateFromGroupId ||
		a.ForwardMethod != b.ForwardMethod {
		return false
	}
	if len(a.ReplicaGroups) != len(b.ReplicaGroups) {
		return false
	}
	for i := range a.ReplicaGroups {
		if len(a.ReplicaGroups[i]) != len(b.ReplicaGroups[i]) {
			return false
		}
		for j := range a.ReplicaGroups[i] {
			if a.ReplicaGroups[i][j] != b.ReplicaGroups[i][j] {
				return false
			}
		}
	}
	return true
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
	bc := s.backendByAddr(r, addr)
	if bc == nil {
		return false
	}
	// 队列满时不能持有拓扑锁。选址后若连接被移除，PushBack 与 Close
	// 的生命周期协议会以 ErrBackendConnReset 完成请求并唤醒等待者。
	bc.PushBack(r)
	r.mirrorRouted = true
	return true
}

func (s *Router) backendByAddr(r *Request, addr string) *BackendConn {
	s.mu.RLock()
	defer s.mu.RUnlock()
	shared := s.pool.primary.Get(addr)
	replica := shared == nil
	if replica {
		shared = s.pool.replica.Get(addr)
	}
	if shared == nil {
		return nil
	}
	if r.ACLIdentity != nil {
		return s.userBackendConn(addr, r.Database, r.Seed16(), replica, r.ACLIdentity, true)
	}
	// 指定地址时没有其他候选。允许首次请求排队等待该 DB 的惰性建连。
	return shared.BackendConn(r.Database, r.Seed16(), true)
}

func (s *Router) fillSlot(m *models.Slot, switched bool, method forwardMethod) {
	// Every fillSlot changes what SLOTSMAPPING reports (including the slots
	// already applied before a mid-batch FillSlots failure), so bump the
	// version and drop the cached reply while still holding the write lock.
	s.bumpTopoVersion()

	slot := &s.slots[m.Id]
	// The fence: publish a locked snapshot and wait for every request that
	// could still be running under the previous snapshot. Only after this
	// returns may the backend connections below be released.
	slot.blockAndWait()
	s.mirror.protectSlot(m)
	// Bump the slot version here, while the slot is still locked and before
	// the unblock below publishes the new backend. Every cached hot key entry
	// that recorded the previous version stops matching at this instant, so an
	// already re-routed slot cannot answer with the old backend's value even
	// though the batch only removes the entries at its end.
	s.hotKeyCacheInvalidateSlot(m.Id)

	old := slot.state.Load()

	old.backendBC.Release()
	old.migrateBC.Release()
	for i := range old.replicaGroups {
		for _, bc := range old.replicaGroups[i] {
			bc.Release()
		}
	}

	next := &slotState{
		id:       slot.id,
		locked:   m.Locked,
		switched: switched,
		method:   old.method,
	}

	if addr := m.BackendAddr; len(addr) != 0 {
		next.backendBC = s.pool.primary.Retain(addr)
		next.backendID = m.BackendAddrGroupId
	}
	if from := m.MigrateFrom; len(from) != 0 {
		next.migrateBC = s.pool.primary.Retain(from)
		next.migrateID = m.MigrateFromGroupId
	}
	if !s.config.BackendPrimaryOnly {
		for i := range m.ReplicaGroups {
			var group []*sharedBackendConn
			for _, addr := range m.ReplicaGroups[i] {
				group = append(group, s.pool.replica.Retain(addr))
			}
			if len(group) == 0 {
				continue
			}
			next.replicaGroups = append(next.replicaGroups, group)
		}
	}
	if method != nil {
		next.method = method
	}

	if next.locked {
		// Stay locked: requests keep waiting on the published unlock channel
		// until a later fillSlot unblocks the slot.
		slot.state.Store(next)
	} else {
		slot.unblock(next)
	}
	if !s.closed {
		if next.migrateBC != nil {
			if switched {
				log.Warnf("fill slot %04d, backend.addr = %s, migrate.from = %s, locked = %t, +switched",
					slot.id, next.backendBC.Addr(), next.migrateBC.Addr(), next.locked)
			} else {
				log.Warnf("fill slot %04d, backend.addr = %s, migrate.from = %s, locked = %t",
					slot.id, next.backendBC.Addr(), next.migrateBC.Addr(), next.locked)
			}
		} else {
			if switched {
				log.Warnf("fill slot %04d, backend.addr = %s, locked = %t, +switched",
					slot.id, next.backendBC.Addr(), next.locked)
			} else {
				log.Warnf("fill slot %04d, backend.addr = %s, locked = %t",
					slot.id, next.backendBC.Addr(), next.locked)
			}
		}
	}
}

func (s *Router) SwitchMasters(masters map[int]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.pruneUserBackendPools()
	if s.closed {
		return ErrClosedRouter
	}
	// A sentinel-driven master switch can change any slot's backend, so treat
	// every SwitchMasters call as a topology change even when no slot moves.
	s.bumpTopoVersion()
	cache := &redis.InfoCache{
		AuthIdentity: s.config.BackendAuthIdentity(), Timeout: time.Millisecond * 100,
	}
	// The moved slots are invalidated as a batch, like every other topology
	// entry point: one cache scan for the whole switch instead of one per
	// moved slot.
	batch := s.hotKeyCacheBeginSlotsBatch()
	defer s.hotKeyCacheEndSlotsBatch(batch)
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
