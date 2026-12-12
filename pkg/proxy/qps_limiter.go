// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

const qpsLimitExceededMessage = "ERR proxy qps limit exceeded"

type QPSLimitStats struct {
	Revision int64 `json:"revision"`
	Limit    int64 `json:"limit"`
	Enabled  bool  `json:"enabled"`
	Accepted int64 `json:"accepted"`
	Rejected int64 `json:"rejected"`
}

type QPSLimitConfig struct {
	Revision int64 `json:"revision"`
	Limit    int64 `json:"limit"`
}

func (s QPSLimitStats) Visible() bool {
	return s.Enabled || s.Revision != 0 || s.Rejected != 0
}

// 一个进程只有一个容量上限。令牌、补充时间和动态调额在同一临界区更新，
// 避免各分片预借后藏住余额，或在空闲后与新补充的额度重复计算。
type QPSLimiter struct {
	mu                 sync.Mutex
	limit              atomic.Int64 // 禁用时无需加锁
	revision           int64
	last               time.Time
	tokens             int64
	fraction           int64 // 不足一个令牌的部分，单位为十亿分之一
	accepted, rejected int64
}

func newQPSLimiter(limit int64) *QPSLimiter {
	l := &QPSLimiter{}
	if err := l.SetLimit(0, limit, time.Now()); err != nil {
		panic(err)
	}
	return l
}

func (l *QPSLimiter) Allow(now time.Time) bool {
	if l == nil || l.limit.Load() == 0 {
		return true
	}
	if now.IsZero() {
		now = time.Now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	limit := l.limit.Load()
	if limit == 0 {
		return true
	}
	if elapsed := now.Sub(l.last).Nanoseconds(); elapsed > 0 {
		l.last = now
		const second = int64(time.Second)
		if elapsed >= second {
			l.tokens, l.fraction = limit, 0
		} else {
			// 分开计算整数和小数部分，避免大限额与纳秒数直接相乘溢出。
			scaled := (limit%second)*elapsed + l.fraction
			earned := (limit/second)*elapsed + scaled/second
			if earned >= limit-l.tokens {
				l.tokens, l.fraction = limit, 0
			} else {
				l.tokens += earned
				l.fraction = scaled % second
			}
		}
	}
	if l.tokens == 0 {
		l.rejected++
		return false
	}
	l.tokens--
	l.accepted++
	return true
}

func (l *QPSLimiter) SetLimit(revision, limit int64, now time.Time) error {
	if limit < 0 {
		return errors.New("invalid proxy_qps_limit")
	}
	if now.IsZero() {
		now = time.Now()
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	oldLimit := l.limit.Load()
	if current := l.revision; revision < current {
		return errors.New("stale QPS limit revision")
	} else if current > 0 && revision == current {
		if oldLimit != limit {
			return errors.New("conflicting QPS limit revision")
		}
		return nil
	}
	// 调额不额外赠送令牌。首次启用从满桶开始，降额时截断剩余额度。
	if oldLimit == 0 || l.tokens >= limit {
		l.tokens, l.fraction = limit, 0
	}
	l.last = now
	l.revision = revision
	l.limit.Store(limit)
	return nil
}

func (l *QPSLimiter) Stats() QPSLimitStats {
	if l == nil {
		return QPSLimitStats{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	limit := l.limit.Load()
	return QPSLimitStats{
		Revision: l.revision,
		Limit:    limit,
		Enabled:  limit > 0,
		Accepted: l.accepted,
		Rejected: l.rejected,
	}
}

func (l *QPSLimiter) ResetStats() {
	if l == nil {
		return
	}
	l.mu.Lock()
	l.accepted, l.rejected = 0, 0
	l.mu.Unlock()
}
