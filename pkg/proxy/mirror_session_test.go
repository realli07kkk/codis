// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// newMirrorSessionRouter wires a router whose every slot points at a fake
// primary, with the mirror enabled against a second fake server.
func newMirrorSessionRouter(t *testing.T, config *Config, primary, mirror string) *Router {
	t.Helper()
	router := NewRouter(config)
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   primary,
			ForwardMethod: models.ForwardSync,
		}); err != nil {
			t.Fatal(err)
		}
	}
	waitBackendConn(t, router, primary, false)
	router.Start()
	t.Cleanup(func() { router.Close() })
	return router
}

func newMirrorSessionConfig(mirror string) *Config {
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	config.MirrorEnabled = true
	config.MirrorAddr = mirror
	config.MirrorMode = MirrorModeWrite
	config.MirrorTrigger = MirrorTriggerSuccess
	config.MirrorPingPeriod = 0
	return config
}

// mirrorSessionCall runs one command through handleRequest and then plays the
// loopWriter role: the reply is resolved first and only then handed to the
// mirror, exactly like Session.loopWriter does after flushing to the client.
func mirrorSessionCall(t *testing.T, session *Session, router *Router, args ...string) (*Request, *redis.Resp, error) {
	t.Helper()
	r := &Request{
		Multi:    redisMultiBulk(args...),
		Batch:    &sync.WaitGroup{},
		Database: session.getDatabase(),
		UnixNano: time.Now().UnixNano(),
	}
	err := session.handleRequest(r, router)
	if err != nil {
		return r, nil, err
	}
	resp, err := session.handleResponse(r)
	if err != nil {
		return r, nil, err
	}
	// A hot key cache hit arms the raw reply path (RawResp) for loopWriter;
	// this helper plays the writer role itself, so it releases that reference.
	if rb := r.RawResp.Swap(nil); rb != nil {
		rb.Release()
	}
	router.mirrorResponded(r, resp)
	return r, resp, nil
}

func waitMirrorCommands(t *testing.T, s *redistest.Server, n int) [][]string {
	t.Helper()
	var cmds [][]string
	waitUntil(t, func() bool {
		cmds = s.Commands()
		return len(cmds) >= n
	})
	return cmds
}

func mirrorCommandNames(cmds [][]string) []string {
	names := make([]string, 0, len(cmds))
	for _, c := range cmds {
		names = append(names, strings.ToUpper(c[0]))
	}
	return names
}

// TestMirrorSessionLocallyRejectedNotMirrored pins R1: a command the proxy
// answers or rejects locally must never reach the mirror target.
func TestMirrorSessionLocallyRejectedNotMirrored(t *testing.T) {
	primary := redistest.NewServer(t, nil)
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())
	session := &Session{config: config}

	rejected := [][]string{
		{"MSET", "k1"}, // odd number of arguments
		{"DEL"},        // no key at all
		{"XREADGROUP", "GROUP", "g", "c", "BLOCK", "0", "STREAMS", "s", ">"},
		{"MULTI"},        // not allowed by the proxy
		{"SCAN", "0"},    // not allowed by the proxy
		{"SELECT", "0"},  // answered locally
		{"SLOTSMAPPING"}, // answered locally
	}
	for _, args := range rejected {
		if _, _, err := mirrorSessionCall(t, session, router, args...); err != nil {
			// Locally refused commands may surface as a handleRequest error;
			// that is fine, they must not be mirrored either way.
			continue
		}
	}

	// A control command that really reaches the primary must be mirrored.
	if _, resp, err := mirrorSessionCall(t, session, router, "SET", "k", "v"); err != nil {
		t.Fatal(err)
	} else if resp == nil || resp.IsError() {
		t.Fatalf("control SET resp = %v", resp)
	}

	cmds := waitMirrorCommands(t, mirror, 1)
	if got := mirrorCommandNames(cmds); len(got) != 1 || got[0] != "SET" {
		t.Fatalf("mirror received %v, want only the forwarded SET", got)
	}
}

