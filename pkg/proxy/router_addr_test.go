// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

func TestAddressCommandColdConnection(t *testing.T) {
	for _, op := range []string{"PING", "INFO", "SLOTSINFO"} {
		t.Run(op, func(t *testing.T) {
			backend := redistest.NewServer(t, nil)
			cfg := newProxyConfig()
			d := NewRouter(cfg)
			defer d.Close()
			if err := d.FillSlot(&models.Slot{Id: 1, BackendAddr: backend.Addr()}); err != nil {
				t.Fatal(err)
			}
			s := &Session{config: cfg}
			r := &Request{Database: 1, Multi: redisMultiBulk(op, backend.Addr()), Batch: new(sync.WaitGroup)}
			if err := s.handleRequest(r, d); err != nil {
				t.Fatal(err)
			}
			resp, err := s.handleResponse(r)
			if err != nil || !resp.IsString() {
				t.Fatalf("首次请求失败: %v %v", resp, err)
			}
			if got := backend.Commands(); !reflect.DeepEqual(got, [][]string{{"SELECT", "1"}, {op}}) {
				t.Fatalf("后端命令 = %v", got)
			}
			if d.dispatchAddr(&Request{}, "127.0.0.1:1") {
				t.Fatal("不应为未知地址创建连接")
			}
		})
	}
}

func TestAddressQueueDoesNotBlockFill(t *testing.T) {
	d := NewRouter(newProxyConfig())
	defer d.Close()
	const addr = "127.0.0.1:30123"
	if err := d.FillSlot(&models.Slot{Id: 0, BackendAddr: addr}); err != nil {
		t.Fatal(err)
	}
	// 不启动 writer，保证入队阻塞直到该后端被移除。
	bc := &BackendConn{}
	bc.initQueue()
	defer bc.Close()
	bc.state.Set(stateConnected)
	d.pool.primary.Get(addr).conns[0].Store(&[]*BackendConn{bc})
	for range backendInputQueueSize {
		bc.PushBack(&Request{})
	}
	r := &Request{OpStr: "SLOTSINFO", Batch: new(sync.WaitGroup)}
	pushed := make(chan bool, 1)
	go func() { pushed <- d.dispatchAddr(r, addr) }()
	waitUntil(t, func() bool { return bc.spaceWtr.Load() > 0 })
	updated := make(chan error, 1)
	go func() {
		updated <- d.FillSlots([]*models.Slot{{Id: 800, BackendAddr: "127.0.0.1:30124"}, {Id: 0}})
	}()
	select {
	case err := <-updated:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("按地址入队阻塞了拓扑更新")
	}
	if !<-pushed {
		t.Fatal("已选中的地址被误判为不存在")
	}
	r.Batch.Wait()
	if !errors.Is(r.Err, ErrBackendConnReset) {
		t.Fatalf("移除后端时应结束等待，实际错误 = %v", r.Err)
	}
}
