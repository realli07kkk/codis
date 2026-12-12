package topom

import (
	stdcontext "context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
	"github.com/CodisLabs/codis/pkg/proxy"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
	rdb "github.com/CodisLabs/codis/pkg/utils/redis"
)

func TestCommunicationRetiredStats(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	addrs := []string{}
	for i := 1; i <= 10; i++ {
		be := redistest.NewServer(t, statsTestHandler)
		addrs = append(addrs, be.Addr())
		contextCreateGroup(t, tm, statsTestGroup(i, be.Addr()))
		st := refreshRedisStats(t, tm, be.Addr())
		if st.Error != nil || st.Timeout {
			t.Fatalf("no success: %+v", st)
		}
		if err := tm.GroupDelServer(i, be.Addr()); err != nil {
			t.Fatal(err)
		}
		if err := tm.RemoveGroup(i); err != nil {
			t.Fatal(err)
		}
	}
	f, e := tm.RefreshRedisStats(time.Second)
	if e != nil {
		t.Fatal(e)
	}
	f.Wait()
	tm.stats.poolMu.Lock()
	defer tm.stats.poolMu.Unlock()
	alive := 0
	for _, addr := range addrs {
		if c := tm.stats.clients[addr]; c != nil {
			if _, e := c.Do("PING"); e == nil {
				alive++
			}
		}
	}
	t.Logf("servers in refresh=%d removed addresses with working stats connection=%d maxmemory cache=%d", len(f.Wait()), alive, len(tm.stats.maxmemory.at))
	if alive != 0 || len(tm.stats.clients) != 0 || len(tm.stats.maxmemory.at) != 0 {
		t.Fatal("unexpected communication state")
	}
}
func TestCommunicationPreparedStuck(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	var recovered atomic.Bool
	f := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if args[0] == "ROLE" {
			if recovered.Load() {
				return redistest.Array(redistest.Bulk("master"))
			}
			return redistest.Error("ERR transient")
		}
		return redistest.OK()
	})
	contextCreateGroup(t, tm, statsTestGroup(1, "127.0.0.1:10001", f.Addr()))
	reviewSlots(t, tm)
	p, c := reviewLocalProxy(t)
	defer c.Shutdown()
	if e := tm.CreateProxy(p.AdminAddr); e != nil {
		t.Fatal(e)
	}
	err := tm.GroupPromoteServer(1, f.Addr())
	if err == nil {
		t.Fatal("promotion unexpectedly succeeded")
	}
	h, e := tm.Health(nil, false)
	if e != nil {
		t.Fatal(e)
	}
	slots, e := c.Slots()
	if e != nil {
		t.Fatal(e)
	}
	t.Logf("role error=%v group state=%s proxy slot locked=%v", err, h.Groups[0].Promoting, slots[12].Locked)
	if !slots[12].Locked || h.Groups[0].Promoting != "prepared" {
		t.Fatal("unexpected communication state")
	}
	snap, e := tm.codisTopologySnapshot()
	if e != nil {
		t.Fatal(e)
	}
	_, e = snap.shards(true)
	t.Logf("prepared and locked group: migration topology complete=%t, current target resolution error=%v", snap.topology().Complete, e)
	if e == nil || snap.topology().Complete {
		t.Fatal("locked slots should prevent data migration")
	}
	recovered.Store(true)
	tm.resumePromotions()
	slots, e = c.Slots()
	if e != nil || slots[12].Locked || slots[12].BackendAddr != f.Addr() || getGroup(t, tm, 1).Promoting.State != "" {
		t.Fatal("promotion did not resume safely")
	}
}