// TestMirrorSessionTriggerSuccessSkipsPrimaryErrors pins R2: with
// mirror_trigger = "success" a command the primary rejected is not mirrored.
func TestMirrorSessionTriggerSuccessSkipsPrimaryErrors(t *testing.T) {
	primary := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if strings.EqualFold(args[0], "SET") && args[1] == "bad" {
			return redistest.Error("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		return redistest.OK()
	})
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	config.MirrorTrigger = MirrorTriggerSuccess
	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())
	session := &Session{config: config}

	if _, resp, err := mirrorSessionCall(t, session, router, "SET", "bad", "v"); err != nil {
		t.Fatal(err)
	} else if resp == nil || !resp.IsError() {
		t.Fatalf("primary resp = %v, want an error reply", resp)
	}
	if _, resp, err := mirrorSessionCall(t, session, router, "SET", "good", "v"); err != nil {
		t.Fatal(err)
	} else if resp == nil || resp.IsError() {
		t.Fatalf("primary resp = %v, want a non-error reply", resp)
	}

	cmds := waitMirrorCommands(t, mirror, 1)
	if got := mirrorCommandNames(cmds); len(got) != 1 || got[0] != "SET" {
		t.Fatalf("mirror received %v, want only the successful SET", got)
	}
	if cmds[0][1] != "good" {
		t.Fatalf("mirror received key %q, want %q", cmds[0][1], "good")
	}
}

// TestMirrorSessionTriggerDispatchMirrorsPrimaryErrors pins the Envoy-parity
// mode: the command is mirrored as soon as it was forwarded.
func TestMirrorSessionTriggerDispatchMirrorsPrimaryErrors(t *testing.T) {
	primary := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if strings.EqualFold(args[0], "SET") && args[1] == "bad" {
			return redistest.Error("ERR rejected by primary")
		}
		return redistest.OK()
	})
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	config.MirrorTrigger = MirrorTriggerDispatch
	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())
	session := &Session{config: config}

	for _, key := range []string{"bad", "good"} {
		if _, _, err := mirrorSessionCall(t, session, router, "SET", key, "v"); err != nil {
			t.Fatal(err)
		}
	}

	cmds := waitMirrorCommands(t, mirror, 2)
	if got := mirrorCommandNames(cmds); len(got) != 2 || got[0] != "SET" || got[1] != "SET" {
		t.Fatalf("mirror received %v, want both SETs", got)
	}
	if cmds[0][1] != "bad" || cmds[1][1] != "good" {
		t.Fatalf("mirror order = %q,%q, want bad,good (dispatch order)", cmds[0][1], cmds[1][1])
	}
}

// TestMirrorSessionMultiKeyMirroredOnce pins that a multi-key command is
// mirrored as one original command, not as per-slot fragments.
func TestMirrorSessionMultiKeyMirroredOnce(t *testing.T) {
	primary := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if strings.EqualFold(args[0], "DEL") {
			return redistest.Int("1")
		}
		return redistest.OK()
	})
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())
	session := &Session{config: config}

	if _, _, err := mirrorSessionCall(t, session, router, "MSET", "k1", "v1", "k2", "v2"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := mirrorSessionCall(t, session, router, "DEL", "k1", "k2"); err != nil {
		t.Fatal(err)
	}

	cmds := waitMirrorCommands(t, mirror, 2)
	if len(cmds) != 2 {
		t.Fatalf("mirror received %d commands, want 2: %v", len(cmds), cmds)
	}
	if got := mirrorCommandNames(cmds); got[0] != "MSET" || got[1] != "DEL" {
		t.Fatalf("mirror received %v, want MSET then DEL", got)
	}
	if len(cmds[0]) != 5 || len(cmds[1]) != 3 {
		t.Fatalf("mirror received fragmented commands: %v", cmds)
	}
}

