// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"strings"
	"sync"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// legacyACLAuthorized is the pre-P5 authorization decision, kept as the
// reference the immutable-identity path is checked against.
func legacyACLAuthorized(identity *SessionACLIdentity, snapshot *ACLSnapshot) bool {
	if identity == nil {
		return false
	}
	if snapshot == nil || !snapshot.Enabled || identity.Stale.Load() || identity.Revision != snapshot.Revision {
		return false
	}
	return true
}

func aclTestConfig() *Config {
	config := newProxyConfig()
	config.CodisACLEnabled = true
	return config
}

func aclTestACL(revision int64, enabled bool, name string, password string) *models.ACL {
	acl := &models.ACL{Revision: revision, Enabled: enabled}
	if name != "" {
		acl.Users = []*models.ACLUser{{
			Name:           name,
			Enabled:        true,
			PasswordHashes: []string{models.ACLPasswordHash([]byte(password))},
			Rules:          []string{"+@all", "~*"},
		}}
	}
	return acl
}

func aclTestIdentity(revision int64) *SessionACLIdentity {
	return &SessionACLIdentity{
		Username:       "app_ro",
		CredentialHash: "hash",
		Password:       []byte("secret"),
		Revision:       revision,
	}
}

func TestACLIdentityIsSharedNotCopied(t *testing.T) {
	s := &Session{}
	identity := aclTestIdentity(3)
	s.setACLIdentity(identity)

	if got := s.getACLIdentity(); got != identity {
		t.Fatal("getACLIdentity returned a copy instead of the shared identity")
	}
	allocs := testing.AllocsPerRun(1000, func() {
		if s.getACLIdentity() == nil {
			t.Fatal("identity disappeared")
		}
	})
	if allocs != 0 {
		t.Fatalf("getACLIdentity allocates %.2f objects per call, want 0", allocs)
	}
	if string(identity.Password) != "secret" || identity.Username != "app_ro" || identity.Revision != 3 {
		t.Fatalf("identity was mutated: %+v", identity)
	}

	s.clearACLIdentity()
	if s.getACLIdentity() != nil {
		t.Fatal("identity survived clearACLIdentity")
	}
}

func TestACLAuthorizedMatchesLegacyDecisions(t *testing.T) {
	config := aclTestConfig()

	newRouter := func(acl *models.ACL) *Router {
		router := NewRouter(config)
		if acl != nil {
			if err := router.SetACL(acl); err != nil {
				t.Fatal(err)
			}
		}
		return router
	}

	cases := []struct {
		name     string
		acl      *models.ACL
		identity *SessionACLIdentity
	}{
		{name: "no-snapshot", acl: nil, identity: aclTestIdentity(1)},
		{name: "disabled-snapshot", acl: aclTestACL(1, false, "app_ro", "secret"), identity: aclTestIdentity(1)},
		{name: "allowed", acl: aclTestACL(1, true, "app_ro", "secret"), identity: aclTestIdentity(1)},
		{name: "revision-mismatch", acl: aclTestACL(2, true, "app_ro", "secret"), identity: aclTestIdentity(1)},
		{name: "no-identity", acl: aclTestACL(1, true, "app_ro", "secret"), identity: nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router := newRouter(tc.acl)
			defer router.Close()

			session := &Session{config: config}
			if tc.identity != nil {
				session.setACLIdentity(tc.identity)
			}
			got := session.isACLAuthorized(router)
			want := legacyACLAuthorized(tc.identity, router.ACLSnapshot())
			if got != want {
				t.Fatalf("isACLAuthorized = %t, legacy = %t", got, want)
			}
			if !got {
				if session.getACLIdentity() != nil {
					t.Fatal("rejected identity was not cleared")
				}
				if session.isAuthorized() {
					t.Fatal("session still authorized after a rejected identity")
				}
				resp := aclWhoami(t, session, router)
				if router.aclAuthEnabled() {
					if !resp.IsError() || string(resp.Value) != "NOAUTH Authentication required" {
						t.Fatalf("ACL WHOAMI = %s %q", resp.Type, resp.Value)
					}
				} else if !resp.IsError() || !strings.Contains(string(resp.Value), "unsupported ACL subcommand") {
					t.Fatalf("ACL WHOAMI = %s %q", resp.Type, resp.Value)
				}
			}
		})
	}
}

