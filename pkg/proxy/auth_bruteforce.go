// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"container/heap"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/log"
)

const (
	authBruteforceLockedMessage = "ERR too many invalid AUTH attempts, try again later"
	authBruteforceMaxTrackedIPs = 4096
	authBruteforceExpiryBatch   = 8
)

type AuthBruteforceStats struct {
	Enabled    bool  `json:"enabled"`
	TrackedIPs int   `json:"tracked_ips"`
	LockedIPs  int   `json:"locked_ips"`
	Failures   int64 `json:"failures"`
	Locks      int64 `json:"locks"`
	Unlocks    int64 `json:"unlocks"`
}

func (s AuthBruteforceStats) Visible() bool {
	return s.Enabled || s.TrackedIPs != 0 || s.LockedIPs != 0 ||
		s.Failures != 0 || s.Locks != 0 || s.Unlocks != 0
}

type authFailureRecord struct {
	ip       string
	failures int
	deadline time.Time
	locked   bool
	index    int
}

// 失败计数和锁定记录分别按到期时间排堆。所有记录的有效期相同，
// 未锁定堆的堆顶也就是达到容量上限时最早失败的可淘汰来源。
type authExpiryHeap []*authFailureRecord

func (h authExpiryHeap) Len() int           { return len(h) }
func (h authExpiryHeap) Less(i, j int) bool { return h[i].deadline.Before(h[j].deadline) }
func (h authExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index, h[j].index = i, j
}
func (h *authExpiryHeap) Push(x any) {
	r := x.(*authFailureRecord)
	r.index = len(*h)
	*h = append(*h, r)
}
func (h *authExpiryHeap) Pop() any {
	last := len(*h) - 1
	r := (*h)[last]
	(*h)[last] = nil
	*h = (*h)[:last]
	r.index = -1
	return r
}

type AuthBruteforceGuard struct {
	mu sync.Mutex

	enabled       bool
	maxFailures   int
	lockDuration  time.Duration
	maxTrackedIPs int

	records         map[string]*authFailureRecord
	pending, locked authExpiryHeap
	stats           AuthBruteforceStats
}

func newAuthBruteforceGuard(config *Config) *AuthBruteforceGuard {
	g := &AuthBruteforceGuard{
		enabled:       config.SessionAuthBruteforceEnabled,
		maxFailures:   config.SessionAuthBruteforceMaxFailures,
		lockDuration:  config.SessionAuthBruteforceLockDuration.Duration(),
		maxTrackedIPs: authBruteforceMaxTrackedIPs,
		records:       make(map[string]*authFailureRecord),
	}
	g.stats.Enabled = g.enabled
	return g
}

func authBruteforceClientIP(remoteAddr string) string {
	if remoteAddr == "" {
		return ""
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = strings.Trim(remoteAddr, "[]")
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return ""
	}
	return ip.String()
}

func (g *AuthBruteforceGuard) active() bool {
	return g != nil && g.enabled && g.maxFailures > 0 && g.lockDuration > 0
}

func (g *AuthBruteforceGuard) BeforeAuth(remoteAddr string, authorized bool, now time.Time) bool {
	if !g.active() || authorized {
		return false
	}
	ip := authBruteforceClientIP(remoteAddr)
	if ip == "" {
		return false
	}
	g.mu.Lock()
	r := g.records[ip]
	expired := g.expireRecordLocked(r, now)
	locked := r != nil && r.locked && !expired
	unlocked := expired && r.locked
	g.mu.Unlock()
	if unlocked {
		log.Warnf("session auth brute-force unlocked ip=%s", ip)
	}
	return locked
}

func (g *AuthBruteforceGuard) RecordAuthFailure(remoteAddr string, authorized bool, now time.Time) bool {
	if !g.active() || authorized {
		return false
	}
	ip := authBruteforceClientIP(remoteAddr)
	if ip == "" {
		log.Warnf("session auth brute-force skip untrackable remote addr=%q", remoteAddr)
		return false
	}

	g.mu.Lock()
	// 每次只推进少量过期记录，避免集中到期让单次 AUTH 承担全表清理。
	unlocked := g.expireLocked(now, authBruteforceExpiryBatch)
	r := g.records[ip]
	if g.expireRecordLocked(r, now) {
		// 当前来源必须立即过期，不受上面的批次限制。
		if r.locked {
			unlocked = append(unlocked, ip)
		}
		r = nil
	}
	if r != nil && r.locked {
		g.mu.Unlock()
		logAuthUnlocks(unlocked)
		return true
	}
	if r == nil {
		if len(g.records) >= g.maxTrackedIPs {
			if len(g.pending) == 0 {
				g.mu.Unlock()
				logAuthUnlocks(unlocked)
				return false
			}
			g.removeLocked(g.pending[0])
		}
		r = &authFailureRecord{ip: ip, index: -1}
		g.records[ip] = r
	}

	r.failures++
	r.deadline = now.Add(g.lockDuration)
	g.stats.Failures++
	if r.failures >= g.maxFailures {
		if r.index >= 0 {
			heap.Remove(&g.pending, r.index)
		}
		r.locked = true
		heap.Push(&g.locked, r)
		g.stats.Locks++
	} else if r.index < 0 {
		heap.Push(&g.pending, r)
	} else {
		heap.Fix(&g.pending, r.index)
	}
	locked, failures, deadline := r.locked, r.failures, r.deadline
	g.mu.Unlock()

	logAuthUnlocks(unlocked)
	if locked {
		log.Warnf("session auth brute-force locked ip=%s failures=%d until=%s", ip, failures, deadline.Format(time.RFC3339))
	}
	return locked
}

func (g *AuthBruteforceGuard) RecordAuthSuccess(remoteAddr string) {
	if !g.active() {
		return
	}
	ip := authBruteforceClientIP(remoteAddr)
	if ip == "" {
		return
	}
	g.mu.Lock()
	if r := g.records[ip]; r != nil {
		g.removeLocked(r)
	}
	g.mu.Unlock()
}

func (g *AuthBruteforceGuard) Stats() AuthBruteforceStats {
	if g == nil {
		return AuthBruteforceStats{}
	}
	g.mu.Lock()
	unlocked := g.expireLocked(time.Now(), len(g.records))
	stats := g.stats
	stats.TrackedIPs = len(g.records)
	stats.LockedIPs = len(g.locked)
	g.mu.Unlock()
	logAuthUnlocks(unlocked)
	return stats
}

func (g *AuthBruteforceGuard) removeLocked(r *authFailureRecord) {
	if r.locked {
		heap.Remove(&g.locked, r.index)
	} else {
		heap.Remove(&g.pending, r.index)
	}
	delete(g.records, r.ip)
}

func (g *AuthBruteforceGuard) expireRecordLocked(r *authFailureRecord, now time.Time) bool {
	if r == nil || now.Before(r.deadline) {
		return false
	}
	g.removeLocked(r)
	if r.locked {
		g.stats.Unlocks++
	}
	return true
}

func (g *AuthBruteforceGuard) expireLocked(now time.Time, limit int) (unlocked []string) {
	for _, h := range []*authExpiryHeap{&g.locked, &g.pending} {
		for limit > 0 && len(*h) != 0 {
			r := (*h)[0]
			if !g.expireRecordLocked(r, now) {
				break
			}
			if r.locked {
				unlocked = append(unlocked, r.ip)
			}
			limit--
		}
	}
	return unlocked
}

func logAuthUnlocks(ips []string) {
	for _, ip := range ips {
		log.Warnf("session auth brute-force unlocked ip=%s", ip)
	}
}
