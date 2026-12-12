// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func newAuthBruteforceTestConfig() *Config {
	config := newProxyConfig()
	config.SessionAuth = "secret"
	config.SessionAuthBruteforceEnabled = true
	config.SessionAuthBruteforceMaxFailures = 3
	config.SessionAuthBruteforceLockDuration.Set(time.Millisecond * 50)
	return config
}

func TestAuthBruteforceClientIP(t *testing.T) {
	cases := map[string]string{
		"127.0.0.1:12345": "127.0.0.1",
		"[::1]:12345":     "::1",
		"not-an-ip":       "",
		"":                "",
	}
	for input, expect := range cases {
		if got := authBruteforceClientIP(input); got != expect {
			t.Fatalf("client ip for %q = %q, want %q", input, got, expect)
		}
	}
}

func TestAuthBruteforceConfigValidation(t *testing.T) {
	config := newProxyConfig()
	config.SessionAuthBruteforceEnabled = true
	config.SessionAuthBruteforceMaxFailures = 0
	if err := config.Validate(); err == nil {
		t.Fatalf("expected invalid max failures")
	}

	config = newProxyConfig()
	config.SessionAuthBruteforceEnabled = true
	config.SessionAuthBruteforceMaxFailures = 3
	config.SessionAuthBruteforceLockDuration = 0
	if err := config.Validate(); err == nil {
		t.Fatalf("expected invalid lock duration")
	}

	config = newProxyConfig()
	config.SessionAuthBruteforceEnabled = true
	config.SessionAuthBruteforceMaxFailures = 3
	config.SessionAuthBruteforceLockDuration.Set(time.Second)
	if err := config.Validate(); err != nil {
		t.Fatalf("enabled guard config validate failed: %v", err)
	}
}

func TestAuthBruteforceGuardLockUnlockAndSuccessReset(t *testing.T) {
	config := newAuthBruteforceTestConfig()
	guard := newAuthBruteforceGuard(config)
	now := time.Now()
	ip := "127.0.0.1"

	for i := 0; i < config.SessionAuthBruteforceMaxFailures-1; i++ {
		if locked := guard.RecordAuthFailure(ip, false, now.Add(time.Duration(i)*time.Millisecond)); locked {
			t.Fatalf("failure %d locked too early", i+1)
		}
	}
	if locked := guard.RecordAuthFailure(ip, false, now.Add(time.Millisecond*3)); !locked {
		t.Fatalf("expected lock at threshold")
	}
	if !guard.BeforeAuth(ip, false, now.Add(time.Millisecond*4)) {
		t.Fatalf("expected locked ip before lock duration")
	}
	if guard.BeforeAuth("127.0.0.2", false, now.Add(time.Millisecond*4)) {
		t.Fatalf("different ip should not be locked")
	}

	stats := guard.Stats()
	if stats.Failures != 3 || stats.Locks != 1 || stats.TrackedIPs != 1 || stats.LockedIPs != 1 {
		t.Fatalf("stats after lock = %+v", stats)
	}

	if guard.BeforeAuth(ip, false, now.Add(config.SessionAuthBruteforceLockDuration.Duration()+time.Millisecond*10)) {
		t.Fatalf("expected automatic unlock after lock duration")
	}
	stats = guard.Stats()
	if stats.Unlocks != 1 || stats.TrackedIPs != 0 || stats.LockedIPs != 0 {
		t.Fatalf("stats after unlock = %+v", stats)
	}

	if locked := guard.RecordAuthFailure(ip, false, now); locked {
		t.Fatalf("first failure after unlock locked")
	}
	guard.RecordAuthSuccess(ip)
	stats = guard.Stats()
	if stats.TrackedIPs != 0 {
		t.Fatalf("success should clear tracked ip, stats = %+v", stats)
	}
}

func TestAuthBruteforceGuardConcurrentRecords(t *testing.T) {
	config := newAuthBruteforceTestConfig()
	config.SessionAuthBruteforceMaxFailures = 1000
	guard := newAuthBruteforceGuard(config)
	now := time.Now()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				guard.RecordAuthFailure("127.0.0.1", false, now.Add(time.Duration(j)*time.Millisecond))
				_ = guard.BeforeAuth("127.0.0.1", false, now.Add(time.Duration(j)*time.Millisecond))
			}
		}()
	}
	wg.Wait()

	stats := guard.Stats()
	if stats.Failures == 0 || stats.TrackedIPs != 1 {
		t.Fatalf("concurrent stats = %+v", stats)
	}
}