func TestACLRevisionChangeStalesAndRejects(t *testing.T) {
	config := aclTestConfig()
	router := NewRouter(config)
	defer router.Close()
	if err := router.SetACL(aclTestACL(1, true, "app_ro", "secret")); err != nil {
		t.Fatal(err)
	}

	session := &Session{config: config}
	identity := aclTestIdentity(1)
	session.setACLIdentity(identity)
	session.setAuthorized(true)
	if !session.isACLAuthorized(router) {
		t.Fatal("fresh identity was rejected")
	}

	// The ACL fan-out marks identities of the old revision stale before the
	// session sees the new snapshot.
	session.markACLStale(1)
	if identity.Stale.Load() {
		t.Fatal("markACLStale marked an identity of the current revision")
	}
	session.markACLStale(2)
	if !identity.Stale.Load() {
		t.Fatal("markACLStale did not mark the old revision stale")
	}
	if err := router.SetACL(aclTestACL(2, true, "app_ro", "secret")); err != nil {
		t.Fatal(err)
	}
	if session.isACLAuthorized(router) {
		t.Fatal("stale identity was authorized after the revision change")
	}
	resp := aclWhoami(t, session, router)
	if !resp.IsError() || string(resp.Value) != "NOAUTH Authentication required" {
		t.Fatalf("ACL WHOAMI = %s %q", resp.Type, resp.Value)
	}
}

func TestACLAuthErrorTextAndIdentity(t *testing.T) {
	config := aclTestConfig()
	config.BackendNumberDatabases = 16
	router := NewRouter(config)
	defer router.Close()
	if err := router.SetACL(aclTestACL(1, true, "app_ro", "secret")); err != nil {
		t.Fatal(err)
	}

	session := &Session{config: config}

	// Wrong password: unified WRONGPASS text, no identity installed.
	r := &Request{Multi: redisMultiBulk("AUTH", "app_ro", "wrong")}
	if err := session.handleAuth(r, router); err != nil {
		t.Fatal(err)
	}
	if !r.Resp.IsError() || string(r.Resp.Value) != "WRONGPASS invalid username-password pair or user is disabled" {
		t.Fatalf("wrong password resp = %s %q", r.Resp.Type, r.Resp.Value)
	}
	if session.getACLIdentity() != nil {
		t.Fatal("failed AUTH installed an identity")
	}

	// Unknown user: same text.
	r = &Request{Multi: redisMultiBulk("AUTH", "ghost", "secret")}
	if err := session.handleAuth(r, router); err != nil {
		t.Fatal(err)
	}
	if !r.Resp.IsError() || string(r.Resp.Value) != "WRONGPASS invalid username-password pair or user is disabled" {
		t.Fatalf("unknown user resp = %s %q", r.Resp.Type, r.Resp.Value)
	}

	// Success: immutable identity with the credential hash and revision.
	r = &Request{Multi: redisMultiBulk("AUTH", "app_ro", "secret")}
	if err := session.handleAuth(r, router); err != nil {
		t.Fatal(err)
	}
	if !r.Resp.IsString() || string(r.Resp.Value) != "OK" {
		t.Fatalf("AUTH resp = %s %q", r.Resp.Type, r.Resp.Value)
	}
	identity := session.getACLIdentity()
	if identity == nil || identity.Username != "app_ro" || identity.Revision != 1 {
		t.Fatalf("identity = %+v", identity)
	}
	if identity.CredentialHash != models.ACLPasswordHash([]byte("secret")) {
		t.Fatalf("credential hash = %q", identity.CredentialHash)
	}
	if string(identity.Password) != "secret" {
		t.Fatalf("password copy = %q", identity.Password)
	}
	if resp := aclWhoami(t, session, router); !resp.IsBulkBytes() || string(resp.Value) != "app_ro" {
		t.Fatalf("ACL WHOAMI = %s %q", resp.Type, resp.Value)
	}

	// A failed re-AUTH keeps the existing identity (documented behavior).
	r = &Request{Multi: redisMultiBulk("AUTH", "app_ro", "wrong")}
	if err := session.handleAuth(r, router); err != nil {
		t.Fatal(err)
	}
	if !r.Resp.IsError() {
		t.Fatal("failed re-AUTH succeeded")
	}
	if session.getACLIdentity() != identity {
		t.Fatal("failed re-AUTH replaced the existing identity")
	}
}

