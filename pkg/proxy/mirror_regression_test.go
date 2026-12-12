package proxy

import (
	"context"
	"net"
	"strings"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

func TestMirrorWindowHeldUntilReply(t *testing.T) {
	target := newMirrorTestServer(t)
	target.closeAfter.Store(10) // 记录请求，暂不回包。
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorMaxPipeline = 1
	m := newMirrorSink(config)
	defer m.Close()
	for i := 0; i < 3; i++ {
		m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "k", "v"))
	}
	waitMirror(t, "writer waiting for second slot", func() bool {
		return target.CountCommand("SET") > 0
	})
	if s := m.Stats(false); s.Written != 1 || s.Inflight != 1 || s.Queued != 2 {
		t.Fatalf("unexpected window accounting: %+v", s)
	}
	m.ResetStats()
	target.stopAccepting()
	waitMirror(t, "connection loss", func() bool { return m.Stats(false).Lost == 1 })
	if s := m.Stats(false); s.Written != 0 {
		t.Fatalf("written after reset and disconnect = %d", s.Written)
	}
}

func TestMirrorFullQueueSkipsEncoding(t *testing.T) {
	target := newMirrorTestServer(t)
	target.mode.Store(int32(mirrorTestBlackHole))
	config := newMirrorTestConfig(t, target.Addr())
	config.MirrorQueueSize = 1
	m := newMirrorSink(config)
	defer m.Close()
	r := mirrorTestRequest("SET", FlagWrite, 1, "k", strings.Repeat("v", 2048))
	m.Submit(r) // DB 1 正在等待 SELECT 回复，队列保持满载。
	if n := testing.AllocsPerRun(1000, func() { m.Submit(r) }); n != 0 {
		t.Fatalf("full queue allocated %.1f objects per rejection", n)
	}
	if s := m.Stats(false); s.Commands != 1 || s.Queued != 1 || s.Dropped != 1001 {
		t.Fatalf("unexpected full queue stats: %+v", s)
	}
}

func TestMirrorHandshakeIsNotBusinessProgress(t *testing.T) {
	config := newMirrorTestConfig(t, "test.invalid:6379")
	config.MirrorMaxPipeline = 1
	m := newMirrorSink(config)
	defer m.Close()
	m.dialFunc = func(context.Context, string, string) (net.Conn, error) {
		local, peer := net.Pipe()
		go func() {
			defer peer.Close()
			dec := redis.NewDecoder(peer)
			cmd, err := dec.DecodeMultiBulk()
			if err == nil && string(cmd[0].Value) == "SELECT" {
				if redis.NewEncoder(peer).Encode(RespOK, true) == nil {
					_, _ = dec.DecodeMultiBulk()
				}
			}
		}()
		return local, nil
	}
	for i := 0; i < 64; i++ {
		m.Submit(mirrorTestRequest("SET", FlagWrite, 1, "k", "v"))
	}
	waitMirror(t, "three rounds without a business reply", func() bool {
		s := m.Stats(false)
		return s.Dropped > 0 && s.QueuedBytes == 0
	})
	if s := m.Stats(false); s.Replies != 0 || s.Lost == 0 || s.Dropped+s.Lost != 64 {
		t.Fatalf("unexpected outage accounting: %+v", s)
	}
}

func TestMirrorSuccessIndependentOfClientSocket(t *testing.T) {
	primary := redistest.NewServer(t, nil)
	target := newMirrorTestServer(t)
	config := newMirrorSessionConfig(target.Addr())
	router := newMirrorSessionRouter(t, config, primary.Addr(), target.Addr())
	slow := newWireSession(t, router, nil)
	fast := newWireSession(t, router, nil)
	slow.send(rawRespCommand("SET", "k", "A"))
	// net.Pipe 上第一条客户端响应必然阻塞到 readN。
	waitMirror(t, "mirror before slow client reads", func() bool { return target.CountCommand("SET") == 1 })
	fast.roundTrip(rawRespCommand("SET", "k", "B"))
	waitMirror(t, "fast session reply", func() bool { return target.CountCommand("SET") == 2 })
	slow.readN(1)
	writes := target.CommandsNamed("SET")
	if writes[0][2] != "A" || writes[1][2] != "B" {
		t.Fatalf("mirror order = %v", writes)
	}
}

func TestMirrorWriteModeMixedRawPipeline(t *testing.T) {
	primary := rawMatrixBackend(t)
	target := newMirrorTestServer(t)
	cfg := newMirrorSessionConfig(target.Addr())
	router := newMirrorSessionRouter(t, cfg, primary.Addr(), target.Addr())
	client := newWireSession(t, router, nil)
	enableRawPassthroughStats()
	defer disableRawPassthroughStats()
	req := append(rawRespCommand("GET", "a"), rawRespCommand("SET", "b", "v")...)
	client.send(append(req, rawRespCommand("GET", "c")...))
	if got := string(client.readN(3)); got != "$3\r\nv:a\r\n+OK\r\n$3\r\nv:c\r\n" {
		t.Fatalf("unexpected pipeline reply %q", got)
	}
	waitMirror(t, "mirrored write", func() bool { return router.mirror.Stats(false).Replies == 1 })
	if rawPassthroughDecisions() != 2 || target.CountCommand("GET") != 0 || target.CountCommand("SET") != 1 {
		t.Fatalf("raw decisions=%d mirror commands=%v", rawPassthroughDecisions(), target.Commands())
	}
}