func TestAuthBruteforceGuardSkipsEmptyIP(t *testing.T) {
	config := newAuthBruteforceTestConfig()
	guard := newAuthBruteforceGuard(config)
	if locked := guard.RecordAuthFailure("", false, time.Now()); locked {
		t.Fatalf("empty ip should not lock")
	}
	stats := guard.Stats()
	if stats.Failures != 0 || stats.TrackedIPs != 0 {
		t.Fatalf("empty ip stats = %+v", stats)
	}
}

func TestAuthBruteforceGuardBoundsTrackedIPs(t *testing.T) {
	config := newAuthBruteforceTestConfig()
	guard := newAuthBruteforceGuard(config)
	guard.maxTrackedIPs = 3
	now := time.Now()

	for i := 0; i < 10; i++ {
		guard.RecordAuthFailure(fmt.Sprintf("10.0.0.%d:1000", i), false, now.Add(time.Duration(i)*time.Millisecond))
	}
	stats := guard.Stats()
	if stats.TrackedIPs > guard.maxTrackedIPs {
		t.Fatalf("tracked ips = %d, max = %d", stats.TrackedIPs, guard.maxTrackedIPs)
	}
}

func TestAuthBruteforceGuardCleansExpiredBeforeInsert(t *testing.T) {
	config := newAuthBruteforceTestConfig()
	guard := newAuthBruteforceGuard(config)
	guard.maxTrackedIPs = 2
	now := time.Now()

	guard.RecordAuthFailure("10.0.0.1:1000", false, now)
	guard.RecordAuthFailure("10.0.0.2:1000", false, now)
	guard.RecordAuthFailure("10.0.0.3:1000", false, now.Add(config.SessionAuthBruteforceLockDuration.Duration()+time.Millisecond))

	stats := guard.Stats()
	if stats.TrackedIPs != 1 {
		t.Fatalf("tracked ips after insert cleanup = %d, want 1", stats.TrackedIPs)
	}
}

func TestAuthBruteforceEvictsOldestUnlocked(t *testing.T) {
	cfg := newAuthBruteforceTestConfig()
	cfg.SessionAuthBruteforceLockDuration.Set(time.Minute)
	g := newAuthBruteforceGuard(cfg)
	g.maxTrackedIPs = 3
	now := time.Now()
	fail := func(ip string, offset int) bool {
		return g.RecordAuthFailure(ip, false, now.Add(time.Duration(offset)*time.Second))
	}
	const a, b, c, d = "10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"
	fail(a, 0)
	fail(a, 1)
	fail(a, 2)
	fail(b, 3)
	fail(c, 4)
	fail(b, 5)
	fail(d, 6)
	if !g.BeforeAuth(a, false, now.Add(7*time.Second)) || g.records[c] != nil || !fail(b, 7) {
		t.Fatal("应保留已锁定和最近更新的记录")
	}
	fail(d, 8)
	fail(d, 9)
	if fail(c, 10) || g.records[c] != nil || g.Stats().LockedIPs != 3 {
		t.Fatal("全锁定时不应挤出已有记录")
	}
	fail(c, 63)
	if stats := g.Stats(); stats.Unlocks != 1 || stats.LockedIPs != 2 || stats.TrackedIPs != 3 {
		t.Fatalf("应仅清理最早到期的一条锁定记录: %+v", stats)
	}
	g.RecordAuthSuccess(c)
	if g.Stats().TrackedIPs != 2 {
		t.Fatal("成功认证没有清理记录")
	}
}

