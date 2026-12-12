// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"container/list"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/assert"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

func TestProxyStats(x *testing.T) {
	t := openTopom(x)
	defer t.Close()

	check := func(succ, fail []string) {
		w, err := t.RefreshProxyStats(time.Second * 5)
		assert.MustNoError(x, err)
		m := w.Wait()
		assert.Must(x, len(m) == len(succ)+len(fail))
		for _, t := range succ {
			s, ok := m[t].(*ProxyStats)
			assert.Must(x, ok && s != nil && s.Stats != nil)
		}
		for _, t := range fail {
			s, ok := m[t].(*ProxyStats)
			assert.Must(x, ok && s != nil && s.Stats == nil)
			assert.Must(x, s.Error != nil)
		}
	}

	p1, c1 := openProxy(x)
	defer c1.Shutdown()

	p2, c2 := openProxy(x)
	defer c2.Shutdown()

	contextCreateProxy(x, t, p1)
	check([]string{p1.Token}, []string{})

	contextCreateProxy(x, t, p2)
	check([]string{p1.Token, p2.Token}, []string{})

	assert.MustNoError(x, c1.Shutdown())
	check([]string{p2.Token}, []string{p1.Token})

	assert.MustNoError(x, c2.Shutdown())
	check([]string{}, []string{p1.Token, p2.Token})

	p3, c3 := openProxy(x)
	defer c3.Shutdown()

	contextCreateProxy(x, t, p3)
	check([]string{p3.Token}, []string{p1.Token, p2.Token})

	contextRemoveProxy(x, t, p1)
	check([]string{p3.Token}, []string{p2.Token})
}

func TestRedisStats(x *testing.T) {
	t := openTopom(x)
	defer t.Close()

	check := func(succ, fail []string) {
		w, err := t.RefreshRedisStats(time.Second * 5)
		assert.MustNoError(x, err)
		m := w.Wait()
		assert.Must(x, len(m) == len(succ)+len(fail))
		for _, addr := range succ {
			s, ok := m[addr].(*RedisStats)
			assert.Must(x, ok && s != nil && s.Stats != nil)
		}
		for _, addr := range fail {
			s, ok := m[addr].(*RedisStats)
			assert.Must(x, ok && s != nil && s.Stats == nil)
			assert.Must(x, s.Error != nil)
		}
	}

	g := &models.Group{Id: 1}

	s1 := newFakeServer(x)
	defer s1.Close()

	s2 := newFakeServer(x)
	defer s2.Close()

	g.Servers = []*models.GroupServer{
		&models.GroupServer{Addr: s1.Addr},
		&models.GroupServer{Addr: s2.Addr},
	}

	check([]string{}, []string{})

	contextCreateGroup(x, t, g)
	check([]string{s1.Addr, s2.Addr}, []string{})

	s1.Close()
	check([]string{s2.Addr}, []string{s1.Addr})

	s2.Close()
	check([]string{}, []string{s1.Addr, s2.Addr})

	s3 := newFakeServer(x)
	defer s3.Close()

	g.Servers = []*models.GroupServer{
		&models.GroupServer{Addr: s3.Addr},
	}
	contextUpdateGroup(x, t, g)
	check([]string{s3.Addr}, []string{})

	contextRemoveGroup(x, t, g)
	check([]string{}, []string{})
}

type fakeServer struct {
	promoted   atomic.Bool
	acceptDone chan struct{}
	net.Listener
	list.List
	Addr    string
	handler func([]string) *redis.Resp
	t       *testing.T
}

func newFakeServer(t *testing.T) *fakeServer {
	return newFakeServerWithHandler(t, nil)
}

func newFakeServerWithHandler(t *testing.T, handler func([]string) *redis.Resp) *fakeServer {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	assert.MustNoError(t, err)
	f := &fakeServer{Listener: l, Addr: l.Addr().String(), handler: handler, t: t, acceptDone: make(chan struct{})}
	go func() {
		defer close(f.acceptDone)
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			f.PushBack(c)
			go f.Serve(c)
		}
	}()
	return f
}

func (s *fakeServer) Close() error {
	// 先停止接收连接，避免测试清理和 PushBack 并发。
	err := s.Listener.Close()
	<-s.acceptDone
	for e := s.List.Front(); e != nil; e = e.Next() {
		e.Value.(net.Conn).Close()
	}
	return err
}

