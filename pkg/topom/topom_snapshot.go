// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"net"
	"strings"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
)

// topoSnapshot is an immutable, fully materialized copy of the topology cache
// (slots, groups, proxies, sentinel, ACL and the proxy QPS limit) plus the ACL
// publish result the read-only APIs render.
//
// It is published with one atomic pointer swap and is never mutated afterwards:
// publishTopoSnapshot always allocates fresh objects, so a concurrent writer can
// keep mutating the (mutable) cache without a reader ever observing a
// half-applied topology. Readers must treat every field as read-only; the
// objects are shared among all readers of one snapshot.
//
// The snapshot is derived state. The cache it is copied from stays guarded by
// Topom.mu; see the lock-ordering comment on the Topom type.
type topoSnapshot struct {
	members       map[string]*statsMember
	publishedUnix int64
	slots         []*models.SlotMapping
	group         map[int]*models.Group
	proxy         map[string]*models.Proxy
	sentinel      *models.Sentinel
	acl           *models.ACL

	proxyQPSLimit *models.ProxyQPSLimit

	// forwardMethod is the parsed config.MigrationMethod the slot views render.
	forwardMethod int

	// aclSyncRevision/aclSyncFailed mirror Topom.aclSync so GetACL can render
	// sync_status without taking Topom.mu.
	aclApply        ACLApplyStatus
	aclSyncRevision int64
	aclSyncFailed   []string
}

// newContext builds the historical read context over the snapshot. It is only
// used by read-only views, so the context never mutates the snapshot.
func (s *topoSnapshot) newContext() *context {
	ctx := &context{}
	ctx.slots = s.slots
	ctx.group = s.group
	ctx.proxy = s.proxy
	ctx.sentinel = s.sentinel
	ctx.acl = s.acl
	ctx.proxyQPSLimit = s.proxyQPSLimit
	ctx.hosts.m = make(map[string]net.IP)
	ctx.method = s.forwardMethod
	return ctx
}

func (s *topoSnapshot) toSlotSlice(p *models.Proxy) []*models.Slot {
	return s.newContext().toSlotSlice(s.slots, p)
}

// aclSyncStatus mirrors Topom.aclSyncStatus for the snapshot's ACL revision.
func (s *topoSnapshot) aclSyncStatus() string {
	if s.acl == nil {
		return "not_configured"
	}
	if s.aclSyncRevision == s.acl.Revision && len(s.aclSyncFailed) != 0 {
		return "proxy_sync_failed:" + strings.Join(s.aclSyncFailed, ",")
	}
	return "ready"
}

// statsSnapshot is the immutable view of the asynchronously collected stats that
// Stats() renders. The three maps are published together, so one read sees a
// consistent set even though the collector replaces them independently.
//
// The pointed-to RedisStats / ProxyStats values are never mutated after they are
// published (each collection builds its result completely before handing it
// over), so a shallow map copy is enough.
type statsSnapshot struct {
	servers map[string]*RedisStats
	proxies map[string]*ProxyStats
	// masters is the sentinel-observed group master map (Topom.ha.masters).
	masters map[int]string
}

// publishTopoSnapshot rebuilds the immutable read snapshot from the current
// cache and publishes it with one atomic swap.
//
// Callers hold Topom.mu (every store write and every refill does), which is what
// makes "build then swap" safe: a reader either sees the previous complete
// snapshot or the new complete one, never a partially copied cache. The cache is
// only published when it is fully loaded (no nil slot/group/proxy entry), so a
// dirty or partially refilled cache can never reach a reader.
func (s *Topom) publishTopoSnapshot() {
	if len(s.cache.slots) != MaxSlotNum {
		return
	}
	if s.cache.group == nil || s.cache.proxy == nil ||
		s.cache.sentinel == nil || s.cache.acl == nil || s.cache.proxyQPSLimit == nil {
		return
	}

	slots := make([]*models.SlotMapping, len(s.cache.slots))
	for i, m := range s.cache.slots {
		if m == nil {
			return
		}
		slots[i] = cloneSlotMapping(m)
	}
	group := make(map[int]*models.Group, len(s.cache.group))
	for gid, g := range s.cache.group {
		if g == nil {
			return
		}
		group[gid] = cloneGroup(g)
	}
	proxy := make(map[string]*models.Proxy, len(s.cache.proxy))
	for token, p := range s.cache.proxy {
		if p == nil {
			return
		}
		proxy[token] = cloneProxy(p)
	}

	// 地址离开后再次加入应视作新成员，不能沿用上次借出的连接或采样。
	members := make(map[string]*statsMember)
	old := s.topo.Load()
	for gid, g := range group {
		for _, server := range g.Servers {
			if server == nil {
				continue
			}
			if old != nil {
				if prev := old.members[server.Addr]; prev != nil && prev.gid == gid {
					members[server.Addr] = prev
					continue
				}
			}
			members[server.Addr] = &statsMember{gid: gid}
		}
	}
	s.stats.poolMu.Lock()
	s.stats.live = members
	s.stats.poolMu.Unlock()
	if old != nil {
		pruned := false
		for addr, prev := range old.members {
			if members[addr] != prev {
				s.retireStats(addr)
				pruned = true
			}
		}
		for token, p := range old.proxy {
			if cur := proxy[token]; cur == nil || cur.AdminAddr != p.AdminAddr {
				delete(s.stats.proxies, token)
				pruned = true
			}
		}
		if pruned {
			s.publishStatsView()
		}
	}
	method, _ := models.ParseForwardMethod(s.config.MigrationMethod)
	s.topo.Store(&topoSnapshot{
		publishedUnix:   time.Now().Unix(),
		members:         members,
		slots:           slots,
		group:           group,
		proxy:           proxy,
		sentinel:        cloneSentinel(s.cache.sentinel),
		acl:             cloneACL(s.cache.acl),
		proxyQPSLimit:   cloneProxyQPSLimit(s.cache.proxyQPSLimit),
		forwardMethod:   method,
		aclApply:        s.aclSync.lastApply,
		aclSyncRevision: s.aclSync.revision,
		aclSyncFailed:   append([]string(nil), s.aclSync.failed...),
	})
}

