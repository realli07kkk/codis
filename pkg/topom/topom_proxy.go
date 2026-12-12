// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	stderrors "errors"
	"net"
	"syscall"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
	"github.com/CodisLabs/codis/pkg/utils/sync2"
)

func (s *Topom) CreateProxy(addr string) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	api := proxy.NewApiClient(addr)
	api.SetTimeout(3 * time.Second)
	p, err := api.Model()
	if err != nil {
		return errors.Errorf("proxy@%s fetch model failed, %s", addr, err)
	}
	c := s.newProxyClient(p)

	if err := c.XPing(); err != nil {
		return errors.Errorf("proxy@%s check xauth failed, %s", addr, err)
	}
	if ctx.proxy[p.Token] != nil {
		return errors.Errorf("proxy-[%s] already exists", p.Token)
	} else {
		p.Id = ctx.maxProxyId() + 1
	}
	defer s.dirtyProxyCache(p.Token)

	if err := s.storeCreateProxy(p); err != nil {
		return err
	} else {
		return s.reinitProxy(ctx, p, c)
	}
}

func (s *Topom) OnlineProxy(addr string) error {
	return s.onlineProxy(addr, "")
}

func (s *Topom) onlineProxy(addr, expectedToken string) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	api := proxy.NewApiClient(addr)
	api.SetTimeout(3 * time.Second)
	p, err := api.Model()
	if err != nil {
		return errors.Errorf("proxy@%s fetch model failed", addr)
	}
	c := s.newProxyClient(p)

	if err := c.XPing(); err != nil {
		return errors.Errorf("proxy@%s check xauth failed", addr)
	}
	defer s.dirtyProxyCache(p.Token)

	if expectedToken != "" && (p.Token != expectedToken || ctx.proxy[p.Token] == nil || ctx.proxy[p.Token].AdminAddr != addr) {
		return errors.New("stale proxy sample")
	}
	if d := ctx.proxy[p.Token]; d != nil {
		p.ReinitRequired = d.ReinitRequired
		p.Id = d.Id
		if err := s.storeUpdateProxy(p); err != nil {
			return err
		}
	} else {
		p.Id = ctx.maxProxyId() + 1
		if err := s.storeCreateProxy(p); err != nil {
			return err
		}
	}
	return s.reinitProxy(ctx, p, c)
}

func (s *Topom) RemoveProxy(token string, force bool) error {
	s.topoWriteMu.Lock()
	defer s.topoWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	p, err := ctx.getProxy(token)
	if err != nil {
		return err
	}
	c := s.newProxyClient(p)
	c.SetTimeout(3 * time.Second)

	if err := c.Shutdown(); err != nil {
		log.WarnErrorf(err, "proxy-[%s] shutdown failed, force remove = %t", token, force)
		if !force || !proxyListenersStopped(p) {
			if !p.ReinitRequired {
				cp := *p
				cp.ReinitRequired = true
				if e := s.storeUpdateProxy(&cp); e != nil {
					return e
				}
			}
			return errors.Errorf("proxy-[%s] shutdown unconfirmed, retained until full reinitialization", p.Token)
		}
	}
	defer s.dirtyProxyCache(p.Token)

	return s.storeRemoveProxy(p)
}

// 显式强制移除已停机实例时，超时、管理接口错误或仍在监听均不能证明停机。
func proxyListenersStopped(p *models.Proxy) bool {
	for _, addr := range []string{p.AdminAddr, p.ProxyAddr} {
		c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond)
		if c != nil {
			c.Close()
		}
		if !stderrors.Is(err, syscall.ECONNREFUSED) {
			log.Warnf("proxy listener %s stop unconfirmed: %v", addr, err)
			return false
		}
	}
	return true
}

func (s *Topom) ReinitProxy(token string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return err
	}

	p, err := ctx.getProxy(token)
	if err != nil {
		return err
	}
	c := s.newProxyClient(p)

	return s.reinitProxy(ctx, p, c)
}

func (s *Topom) newProxyClient(p *models.Proxy) *proxy.ApiClient {
	c := proxy.NewApiClient(p.AdminAddr)
	c.SetTimeout(5 * time.Second)
	c.SetXAuth(s.config.ProductName, s.config.ProductAuth, p.Token)
	return c
}

// nextDispatchVersion returns the (DispatchEpoch, DispatchSeq) stamped on a
// new FillSlots dispatch intent. Callers must hold s.mu.
//
// DispatchEpoch is the CreateRevision of the persistent /topom lock this
// Dashboard holds, so two Dashboard tenures can never share an epoch. It is
// only meaningful while online; a Topom with no lock emits an unversioned
// (0, 0) intent, which proxies accept only before they have a watermark.
func (s *Topom) nextDispatchVersion() (epoch, seq int64) {
	s.dispatchSeq++
	if s.lock == nil {
		return 0, 0
	}
	return s.lock.CreateRevision, s.dispatchSeq
}

// stampDispatchVersion writes one dispatch version onto a per-proxy slot
// slice. Each proxy gets its own models.Slot copies from ctx.toSlotSlice, so
// they can be stamped in place without sharing state across the fan-out.
func stampDispatchVersion(slots []*models.Slot, epoch, seq int64) {
	for _, m := range slots {
		m.DispatchEpoch = epoch
		m.DispatchSeq = seq
	}
}