func TestAuthBruteforceBoundedExpiry(t *testing.T) {
	g := newAuthBruteforceGuard(newAuthBruteforceTestConfig())
	now := time.Now()
	const n = authBruteforceExpiryBatch * 4
	var ip string
	for i := range n {
		ip = fmt.Sprintf("10.0.0.%d", i)
		g.RecordAuthFailure(ip, false, now.Add(time.Duration(i)))
	}
	// 全部到期时仅批量清理前几条，但当前 IP 仍须立即重新计数。
	g.RecordAuthFailure(ip, false, now.Add(time.Second))
	if len(g.records) != n-authBruteforceExpiryBatch || g.records[ip].failures != 1 {
		t.Fatalf("过期处理有误: records=%d current=%+v", len(g.records), g.records[ip])
	}
	if len(g.pending) != len(g.records) || len(g.locked) != 0 {
		t.Fatal("过期索引与来源表不一致")
	}
}

func BenchmarkAuthBruteforceNewSource(b *testing.B) {
	cfg := newAuthBruteforceTestConfig()
	cfg.SessionAuthBruteforceLockDuration.Set(time.Hour)
	g := newAuthBruteforceGuard(cfg)
	now := time.Now()
	ips := make([]string, g.maxTrackedIPs+1)
	for i := range ips {
		ips[i] = fmt.Sprintf("10.0.%d.%d:1234", i/256, i%256)
		if i < g.maxTrackedIPs {
			g.RecordAuthFailure(ips[i], false, now.Add(time.Duration(i)))
		}
	}
	i := g.maxTrackedIPs
	b.ReportAllocs()
	for b.Loop() {
		g.RecordAuthFailure(ips[i%len(ips)], false, now.Add(time.Duration(i)))
		i++
	}
}

func TestSessionAuthBruteforceDefaultDisabledKeepsAuthErrors(t *testing.T) {
	config := newProxyConfig()
	config.SessionAuth = "secret"
	config.SessionAuthBruteforceEnabled = false

	s, addr := openStartedProxy(t, config)
	defer s.Close()

	c := dialProxy(t, addr)
	defer c.Close()

	for i := 0; i < 4; i++ {
		resp := proxyCall(t, c, "AUTH", "wrong")
		if !resp.IsError() || string(resp.Value) != "ERR invalid password" {
			t.Fatalf("wrong auth resp = %s %q", resp.Type, resp.Value)
		}
	}
	resp := proxyCall(t, c, "AUTH", "secret")
	if !resp.IsString() || string(resp.Value) != "OK" {
		t.Fatalf("correct auth resp = %s %q", resp.Type, resp.Value)
	}
}

func TestSessionAuthBruteforceWrongArityDoesNotRecordFailure(t *testing.T) {
	config := newAuthBruteforceTestConfig()

	s, addr := openStartedProxy(t, config)
	defer s.Close()

	c := dialProxy(t, addr)
	defer c.Close()

	resp := proxyCall(t, c, "AUTH")
	if !resp.IsError() || string(resp.Value) != "ERR wrong number of arguments for 'AUTH' command" {
		t.Fatalf("wrong arity auth resp = %s %q", resp.Type, resp.Value)
	}
	stats := s.Stats(0).SessionAuthBruteforce
	if stats == nil || stats.Failures != 0 || stats.TrackedIPs != 0 {
		t.Fatalf("wrong arity stats = %+v", stats)
	}
}

func TestSessionAuthBruteforceLocksAndUnlocks(t *testing.T) {
	config := newAuthBruteforceTestConfig()

	s, addr := openStartedProxy(t, config)
	defer s.Close()

	c := dialProxy(t, addr)
	defer c.Close()

	for i := 0; i < config.SessionAuthBruteforceMaxFailures; i++ {
		resp := proxyCall(t, c, "AUTH", "wrong")
		if !resp.IsError() || string(resp.Value) != "ERR invalid password" {
			t.Fatalf("wrong auth %d resp = %s %q", i+1, resp.Type, resp.Value)
		}
	}
	resp := proxyCall(t, c, "AUTH", "secret")
	if !resp.IsError() || string(resp.Value) != authBruteforceLockedMessage {
		t.Fatalf("locked auth resp = %s %q", resp.Type, resp.Value)
	}

	assertEventually(t, func() bool {
		resp = proxyCall(t, c, "AUTH", "secret")
		return resp.IsString() && string(resp.Value) == "OK"
	})
}