func TestCommunicationPitrOvertakes(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	a := redistest.NewServer(t, statsTestHandler)
	b := redistest.NewServer(t, statsTestHandler)
	contextCreateGroup(t, tm, statsTestGroup(1, a.Addr(), b.Addr()))
	d := &topomPitrDeps{topom: tm}
	job := &PitrJob{mu: &sync.Mutex{}, ID: "test", ServerAddr: a.Addr()}
	if e := tm.pitr.stepValidate(stdcontext.Background(), job, d); e != nil {
		t.Fatal(e)
	}
	if e := d.checkMaintenance(stdcontext.Background(), job, true); e != nil {
		t.Fatal(e)
	}
	if e := tm.SwitchMasters(map[int]string{1: b.Addr()}); e == nil {
		t.Fatal("switched group under maintenance")
	}
	// 模拟绕过本进程维护锁的外部修改。
	contextUpdateGroup(t, tm, statsTestGroup(1, b.Addr(), a.Addr()))
	_, primary, e := d.GroupOfServer(b.Addr())
	if e != nil || !primary {
		t.Fatal("master change missing")
	}
	e = tm.pitr.stepResync(stdcontext.Background(), job, d)
	t.Logf("after master A->B, resync error=%v new primary B received SLAVEOF=%d", e, b.CountCommand("SLAVEOF"))
	if e == nil || b.CountCommand("SLAVEOF") != 0 {
		t.Fatal("unexpected communication state")
	}
}
func TestCommunicationPitrAmbiguousStop(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	var refused atomic.Bool
	a := redistest.NewServer(t, func(args []string) *redistest.Resp {
		switch strings.ToUpper(args[0]) {
		case "INFO":
			return redistest.Bulk("role:master\r\nprocess_id:" + strconv.Itoa(os.Getpid()) + "\r\n")
		case "SHUTDOWN":
			refused.Store(true)
			return redistest.Error("ERR shutdown denied")
		case "PING":
			if refused.Load() {
				return redistest.Error("ERR busy")
			}
		}
		return statsTestHandler(args)
	})
	d := &topomPitrDeps{topom: tm}
	e := d.Shutdown(stdcontext.Background(), a.Addr())
	t.Logf("SHUTDOWN rejected=%t PING attempts=%d dashboard shutdown result=%v", refused.Load(), a.CountCommand("PING"), e)
	if e == nil || !refused.Load() {
		t.Fatal("unexpected communication state")
	}
}
func TestCommunicationLostProxy(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	old := redistest.NewServer(t, statsTestHandler)
	next := redistest.NewServer(t, statsTestHandler)
	contextCreateGroup(t, tm, statsTestGroup(1, old.Addr()))
	contextCreateGroup(t, tm, statsTestGroup(2, next.Addr()))
	contextUpdateSlotMapping(t, tm, &models.SlotMapping{Id: 12, GroupId: 1})
	p, c := reviewLocalProxy(t)
	defer c.Shutdown()
	if e := tm.CreateProxy(p.AdminAddr); e != nil {
		t.Fatal(e)
	}
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "admin outage", 503) }))
	defer bad.Close()
	ctx, e := tm.newContext()
	if e != nil {
		t.Fatal(e)
	}
	q := *ctx.proxy[p.Token]
	q.AdminAddr = strings.TrimPrefix(bad.URL, "http://")
	if e := tm.storeUpdateProxy(&q); e != nil {
		t.Fatal(e)
	}
	if e := tm.RemoveProxy(p.Token, true); e == nil {
		t.Fatal("removed a serving proxy")
	}
	if err := tm.SlotsAssignGroup([]*models.SlotMapping{{Id: 12, GroupId: 2}}); err == nil {
		t.Fatal("reassigned slot while proxy still serving")
	}
	st, e := c.StatsSimple()
	if e != nil {
		t.Fatal(e)
	}
	slots, e := c.Slots()
	if e != nil {
		t.Fatal(e)
	}
	view, e := tm.Health(nil, false)
	if e != nil {
		t.Fatal(e)
	}
	t.Logf("admin outage + force removal: proxy online=%t still on group=%d dashboard slot group=%d proxy count=%d", st.Online, slots[12].BackendAddrGroupId, tm.topo.Load().slots[12].GroupId, len(view.Proxies))
	if !st.Online || slots[12].BackendAddrGroupId != 1 || tm.topo.Load().slots[12].GroupId != 1 || len(view.Proxies) != 1 {
		t.Fatal("unexpected communication state")
	}
}
func TestCommunicationMigrationAllowsUnrelatedPromotion(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	src := newAdmissionFakeServer(t, "valkey", "tmp-review-A")
	defer src.Close()
	dst := newAdmissionFakeServer(t, "valkey", "tmp-review-B")
	defer dst.Close()
	srv := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if args[0] == "ROLE" {
			return redistest.Array(redistest.Bulk("master"))
		}
		return redistest.OK()
	})
	contextCreateGroup(t, tm, statsTestGroup(400, "127.0.0.1:10001", srv.Addr()))
	start := migratingSlot(t, tm, src, dst)
	block := make(chan struct{})
	seen := make(chan struct{})
	src.setBatch(func(n int64) *redistest.Resp {
		if n == 1 {
			close(seen)
			<-block
		}
		return redistest.Array(redistest.Int("0"), redistest.Int("0"))
	})
	done := start()
	select {
	case <-seen:
	case <-time.After(3 * time.Second):
		close(block)
		t.Fatal("no batch")
	}
	e := tm.GroupPromoteServer(400, srv.Addr())
	close(block)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if e != nil {
		t.Fatalf("unrelated promotion blocked: %v", e)
	}
}
func TestCommunicationQPSDoesNotMaskHealthyBackend(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	qpsStarted := make(chan struct{})
	finish := make(chan struct{})
	serve := make(chan struct{})
	responded := make(chan struct{})
	be := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if strings.EqualFold(args[0], "CONFIG") {
			close(serve)
			<-qpsStarted
			close(responded)
		}
		return statsTestHandler(args)
	})
	httpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(qpsStarted); <-finish; w.WriteHeader(200) }))
	defer httpSrv.Close()
	contextCreateGroup(t, tm, statsTestGroup(1, be.Addr()))
	contextCreateProxy(t, tm, &models.Proxy{Id: 1, Token: "qps", AdminAddr: strings.TrimPrefix(httpSrv.URL, "http://")})
	start := time.Now()
	f, err := tm.RefreshRedisStats(tm.statsCollectTimeout())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-serve:
	case <-time.After(3 * time.Second):
		t.Fatal("backend not called")
	}
	sent := make(chan error, 1)
	go func() { _, e := tm.UpdateProxyQPSLimit(&ProxyQPSLimitUpdateRequest{Limit: 44}); sent <- e }()
	<-responded
	elapsed := time.Since(start)
	st := f.Wait()[be.Addr()].(*RedisStats)
	close(finish)
	if e := <-sent; e != nil {
		t.Fatal(e)
	}
	published := waitForStatsView(t, tm, be.Addr())
	t.Logf("healthy backend returned INFO + CONFIG in %s; held QPS push for %s; health timeout=%v, published=%v", elapsed, time.Since(start), st.Timeout, published.Timeout)
	if elapsed >= time.Second || st.Timeout || published.Timeout {
		t.Fatal("unexpected communication state")
	}
}

