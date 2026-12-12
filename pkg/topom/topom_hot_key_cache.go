// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"bytes"
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

const (
	hotKeyCacheBroadcastMinTimeout     = 10 * time.Millisecond
	hotKeyCacheBroadcastDefaultTimeout = 100 * time.Millisecond
	hotKeyCacheBroadcastMaxTimeout     = time.Second
)

func normalizeHotKeyCacheBroadcastTimeout(timeoutMillis int64) time.Duration {
	if timeoutMillis <= 0 {
		return hotKeyCacheBroadcastDefaultTimeout
	}
	if timeoutMillis < int64(hotKeyCacheBroadcastMinTimeout/time.Millisecond) {
		return hotKeyCacheBroadcastMinTimeout
	}
	if timeoutMillis > int64(hotKeyCacheBroadcastMaxTimeout/time.Millisecond) {
		return hotKeyCacheBroadcastMaxTimeout
	}
	return time.Duration(timeoutMillis) * time.Millisecond
}

func (s *Topom) HotKeyCacheInvalidate(req *proxy.HotKeyCacheBroadcastRequest) (*proxy.HotKeyCacheBroadcastResult, error) {
	if req == nil || req.SourceProxyToken == "" {
		return nil, errors.New("missing source proxy token")
	}
	if len(req.Keys) == 0 {
		return &proxy.HotKeyCacheBroadcastResult{}, nil
	}
	if len(req.Keys) > proxy.HotKeyCacheBroadcastMaxKeys {
		return nil, errors.Errorf("too many hot key cache invalidation keys: %d", len(req.Keys))
	}

	targets, err := s.hotKeyCacheFanoutTargets(req.SourceProxyToken)
	if err != nil {
		return nil, err
	}

	size := 0
	for _, key := range req.Keys {
		size += len(key)
		if size > maxBroadcastBytes {
			return nil, errors.New("hot key cache invalidation exceeds byte limit")
		}
	}
	budget := normalizeHotKeyCacheBroadcastTimeout(req.TimeoutMillis) * 4 / 5
	deadline := time.Now().Add(budget)
	result := &proxy.HotKeyCacheBroadcastResult{TotalProxies: len(targets)}
	batches := make([]*broadcastBatch, 0, len(targets))
	for _, p := range targets {
		b := s.enqueueInvalidation(p, req, deadline)
		if b == nil {
			result.FailedProxies++
			continue
		}
		batches = append(batches, b)
	}
	timer := time.NewTimer(max(0, time.Until(deadline)))
	defer timer.Stop()
	for i, b := range batches {
		select {
		case <-b.done:
			if b.result == nil {
				result.FailedProxies++
			} else {
				// 同一批次的实际失效数只记一次。
				b.once.Do(func() { result.Invalidated += b.result.Invalidated })
			}
		case <-timer.C:
			result.FailedProxies += len(batches) - i
			return result, nil
		}
	}
	return result, nil
}

const maxBroadcastBytes = 64 << 10

type broadcastKey struct {
	token, addr string
	database    int32
}
type broadcastQueue struct {
	sync.Mutex
	pending map[broadcastKey]*broadcastBatch
	active  int
	workers chan struct{}
}
type broadcastBatch struct {
	done     chan struct{}
	seen     map[string]bool
	keys     [][]byte
	bytes    int
	deadline time.Time
	result   *proxy.HotKeyCacheInvalidationResult
	once     sync.Once
}

// 按实际目标和 DB 合并。限制待处理批次及同时在途的 HTTP 请求，过载计入失败。
func (s *Topom) enqueueInvalidation(p *models.Proxy, req *proxy.HotKeyCacheBroadcastRequest, deadline time.Time) *broadcastBatch {
	q := &s.broadcast
	q.Lock()
	defer q.Unlock()
	if q.pending == nil {
		q.pending = make(map[broadcastKey]*broadcastBatch)
		q.workers = make(chan struct{}, 16)
	}
	k := broadcastKey{p.Token, p.AdminAddr, req.Database}
	b := q.pending[k]
	if b == nil {
		if q.active >= 256 || time.Now().After(deadline) {
			return nil
		}
		b = &broadcastBatch{done: make(chan struct{}), seen: make(map[string]bool), deadline: deadline}
		q.pending[k] = b
		q.active++
		time.AfterFunc(time.Millisecond, func() { s.flushInvalidation(k, b) })
	}
	if deadline.Before(b.deadline) {
		b.deadline = deadline
	}
	for _, key := range req.Keys {
		if b.seen[string(key)] {
			continue
		}
		if len(b.keys) >= proxy.HotKeyCacheBroadcastMaxKeys || b.bytes+len(key) > maxBroadcastBytes {
			return nil
		}
		b.seen[string(key)] = true
		b.keys = append(b.keys, bytes.Clone(key))
		b.bytes += len(key)
	}
	return b
}

func (s *Topom) flushInvalidation(k broadcastKey, b *broadcastBatch) {
	q := &s.broadcast
	q.Lock()
	delete(q.pending, k)
	q.Unlock()
	defer func() { q.Lock(); q.active--; q.Unlock(); close(b.done) }()
	timer := time.NewTimer(max(0, time.Until(b.deadline)))
	defer timer.Stop()
	select {
	case q.workers <- struct{}{}:
		defer func() { <-q.workers }()
	case <-timer.C:
		return
	case <-s.exit.C:
		return
	}
	left := time.Until(b.deadline)
	if left <= 0 || s.closedFlag.Load() {
		return
	}
	c := s.newProxyClient(&models.Proxy{Token: k.token, AdminAddr: k.addr})
	c.SetTimeout(left)
	res, err := c.InvalidateHotKeyCache(&proxy.HotKeyCacheInvalidationRequest{Database: k.database, Keys: b.keys})
	if err != nil {
		log.WarnErrorf(err, "proxy-[%s] hot key cache invalidation failed", k.token)
		return
	}
	b.result = res
}

// hotKeyCacheFanoutTargets resolves the broadcast targets from the published
// snapshot, lock-free, so a slow topology write cannot delay a hot-key
// invalidation broadcast.
func (s *Topom) hotKeyCacheFanoutTargets(sourceProxyToken string) ([]*models.Proxy, error) {
	snap, err := s.readTopoSnapshot()
	if err != nil {
		return nil, err
	}
	if snap.proxy[sourceProxyToken] == nil {
		return nil, errors.Errorf("proxy-[%s] does not exist", sourceProxyToken)
	}

	targets := make([]*models.Proxy, 0, len(snap.proxy))
	for _, p := range snap.proxy {
		if p.Token == sourceProxyToken {
			continue
		}
		cp := *p
		targets = append(targets, &cp)
	}
	return targets, nil
}