func (s *fakeServer) Serve(c net.Conn) {
	defer c.Close()
	dec := redis.NewDecoder(c)
	enc := redis.NewEncoder(c)
	var multi int
	var promote bool
	for {
		r, err := dec.Decode()
		if err != nil {
			return
		}
		assert.Must(s.t, r.Type == redis.TypeArray && len(r.Array) != 0)
		args := make([]string, len(r.Array))
		for i, a := range r.Array {
			args[i] = string(a.Value)
		}
		if strings.EqualFold(strings.Join(args, " "), "SLAVEOF NO ONE") {
			promote = true
		}
		if strings.EqualFold(args[0], "EXEC") && promote {
			s.promoted.Store(true)
			promote = false
		}
		var resp *redis.Resp
		if s.handler != nil {
			resp = s.handler(args)
		}
		if resp == nil {
			var ok bool
			resp, ok = s.defaultResponse(r, &multi)
			if !ok {
				continue
			}
		}
		assert.MustNoError(s.t, enc.Encode(resp, true))
	}
}

func (s *fakeServer) defaultResponse(r *redis.Resp, multi *int) (*redis.Resp, bool) {
	cmd := strings.ToUpper(string(r.Array[0].Value))
	switch cmd {
	case "HELLO":
		return redis.NewError([]byte("ERR unknown command 'HELLO'")), true
	case "ROLE":
		role := "slave"
		if s.promoted.Load() {
			role = "master"
		}
		return redis.NewArray([]*redis.Resp{redis.NewBulkBytes([]byte(role))}), true
	case "PING":
		return redis.NewString([]byte("PONG")), true
	case "SLOTSINFO":
		return redis.NewArray([]*redis.Resp{}), true
	case "AUTH":
		return redis.NewBulkBytes([]byte("OK")), true
	case "SELECT":
		return redis.NewBulkBytes([]byte("OK")), true
	case "INFO":
		if len(r.Array) == 2 && strings.ToUpper(string(r.Array[1].Value)) == "KEYSPACE" {
			return redis.NewBulkBytes([]byte("# Keyspace\r\n")), true
		}
		return redis.NewBulkBytes([]byte("#Fake Codis Server\r\n" +
			"server_name:valkey\r\nvalkey_version:9.2.1\r\nredis_version:7.2.4\r\n" +
			"loading:0\r\nmaster_link_status:up\r\n")), true
	case "MULTI":
		assert.Must(s.t, *multi == 0)
		(*multi)++
		return redis.NewString([]byte("OK")), true
	case "SLAVEOF", "CLIENT":
		assert.Must(s.t, *multi != 0)
		(*multi)++
		return redis.NewString([]byte("QUEUED")), true
	case "EXEC":
		assert.Must(s.t, *multi != 0)
		resp := redis.NewArray([]*redis.Resp{})
		for i := 1; i < *multi; i++ {
			resp.Array = append(resp.Array, redis.NewBulkBytes([]byte("OK")))
		}
		*multi = 0
		return resp, true
	case "CONFIG":
		if *multi != 0 {
			(*multi)++
			return redis.NewString([]byte("QUEUED")), true
		}
		assert.Must(s.t, len(r.Array) >= 2)
		var sub = strings.ToUpper(string(r.Array[1].Value))
		var key string
		if len(r.Array) >= 3 {
			key = string(r.Array[2].Value)
		}
		switch {
		case sub == "GET" && key == "maxmemory":
			assert.Must(s.t, len(r.Array) == 3)
			return redis.NewArray([]*redis.Resp{
				redis.NewBulkBytes([]byte("maxmemory")),
				redis.NewInt([]byte("0")),
			}), true
		case sub == "SET" && (key == "masteruser" || key == "masterauth"):
			return redis.NewString([]byte("OK")), true
		default:
			log.Panicf("unknown subcommand of <%s>", cmd)
		}
	case "SLOTSMGRTTAGSLOT":
		return redis.NewArray([]*redis.Resp{
			redis.NewInt([]byte("0")),
			redis.NewInt([]byte("0")),
		}), true
	default:
		log.Panicf("unknown command <%s>", cmd)
	}
	return nil, false
}
