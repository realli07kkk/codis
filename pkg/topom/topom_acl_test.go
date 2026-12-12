// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
	"github.com/CodisLabs/codis/pkg/proxy"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
	"github.com/CodisLabs/codis/pkg/utils/assert"
)

func newACLBackend(t *testing.T, handler redistest.Handler) *redistest.Server {
	t.Helper()
	return redistest.NewServer(t, func(args []string) *redistest.Resp {
		if len(args) == 2 && args[0] == "ACL" && args[1] == "USERS" {
			return redistest.Array(redistest.Bulk("default"))
		}
		if handler != nil {
			return handler(args)
		}
		return redistest.OK()
	})
}

func openACLTopom(x *testing.T) *Topom {
	cfg := NewDefaultConfig()
	cfg.AdminAddr = "127.0.0.1:0"
	cfg.ProductName = "topom_acl_test"
	cfg.ProductAuth = "topom_auth"
	t, err := New(newDiskClient(x), cfg)
	assert.MustNoError(x, err)
	assert.MustNoError(x, t.Start(false))
	return t
}

func TestUpdateACLSyncsRedisAndStoresRedactedView(x *testing.T) {
	t := openACLTopom(x)
	defer t.Close()

	server := newACLBackend(x, nil)

	g := &models.Group{Id: 1, Servers: []*models.GroupServer{{Addr: server.Addr()}}}
	t.dirtyGroupCache(g.Id)
	assert.MustNoError(x, t.storeCreateGroup(g))

	view, err := t.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:        "app_ro",
			Enabled:     true,
			NewPassword: "secret",
			Rules:       []string{"~app:*", "+@read"},
		}},
	})
	assert.MustNoError(x, err)
	assert.Must(x, view.Revision == 1)
	assert.Must(x, view.Enabled)
	assert.Must(x, view.SyncStatus == "ready")
	assert.Must(x, len(view.Users) == 1)
	assert.Must(x, view.Users[0].PasswordCount == 1)
	assert.Must(x, reflect.DeepEqual(view.Users[0].Rules, []string{"~app:*", "+@read"}))

	hash := models.ACLPasswordHash([]byte("secret"))
	assert.Must(x, commandExists(server.Commands(), []string{"AUTH", "topom_auth"}))
	assert.Must(x, commandExists(server.Commands(), []string{"ACL", "SETUSER", "app_ro", "reset", "on", "#" + hash, "~app:*", "+@read"}))

	acl, err := t.store.LoadACL(true)
	assert.MustNoError(x, err)
	assert.Must(x, acl.Revision == 1)
	assert.Must(x, len(acl.Users) == 1)
	assert.Must(x, acl.Users[0].PasswordHashes[0] == hash)
}

func TestUpdateACLSyncsBackendServiceUserWithHash(x *testing.T) {
	cfg := NewDefaultConfig()
	cfg.AdminAddr = "127.0.0.1:0"
	cfg.ProductName = "topom_acl_service_user_test"
	cfg.ProductAuth = "topom_auth"
	cfg.BackendAuthUsername = "svc"
	cfg.BackendAuthPassword = "backend-secret"
	topom, err := New(newDiskClient(x), cfg)
	assert.MustNoError(x, err)
	assert.MustNoError(x, topom.Start(false))
	defer topom.Close()

	server := newACLBackend(x, nil)

	g := &models.Group{Id: 1, Servers: []*models.GroupServer{{Addr: server.Addr()}}}
	topom.dirtyGroupCache(g.Id)
	assert.MustNoError(x, topom.storeCreateGroup(g))

	_, err = topom.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:        "app_ro",
			Enabled:     true,
			NewPassword: "secret",
			Rules:       []string{"~app:*", "+@read"},
		}},
	})
	assert.MustNoError(x, err)

	hash := models.ACLPasswordHash([]byte("backend-secret"))
	assert.Must(x, commandExists(server.Commands(), []string{"AUTH", "svc", "backend-secret"}))
	assert.Must(x, commandExists(server.Commands(), []string{"ACL", "SETUSER", "svc", "reset", "on", "#" + hash, "+@all", "~*"}))
}