func reviewServer(t *testing.T) *rdb.Client {
	t.Helper()
	return startCommunicationServer(t, false)
}

func startCommunicationServer(t *testing.T, sentinel bool) *rdb.Client {
	t.Helper()
	l, e := net.Listen("tcp4", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	addr := l.Addr().String()
	port := l.Addr().(*net.TCPAddr).Port
	l.Close()
	dir := t.TempDir()
	path := os.Getenv("CODIS_TEST_CODIS_SERVER")
	if path == "" {
		t.Skip("设置 CODIS_TEST_CODIS_SERVER 为本地 codis-server 绝对路径以运行集成测试")
	}
	cfg := filepath.Join(dir, "review.conf")
	config := "bind 127.0.0.1\nport " + strconv.Itoa(port) + "\nloglevel warning\n"
	args := []string{cfg}
	if sentinel {
		args = append(args, "--sentinel")
	} else {
		config += "save \"\"\nappendonly no\ncodis-enabled yes\nrepl-diskless-sync-delay 0\n"
	}
	if e = os.WriteFile(cfg, []byte(config), 0600); e != nil {
		t.Fatal(e)
	}
	cmd := exec.Command(path, args...)
	cmd.Dir = dir
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout
	if e = cmd.Start(); e != nil {
		t.Fatal(e)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() { _ = cmd.Process.Signal(os.Interrupt); <-done })
	time.Sleep(60 * time.Millisecond)
	for i := 0; i < 100; i++ {
		c, e := rdb.NewClientNoAuth(addr, 4*time.Second)
		if e == nil {
			t.Cleanup(func() { c.Close() })
			return c
		}
		time.Sleep(time.Millisecond * 12)
	}
	t.Fatal("local backend not ready")
	return nil
}
func reviewDo(t *testing.T, c *rdb.Client, cmd string, args ...any) any {
	t.Helper()
	rep, e := c.Do(cmd, args...)
	if e != nil {
		t.Fatalf("%s: %v", cmd, e)
	}
	return rep
}

func TestCommunicationLateReparent(t *testing.T) {
	a := reviewServer(t)
	b := reviewServer(t)
	tm := openTopomWithConfig(t, newStatsTestConfig())
	defer tm.Close()
	if e := tm.CreateGroup(1); e != nil {
		t.Fatal(e)
	}
	for _, c := range []*rdb.Client{a, b} {
		if e := tm.GroupAddServer(1, "", c.Addr); e != nil {
			t.Fatal(e)
		}
	}
	ah, ap, _ := net.SplitHostPort(a.Addr)
	reviewDo(t, b, "SLAVEOF", ah, ap)
	deadline := time.Now().Add(6 * time.Second)
	for {
		info, e := b.Info()
		if e == nil && info["master_link_status"] == "up" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("not a replica yet %v", e)
		}
		time.Sleep(40 * time.Millisecond)
	}
	if e := tm.SyncCreateAction(b.Addr); e != nil {
		t.Fatal(e)
	}
	addr, e := tm.SyncActionPrepare()
	if e != nil || addr != b.Addr {
		t.Fatalf("prepare %s %v", addr, e)
	}
	exec, e := tm.newSyncActionExecutor(addr)
	if e != nil || exec == nil {
		t.Fatalf("executor %v", e)
	}
	if e := tm.GroupPromoteServer(1, b.Addr); e != nil {
		t.Fatal(e)
	}
	role := func() string {
		c, e := rdb.NewClientNoAuth(b.Addr, time.Second)
		if e != nil {
			t.Fatal(e)
		}
		defer c.Close()
		v, e := c.Role()
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	before := role()
	if e := exec(); e == nil {
		t.Fatal("stale sync accepted")
	}
	if e := tm.SyncActionComplete(b.Addr, false); e != nil {
		t.Fatal(e)
	}
	after := role()
	g := getGroup(t, tm, 1)
	t.Logf("B after promotion: %s, after previous sync action: %s, dashboard primary remains B=%t", before, after, g.Servers[0].Addr == b.Addr)
	if before != "MASTER" || after != "MASTER" || g.Servers[0].Addr != b.Addr {
		t.Error("unexpected communication state")
	}
}

func reviewSlots(t *testing.T, tm *Topom) {
	all := make([]*models.SlotMapping, MaxSlotNum)
	for i := range all {
		all[i] = &models.SlotMapping{Id: i, GroupId: 1}
	}
	if e := tm.store.UpdateSlotMappings(all); e != nil {
		t.Fatal(e)
	}
	tm.dirtyCacheAll()
}
func TestCommunicationManualBroadcast(t *testing.T) {
	tm := openTopomWithConfig(t, newStatsTestConfig())
	defer tm.Close()
	be := redistest.NewServer(t, statsTestHandler)
	contextCreateGroup(t, tm, statsTestGroup(1, be.Addr()))
	reviewSlots(t, tm)
	cfg := proxy.NewDefaultConfig()
	cfg.AdminAddr = "127.0.0.1:0"
	cfg.ProxyAddr = "127.0.0.1:0"
	cfg.ProxyHeapPlaceholder = 0
	cfg.ProxyMaxOffheapBytes = 0
	cfg.HotKeyCacheEnabled = true
	cfg.HotKeyCacheKeys = []string{"demo"}
	cfg.HotKeyCacheBroadcastEnabled = true
	p, e := proxy.New(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	if e = tm.CreateProxy(p.Model().AdminAddr); e != nil {
		t.Fatal(e)
	}
	c, e := rdb.NewClientNoAuth(p.Model().ProxyAddr, time.Second)
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	reviewDo(t, c, "SET", "demo", "first")
	time.Sleep(100 * time.Millisecond)
	before := p.Stats(0).HotKeyCache.BroadcastAttempts
	p.SetTopomAdminAddr(tm.Model().AdminAddr)
	reviewDo(t, c, "SET", "demo", "second")
	time.Sleep(100 * time.Millisecond)
	after := p.Stats(0).HotKeyCache.BroadcastAttempts
	t.Logf("configured hot key source, attempts after manual onboarding=%d; after automatic path sets dashboard address=%d", before, after)
	if before != 1 || after != 2 {
		t.Fatal("unexpected communication state")
	}
}

func reviewLocalProxy(t *testing.T) (*models.Proxy, *proxy.ApiClient) {
	cfg := proxy.NewDefaultConfig()
	cfg.AdminAddr = "127.0.0.1:0"
	cfg.ProxyAddr = "127.0.0.1:0"
	cfg.ProductName = config.ProductName
	cfg.ProductAuth = config.ProductAuth
	cfg.ProxyHeapPlaceholder = 0
	cfg.ProxyMaxOffheapBytes = 0
	p, e := proxy.New(cfg)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { p.Close() })
	c := proxy.NewApiClient(p.Model().AdminAddr)
	c.SetXAuth(cfg.ProductName, cfg.ProductAuth, p.Model().Token)
	model, e := c.Model()
	if e != nil {
		t.Fatal(e)
	}
	return model, c
}

func TestCommunicationPendingAfterSwitch(t *testing.T) {
	src := reviewServer(t)
	next := reviewServer(t)
	prev := redistest.NewServer(t, func(args []string) *redistest.Resp {
		switch strings.ToUpper(args[0]) {
		case "INFO":
			return redistest.Bulk("# Server\r\nserver_name:valkey\r\nrun_id:prev-review\r\n")
		case "SLOTSINFO":
			return redistest.Array([]*redistest.Resp{}...)
		case "SLOTSRESTORE-ASYNC":
			return redistest.Error("ERR simulated restore failure")
		}
		return redistest.OK()
	})
	tm := openTopomWithConfig(t, newStatsTestConfig())
	defer tm.Close()
	k := "{review-pending}:primary"
	sid := int(proxy.Hash([]byte(k)) % MaxSlotNum)
	reviewDo(t, src, "SET", k, "source")
	contextCreateGroup(t, tm, statsTestGroup(1, src.Addr))
	contextCreateGroup(t, tm, statsTestGroup(2, prev.Addr(), next.Addr))
	m := &models.SlotMapping{Id: sid, GroupId: 1}
	m.Action.State = models.ActionMigrating
	m.Action.TargetId = 2
	contextUpdateSlotMapping(t, tm, m)
	first := tm.processSlotAction(sid)
	if first == nil || prev.CountCommand("SLOTSRESTORE-ASYNC") == 0 {
		t.Fatalf("failure at wrong phase: %v", first)
	}
	// 删除原键后仍应由源端处理同 tag 新键，直至原批次确认。
	reviewDo(t, src, "DEL", k)
	other := "{review-pending}:other"
	reviewDo(t, src, "SLOTSMGRT-EXEC-WRAPPER", other, "SET", other, "yes")
	if reviewDo(t, src, "GET", other) != "yes" {
		t.Fatal("pending tag lost source ownership")
	}
	if err := tm.SwitchMasters(map[int]string{2: next.Addr}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		e := tm.processSlotAction(sid)
		t.Logf("retry=%d, error=%v, state=%s", i+1, e, getSlotMapping(t, tm, sid).Action.State)
		if e == nil || !strings.Contains(e.Error(), "original target") {
			t.Fatal("unexpected communication state")
		}
	}
	blocked := getSlotMapping(t, tm, sid)
	if blocked.Action.OriginalTarget != prev.Addr() || !strings.Contains(blocked.Action.Blocked, "DB 0") || !strings.Contains(blocked.Action.Blocked, next.Addr) {
		t.Fatalf("suspension not recorded: %s", blocked.Encode())
	}
	if _, ok, err := tm.SlotActionPrepare(); ok || err != nil {
		t.Fatalf("blocked slot scheduled %v %v", ok, err)
	}
}
func TestCommunicationMigrationPreservesWrites(t *testing.T) {
	src := reviewServer(t)
	dst := reviewServer(t)
	cfg := proxy.NewDefaultConfig()
	cfg.ProxyHeapPlaceholder = 0
	cfg.ProxyMaxOffheapBytes = 0
	cfg.ProxyAddr = "127.0.0.1:0"
	cfg.AdminAddr = "127.0.0.1:0"
	p, e := proxy.New(cfg)
	if e != nil {
		t.Fatal(e)
	}
	defer p.Close()
	for i := 0; i < MaxSlotNum; i++ {
		if e = p.FillSlot(&models.Slot{Id: i, BackendAddr: src.Addr}); e != nil {
			t.Fatal(e)
		}
	}
	if e = p.Start(); e != nil {
		t.Fatal(e)
	}
	cli, e := rdb.NewClientNoAuth(p.Model().ProxyAddr, 4*time.Second)
	if e != nil {
		t.Fatal(e)
	}
	defer cli.Close()
	route := func(key string, method int, from string, to string) int {
		sid := int(proxy.Hash([]byte(key)) % MaxSlotNum)
		if e := p.FillSlot(&models.Slot{Id: sid, BackendAddr: to, MigrateFrom: from, ForwardMethod: method}); e != nil {
			t.Fatal(e)
		}
		return sid
	}
	m := models.ForwardSemiAsync
	missing := "{x}:absent"
	exists := "{x}:present"
	route(exists, m, "", src.Addr)
	reviewDo(t, cli, "XADD", exists, "1-0", "f", "hello")
	before := reviewDo(t, cli, "XREAD", "STREAMS", missing, exists, "0-0", "0-0")
	route(exists, m, src.Addr, dst.Addr)
	during := reviewDo(t, cli, "XREAD", "STREAMS", missing, exists, "0-0", "0-0")
	rev := reviewDo(t, cli, "XREAD", "STREAMS", exists, missing, "0-0", "0-0")
	t.Logf("XREAD before=%v while migrating (missing first)=%v (existing first)=%v", before, during, rev)
	if before == nil || !reflect.DeepEqual(before, during) || !reflect.DeepEqual(before, rev) {
		t.Error("XREAD results differ")
	}
	route("{y}:in", m, "", src.Addr)
	reviewDo(t, cli, "SADD", "{y}:in", "v")
	route("{y}:in", m, src.Addr, dst.Addr)
	members := reviewDo(t, cli, "SUNIONSTORE", "{y}:out", "{y}:in")
	t.Logf("SUNIONSTORE same tag, absent destination: input size=%v reply=%v", reviewDo(t, src, "SCARD", "{y}:in"), members)
	if members != int64(1) {
		t.Error("SUNIONSTORE results differ")
	}
	route("{z}:value", m, "", src.Addr)
	reviewDo(t, cli, "SET", "{z}:value", "old")
	z := route("{z}:value", m, src.Addr, dst.Addr)
	ack := reviewDo(t, cli, "EVAL", "if redis.call('exists',KEYS[1])==0 then return redis.call('set',KEYS[2],ARGV[1]) end", 2, "{z}:absent", "{z}:value", "new")
	dstBefore := reviewDo(t, dst, "GET", "{z}:value")
	rem, err := src.MigrateSlotAsync(z, dst.Addr, &rdb.MigrateSlotAsyncOption{MaxBulks: 500, MaxBytes: 32 * 1024 * 1024, NumKeys: 2000, Timeout: 3 * time.Second})
	if err != nil || rem != 0 {
		t.Fatalf("tag move: remaining %d err=%v", rem, err)
	}
	route("{z}:value", m, "", dst.Addr)
	dstAfter := reviewDo(t, cli, "GET", "{z}:value")
	t.Logf("EVAL same tag missing first key: ACK=%v target before migration=%v final GET=%v", ack, dstBefore, dstAfter)
	if ack != "OK" || dstAfter != "new" {
		t.Error("EVAL lost confirmed write")
	}
	for _, method := range []int{models.ForwardSemiAsync, models.ForwardSync} {
		sid := route("", method, "", src.Addr)
		reviewDo(t, cli, "SET", "", "old")
		route("", method, src.Addr, dst.Addr)
		ack := reviewDo(t, cli, "SET", "", "new")
		seen := reviewDo(t, cli, "GET", "")
		var n int
		if method == models.ForwardSemiAsync {
			n, e = src.MigrateSlotAsync(sid, dst.Addr, &rdb.MigrateSlotAsyncOption{MaxBulks: 500, MaxBytes: 32 * 1024 * 1024, NumKeys: 2000, Timeout: 3 * time.Second})
		} else {
			n, e = src.MigrateSlot(sid, dst.Addr)
		}
		if e != nil || n != 0 {
			t.Fatalf("move %d: remaining %d err=%v", sid, n, e)
		}
		route("", method, "", dst.Addr)
		after := reviewDo(t, cli, "GET", "")
		t.Logf("empty string key, forward=%d: SET ack=%v GET before=%v GET after=%v", method, ack, seen, after)
		if ack != "OK" || seen != "new" || after != "new" {
			t.Error("empty key results differ")
		}
		reviewDo(t, cli, "DEL", "")
	}
}

func TestCommunicationAutoFailover(t *testing.T) {
	old := reviewServer(t)
	b := reviewServer(t)
	other := reviewServer(t)
	tm := openTopomWithConfig(t, newStatsTestConfig())
	defer tm.Close()
	contextCreateGroup(t, tm, statsTestGroup(1, old.Addr, b.Addr, other.Addr))
	host, port, _ := net.SplitHostPort(old.Addr)
	reviewDo(t, old, "SET", "confirmed", "yes")
	for _, replica := range []*rdb.Client{b, other} {
		reviewDo(t, replica, "SLAVEOF", host, port)
		deadline := time.Now().Add(6 * time.Second)
		for {
			info, e := replica.Info()
			if e == nil && info["master_link_status"] == "up" && reviewDo(t, replica, "GET", "confirmed") == "yes" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("initial replication failed")
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	client := NewApiClient(tm.Model().AdminAddr)
	client.SetXAuth(tm.config.ProductName)
	d := &topomPitrDeps{topom: tm}
	if err := d.Shutdown(stdcontext.Background(), old.Addr); err != nil {
		t.Fatal(err)
	}
	var addr string
	var h *Health
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		var err error
		h, err = client.Health([]int{1}, true)
		if err != nil {
			t.Fatal(err)
		}
		addr = PromotionCandidate(h.Groups[0].Servers, h.Servers, 50)
		if addr != "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if addr == "" {
		t.Fatalf("no candidate: %+v, %+v, %+v", h.Servers[old.Addr], h.Servers[b.Addr], h.Servers[other.Addr])
	}
	stale := *h.Servers[addr]
	stale.RunID = "old-instance"
	if err := client.PromoteReplica(1, addr, old.Addr, &stale, 50); err == nil {
		t.Fatal("stale identity accepted")
	}
	if err := client.PromoteReplica(1, addr, old.Addr, h.Servers[addr], 50); err != nil {
		t.Fatal(err)
	}
	g := getGroup(t, tm, 1)
	if g.Servers[0].Addr != addr || g.Promoting.State != "" {
		t.Fatalf("wrong routing: %+v", g)
	}
	conn, err := rdb.NewClientNoAuth(addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if role, e := conn.Role(); e != nil || role != "MASTER" || reviewDo(t, conn, "GET", "confirmed") != "yes" {
		t.Fatalf("role %q, %v", role, e)
	}
	if g.Servers[1].Action.State != models.ActionPending || g.Servers[2].Action.State != models.ActionNothing {
		t.Fatalf("wrong sibling actions %s", g.Encode())
	}
	if err := tm.ProcessSyncAction(); err != nil {
		t.Fatal(err)
	}
	g = getGroup(t, tm, 1)
	if g.Servers[1].Action.State != "synced" {
		t.Fatalf("reattachment failed %s", g.Encode())
	}
	sibling, err := rdb.NewClientNoAuth(g.Servers[1].Addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer sibling.Close()
	info, err := sibling.Info()
	if err != nil || net.JoinHostPort(info["master_host"], info["master_port"]) != addr {
		t.Fatalf("wrong sibling upstream after promotion: %v", err)
	}
}

func TestCommunicationCandidateSafety(t *testing.T) {
	servers := []string{"a", "b", "c"}
	h := map[string]*ServerHealth{"a": {Timeout: true}}
	b := ServerHealth{Role: "slave", MasterAddr: "a", MasterLinkStatus: "down", RunID: "b", ReplID: "x", Offset: 10, MasterLinkDownSinceSeconds: 1}
	c := b
	c.RunID = "c"
	c.Offset = 20
	h["b"], h["c"] = &b, &c
	if PromotionCandidate(servers, h, 5) != "c" {
		t.Fatal("did not select latest offset")
	}
	c.ReplID = "different"
	if PromotionCandidate(servers, h, 5) != "" {
		t.Fatal("compared unrelated histories")
	}
	c.MasterLinkStatus = "up"
	if PromotionCandidate(servers, h, 5) != "" {
		t.Fatal("live replication link ignored")
	}
	delete(h, "c")
	for _, mutate := range []func(*ServerHealth){
		func(x *ServerHealth) { x.Loading = true },
		func(x *ServerHealth) { x.Syncing = true },
		func(x *ServerHealth) { x.Offset = -1 },
		func(x *ServerHealth) { x.MasterLinkDownSinceSeconds = -1 },
		func(x *ServerHealth) { x.MasterLinkDownSinceSeconds = 6 },
		func(x *ServerHealth) { x.RunID = "" },
		func(x *ServerHealth) { x.ReplID = "" },
	} {
		v := b
		mutate(&v)
		h["b"] = &v
		if PromotionCandidate(servers, h, 5) != "" {
			t.Fatalf("accepted %+v", v)
		}
	}
}

func TestCommunicationLateStatsRetired(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	started, release := make(chan struct{}), make(chan struct{})
	be := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if strings.EqualFold(args[0], "INFO") {
			close(started)
			<-release
		}
		return statsTestHandler(args)
	})
	contextCreateGroup(t, tm, statsTestGroup(1, be.Addr()))
	w, err := tm.RefreshRedisStats(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	err = tm.GroupDelServer(1, be.Addr())
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	w.Wait()
	tm.stats.poolMu.Lock()
	defer tm.stats.poolMu.Unlock()
	if len(tm.stats.clients) != 0 || len(tm.stats.maxmemory.val) != 0 {
		t.Fatal("retired sample was returned to pool")
	}
}

func TestCommunicationPitrMaintenanceSurvivesRestart(t *testing.T) {
	state := modelstest.NewState()
	tm := openTopomOn(t, state.NewClient())
	a := redistest.NewServer(t, statsTestHandler)
	b := redistest.NewServer(t, statsTestHandler)
	contextCreateGroup(t, tm, statsTestGroup(1, a.Addr(), b.Addr()))
	reviewSlots(t, tm)
	p, c := reviewLocalProxy(t)
	defer c.Shutdown()
	if err := tm.CreateProxy(p.AdminAddr); err != nil {
		t.Fatal(err)
	}
	job := &PitrJob{ID: "old-job", ServerAddr: a.Addr(), mu: &sync.Mutex{}}
	d := &topomPitrDeps{topom: tm}
	if err := tm.pitr.stepValidate(stdcontext.Background(), job, d); err != nil {
		t.Fatal(err)
	}
	if err := d.checkMaintenance(stdcontext.Background(), job, true); err != nil {
		t.Fatal(err)
	}
	tm.Close()
	next := openTopomOn(t, state.NewClient())
	defer next.Close()
	if err := next.GroupPromoteServer(1, b.Addr()); err == nil {
		t.Fatal("PITR marker lost across restart")
	}
	if err := next.SlotsAssignOffline([]*models.SlotMapping{{Id: 0}}); err == nil {
		t.Fatal("reassigned PITR slot")
	}
	if err := next.pitr.Remove("wrong-id"); err == nil {
		t.Fatal("released another PITR job")
	}
	if st, err := c.Slots(); err != nil || !st[0].Locked {
		t.Fatal("PITR fence not present")
	}
	if err := next.pitr.Remove(job.ID); err != nil {
		t.Fatal(err)
	}
	if st, err := c.Slots(); err != nil || st[0].Locked || st[0].BackendAddr != a.Addr() {
		t.Fatal("failed to restore routing")
	}
}

func TestCommunicationReconcileProxyConfiguration(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	p, c := reviewLocalProxy(t)
	defer c.Shutdown()
	if err := tm.CreateProxy(p.AdminAddr); err != nil {
		t.Fatal(err)
	}
	if err := tm.storeUpdateACL(&models.ACL{Revision: 9}); err != nil {
		t.Fatal(err)
	}
	if err := tm.storeUpdateProxyQPSLimit(&models.ProxyQPSLimit{Revision: 7, Limit: 100}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		f, err := tm.RefreshProxyStats(time.Second)
		if err != nil {
			t.Fatal(err)
		}
		f.Wait()
	}
	st, err := c.StatsSimple()
	if err != nil || st.ACLRevision == nil || *st.ACLRevision != 9 || st.QPSLimit == nil || st.QPSLimit.Revision != 7 {
		t.Fatalf("configuration still stale %v %v", err, st)
	}
	if view, err := tm.GetACL(); err != nil || view.SyncStatus != "ready" {
		t.Fatalf("ACL status %v %v", view, err)
	}
	if view, err := tm.GetProxyQPSLimit(); err != nil || view.SyncStatus != "ready" {
		t.Fatalf("QPS status %v %v", view, err)
	}
}

func TestCommunicationCoalescesQPSQueries(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	var reads atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reads.Add(1)
		json.NewEncoder(w).Encode(proxy.Stats{Online: true, QPSLimit: &proxy.QPSLimitStats{Revision: 2, Limit: 500}})
	}))
	defer h.Close()
	contextCreateProxy(t, tm, &models.Proxy{Token: "proxy", AdminAddr: strings.TrimPrefix(h.URL, "http://")})
	if err := tm.storeUpdateProxyQPSLimit(&models.ProxyQPSLimit{Revision: 2, Limit: 500}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			if view, err := tm.GetProxyQPSLimit(); err != nil || view.SyncStatus != "ready" {
				t.Errorf("view %v %v", view, err)
			}
		})
	}
	wg.Wait()
	if n := reads.Load(); n != 1 {
		t.Fatalf("read %d times", n)
	}
}