func TestACLAuthForcedDB(t *testing.T) {
	config := aclTestConfig()
	config.BackendNumberDatabases = 4
	router := NewRouter(config)
	defer router.Close()
	db := 2
	if err := router.SetACL(&models.ACL{
		Revision: 1,
		Enabled:  true,
		Users: []*models.ACLUser{{
			Name:           "app_ro",
			Enabled:        true,
			PasswordHashes: []string{models.ACLPasswordHash([]byte("secret"))},
			Rules:          []string{"+@all", "~*"},
			DB:             &db,
		}},
	}); err != nil {
		t.Fatal(err)
	}

	session := &Session{config: config}
	r := &Request{Multi: redisMultiBulk("AUTH", "app_ro", "secret")}
	if err := session.handleAuth(r, router); err != nil {
		t.Fatal(err)
	}
	identity := session.getACLIdentity()
	if identity == nil || identity.ForcedDB == nil || *identity.ForcedDB != 2 {
		t.Fatalf("ForcedDB = %+v", identity)
	}
	if got := session.getDatabase(); got != 2 {
		t.Fatalf("database = %d, want 2", got)
	}

	// Out of range is fail-closed with the documented error text.
	out := 9
	if err := router.SetACL(&models.ACL{
		Revision: 2,
		Enabled:  true,
		Users: []*models.ACLUser{{
			Name:           "app_ro",
			Enabled:        true,
			PasswordHashes: []string{models.ACLPasswordHash([]byte("secret"))},
			Rules:          []string{"+@all", "~*"},
			DB:             &out,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	fresh := &Session{config: config}
	r = &Request{Multi: redisMultiBulk("AUTH", "app_ro", "secret")}
	if err := fresh.handleAuth(r, router); err != nil {
		t.Fatal(err)
	}
	want := "ERR acl user app_ro bound db 9 exceeds backend db count 4"
	if !r.Resp.IsError() || string(r.Resp.Value) != want {
		t.Fatalf("out-of-range db resp = %s %q, want %q", r.Resp.Type, r.Resp.Value, want)
	}
	if fresh.getACLIdentity() != nil {
		t.Fatal("out-of-range db AUTH installed an identity")
	}
}

func TestACLUserPoolLifecycleAcrossRevisions(t *testing.T) {
	config := aclTestConfig()
	router := NewRouter(config)
	defer router.Close()
	if err := router.SetACL(aclTestACL(1, true, "app_ro", "secret")); err != nil {
		t.Fatal(err)
	}

	old := aclTestIdentity(1)
	pool := router.userBackendPool(false, old)
	if pool == nil {
		t.Fatal("userBackendPool returned nil for a current identity")
	}
	if again := router.userBackendPool(false, old); again != pool {
		t.Fatal("user pool was not reused")
	}
	if pool.auth.Username != "app_ro" || pool.auth.Password != "secret" {
		t.Fatalf("pool auth = %+v", pool.auth)
	}
	if replica := router.userBackendPool(true, old); replica == nil || replica == pool {
		t.Fatal("replica pool shares the primary pool")
	}

	// Same revision and state: nothing is closed.
	if err := router.SetACL(aclTestACL(1, true, "app_ro", "secret")); err != nil {
		t.Fatal(err)
	}
	if got := router.userBackendPool(false, old); got != pool {
		t.Fatal("pool was rebuilt for an unchanged ACL revision")
	}

	// Revision switch: the old pool is closed and no longer reachable.
	if err := router.SetACL(aclTestACL(2, true, "app_ro", "secret")); err != nil {
		t.Fatal(err)
	}
	if got := router.userBackendPool(false, old); got != nil {
		t.Fatal("outdated identity still resolves a user pool")
	}
	if bc := pool.GetOrCreate("127.0.0.1:1"); bc != nil {
		t.Fatal("old user pool was not closed")
	}

	fresh := aclTestIdentity(2)
	freshPool := router.userBackendPool(false, fresh)
	if freshPool == nil || freshPool == pool {
		t.Fatal("new revision did not get a new pool")
	}
	if again := router.userBackendPool(false, fresh); again != freshPool {
		t.Fatal("new pool was not reused")
	}

	// Disabling ACL closes everything as well.
	if err := router.SetACL(aclTestACL(3, false, "", "")); err != nil {
		t.Fatal(err)
	}
	if freshPool.GetOrCreate("127.0.0.1:1") != nil {
		t.Fatal("pool survived an ACL disable")
	}
	if got := router.userBackendPool(false, fresh); got != nil {
		t.Fatal("disabled ACL still resolves user pools")
	}
}

func TestACLConcurrentUpdatesAndSessions(t *testing.T) {
	config := aclTestConfig()
	router := NewRouter(config)
	defer router.Close()
	if err := router.SetACL(aclTestACL(1, true, "app_ro", "secret")); err != nil {
		t.Fatal(err)
	}

	const sessions = 8
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for i := 0; i < sessions; i++ {
		session := &Session{config: config}
		identity := aclTestIdentity(1)
		session.setACLIdentity(identity)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if id := session.getACLIdentity(); id != nil && id.Revision == 0 {
					t.Error("identity lost its revision")
					return
				}
				_ = session.isACLAuthorized(router)
				if snap := router.ACLSnapshot(); snap != nil && snap.Enabled && len(snap.Users) == 0 {
					t.Error("published snapshot has no users")
					return
				}
				_ = router.userBackendPool(false, identity)
				_ = router.userBackendPool(true, identity)
				session.markACLStale(identity.Revision)
			}
		}()
	}

	for revision := int64(2); revision < 200; revision++ {
		if err := router.SetACL(aclTestACL(revision, true, "app_ro", "secret")); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestACLIdentityConcurrentPublishAndRead(t *testing.T) {
	session := &Session{}
	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20000; i++ {
			identity := aclTestIdentity(int64(i))
			session.setACLIdentity(identity)
			session.markACLStale(int64(i) + 1)
			_ = identity.Stale.Load()
			if i%3 == 0 {
				session.clearACLIdentity()
			}
		}
		close(stop)
	}()
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if identity := session.getACLIdentity(); identity != nil {
					_ = identity.Username
					_ = identity.CredentialHash
					_ = string(identity.Password)
					_ = identity.Revision
					_ = identity.Stale.Load()
				}
			}
		}()
	}
	wg.Wait()
}