// TestMirrorSessionModeAllSkipsHotKeyCacheHits pins D3: with mode=all a read
// answered from the local hot key cache is not mirrored, so the mirror load
// never exceeds the primary load.
func TestMirrorSessionModeAllSkipsHotKeyCacheHits(t *testing.T) {
	primary := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if strings.EqualFold(args[0], "GET") {
			return redistest.Bulk("value")
		}
		return redistest.OK()
	})
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	config.MirrorMode = MirrorModeAll
	config.HotKeyCacheEnabled = true
	config.HotKeyCacheTTL.Set(time.Second)
	config.HotKeyCacheKeys = []string{"hot"}

	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())
	session := &Session{config: config}

	for i := 0; i < 3; i++ {
		if _, resp, err := mirrorSessionCall(t, session, router, "GET", "hot"); err != nil {
			t.Fatal(err)
		} else if resp == nil || resp.IsError() {
			t.Fatalf("GET resp = %v", resp)
		}
	}

	cmds := waitMirrorCommands(t, mirror, 1)
	// Only the first GET reached the primary; the cached ones must not be
	// mirrored. Give the sink a moment to prove nothing else arrives.
	time.Sleep(100 * time.Millisecond)
	cmds = mirror.Commands()
	if got := mirrorCommandNames(cmds); len(got) != 1 || got[0] != "GET" {
		t.Fatalf("mirror received %v, want exactly one GET", got)
	}
}

// TestMirrorSessionDatabaseRouting pins that a command on db > 0 is mirrored
// on its own connection with SELECT, and that db 0 never sends SELECT.
func TestMirrorSessionDatabaseRouting(t *testing.T) {
	primary := redistest.NewServer(t, nil)
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	config.BackendNumberDatabases = 4
	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())
	session := &Session{config: config}

	if _, _, err := mirrorSessionCall(t, session, router, "SET", "k0", "v"); err != nil {
		t.Fatal(err)
	}
	session.setDatabase(1)
	if _, _, err := mirrorSessionCall(t, session, router, "SET", "k1", "v"); err != nil {
		t.Fatal(err)
	}

	cmds := waitMirrorCommands(t, mirror, 3)
	var selects [][]string
	var sets []string
	for _, c := range cmds {
		switch strings.ToUpper(c[0]) {
		case "SELECT":
			selects = append(selects, c)
		case "SET":
			sets = append(sets, c[1])
		default:
			t.Fatalf("unexpected mirror command %v", c)
		}
	}
	if len(selects) != 1 || len(selects[0]) != 2 || selects[0][1] != "1" {
		t.Fatalf("mirror SELECT commands = %v, want exactly SELECT 1", selects)
	}
	if len(sets) != 2 || sets[0] != "k0" || sets[1] != "k1" {
		t.Fatalf("mirror SET keys = %v, want k0 then k1", sets)
	}
}

// TestMirrorSessionRespondedSubmitsOnce pins that a request is submitted at
// most once even if the writer hook runs twice.
func TestMirrorSessionRespondedSubmitsOnce(t *testing.T) {
	primary := redistest.NewServer(t, nil)
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())
	session := &Session{config: config}

	r, resp, err := mirrorSessionCall(t, session, router, "SET", "k", "v")
	if err != nil {
		t.Fatal(err)
	}
	router.mirrorResponded(r, resp)

	cmds := waitMirrorCommands(t, mirror, 1)
	time.Sleep(100 * time.Millisecond)
	if got := mirrorCommandNames(mirror.Commands()); len(got) != 1 {
		t.Fatalf("mirror received %v (%d commands), want exactly one", got, len(cmds))
	}
}

