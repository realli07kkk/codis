// Copyright 2026 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	proxyredis "github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

const pipelineTestInfo = "# Replication\r\n" +
	"role:slave\r\n" +
	"master_host:127.0.0.1\r\n" +
	"master_port:6380\r\n" +
	"master_link_status:up\r\n"

// pipelineProbe is a minimal RESP server that reports whether a command other
// than INFO had already arrived before the INFO reply was written. Pipelined
// clients send both commands up front, so the probe sees CONFIG while it is
// still waiting to answer INFO.
type pipelineProbe struct {
	ln        net.Listener
	pipelined atomic.Bool
}

func startPipelineProbe(t *testing.T) *pipelineProbe {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &pipelineProbe{ln: ln}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serveConn(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return p
}

func (p *pipelineProbe) Addr() string { return p.ln.Addr().String() }

func (p *pipelineProbe) serveConn(c net.Conn) {
	defer c.Close()
	dec := proxyredis.NewDecoder(c)
	enc := proxyredis.NewEncoder(c)

	cmdCh := make(chan []string, 16)
	go func() {
		defer close(cmdCh)
		for {
			r, err := dec.Decode()
			if err != nil {
				return
			}
			if r.Type != proxyredis.TypeArray || len(r.Array) == 0 {
				return
			}
			args := make([]string, len(r.Array))
			for i, a := range r.Array {
				args[i] = string(a.Value)
			}
			cmdCh <- args
		}
	}()

	var pending [][]string
	next := func() ([]string, bool) {
		if len(pending) > 0 {
			a := pending[0]
			pending = pending[1:]
			return a, true
		}
		a, ok := <-cmdCh
		return a, ok
	}

	for {
		args, ok := next()
		if !ok {
			return
		}
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			_ = enc.Encode(redistest.Error("ERR unknown command 'HELLO'"), true)
		case "PING":
			_ = enc.Encode(redistest.String("PONG"), true)
		case "INFO":
			// Wait briefly for a command that a pipelined client has already
			// sent. A serial client cannot send one until INFO is answered.
			select {
			case a, ok := <-cmdCh:
				if ok {
					p.pipelined.Store(true)
					pending = append(pending, a)
				}
			case <-time.After(200 * time.Millisecond):
			}
			_ = enc.Encode(redistest.Bulk(pipelineTestInfo), true)
		case "CONFIG":
			_ = enc.Encode(redistest.Array(redistest.Bulk("maxmemory"), redistest.Int("1048576")), true)
		default:
			_ = enc.Encode(redistest.String("PONG"), true)
		}
	}
}

func TestInfoFullIssuesSinglePipelineRoundTrip(t *testing.T) {
	p := startPipelineProbe(t)
	c, err := NewClientNoAuth(p.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	got, err := c.InfoFull()
	if err != nil {
		t.Fatal(err)
	}
	if !p.pipelined.Load() {
		t.Fatal("INFO and CONFIG GET maxmemory were not sent in one pipeline")
	}
	if got["master_addr"] != "127.0.0.1:6380" {
		t.Fatalf("master_addr = %q", got["master_addr"])
	}
	if got["master_link_status"] != "up" {
		t.Fatalf("master_link_status = %q", got["master_link_status"])
	}
	if got["maxmemory"] != "1048576" {
		t.Fatalf("maxmemory = %q", got["maxmemory"])
	}
	// The pipeline must be fully drained so the client stays recyclable.
	if c.Pipeline.Send != c.Pipeline.Recv {
		t.Fatalf("pipeline not drained: %d/%d", c.Pipeline.Send, c.Pipeline.Recv)
	}
	if !c.isRecyclable() {
		t.Fatal("client should be recyclable after InfoFull")
	}
}

func TestInfoFullResultMatchesSerialComputation(t *testing.T) {
	// Compute the expected map the way the old serial implementation did and
	// compare it against InfoFull.
	info, err := parseInfoReply(redistest.Bulk(pipelineTestInfo).Value)
	if err != nil {
		t.Fatal(err)
	}
	info["master_addr"] = net.JoinHostPort(info["master_host"], info["master_port"])
	info["maxmemory"] = "1048576"

	p := startPipelineProbe(t)
	c, err := NewClientNoAuth(p.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	got, err := c.InfoFull()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(info) {
		t.Fatalf("InfoFull = %v, want %v", got, info)
	}
	for k, v := range info {
		if got[k] != v {
			t.Fatalf("InfoFull[%q] = %q, want %q (all = %v)", k, got[k], v, got)
		}
	}
}

func TestInfoOnlyDoesNotQueryConfig(t *testing.T) {
	var sawConfig atomic.Bool
	s := newRedisClientTestServer(t, func(args []string) *redistest.Resp {
		switch strings.ToUpper(args[0]) {
		case "INFO":
			return redistest.Bulk(pipelineTestInfo)
		case "CONFIG":
			sawConfig.Store(true)
			return redistest.Array(redistest.Bulk("maxmemory"), redistest.Int("0"))
		}
		return nil
	})
	c, err := NewClientNoAuth(s.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	got, err := c.InfoOnly()
	if err != nil {
		t.Fatal(err)
	}
	if sawConfig.Load() {
		t.Fatal("InfoOnly must not issue CONFIG GET maxmemory")
	}
	if got["master_link_status"] != "up" {
		t.Fatalf("InfoOnly = %v", got)
	}
	if _, ok := got["master_addr"]; ok {
		t.Fatalf("InfoOnly should not add master_addr: %v", got)
	}
	if _, ok := got["maxmemory"]; ok {
		t.Fatalf("InfoOnly should not add maxmemory: %v", got)
	}
}

func TestPoolClosesConnectionsBeyondIdleCap(t *testing.T) {
	s := newRedisClientTestServer(t, func(args []string) *redistest.Resp {
		return nil
	})
	p := NewPool("", time.Minute)
	defer p.Close()
	p.maxIdlePerAddr = 2

	clients := make([]*Client, 3)
	for i := range clients {
		c, err := NewClientNoAuth(s.Addr(), time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		clients[i] = c
	}
	for _, c := range clients {
		p.PutClient(c)
	}

	p.mu.Lock()
	n := p.pool[s.Addr()].Len()
	p.mu.Unlock()
	if n != 2 {
		t.Fatalf("idle clients for address = %d, want cap 2", n)
	}
	// The third client was closed instead of pooled.
	if !clients[2].broken || clients[2].conn != nil {
		t.Fatal("connection beyond the idle cap was not closed")
	}

	// Close everything still pooled.
	for _, c := range clients {
		c.Close()
	}
}

func TestPoolDefaultIdleCap(t *testing.T) {
	p := NewPool("", 0)
	defer p.Close()
	if p.maxIdlePerAddr != 16 {
		t.Fatalf("default idle cap = %d, want 16", p.maxIdlePerAddr)
	}
}
