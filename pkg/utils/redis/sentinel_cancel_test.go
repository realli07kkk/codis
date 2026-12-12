package redis

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

func TestSentinelCancelAfterSubscription(t *testing.T) {
	server := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if strings.EqualFold(args[0], "SUBSCRIBE") {
			return redistest.Array(redistest.Bulk("subscribe"), redistest.Bulk("+switch-master"), redistest.Int("1"))
		}
		return redistest.OK()
	})
	for i := 0; i < 5; i++ {
		s := NewSentinel("test", "")
		ack := make(chan struct{})
		done := make(chan struct{})
		go func() { defer close(done); s.Subscribe([]string{server.Addr()}, time.Second, func() { close(ack) }) }()
		select {
		case <-ack:
		case <-time.After(time.Second):
			t.Fatal("missing ack")
		}
		s.Cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("missing stop")
		}
	}
	time.Sleep(80 * time.Millisecond)
}

func TestSentinelMonitorNamedBackend(t *testing.T) {
	server := newRedisClientTestServer(t, func(args []string) *redistest.Resp {
		if len(args) > 1 && strings.EqualFold(args[1], "get-master-addr-by-name") {
			return redistest.Array()
		}
		return redistest.OK()
	})
	s := NewSentinelWithAuthIdentity("prod", RedisAuthIdentity{Username: "monitor", Password: "secret"})
	defer s.Cancel()
	c, err := NewClientNoAuth(server.Addr(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := s.monitorGroupsCommand(c, server.Addr(), &MonitorConfig{Quorum: 2}, map[int]*net.TCPAddr{1: {IP: net.ParseIP("127.0.0.1"), Port: 6379}}); err != nil {
		t.Fatal(err)
	}
	if !redisCommandExistsFold(redisUserCommands(server.Commands()), []string{"SENTINEL", "set", "prod-1", "auth-user", "monitor", "auth-pass", "secret"}) {
		t.Fatal("missing backend identity")
	}
}

func TestSentinelCancelDuringHandshake(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	s := NewSentinel("prod", "")
	done := make(chan struct{})
	go func() { defer close(done); s.Subscribe([]string{l.Addr().String()}, time.Minute, func() {}) }()
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	s.Cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("blocked handshake outlived cancellation")
	}
}