func TestCommunicationBoundedBroadcast(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	var calls atomic.Int32
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req proxy.HotKeyCacheInvalidationRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Keys) != 1 || req.Database != 3 || string(req.Keys[0]) != "demo" {
			t.Errorf("unexpected batch %+v %v", req, err)
		}
		calls.Add(1)
		json.NewEncoder(w).Encode(&proxy.HotKeyCacheInvalidationResult{Invalidated: 1})
	}))
	defer h.Close()
	contextCreateProxy(t, tm, &models.Proxy{Token: "source", AdminAddr: "127.0.0.1:1"})
	contextCreateProxy(t, tm, &models.Proxy{Token: "target", AdminAddr: strings.TrimPrefix(h.URL, "http://")})
	req := &proxy.HotKeyCacheBroadcastRequest{SourceProxyToken: "source", Keys: [][]byte{[]byte("demo"), []byte("demo")}, Database: 3, TimeoutMillis: 1000}
	var wg sync.WaitGroup
	start := make(chan struct{})
	var count atomic.Int64
	for range 30 {
		wg.Go(func() {
			<-start
			res, err := tm.HotKeyCacheInvalidate(req)
			if err != nil || res.FailedProxies != 0 || res.TotalProxies != 1 {
				t.Errorf("unexpected result %v %v", res, err)
				return
			}
			count.Add(res.Invalidated)
		})
	}
	close(start)
	wg.Wait()
	if calls.Load() == 0 || calls.Load() >= 30 || int64(calls.Load()) != count.Load() {
		t.Fatalf("calls=%d invalidated=%d", calls.Load(), count.Load())
	}
	req.Keys = [][]byte{make([]byte, maxBroadcastBytes+1)}
	if _, err := tm.HotKeyCacheInvalidate(req); err == nil {
		t.Fatal("oversized notification accepted")
	}
}