func TestMirrorConfigValidate(t *testing.T) {
	base := func() *Config {
		c := newProxyConfig()
		c.MirrorEnabled = true
		c.MirrorAddr = "127.0.0.1:6379"
		return c
	}
	if err := base().Validate(); err != nil {
		t.Fatalf("baseline mirror config rejected: %v", err)
	}

	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"enabled without addr", func(c *Config) { c.MirrorAddr = "" }},
		{"addr without port", func(c *Config) { c.MirrorAddr = "127.0.0.1" }},
		{"addr with empty host", func(c *Config) { c.MirrorAddr = ":6379" }},
		{"addr with bad port", func(c *Config) { c.MirrorAddr = "127.0.0.1:0" }},
		{"addr with huge port", func(c *Config) { c.MirrorAddr = "127.0.0.1:70000" }},
		{"bad mode", func(c *Config) { c.MirrorMode = "reads" }},
		{"empty mode", func(c *Config) { c.MirrorMode = "" }},
		{"bad trigger", func(c *Config) { c.MirrorTrigger = "before" }},
		{"username without password", func(c *Config) { c.MirrorUsername = "u" }},
		{"zero queue size", func(c *Config) { c.MirrorQueueSize = 0 }},
		{"huge queue size", func(c *Config) { c.MirrorQueueSize = MaxMirrorQueueSize + 1 }},
		{"zero max bytes", func(c *Config) { c.MirrorQueueMaxBytes = 0 }},
		{"zero pipeline", func(c *Config) { c.MirrorMaxPipeline = 0 }},
		{"zero dial timeout", func(c *Config) { c.MirrorDialTimeout = 0 }},
		{"zero io timeout", func(c *Config) { c.MirrorIOTimeout = 0 }},
		{"negative ping period", func(c *Config) { c.MirrorPingPeriod = -1 }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := base()
			tt.mutate(c)
			if err := c.Validate(); err == nil {
				t.Fatalf("Validate() accepted an invalid mirror config")
			}
		})
	}

	// The enums and ranges are validated even while the mirror is disabled.
	disabled := base()
	disabled.MirrorEnabled = false
	disabled.MirrorAddr = ""
	disabled.MirrorMode = "nonsense"
	if err := disabled.Validate(); err == nil {
		t.Fatalf("Validate() accepted a dormant invalid mirror_mode")
	}
}

func TestMirrorConfigDoesNotLeakPassword(t *testing.T) {
	c := newProxyConfig()
	c.MirrorEnabled = true
	c.MirrorAddr = "127.0.0.1:6379"
	c.MirrorUsername = "mirror-user"
	c.MirrorPassword = "s3cr3t"

	if got := c.Redacted().MirrorPassword; got == "s3cr3t" || got == "" {
		t.Fatalf("Redacted().MirrorPassword = %q, want a placeholder", got)
	}
	if strings.Contains(c.String(), "s3cr3t") {
		t.Fatalf("Config.String() leaked the mirror password")
	}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "s3cr3t") {
		t.Fatalf("JSON encoding leaked the mirror password: %s", b)
	}
}

func TestMirrorProxyRejectsSelfTarget(t *testing.T) {
	config := newProxyConfig()
	config.MirrorEnabled = true
	config.MirrorAddr = config.ProxyAddr
	if _, err := New(config); err == nil {
		t.Fatalf("New() accepted a mirror target pointing at this proxy")
	}
}

func TestMirrorProxyStatsAndResetStats(t *testing.T) {
	mirror := redistest.NewServer(t, nil)

	config := newProxyConfig()
	config.MirrorEnabled = true
	config.MirrorAddr = mirror.Addr()
	config.MirrorMode = MirrorModeWrite
	config.MirrorTrigger = MirrorTriggerSuccess

	p, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	stats := p.Stats(StatsCmds)
	if stats.Mirror == nil {
		t.Fatalf("Stats() did not report the mirror block")
	}
	if !stats.Mirror.Enabled || stats.Mirror.Addr != mirror.Addr() {
		t.Fatalf("mirror stats = %+v, want enabled with addr %s", stats.Mirror, mirror.Addr())
	}
	// mirror.cmd is gated by StatsCmds and only populated once a command was
	// actually submitted.
	p.router.mirror.Submit(&Request{
		OpStr:  "SET",
		OpFlag: FlagWrite,
		Multi:  redisMultiBulk("SET", "k", "v"),
	})
	waitUntil(t, func() bool { return p.Stats(0).Mirror.Commands == 1 })

	if got := p.Stats(StatsCmds).Mirror.Cmd; len(got) == 0 {
		t.Fatalf("Stats(StatsCmds) mirror.cmd = %v, want non-empty after a submitted command", got)
	}
	if got := p.Stats(0).Mirror.Cmd; got != nil {
		t.Fatalf("Stats(0) mirror.cmd = %v, want nil", got)
	}

	p.ResetStats()
	if got := p.Stats(0).Mirror; got.Commands != 0 || got.Dropped != 0 || got.Lost != 0 {
		t.Fatalf("after ResetStats mirror counters = %+v, want zero", got)
	}
	if p.Stats(0).Mirror == nil {
		t.Fatalf("mirror block disappeared after ResetStats")
	}
}