func TestUpdateACLFailureDoesNotStoreRevision(x *testing.T) {
	t := openACLTopom(x)
	defer t.Close()

	server := newACLBackend(x, func(args []string) *redistest.Resp {
		if strings.EqualFold(args[0], "ACL") {
			return redistest.Error("ERR acl failed")
		}
		return redistest.OK()
	})

	g := &models.Group{Id: 1, Servers: []*models.GroupServer{{Addr: server.Addr()}}}
	t.dirtyGroupCache(g.Id)
	assert.MustNoError(x, t.storeCreateGroup(g))

	_, err := t.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:        "app_ro",
			Enabled:     true,
			NewPassword: "secret",
			Rules:       []string{"~app:*", "+@read"},
		}},
	})
	assert.Must(x, err != nil)
	acl, err := t.store.LoadACL(false)
	assert.MustNoError(x, err)
	assert.Must(x, acl == nil)
}

func TestUpdateACLProxySyncFailureRecordsAllFailedTokens(x *testing.T) {
	topom := openACLTopom(x)
	defer topom.Close()

	received := make(chan *models.ACL, 1)
	okProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer r.Body.Close()
		acl := &models.ACL{}
		assert.MustNoError(x, json.NewDecoder(r.Body).Decode(acl))
		received <- acl
		w.WriteHeader(http.StatusOK)
	}))
	defer okProxy.Close()

	failedProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "failed", http.StatusInternalServerError)
	}))
	defer failedProxy.Close()

	failedProxy2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "failed", http.StatusInternalServerError)
	}))
	defer failedProxy2.Close()

	okURL, err := url.Parse(okProxy.URL)
	assert.MustNoError(x, err)
	failedURL, err := url.Parse(failedProxy.URL)
	assert.MustNoError(x, err)
	failedURL2, err := url.Parse(failedProxy2.URL)
	assert.MustNoError(x, err)

	contextCreateProxy(x, topom, &models.Proxy{Token: "a_failed", AdminAddr: failedURL.Host})
	contextCreateProxy(x, topom, &models.Proxy{Token: "b_ok", AdminAddr: okURL.Host})
	contextCreateProxy(x, topom, &models.Proxy{Token: "c_failed", AdminAddr: failedURL2.Host})

	_, err = topom.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:        "app_ro",
			Enabled:     true,
			NewPassword: "secret",
			Rules:       []string{"~app:*", "+@read"},
		}},
	})
	assert.Must(x, err != nil)
	assert.Must(x, strings.Contains(err.Error(), "a_failed"))
	assert.Must(x, strings.Contains(err.Error(), "c_failed"))

	select {
	case acl := <-received:
		assert.Must(x, acl.Revision == 1)
	default:
		x.Fatal("successful proxy did not receive ACL sync")
	}

	view, err := topom.GetACL()
	assert.MustNoError(x, err)
	assert.Must(x, view.SyncStatus == "proxy_sync_failed:a_failed,c_failed")
}

func TestSyncACLRetriesStoredRevision(x *testing.T) {
	topom := openACLTopom(x)
	defer topom.Close()

	var failedProxyOK atomic.Bool
	failedProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !failedProxyOK.Load() {
			http.Error(w, "failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer failedProxy.Close()

	failedURL, err := url.Parse(failedProxy.URL)
	assert.MustNoError(x, err)
	contextCreateProxy(x, topom, &models.Proxy{Token: "failed", AdminAddr: failedURL.Host})

	_, err = topom.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:        "app_ro",
			Enabled:     true,
			NewPassword: "secret",
			Rules:       []string{"~app:*", "+@read"},
		}},
	})
	assert.Must(x, err != nil)

	view, err := topom.GetACL()
	assert.MustNoError(x, err)
	assert.Must(x, view.Revision == 1)
	assert.Must(x, view.SyncStatus == "proxy_sync_failed:failed")

	failedProxyOK.Store(true)
	view, err = topom.SyncACL()
	assert.MustNoError(x, err)
	assert.Must(x, view.Revision == 1)
	assert.Must(x, view.SyncStatus == "ready")
}