func TestMirrorProtectsAliasesAndTopologyChanges(t *testing.T) {
	alias := newMirrorSink(newMirrorTestConfig(t, "localhost:19000"))
	defer alias.Close()
	if err := alias.protectListener("0.0.0.0:19000"); err == nil {
		t.Fatal("wildcard listener accepted its loopback alias")
	}

	target := newMirrorTestServer(t)
	config := newMirrorTestConfig(t, target.Addr())
	router := NewRouter(config)
	defer router.Close()
	m := router.mirror
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "before", "v"))
	waitMirror(t, "original mirror connection", func() bool { return m.Stats(false).Replies == 1 })
	_, port, _ := net.SplitHostPort(target.Addr())
	host := net.JoinHostPort("localhost", port)
	for _, slot := range []*models.Slot{
		{Id: 0, MigrateFrom: host},
		{Id: 1, ReplicaGroups: [][]string{{host}}},
		{Id: 0},
	} {
		if err := router.FillSlot(slot); err != nil {
			t.Fatal(err)
		}
	}
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "during", "v"))
	waitMirror(t, "replica remains protected", func() bool {
		return m.Stats(false).ConnectErrors >= 3
	})
	if target.CountCommand("SET") != 1 {
		t.Fatal("active mirror socket survived topology conflict")
	}
	if err := router.FillSlot(&models.Slot{Id: 1}); err != nil {
		t.Fatal(err)
	}
	waitMirrorDB0Connected(t, m)
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "after", "v"))
	waitMirror(t, "target removed from source topology", func() bool { return m.Stats(false).Replies == 2 })
}

func TestMirrorTargetProxyVerifiesDatabase(t *testing.T) {
	targetBackend := newMirrorTestServer(t)
	type write struct{ db, value string }
	applied := make(chan write, 8)
	targetBackend.mu.Lock()
	targetBackend.observe = func(db string, args []string) {
		if args[0] == "SET" {
			applied <- write{db, args[2]}
		}
	}
	targetBackend.mu.Unlock()
	targetBackend.setHandler(func(args []string) *redis.Resp {
		if args[0] == "HELLO" {
			return redis.NewErrorf("ERR unknown command 'HELLO'")
		}
		return nil
	})
	cfg := newProxyConfig()
	cfg.ProxyAddr = "127.0.0.1:0"
	cfg.CodisACLEnabled = true
	cfg.BackendNumberDatabases = 3
	target, addr := openStartedProxy(t, cfg)
	defer target.Close()
	db1 := 1
	snapshot := &models.ACL{Revision: 1, Enabled: true}
	for _, name := range []string{"unbound", "bound"} {
		u := &models.ACLUser{Name: name, Enabled: true, Rules: []string{"+@all", "~*"}, PasswordHashes: []string{models.ACLPasswordHash([]byte("test"))}}
		if name == "bound" {
			u.DB = &db1
		}
		snapshot.Users = append(snapshot.Users, u)
	}
	if err := target.SetACL(snapshot); err != nil {
		t.Fatal(err)
	}
	fillProxySlotForKey(t, target, []byte("same-key"), targetBackend.Addr())
	for _, name := range []string{"unbound", "bound"} {
		t.Run(name, func(t *testing.T) {
			config := newMirrorTestConfig(t, addr)
			config.MirrorUsername, config.MirrorPassword = name, "test"
			m := newMirrorSink(config)
			defer m.Close()
			m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "same-key", "zero"))
			m.Submit(mirrorTestRequest("SET", FlagWrite, 2, "same-key", "two"))
			if name == "bound" {
				waitMirror(t, "both mismatched DBs rejected", func() bool { return m.Stats(false).Dropped == 2 })
				if len(applied) != 0 || m.Stats(false).Written != 0 {
					t.Fatal("mismatched DB accepted")
				}
				return
			}
			waitMirror(t, "both writes acknowledged", func() bool { return m.Stats(false).Replies == 2 })
			got := make(map[string]string)
			for len(applied) > 0 {
				w := <-applied
				got[w.db] = w.value
			}
			if got["0"] != "zero" || got["2"] != "two" {
				t.Fatalf("values by effective target DB = %v", got)
			}
		})
	}
}

func TestMirrorProtectsLiveBackendUntilLastConnectionCloses(t *testing.T) {
	target := newMirrorTestServer(t)
	m := newMirrorSink(newMirrorTestConfig(t, target.Addr()))
	defer m.Close()
	m.Start()
	waitMirrorDB0Connected(t, m)
	peer, err := net.ResolveTCPAddr("tcp", target.Addr())
	if err != nil {
		t.Fatal(err)
	}
	releaseA := m.protectBackendPeer(peer)
	releaseB := m.protectBackendPeer(peer)
	releaseA()
	waitMirror(t, "idle mirror disconnected and peer still protected", func() bool {
		return strings.Contains(m.Stats(false).LastError, "overlaps the source")
	})
	releaseB()
	waitMirrorDB0Connected(t, m)
	m.Submit(mirrorTestRequest("SET", FlagWrite, 0, "after", "v"))
	waitMirror(t, "last live source peer released", func() bool { return m.Stats(false).Replies == 1 })
}

func TestMirrorBlocksConnectionStateCommands(t *testing.T) {
	for _, op := range []string{"RESET", "SSUBSCRIBE", "SUNSUBSCRIBE"} {
		_, flag, err := getOpInfo(redisMultiBulk(strings.ToLower(op)))
		if err != nil || !flag.IsNotAllowed() || flag&FlagMirrorDeny == 0 {
			t.Fatalf("%s flags=%v err=%v", op, flag, err)
		}
	}
}