func TestSessionAuthBruteforceSuccessClearsFailureCount(t *testing.T) {
	config := newAuthBruteforceTestConfig()

	s, addr := openStartedProxy(t, config)
	defer s.Close()

	c := dialProxy(t, addr)
	defer c.Close()

	for i := 0; i < config.SessionAuthBruteforceMaxFailures-1; i++ {
		resp := proxyCall(t, c, "AUTH", "wrong")
		if !resp.IsError() || string(resp.Value) != "ERR invalid password" {
			t.Fatalf("wrong auth before success resp = %s %q", resp.Type, resp.Value)
		}
	}
	resp := proxyCall(t, c, "AUTH", "secret")
	if !resp.IsString() || string(resp.Value) != "OK" {
		t.Fatalf("auth success resp = %s %q", resp.Type, resp.Value)
	}

	for i := 0; i < config.SessionAuthBruteforceMaxFailures-1; i++ {
		resp := proxyCall(t, c, "AUTH", "wrong")
		if !resp.IsError() || string(resp.Value) != "ERR invalid password" {
			t.Fatalf("wrong auth after success resp = %s %q", resp.Type, resp.Value)
		}
	}
	resp = proxyCall(t, c, "AUTH", "secret")
	if !resp.IsString() || string(resp.Value) != "OK" {
		t.Fatalf("auth after reset resp = %s %q", resp.Type, resp.Value)
	}
}

func TestSessionAuthBruteforceNoSessionAuthNoFailureRecord(t *testing.T) {
	config := newAuthBruteforceTestConfig()
	config.SessionAuth = ""

	s, addr := openStartedProxy(t, config)
	defer s.Close()

	c := dialProxy(t, addr)
	defer c.Close()

	resp := proxyCall(t, c, "AUTH", "anything")
	if !resp.IsError() || string(resp.Value) != "ERR Client sent AUTH, but no password is set" {
		t.Fatalf("auth without session_auth resp = %s %q", resp.Type, resp.Value)
	}
	stats := s.Stats(0).SessionAuthBruteforce
	if stats == nil || !stats.Enabled || stats.Failures != 0 || stats.TrackedIPs != 0 {
		t.Fatalf("session auth brute-force stats = %+v", stats)
	}
}

func TestProxyAuthBruteforceAuthorizedSessionUnaffected(t *testing.T) {
	config := newAuthBruteforceTestConfig()

	s, addr := openStartedProxy(t, config)
	defer s.Close()

	authorized := dialProxy(t, addr)
	defer authorized.Close()
	resp := proxyCall(t, authorized, "AUTH", "secret")
	if !resp.IsString() || string(resp.Value) != "OK" {
		t.Fatalf("initial auth resp = %s %q", resp.Type, resp.Value)
	}

	attacker := dialProxy(t, addr)
	defer attacker.Close()
	for i := 0; i < config.SessionAuthBruteforceMaxFailures; i++ {
		resp = proxyCall(t, attacker, "AUTH", "wrong")
		if !resp.IsError() || string(resp.Value) != "ERR invalid password" {
			t.Fatalf("wrong auth resp = %s %q", resp.Type, resp.Value)
		}
	}

	resp = proxyCall(t, authorized, "CLIENT", "LIST")
	if !resp.IsBulkBytes() || len(parseClientList(resp.Value)) == 0 {
		t.Fatalf("authorized CLIENT LIST resp = %s %q", resp.Type, resp.Value)
	}
}

func TestProxyAuthBruteforceStats(t *testing.T) {
	config := newAuthBruteforceTestConfig()

	s, addr := openStartedProxy(t, config)
	defer s.Close()

	c := dialProxy(t, addr)
	defer c.Close()

	for i := 0; i < config.SessionAuthBruteforceMaxFailures; i++ {
		_ = proxyCall(t, c, "AUTH", "wrong")
	}
	stats := s.Stats(0).SessionAuthBruteforce
	if stats == nil || !stats.Enabled || stats.Failures != 3 || stats.Locks != 1 || stats.LockedIPs != 1 || stats.TrackedIPs != 1 {
		t.Fatalf("session auth brute-force stats = %+v", stats)
	}
}