func (s *Topom) reinitProxy(ctx *context, p *models.Proxy, c *proxy.ApiClient) error {
	log.Warnf("proxy-[%s] reinit:\n%s", p.Token, p.Encode())
	epoch, seq := s.nextDispatchVersion()
	slots := ctx.toSlotSlice(ctx.slots, p)
	stampDispatchVersion(slots, epoch, seq)
	if err := c.FillSlots(slots...); err != nil {
		log.ErrorErrorf(err, "proxy-[%s] fillslots failed", p.Token)
		return errors.Errorf("proxy-[%s] fillslots failed", p.Token)
	}
	if err := c.SetACL(ctx.acl); err != nil {
		log.ErrorErrorf(err, "proxy-[%s] set acl failed", p.Token)
		return errors.Errorf("proxy-[%s] set acl failed", p.Token)
	}
	if shouldSyncProxyQPSLimit(ctx.proxyQPSLimit) {
		if err := c.SetQPSLimit(ctx.proxyQPSLimit.Revision, ctx.proxyQPSLimit.Limit); err != nil {
			log.ErrorErrorf(err, "proxy-[%s] set qps limit failed", p.Token)
			return errors.Errorf("proxy-[%s] set qps limit failed", p.Token)
		}
	}
	if err := c.StartWithDashboard(s.model.AdminAddr); err != nil {
		log.ErrorErrorf(err, "proxy-[%s] start failed", p.Token)
		return errors.Errorf("proxy-[%s] start failed", p.Token)
	}
	if err := c.SetSentinels(ctx.sentinel); err != nil {
		log.ErrorErrorf(err, "proxy-[%s] set sentinels failed", p.Token)
		return errors.Errorf("proxy-[%s] set sentinels failed", p.Token)
	}
	if p.ReinitRequired {
		cp := *p
		cp.ReinitRequired = false
		return s.storeUpdateProxy(&cp)
	}
	return nil
}

// 仍可能持有旧路由的实例恢复管理连接后，必须先完成全量路由下发。
func (ctx *context) checkProxyRouting() error {
	for token, p := range ctx.proxy {
		if p.ReinitRequired {
			return errors.Errorf("proxy-[%s] requires full reinitialization", token)
		}
	}
	return nil
}

func (s *Topom) resyncSlotMappingsByGroupId(ctx *context, gid int) error {
	return s.resyncSlotMappings(ctx, ctx.getSlotMappingsByGroupId(gid)...)
}

func (s *Topom) resyncSlotMappings(ctx *context, slots ...*models.SlotMapping) error {
	if len(slots) == 0 {
		return nil
	}
	// One dispatch intent for the whole batch, fanned out to every proxy with
	// the same version so a proxy that missed an earlier push can use the
	// per-slot (epoch, seq) watermarks to reject a late replay.
	epoch, seq := s.nextDispatchVersion()
	var fut sync2.Future
	for _, p := range ctx.proxy {
		fut.Add()
		go func(p *models.Proxy) {
			push := ctx.toSlotSlice(slots, p)
			stampDispatchVersion(push, epoch, seq)
			err := s.newProxyClient(p).FillSlots(push...)
			if err != nil {
				log.ErrorErrorf(err, "proxy-[%s] resync slots failed", p.Token)
			}
			fut.Done(p.Token, err)
		}(p)
	}
	for t, v := range fut.Wait() {
		switch err := v.(type) {
		case error:
			if err != nil {
				return errors.Errorf("proxy-[%s] resync slots failed", t)
			}
		}
	}
	return nil
}

// 以实际生效版本为准。未上报 ACL 或回调地址的老 Proxy 仍走原纳管流程。
func (s *Topom) reconcileProxyConfig(p *models.Proxy, st *proxy.Stats) {
	snap := s.topo.Load()
	if snap == nil || snap.proxy[p.Token] == nil || snap.proxy[p.Token].AdminAddr != p.AdminAddr || snap.proxy[p.Token].StartTime != p.StartTime || s.closedFlag.Load() {
		return
	}
	c := s.newProxyClient(p)
	c.SetTimeout(time.Second)
	if a := snap.acl; a != nil && st.ACLRevision != nil && *st.ACLRevision < a.Revision {
		if err := c.SetACL(a); err != nil {
			log.WarnErrorf(err, "repair ACL on %s", p.Token)
		}
	}
	if q := snap.proxyQPSLimit; shouldSyncProxyQPSLimit(q) && (st.QPSLimit == nil || st.QPSLimit.Revision < q.Revision) {
		if err := c.SetQPSLimit(q.Revision, q.Limit); err != nil {
			log.WarnErrorf(err, "repair QPS limit on %s", p.Token)
		}
	}
	if addr := st.BroadcastDashboard; addr != nil && *addr != s.model.AdminAddr {
		if err := c.StartWithDashboard(s.model.AdminAddr); err != nil {
			log.WarnErrorf(err, "repair broadcast dashboard on %s", p.Token)
		}
	}
}