// TestMirrorSessionACLBoundDB pins design §7.1 #3 / D8: after AUTH as a user
// bound to db 2, SELECT 0 returns OK but does not change the routing db, so the
// mirrored command lands on the db-2 mirror connection after SELECT 2.
func TestMirrorSessionACLBoundDB(t *testing.T) {
	primary := redistest.NewServer(t, nil)
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	config.CodisACLEnabled = true
	config.BackendNumberDatabases = 4
	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())

	db2 := 2
	if err := router.SetACL(&models.ACL{
		Revision: 1,
		Enabled:  true,
		Users: []*models.ACLUser{{
			Name:           "app1",
			Enabled:        true,
			DB:             &db2,
			PasswordHashes: []string{models.ACLPasswordHash([]byte("secret"))},
			Rules:          []string{"+@all", "~*"},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	session := &Session{config: config}
	if _, resp, err := mirrorSessionCall(t, session, router, "AUTH", "app1", "secret"); err != nil {
		t.Fatal(err)
	} else if resp == nil || !resp.IsString() || string(resp.Value) != "OK" {
		t.Fatalf("AUTH resp = %v, want OK", resp)
	}
	if got := session.getDatabase(); got != 2 {
		t.Fatalf("database after AUTH = %d, want the bound db 2", got)
	}

	if _, resp, err := mirrorSessionCall(t, session, router, "SELECT", "0"); err != nil {
		t.Fatal(err)
	} else if resp == nil || !resp.IsString() || string(resp.Value) != "OK" {
		t.Fatalf("SELECT 0 resp = %v, want OK", resp)
	}
	if got := session.getDatabase(); got != 2 {
		t.Fatalf("SELECT 0 changed the routing db to %d, want 2", got)
	}

	if _, resp, err := mirrorSessionCall(t, session, router, "SET", "k", "v"); err != nil {
		t.Fatal(err)
	} else if resp == nil || resp.IsError() {
		t.Fatalf("SET resp = %v, want a non-error reply", resp)
	}

	cmds := waitMirrorCommands(t, mirror, 2)
	if got := mirrorCommandNames(cmds); len(got) != 2 || got[0] != "SELECT" || got[1] != "SET" {
		t.Fatalf("mirror received %v, want SELECT 2 then SET", got)
	}
	if len(cmds[0]) != 2 || cmds[0][1] != "2" {
		t.Fatalf("mirror SELECT = %v, want SELECT 2", cmds[0])
	}
	if got := stringList(cmds[1]); got != "SET k v" {
		t.Fatalf("mirror SET = %q, want %q", got, "SET k v")
	}

	time.Sleep(100 * time.Millisecond)
	for _, c := range mirror.Commands() {
		if strings.EqualFold(c[0], "SELECT") && len(c) == 2 && c[1] == "0" {
			t.Fatalf("mirror received SELECT 0, the routing db must stay bound to 2")
		}
	}
}

// TestMirrorSameAddrBackendWarning pins D11.2: a slot whose backend address
// equals mirror_addr is recorded (for the once-per-address warning) only while
// the mirror is enabled.
func TestMirrorSameAddrBackendWarning(t *testing.T) {
	primary := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(primary.Addr())
	router := newMirrorSessionRouter(t, config, primary.Addr(), primary.Addr())
	m := router.mirror
	m.addrMu.Lock()
	seen := len(m.seenAddr)
	recorded := m.seenAddr[primary.Addr()]
	m.addrMu.Unlock()
	if seen != 1 || !recorded {
		t.Fatalf("seenAddr has %d entries (addr recorded=%v), want exactly the backend address", seen, recorded)
	}

	disabled := newMirrorSessionConfig(primary.Addr())
	disabled.MirrorEnabled = false
	router2 := newMirrorSessionRouter(t, disabled, primary.Addr(), primary.Addr())
	m2 := router2.mirror
	m2.addrMu.Lock()
	seen = len(m2.seenAddr)
	m2.addrMu.Unlock()
	if seen != 0 {
		t.Fatalf("disabled mirror recorded %d backend addresses, want 0", seen)
	}
}

// TestMirrorSessionInfoAddrModeAllConcurrent pins §7.1 #8: INFO <addr> rewrites
// r.Multi in place, and under mode=all it must still never reach the mirror.
// Running it from several sessions under -race proves the asynchronous mirror
// never races with that rewrite.
func TestMirrorSessionInfoAddrModeAllConcurrent(t *testing.T) {
	primary := redistest.NewServer(t, nil)
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	config.MirrorMode = MirrorModeAll
	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())

	const goroutines, calls = 8, 20
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			session := &Session{config: config}
			for i := 0; i < calls; i++ {
				_, resp, err := mirrorSessionCall(t, session, router, "INFO", primary.Addr())
				if err != nil {
					t.Errorf("INFO call failed: %v", err)
					return
				}
				if resp == nil {
					t.Errorf("INFO returned a nil reply")
					return
				}
			}
		}()
	}
	wg.Wait()

	// A control write proves the mirror sink is live; only it may be mirrored.
	if _, resp, err := mirrorSessionCall(t, &Session{config: config}, router, "SET", "control", "v"); err != nil {
		t.Fatal(err)
	} else if resp == nil || resp.IsError() {
		t.Fatalf("control SET resp = %v", resp)
	}
	cmds := waitMirrorCommands(t, mirror, 1)
	time.Sleep(100 * time.Millisecond)
	cmds = mirror.Commands()
	if got := mirrorCommandNames(cmds); len(got) != 1 || got[0] != "SET" {
		t.Fatalf("mirror received %v, want only the control SET", got)
	}
	if n := mirror.CountCommand("INFO"); n != 0 {
		t.Fatalf("INFO reached the mirror %d times", n)
	}
}