func TestGroupAddServerSyncsStoredACL(x *testing.T) {
	topom := openACLTopom(x)
	defer topom.Close()

	assert.MustNoError(x, topom.CreateGroup(1))
	_, err := topom.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:        "app_ro",
			Enabled:     true,
			NewPassword: "secret",
			Rules:       []string{"~app:*", "+@read"},
		}},
	})
	assert.MustNoError(x, err)

	server := newACLBackend(x, func(args []string) *redistest.Resp {
		switch {
		case strings.EqualFold(args[0], "INFO"):
			return redistest.Bulk("# Server\r\nserver_name:valkey\r\nvalkey_version:9.2.1\r\nredis_version:7.2.4\r\n")
		case strings.EqualFold(args[0], "SLOTSINFO"):
			// The shared admission check now validates the SLOTSINFO reply
			// shape, so answer with one well-formed [slot, size] entry.
			return redistest.Array(redistest.Array(redistest.Int("0"), redistest.Int("0")))
		}
		return redistest.OK()
	})

	assert.MustNoError(x, topom.GroupAddServer(1, "", server.Addr()))

	hash := models.ACLPasswordHash([]byte("secret"))
	assert.Must(x, commandExists(server.Commands(), []string{"AUTH", "topom_auth"}))
	assert.Must(x, commandExists(server.Commands(), []string{"ACL", "SETUSER", "app_ro", "reset", "on", "#" + hash, "~app:*", "+@read"}))
}

// TestUpdateACLEchoesDBAndKeepsRedisACLEndpointClean: submitting a user with a
// bound db must (a) echo db back in the GET view, (b) persist it in the store,
// and (c) NOT render any db/select token into the Redis ACL SETUSER command.
func TestUpdateACLEchoesDBAndKeepsRedisACLEndpointClean(x *testing.T) {
	t := openACLTopom(x)
	defer t.Close()

	server := newACLBackend(x, nil)

	g := &models.Group{Id: 1, Servers: []*models.GroupServer{{Addr: server.Addr()}}}
	t.dirtyGroupCache(g.Id)
	assert.MustNoError(x, t.storeCreateGroup(g))

	db3 := 3
	view, err := t.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:        "app1",
			Enabled:     true,
			NewPassword: "secret",
			DB:          &db3,
			Rules:       []string{"~app:*", "+@read"},
		}},
	})
	assert.MustNoError(x, err)
	assert.Must(x, len(view.Users) == 1)
	assert.Must(x, view.Users[0].DB != nil && *view.Users[0].DB == 3)

	// Store must persist db so proxy sync sees it.
	acl, err := t.store.LoadACL(true)
	assert.MustNoError(x, err)
	assert.Must(x, len(acl.Users) == 1)
	assert.Must(x, acl.Users[0].DB != nil && *acl.Users[0].DB == 3)

	// Redis backend ACL SETUSER must NOT contain any db token (db is a
	// proxy-only routing attribute).
	hash := models.ACLPasswordHash([]byte("secret"))
	setuser := []string{"ACL", "SETUSER", "app1", "reset", "on", "#" + hash, "~app:*", "+@read"}
	assert.Must(x, commandExists(server.Commands(), setuser))
	for _, cmd := range server.Commands() {
		if len(cmd) >= 4 && strings.EqualFold(cmd[0], "ACL") && strings.EqualFold(cmd[1], "SETUSER") {
			for _, tok := range cmd[3:] {
				lower := strings.ToLower(tok)
				if lower == "db" || strings.HasPrefix(lower, "select") {
					x.Fatalf("ACL SETUSER must not contain db token, got %v", cmd)
				}
			}
		}
	}
}

// TestUpdateACLRejectsNegativeDB: topom validates db>=0 before persisting.
func TestUpdateACLRejectsNegativeDB(x *testing.T) {
	t := openACLTopom(x)
	defer t.Close()

	dbBad := -1
	_, err := t.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:        "app1",
			Enabled:     true,
			NewPassword: "secret",
			DB:          &dbBad,
			Rules:       []string{"~app:*", "+@read"},
		}},
	})
	assert.Must(x, err != nil)
	assert.Must(x, strings.Contains(err.Error(), "invalid db"))
}

