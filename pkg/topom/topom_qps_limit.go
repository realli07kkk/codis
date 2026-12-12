// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

type ProxyQPSLimitView struct {
	Revision   int64  `json:"revision"`
	Limit      int64  `json:"limit"`
	Enabled    bool   `json:"enabled"`
	SyncStatus string `json:"sync_status"`
}

type ProxyQPSLimitUpdateRequest struct {
	Limit int64 `json:"limit"`
}

// GetProxyQPSLimit renders the current limit from the published topology
// snapshot, lock-free, so it does not queue behind a slow topology write. The
// sync status reuses fresh samples and coalesces concurrent cache misses.
func (s *Topom) GetProxyQPSLimit() (*ProxyQPSLimitView, error) {
	snap, err := s.readTopoSnapshot()
	if err != nil {
		return nil, err
	}
	return newProxyQPSLimitView(snap.proxyQPSLimit, s.cachedQPSStatus(snap)), nil
}

func (s *Topom) UpdateProxyQPSLimit(req *ProxyQPSLimitUpdateRequest) (*ProxyQPSLimitView, error) {
	s.qpsWriteMu.Lock()
	defer s.qpsWriteMu.Unlock()
	snap, err := s.persistProxyQPSLimit(req)
	if err != nil {
		return nil, err
	}
	config := snap.proxyQPSLimit
	if _, err := s.syncProxyQPSLimitToProxies(snap.newContext(), config); err != nil {
		return nil, err
	}
	return newProxyQPSLimitView(config, "ready"), nil
}

func (s *Topom) persistProxyQPSLimit(req *ProxyQPSLimitUpdateRequest) (*topoSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ctx, err := s.newContext()
	if err != nil {
		return nil, err
	}
	config, err := s.buildProxyQPSLimit(ctx.proxyQPSLimit, req)
	if err != nil {
		return nil, err
	}
	if err := s.storeUpdateProxyQPSLimit(config); err != nil {
		return nil, err
	}
	s.dirtyProxyQPSLimitCache()
	return s.topo.Load(), nil
}

// 读路径的并发补查共用结果，避免刷新页面反复对整个集群扇出请求。
func (s *Topom) cachedQPSStatus(snap *topoSnapshot) string {
	c := &s.qpsProbe
	c.Lock()
	defer c.Unlock()
	sameTargets := c.snap == snap || c.snap != nil && *c.snap.proxyQPSLimit == *snap.proxyQPSLimit &&
		maps.EqualFunc(c.snap.proxy, snap.proxy, func(a, b *models.Proxy) bool {
			return a.AdminAddr == b.AdminAddr && a.StartTime == b.StartTime
		})
	if !sameTargets || time.Since(c.at) >= time.Second {
		c.status = s.proxyQPSLimitSyncStatus(snap.proxy, snap.proxyQPSLimit)
		c.snap, c.at = snap, time.Now()
	}
	return c.status
}

// 每轮最多 8 个并行请求，超出总预算的实例按未确认处理。
func proxyFanout(tokens []string, budget time.Duration, call func(string, time.Duration) bool) []string {
	deadline := time.Now().Add(budget)
	work := make(chan int, len(tokens))
	for i := range tokens {
		work <- i
	}
	close(work)
	ok := make([]bool, len(tokens))
	var wg sync.WaitGroup
	for range min(8, len(tokens)) {
		wg.Go(func() {
			for i := range work {
				left := time.Until(deadline)
				if left <= 0 {
					return
				}
				ok[i] = call(tokens[i], min(left, time.Second))
			}
		})
	}
	wg.Wait()
	var failed []string
	for i, token := range tokens {
		if !ok[i] {
			failed = append(failed, token)
		}
	}
	return failed
}

func cloneProxyQPSLimit(config *models.ProxyQPSLimit) *models.ProxyQPSLimit {
	if config == nil {
		return nil
	}
	cp := *config
	return &cp
}

func (s *Topom) buildProxyQPSLimit(current *models.ProxyQPSLimit, req *ProxyQPSLimitUpdateRequest) (*models.ProxyQPSLimit, error) {
	if req == nil {
		return nil, errors.New("missing proxy qps limit request")
	}
	if req.Limit < 0 {
		return nil, errors.New("proxy qps limit must be >= 0")
	}
	revision := int64(1)
	if current != nil && current.Revision >= revision {
		revision = current.Revision + 1
	}
	return &models.ProxyQPSLimit{
		Revision:  revision,
		Limit:     req.Limit,
		UpdatedAt: time.Now().Format(time.RFC3339Nano),
	}, nil
}

func newProxyQPSLimitView(config *models.ProxyQPSLimit, status string) *ProxyQPSLimitView {
	view := &ProxyQPSLimitView{SyncStatus: status}
	if config == nil {
		view.SyncStatus = "not_configured"
		return view
	}
	view.Revision = config.Revision
	view.Limit = config.Limit
	view.Enabled = config.Limit > 0
	if config.Revision == 0 && config.Limit == 0 {
		view.SyncStatus = "not_configured"
	}
	return view
}

func (s *Topom) proxyQPSLimitSyncStatus(proxies map[string]*models.Proxy, config *models.ProxyQPSLimit) string {
	if !shouldSyncProxyQPSLimit(config) {
		return "not_configured"
	}
	var tokens []string
	for token := range proxies {
		if proxies[token] != nil {
			tokens = append(tokens, token)
		}
	}
	slices.Sort(tokens)

	view := s.readStatsView()
	updated, _ := time.Parse(time.RFC3339Nano, config.UpdatedAt)
	failed := proxyFanout(tokens, time.Second, func(token string, timeout time.Duration) bool {
		st := view.proxies[token]
		if st == nil || st.sampled.Before(updated) || time.Since(st.sampled) > 2*s.statsCollectTimeout() {
			st = s.newProxyStats(proxies[token], timeout)
		}
		return proxyQPSLimitApplied(st, config)
	})
	if len(failed) != 0 {
		return "proxy_sync_failed:" + strings.Join(failed, ",")
	}
	return "ready"
}

func proxyQPSLimitApplied(v any, config *models.ProxyQPSLimit) bool {
	stats, ok := v.(*ProxyStats)
	if !ok || stats == nil || stats.Timeout || stats.Error != nil || stats.Stats == nil {
		return false
	}
	qpsLimit := stats.Stats.QPSLimit
	return qpsLimit != nil && qpsLimit.Revision == config.Revision && qpsLimit.Limit == config.Limit
}

func shouldSyncProxyQPSLimit(config *models.ProxyQPSLimit) bool {
	return config != nil && config.Revision > 0
}

func (s *Topom) syncProxyQPSLimitToProxies(ctx *context, config *models.ProxyQPSLimit) ([]string, error) {
	if !shouldSyncProxyQPSLimit(config) {
		return nil, nil
	}
	var tokens []string
	for token := range ctx.proxy {
		tokens = append(tokens, token)
	}
	slices.Sort(tokens)

	failed := proxyFanout(tokens, 3*time.Second, func(token string, timeout time.Duration) bool {
		p := ctx.proxy[token]
		if p == nil {
			return true
		}
		c := s.newProxyClient(p)
		c.SetTimeout(timeout)
		if err := c.SetQPSLimit(config.Revision, config.Limit); err != nil {
			log.ErrorErrorf(err, "proxy-[%s] sync qps limit failed", token)
			return false
		}
		return true
	})
	if len(failed) != 0 {
		return failed, errors.Errorf("proxy qps limit sync failed: %s", strings.Join(failed, ","))
	}
	return nil, nil
}
