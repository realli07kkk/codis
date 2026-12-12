// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/rpc"
)

const defaultACLUser = "default"

// SessionACLIdentity is the immutable per-session ACL identity installed by a
// successful AUTH. Every field except Stale is frozen at authentication time,
// so the same pointer can be handed to requests, ACL DRYRUN calls and user
// backend pools without copying the password. Stale is the only mutable part,
// which keeps a revision switch lock-free.
type SessionACLIdentity struct {
	Username       string
	CredentialHash string
	Password       []byte
	Revision       int64
	// ForcedDB, when non-nil, makes this session route every command to the
	// bound DB regardless of subsequent SELECT commands. It is derived from
	// the authenticated user's DB binding at AUTH time.
	ForcedDB *int
	// Stale marks the identity outdated after an ACL revision change. It is
	// set on the shared identity and observed by the owning session only.
	Stale atomic.Bool
}

func (s *Session) handleAuth(r *Request, d *Router) error {
	if d.aclAuthEnabled() {
		return s.handleACLAuth(r, d)
	}
	return s.handleLegacyAuth(r)
}

func (s *Session) handleLegacyAuth(r *Request) error {
	if len(r.Multi) != 2 {
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'AUTH' command")
		return nil
	}
	if s.config.SessionAuth == "" {
		r.Resp = redis.NewErrorf("ERR Client sent AUTH, but no password is set")
		return nil
	}

	wasAuthorized := s.isAuthorized()
	now := time.Now()
	remoteAddr := s.remoteAddr()
	if s.authBruteforce.BeforeAuth(remoteAddr, wasAuthorized, now) {
		r.Resp = redis.NewErrorf(authBruteforceLockedMessage)
		return nil
	}

	switch {
	case !rpc.ConstantTimeCompareString(s.config.SessionAuth, string(r.Multi[1].Value)):
		s.setAuthorized(false)
		if !wasAuthorized {
			s.authBruteforce.RecordAuthFailure(remoteAddr, wasAuthorized, now)
		}
		r.Resp = redis.NewErrorf("ERR invalid password")
	default:
		s.setAuthorized(true)
		s.authBruteforce.RecordAuthSuccess(remoteAddr)
		r.Resp = RespOK
	}
	return nil
}

func (s *Session) handleACLAuth(r *Request, d *Router) error {
	if len(r.Multi) != 2 && len(r.Multi) != 3 {
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'AUTH' command")
		return nil
	}
	snapshot := d.ACLSnapshot()
	if snapshot == nil || !snapshot.Enabled {
		r.Resp = redis.NewErrorf("ERR Client sent AUTH, but no password is set")
		return nil
	}

	username := defaultACLUser
	password := r.Multi[1].Value
	if len(r.Multi) == 3 {
		username = string(r.Multi[1].Value)
		password = r.Multi[2].Value
	}

	wasAuthorized := s.isAuthorized()
	now := time.Now()
	remoteAddr := s.remoteAddr()
	if s.authBruteforce.BeforeAuth(remoteAddr, false, now) {
		r.Resp = redis.NewErrorf(authBruteforceLockedMessage)
		return nil
	}

	hash := models.ACLPasswordHash(password)
	user := snapshot.Users[username]
	if user == nil || !user.Enabled || !aclPasswordAllowed(user, hash) {
		s.authBruteforce.RecordAuthFailure(remoteAddr, false, now)
		if !wasAuthorized {
			s.clearACLIdentity()
			s.setAuthorized(false)
		}
		r.Resp = redis.NewErrorf("WRONGPASS invalid username-password pair or user is disabled")
		return nil
	}

	// DB-bound ACL user: resolve ForcedDB. Out-of-range is fail-closed —
	// reject AUTH without writing identity (topom only checks db>=0; the
	// proxy has the actual backend_number_databases and is the final gate).
	var forcedDB *int
	if user.DB != nil {
		db := *user.DB
		if db < 0 || db >= int(s.config.BackendNumberDatabases) {
			r.Resp = redis.NewErrorf("ERR acl user %s bound db %d exceeds backend db count %d",
				username, db, s.config.BackendNumberDatabases)
			return nil
		}
		forcedDB = &db
	}

	previous := s.getACLIdentity()
	s.setACLIdentity(&SessionACLIdentity{
		Username:       username,
		CredentialHash: hash,
		Password:       append([]byte(nil), password...),
		Revision:       snapshot.Revision,
		ForcedDB:       forcedDB,
	})
	if forcedDB != nil {
		s.setDatabase(int32(*forcedDB))
	} else if previous == nil || previous.Username != username || previous.ForcedDB != nil || previous.Revision != snapshot.Revision {
		// 新身份从默认库开始。同一未绑定身份重复认证保留显式 SELECT。
		s.setDatabase(0)
	}
	s.setAuthorized(true)
	s.authBruteforce.RecordAuthSuccess(remoteAddr)
	r.Resp = RespOK
	return nil
}