// TestUpdateACLEditDBToUnbound: a user previously bound to a db must become
// unbound when the follow-up request omits the db field (request db==nil).
func TestUpdateACLEditDBToUnbound(x *testing.T) {
	t := openACLTopom(x)
	defer t.Close()

	server := newACLBackend(x, nil)

	g := &models.Group{Id: 1, Servers: []*models.GroupServer{{Addr: server.Addr()}}}
	t.dirtyGroupCache(g.Id)
	assert.MustNoError(x, t.storeCreateGroup(g))

	db3 := 3
	_, err := t.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:           "app1",
			Enabled:        true,
			PasswordHashes: []string{models.ACLPasswordHash([]byte("secret"))},
			DB:             &db3,
			Rules:          []string{"~app:*", "+@read"},
		}},
	})
	assert.MustNoError(x, err)

	// Follow-up without DB field → unbound (DB == nil).
	view, err := t.UpdateACL(&ACLUpdateRequest{
		Enabled: true,
		Users: []*ACLUserUpdate{{
			Name:           "app1",
			Enabled:        true,
			PasswordHashes: []string{models.ACLPasswordHash([]byte("secret"))},
			Rules:          []string{"~app:*", "+@read"},
		}},
	})
	assert.MustNoError(x, err)
	assert.Must(x, len(view.Users) == 1)
	assert.Must(x, view.Users[0].DB == nil)
}

