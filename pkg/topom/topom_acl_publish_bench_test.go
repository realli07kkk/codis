// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
	proxyredis "github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
	redisclient "github.com/CodisLabs/codis/pkg/utils/redis"
)

const (
	aclBenchNodes    = 16
	aclBenchUsers    = 20
	aclBenchProxies  = 8
	aclBenchRTT      = 200 * time.Microsecond
	aclBenchProxyRTT = 2 * time.Millisecond
)

func newACLBenchTopom(b *testing.B) *Topom {
	b.Helper()
	cfg := aclTestConfig("topom_acl_bench")
	cfg.AdminAddr = "127.0.0.1:0"
	tp, err := New(modelstest.NewState().NewClient(), cfg)
	if err != nil {
		b.Fatal(err)
	}
	if err := tp.Start(false); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = tp.Close() })
	return tp
}

func aclBenchACL(users int) *models.ACL {
	acl := &models.ACL{Revision: 1, Enabled: true}
	for i := 0; i < users; i++ {
		acl.Users = append(acl.Users, aclTestUser(fmt.Sprintf("user%02d", i), fmt.Sprintf("secret%02d", i)))
	}
	return acl
}

func aclBenchServers(b *testing.B, n int) []string {
	b.Helper()
	var addrs []string
	for i := 0; i < n; i++ {
		srv := newACLWireServer(b, func(args []string) *proxyredis.Resp {
			return redistest.OK()
		})
		srv.batchDelay = aclBenchRTT
		addrs = append(addrs, srv.Addr())
	}
	return addrs
}

// serialACLServerSync reproduces the pre-D6 Stage 1: one fresh connection with
// a connection-time PING per node, then one round trip per command.
func serialACLServerSync(tp *Topom, addrs []string, acl *models.ACL) error {
	cmds := tp.aclServerCommands(acl, nil)
	for _, addr := range addrs {
		c, err := redisclient.NewClientNoAuth(addr, aclRedisSyncTimeout)
		if err != nil {
			return err
		}
		for _, cmd := range cmds {
			if _, err := c.Do(cmd.args[0], aclCommandArgs(cmd.args[1:])...); err != nil {
				c.Close()
				return err
			}
		}
		c.Close()
	}
	return nil
}

// BenchmarkACLStage1Serial is the pre-D6 baseline (node-serial, command-serial).
func BenchmarkACLStage1Serial(b *testing.B) {
	tp := newACLBenchTopom(b)
	addrs := aclBenchServers(b, aclBenchNodes)
	acl := aclBenchACL(aclBenchUsers)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := serialACLServerSync(tp, addrs, acl); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkACLStage1Concurrent is the D6 fan-out: bounded concurrency plus one
// pipeline per node.
func BenchmarkACLStage1Concurrent(b *testing.B) {
	tp := newACLBenchTopom(b)
	addrs := aclBenchServers(b, aclBenchNodes)
	acl := aclBenchACL(aclBenchUsers)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := tp.syncACLToRedisAddrs(addrs, acl, nil, aclPublishConcurrency); err != nil {
			b.Fatal(err)
		}
	}
}

func benchmarkProxyFanout(b *testing.B, serial bool) {
	tp := newACLBenchTopom(b)
	ctx := &context{proxy: make(map[string]*models.Proxy)}
	for i := 0; i < aclBenchProxies; i++ {
		token := fmt.Sprintf("proxy%02d", i)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(aclBenchProxyRTT)
			w.WriteHeader(http.StatusOK)
		}))
		b.Cleanup(srv.Close)
		u, err := url.Parse(srv.URL)
		if err != nil {
			b.Fatal(err)
		}
		ctx.proxy[token] = &models.Proxy{Token: token, AdminAddr: u.Host}
	}
	acl := aclBenchACL(1)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if serial {
			for _, p := range ctx.proxy {
				_ = tp.newProxyClient(p).SetACL(acl)
			}
		} else {
			_, _ = tp.syncACLToProxies(ctx, acl)
		}
	}
}

// BenchmarkACLStage3Serial is the pre-D6 proxy push (one round trip per proxy).
func BenchmarkACLStage3Serial(b *testing.B) { benchmarkProxyFanout(b, true) }

// BenchmarkACLStage3Concurrent is the D6 concurrent proxy fan-out.
func BenchmarkACLStage3Concurrent(b *testing.B) { benchmarkProxyFanout(b, false) }