// publishStatsView republishes the immutable stats view. Callers hold Topom.mu.
func (s *Topom) publishStatsView() {
	view := &statsSnapshot{
		servers: make(map[string]*RedisStats, len(s.stats.servers)),
		proxies: make(map[string]*ProxyStats, len(s.stats.proxies)),
		masters: make(map[int]string, len(s.ha.masters)),
	}
	for addr, st := range s.stats.servers {
		view.servers[addr] = st
	}
	for token, st := range s.stats.proxies {
		view.proxies[token] = st
	}
	for gid, addr := range s.ha.masters {
		view.masters[gid] = addr
	}
	s.statsView.Store(view)
}

// readTopoSnapshot returns the published topology snapshot with a single atomic
// load and no mutex.
//
// Before the first publication (a topom that has not built a context yet, e.g.
// after Start(false) or while it is not online at all) it falls back once to the
// historical locked path, so error reporting is unchanged: ErrClosedTopom,
// ErrNotOnline and the store failures are exactly the ones newContext returns.
func (s *Topom) readTopoSnapshot() (*topoSnapshot, error) {
	if s.closedFlag.Load() {
		return nil, ErrClosedTopom
	}
	if snap := s.topo.Load(); snap != nil && s.IsOnline() {
		return snap, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosedTopom
	}
	if snap := s.topo.Load(); snap != nil && s.online {
		return snap, nil
	}
	if _, err := s.newContext(); err != nil {
		return nil, err
	}
	s.publishTopoSnapshot()
	if snap := s.topo.Load(); snap != nil {
		return snap, nil
	}
	return nil, ErrNotOnline
}

// readStatsView returns the published stats view. The empty fallback keeps the
// JSON shape of a fresh topom (empty objects instead of null) exactly as before.
func (s *Topom) readStatsView() *statsSnapshot {
	if view := s.statsView.Load(); view != nil {
		return view
	}
	return &statsSnapshot{
		servers: make(map[string]*RedisStats),
		proxies: make(map[string]*ProxyStats),
		masters: make(map[int]string),
	}
}

func cloneSlotMapping(m *models.SlotMapping) *models.SlotMapping {
	cp := *m
	return &cp
}

func cloneGroup(g *models.Group) *models.Group {
	cp := *g
	cp.Servers = make([]*models.GroupServer, len(g.Servers))
	for i, x := range g.Servers {
		if x == nil {
			continue
		}
		sx := *x
		cp.Servers[i] = &sx
	}
	return &cp
}

func cloneProxy(p *models.Proxy) *models.Proxy {
	cp := *p
	return &cp
}

func cloneSentinel(p *models.Sentinel) *models.Sentinel {
	cp := *p
	cp.Servers = append([]string(nil), p.Servers...)
	return &cp
}

func cloneACL(acl *models.ACL) *models.ACL {
	cp := *acl
	cp.Users = make([]*models.ACLUser, len(acl.Users))
	for i, u := range acl.Users {
		if u == nil {
			continue
		}
		cu := *u
		if u.DB != nil {
			db := *u.DB
			cu.DB = &db
		}
		cu.PasswordHashes = append([]string(nil), u.PasswordHashes...)
		cu.Rules = append([]string(nil), u.Rules...)
		cp.Users[i] = &cu
	}
	return &cp
}