func TestCommunicationSentinelUsesNamedAccount(t *testing.T) {
	backend := reviewServer(t)
	node := startCommunicationServer(t, true)
	info, err := backend.Info()
	if err != nil || info["run_id"] == "" {
		t.Fatal("missing run ID")
	}
	reviewDo(t, backend, "ACL", "SETUSER", "monitor", "on", ">test-password", "~*", "&*", "+@all")
	reviewDo(t, backend, "ACL", "SETUSER", "default", "off")
	monitor := rdb.NewSentinelWithAuthIdentity("test", rdb.RedisAuthIdentity{Username: "monitor", Password: "test-password"})
	defer monitor.Cancel()
	if err := monitor.MonitorGroups([]string{node.Addr}, 3*time.Second, &rdb.MonitorConfig{Quorum: 1}, map[int]string{1: backend.Addr}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(6 * time.Second)
	for {
		groups, err := monitor.MastersAndSlaves(node.Addr, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		g := groups[monitor.NodeName(1)]
		if g != nil && g.Master["runid"] == info["run_id"] && !strings.Contains(g.Master["flags"], "disconnected") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("monitor failed to authenticate: %+v", g)
		}
		time.Sleep(80 * time.Millisecond)
	}
}

func TestCommunicationResumeLegacyMigration(t *testing.T) {
	tm := openTopom(t)
	defer tm.Close()
	contextCreateGroup(t, tm, statsTestGroup(1, "a:6379"))
	contextCreateGroup(t, tm, statsTestGroup(2, "b:6379"))
	for i := range 2 {
		slot := &models.SlotMapping{Id: i, GroupId: 1}
		slot.Action.State = models.ActionMigrating
		slot.Action.TargetId = 2
		slot.Action.Blocked = unconfirmedTargetError
		if i == 1 {
			slot.Action.OriginalTarget = "old:6379"
		}
		contextUpdateSlotMapping(t, tm, slot)
	}
	tm.SetSlotActionDisabled(true)
	tm.SetSlotActionDisabled(false)
	if getSlotMapping(t, tm, 0).Action.Blocked != "" || getSlotMapping(t, tm, 1).Action.Blocked == "" {
		t.Fatal("incorrect migration recheck")
	}
}