// TestMirrorSessionMGetHotKeyCache pins design D3/D4: a full MGET hit is
// answered locally and not mirrored, while a partial hit mirrors the original
// multi-key argv exactly once.
func TestMirrorSessionMGetHotKeyCache(t *testing.T) {
	primary := redistest.NewServer(t, func(args []string) *redistest.Resp {
		switch strings.ToUpper(args[0]) {
		case "GET":
			return redistest.Bulk("value-" + args[1])
		case "MGET":
			if len(args) != 2 {
				t.Errorf("backend MGET argv = %v, want one key per sub-request", args)
				return redistest.Error("bad mget")
			}
			return redistest.Array(redistest.Bulk("value-" + args[1]))
		default:
			return redistest.OK()
		}
	})
	mirror := redistest.NewServer(t, nil)

	config := newMirrorSessionConfig(mirror.Addr())
	config.MirrorMode = MirrorModeAll
	config.HotKeyCacheEnabled = true
	config.HotKeyCacheTTL.Set(time.Second)
	config.HotKeyCacheKeys = []string{"hot", "hot2"}
	router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())
	session := &Session{config: config}

	// Prime the cache; the priming GET does reach the mirror.
	if _, resp, err := mirrorSessionCall(t, session, router, "GET", "hot"); err != nil {
		t.Fatal(err)
	} else if resp == nil || !resp.IsBulkBytes() || string(resp.Value) != "value-hot" {
		t.Fatalf("GET hot resp = %v", resp)
	}
	waitMirrorCommands(t, mirror, 1)

	// Full hit: answered from the local cache, never mirrored.
	if _, resp, err := mirrorSessionCall(t, session, router, "MGET", "hot"); err != nil {
		t.Fatal(err)
	} else if resp == nil || !resp.IsArray() || len(resp.Array) != 1 {
		t.Fatalf("MGET hot resp = %v", resp)
	}
	time.Sleep(100 * time.Millisecond)
	if n := mirror.CountCommand("MGET"); n != 0 {
		t.Fatalf("full cache hit mirrored MGET %d times", n)
	}

	// Partial hit: one miss reaches the backend and the original argv is
	// mirrored once.
	if _, resp, err := mirrorSessionCall(t, session, router, "MGET", "hot", "cold"); err != nil {
		t.Fatal(err)
	} else if resp == nil || !resp.IsArray() || len(resp.Array) != 2 {
		t.Fatalf("MGET hot,cold resp = %v", resp)
	}
	cmds := waitMirrorCommands(t, mirror, 2)
	time.Sleep(100 * time.Millisecond)
	cmds = mirror.Commands()
	var mgets [][]string
	for _, c := range cmds {
		if strings.EqualFold(c[0], "MGET") {
			mgets = append(mgets, c)
		}
	}
	if len(mgets) != 1 {
		t.Fatalf("mirror MGET commands = %v, want exactly one", mgets)
	}
	if len(mgets[0]) != 3 || mgets[0][0] != "MGET" || mgets[0][1] != "hot" || mgets[0][2] != "cold" {
		t.Fatalf("mirror MGET argv = %v, want the original MGET hot cold", mgets[0])
	}
	if got := mirrorCommandNames(cmds); len(got) != 2 || got[0] != "GET" || got[1] != "MGET" {
		t.Fatalf("mirror received %v, want GET then MGET", got)
	}
}