func commandExists(commands [][]string, want []string) bool {
	for _, cmd := range commands {
		if len(cmd) != len(want) {
			continue
		}
		match := true
		for i := range cmd {
			if !strings.EqualFold(cmd[i], want[i]) {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

func TestInvalidAdminUpdatesLeaveRuntimeUntouched(t *testing.T) {
	s, h, x := newTopomContractServer(t)
	backend := newACLBackend(t, nil)
	contextCreateGroup(t, s, &models.Group{Id: 1, Servers: []*models.GroupServer{{Addr: backend.Addr()}}})
	if _, err := s.UpdateACL(&ACLUpdateRequest{Enabled: true, Users: []*ACLUserUpdate{aclTestUpdate("existing")}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateProxyQPSLimit(&ProxyQPSLimitUpdateRequest{Limit: 100}); err != nil {
		t.Fatal(err)
	}
	before := backend.CountCommand("ACL")
	for path, bodies := range map[string][]string{
		"acl":             {"", "{", "null", "{}", `{"enabled":false}`, `{"enabled":null,"users":[]}`, `{"enabled":false,"users":null}`, `{"enabled":true,"users":[],"expected_revision":"1"}`, `{"enabled":false,"users":[]} {}`, `{"enabled":true,"users":[],"Users":[] }`, `{"enabled":true,"users":[],"expected_revision":null}`, `{"enabled":true,"users":[{"name":"existing","rules":["+get"]}]}`},
		"proxy/qps-limit": {"", "{", "null", "{}", `{"limit":null}`, `{"limit":"100"}`, `{"limit":0} {}`, `{"limit":100,"limit":0}`},
	} {
		for _, body := range bodies {
			rec := serveTopomAPIRequest(t, h, topomAPIRequest{method: "PUT", path: "/api/topom/" + path + "/" + x, body: body})
			if rec.Code != 800 {
				t.Errorf("%s %q: code=%d", path, body, rec.Code)
			}
		}
	}
	acl, err := s.store.LoadACL(true)
	if err != nil || acl.Revision != 1 || !acl.Enabled || len(acl.Users) != 1 || backend.CountCommand("ACL") != before {
		t.Fatalf("unexpected ACL write: %+v %v", acl, err)
	}
	q, err := s.store.LoadProxyQPSLimit(true)
	if err != nil || q.Revision != 1 || q.Limit != 100 {
		t.Fatalf("unexpected QPS write: %+v %v", q, err)
	}
	for path, body := range map[string]string{"acl": `{"enabled":false,"users":[]}`, "proxy/qps-limit": `{"limit":0}`} {
		requireTopomAPIStatus(t, serveTopomAPIRequest(t, h, topomAPIRequest{method: "PUT", path: "/api/topom/" + path + "/" + x, body: body}), 200)
	}
}

func TestACLPartialPublishRecoveredAfterRestart(t *testing.T) {
	v := startMigrationRedis(t, migrationServerBinary(t))
	cfg := NewDefaultConfig()
	cfg.AdminAddr = "127.0.0.1:0"
	cfg.ProductName = "acl_recovery"
	cfg.ProductAuth = ""
	c := newDiskClient(t)
	next := newForkClient(t, c)
	s := openACLTestTopom(t, cfg, c)
	contextCreateGroup(t, s, statsTestGroup(1, v.addr))
	v.do("ACL", "SETUSER", "manual", "on", "nopass", "+ping")
	base := aclTestUpdate("base")
	_, err := s.UpdateACL(&ACLUpdateRequest{Enabled: true, Users: []*ACLUserUpdate{base}})
	assert.MustNoError(t, err)
	bad := aclTestUpdate("z_invalid")
	bad.Rules = []string{"+invalid_command"}
	_, err = s.UpdateACL(&ACLUpdateRequest{Enabled: true, Users: []*ACLUserUpdate{base, aclTestUpdate("created"), bad}})
	if err == nil {
		t.Fatal("invalid command accepted")
	}
	if v.do("ACL", "GETUSER", "created") == nil {
		t.Fatal("fixture did not apply the first user")
	}
	assert.MustNoError(t, s.Close())
	s = openACLTestTopom(t, cfg, next)
	defer s.Close()
	view, err := s.SyncACL()
	assert.MustNoError(t, err)
	if view.Revision != 1 || v.do("ACL", "GETUSER", "created") != nil || v.do("ACL", "GETUSER", "base") == nil || v.do("ACL", "GETUSER", "manual") == nil {
		t.Fatalf("unexpected users after recovery: %v", v.do("ACL", "USERS"))
	}
}

func TestACLReadAfterPublishIgnoresPreviousSample(t *testing.T) {
	s := openTopom(t)
	defer s.Close()
	p, c := openProxy(t)
	defer c.Shutdown()
	assert.MustNoError(t, s.OnlineProxy(p.AdminAddr))
	active, ac := openProxyWithACL(t, true)
	defer ac.Shutdown()
	assert.MustNoError(t, s.OnlineProxy(active.AdminAddr))
	f, err := s.RefreshProxyStats(time.Second)
	assert.MustNoError(t, err)
	f.Wait()
	_, err = s.UpdateACL(&ACLUpdateRequest{Enabled: true, Users: []*ACLUserUpdate{aclTestUpdate("base")}})
	assert.MustNoError(t, err)
	got, err := s.GetACL()
	assert.MustNoError(t, err)
	if got.SyncStatus != "ready" {
		t.Errorf("status after confirmed fanout = %s", got.SyncStatus)
	}

	if got.ProxySynced != 2 || got.ProxyReported != 0 {
		t.Fatalf("stale sample counted: %+v", got)
	}
	f, err = s.RefreshProxyStats(time.Second)
	assert.MustNoError(t, err)
	f.Wait()
	got, err = s.GetACL()
	assert.MustNoError(t, err)
	if got.SyncStatus != "ready" || got.ProxySynced != 2 || got.ProxyReported != 2 || got.ProxyEnforcing != 1 {
		t.Fatalf("mixed local flags: %+v", got)
	}
	s.mu.Lock()
	s.cache.proxy[p.Token].StartTime = "new process"
	s.publishTopoSnapshot()
	s.mu.Unlock()
	got, err = s.GetACL()
	assert.MustNoError(t, err)
	if got.SyncStatus != "unknown" || got.ProxySynced != 1 || got.ProxyReported != 1 {
		t.Fatalf("reused old process confirmation: %+v", got)
	}
}

type failACLUpdateClient struct {
	*modelstest.Client
	failPath string
}

func (c *failACLUpdateClient) Update(path string, value []byte) error {
	if path == c.failPath {
		return errors.New("injected coordinator failure")
	}
	return c.Client.Update(path, value)
}

func TestACLRecoveryBeforeFirstCommit(t *testing.T) {
	v := startMigrationRedis(t, migrationServerBinary(t))
	cfg := aclTestConfig("acl_first_commit")
	cfg.ProductAuth = ""
	c := &failACLUpdateClient{Client: newDiskClient(t), failPath: models.PendingACLPath(cfg.ProductName)}
	s := openACLTestTopom(t, cfg, c)
	defer s.Close()
	contextCreateGroup(t, s, statsTestGroup(1, v.addr))
	req := &ACLUpdateRequest{Enabled: true, Users: []*ACLUserUpdate{aclTestUpdate("created")}}
	if _, err := s.UpdateACL(req); err == nil || v.do("ACL", "GETUSER", "created") != nil {
		t.Fatalf("wrote without recovery record: %v", err)
	}
	c.failPath = models.ACLPath(cfg.ProductName)
	if _, err := s.UpdateACL(req); err == nil || v.do("ACL", "GETUSER", "created") == nil {
		t.Fatalf("missing partial publish: %v", err)
	}
	view, err := s.GetACL()
	assert.MustNoError(t, err)
	assert.Must(t, view.BackendPending && view.Revision == 0 && view.LastApply.Store == "unknown")
	view, err = s.SyncACL()
	assert.MustNoError(t, err)
	if view.BackendPending || view.Revision != 0 || v.do("ACL", "GETUSER", "created") != nil {
		t.Fatalf("failed to restore empty revision: %+v", view)
	}
}

func TestACLReauthRoutesSameConnectionToDB0(t *testing.T) {
	v := startMigrationRedis(t, migrationServerBinary(t))
	v.do("SET", "key", "zero")
	v.do("SELECT", 3)
	v.do("SET", "key", "three")
	cfg := proxy.NewDefaultConfig()
	cfg.AdminAddr, cfg.ProxyAddr = "127.0.0.1:0", "127.0.0.1:0"
	cfg.ProxyHeapPlaceholder, cfg.ProxyMaxOffheapBytes = 0, 0
	cfg.CodisACLEnabled = true
	p, err := proxy.New(cfg)
	assert.MustNoError(t, err)
	defer p.Close()
	db3 := 3
	users := []*models.ACLUser{aclTestUser("bound", "secret"), aclTestUser("free", "secret")}
	users[0].DB = &db3
	for _, u := range users {
		v.do("ACL", "SETUSER", u.Name, "on", ">secret", "~*", "+get", "+set", "+select")
	}
	assert.MustNoError(t, p.SetACL(&models.ACL{Revision: 1, Enabled: true, Users: users}))
	assert.MustNoError(t, p.FillSlot(&models.Slot{Id: int(proxy.Hash([]byte("key")) % proxy.MaxSlotNum), BackendAddr: v.addr, BackendAddrGroupId: 1, ForwardMethod: models.ForwardSync}))
	assert.MustNoError(t, p.Start())
	c, err := redis.DialTimeout(p.Model().ProxyAddr, 3*time.Second, 4096, 4096)
	assert.MustNoError(t, err)
	defer c.Close()
	c.ReaderTimeout = 3 * time.Second
	expect := func(want string, args ...string) {
		t.Helper()
		var req []*redis.Resp
		for _, a := range args {
			req = append(req, redis.NewBulkBytes([]byte(a)))
		}
		assert.MustNoError(t, c.EncodeMultiBulk(req, true))
		resp, err := c.Decode()
		assert.MustNoError(t, err)
		if string(resp.Value) != want {
			t.Fatalf("%s returned %s, want %s", args[0], resp.Value, want)
		}
	}
	expect("OK", "AUTH", "bound", "secret")
	expect("three", "GET", "key")
	expect("OK", "AUTH", "free", "secret")
	expect("zero", "GET", "key")
	expect("OK", "SET", "key", "new")
	assert.Must(t, v.get("key") == "three")
	v.do("SELECT", 0)
	assert.Must(t, v.get("key") == "new")
}