func TestACLSetACLPublishesAtomically(t *testing.T) {
	config := aclTestConfig()
	router := NewRouter(config)
	defer router.Close()

	if router.ACLSnapshot() != nil {
		t.Fatal("fresh router already has an ACL snapshot")
	}
	if err := router.SetACL(aclTestACL(1, true, "app_ro", "secret")); err != nil {
		t.Fatal(err)
	}
	first := router.ACLSnapshot()
	if first == nil || first.Revision != 1 || !first.Enabled || first.Users["app_ro"] == nil {
		t.Fatalf("snapshot = %+v", first)
	}
	if again := router.ACLSnapshot(); again != first {
		t.Fatal("ACLSnapshot copied the snapshot instead of sharing it")
	}
	if err := router.SetACL(aclTestACL(2, true, "app_ro", "secret")); err != nil {
		t.Fatal(err)
	}
	if second := router.ACLSnapshot(); second == first || second.Revision != 2 {
		t.Fatal("SetACL did not publish a new immutable snapshot")
	}
}

func aclWhoami(t *testing.T, session *Session, router *Router) *redis.Resp {
	t.Helper()
	r := &Request{Multi: redisMultiBulk("ACL", "WHOAMI")}
	if err := session.handleRequestACL(r, router); err != nil {
		t.Fatal(err)
	}
	if r.Resp == nil {
		t.Fatal("ACL WHOAMI produced no response")
	}
	return r.Resp
}