// TestMirrorSessionOpFlags pins §7.1 #1 through the real opTable: write
// commands and unknown (may-write) commands are mirrored in write mode, and
// read-only commands only in all mode.
func TestMirrorSessionOpFlags(t *testing.T) {
	writeCmds := [][]string{
		{"SORT", "k"},
		{"XADD", "k", "*", "f", "v"},
		{"PHSET", "k", "/a", "FIELDS", "1", "f", "v"},
		{"DELIFEQ", "k", "v"},
		{"FOOBARUNKNOWN", "k"},
	}
	readCmds := [][]string{
		{"PHGET", "k", "/a", "f"},
		{"GET", "k"},
		{"MGET", "k"},
		{"EXISTS", "k"},
		{"HGETALL", "k"},
	}

	for _, mode := range []string{MirrorModeWrite, MirrorModeAll} {
		t.Run(mode, func(t *testing.T) {
			primary := redistest.NewServer(t, nil)
			mirror := redistest.NewServer(t, nil)

			config := newMirrorSessionConfig(mirror.Addr())
			config.MirrorMode = mode
			router := newMirrorSessionRouter(t, config, primary.Addr(), mirror.Addr())
			session := &Session{config: config}

			want := make([]string, 0, len(writeCmds)+len(readCmds))
			for _, args := range writeCmds {
				if _, _, err := mirrorSessionCall(t, session, router, args...); err != nil {
					t.Fatalf("%s failed: %v", args[0], err)
				}
				want = append(want, strings.ToUpper(args[0]))
			}
			for _, args := range readCmds {
				if _, _, err := mirrorSessionCall(t, session, router, args...); err != nil {
					t.Fatalf("%s failed: %v", args[0], err)
				}
				if mode == MirrorModeAll {
					want = append(want, strings.ToUpper(args[0]))
				}
			}

			cmds := waitMirrorCommands(t, mirror, len(want))
			time.Sleep(100 * time.Millisecond)
			cmds = mirror.Commands()
			got := mirrorCommandNames(cmds)
			if len(got) != len(want) {
				t.Fatalf("mirror received %v, want exactly %v", got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("mirror order = %v, want %v", got, want)
				}
			}
		})
	}
}