func aclPasswordAllowed(user *models.ACLUser, hash string) bool {
	for _, rule := range user.Rules {
		if stringEqualFold(rule, "nopass") {
			return true
		}
	}
	for _, allowed := range user.PasswordHashes {
		if rpc.ConstantTimeCompareString(allowed, hash) {
			return true
		}
	}
	return false
}

func (s *Session) handleRequestACL(r *Request, d *Router) error {
	if d.aclAuthEnabled() && len(r.Multi) == 2 && stringFoldEqual(r.Multi[1].Value, "WHOAMI") {
		identity := s.getACLIdentity()
		if identity == nil || identity.Stale.Load() {
			r.Resp = redis.NewErrorf("NOAUTH Authentication required")
			return nil
		}
		r.Resp = redis.NewBulkBytes([]byte(identity.Username))
		return nil
	}
	r.Resp = redis.NewErrorf("ERR unsupported ACL subcommand '%s'", aclSubcommand(r))
	return nil
}

func aclSubcommand(r *Request) string {
	if len(r.Multi) < 2 {
		return ""
	}
	return string(r.Multi[1].Value)
}

func stringFoldEqual(value []byte, expect string) bool {
	return stringEqualFold(string(value), expect)
}

func stringEqualFold(value, expect string) bool {
	return strings.EqualFold(value, expect)
}

func (s *Session) isACLAuthorized(d *Router) bool {
	identity := s.getACLIdentity()
	if identity == nil {
		return false
	}
	snapshot := d.ACLSnapshot()
	if snapshot == nil || !snapshot.Enabled || identity.Stale.Load() || identity.Revision != snapshot.Revision {
		s.clearACLIdentity()
		s.setAuthorized(false)
		return false
	}
	return true
}

// getACLIdentity returns the session's immutable identity without copying it
// and without taking the session lock. Callers must treat the result as
// read-only; Stale is the only field that may be observed changing.
//
// The field is declared as *SessionACLIdentity in session.go and every access
// goes through this function and storeACLIdentity, so it is published and read
// atomically. Keep it that way: a plain read of s.aclIdentity would race.
func (s *Session) getACLIdentity() *SessionACLIdentity {
	p := (*unsafe.Pointer)(unsafe.Pointer(&s.aclIdentity))
	return (*SessionACLIdentity)(atomic.LoadPointer(p))
}

func (s *Session) storeACLIdentity(identity *SessionACLIdentity) {
	p := (*unsafe.Pointer)(unsafe.Pointer(&s.aclIdentity))
	atomic.StorePointer(p, unsafe.Pointer(identity))
}

// compile-time guard: aclIdentity must stay a plain *SessionACLIdentity, the
// exact shape the atomic pointer helpers above rely on.
var _ *SessionACLIdentity = (&Session{}).aclIdentity

func (s *Session) setACLIdentity(identity *SessionACLIdentity) {
	// Identities are immutable, so replacing the pointer is enough; readers
	// that still hold the previous one keep observing a consistent value.
	s.storeACLIdentity(identity)
}

func (s *Session) clearACLIdentity() {
	// The password buffer is intentionally not wiped: a request that already
	// holds the identity may still be using it, and immutable sharing is what
	// removes the per-command copies. The buffer is reclaimed by the GC.
	s.storeACLIdentity(nil)
}

func (s *Session) clearACLAuthorization() {
	s.clearACLIdentity()
	s.setAuthorized(false)
}

func (s *Session) markACLStale(revision int64) {
	if identity := s.getACLIdentity(); identity != nil && identity.Revision != revision {
		identity.Stale.Store(true)
	}
}

func (s *Session) remoteAddr() string {
	if s.Conn == nil {
		return ""
	}
	return s.Conn.RemoteAddr()
}
