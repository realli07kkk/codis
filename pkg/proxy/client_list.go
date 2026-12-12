// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/sync2/atomic2"
)

type clientSessionRegistry struct {
	sync.RWMutex

	next     atomic2.Int64
	sessions map[int64]*Session
}

var clientSessions = &clientSessionRegistry{
	sessions: make(map[int64]*Session),
}

func (r *clientSessionRegistry) nextID() int64 {
	return r.next.Incr()
}

func (r *clientSessionRegistry) register(s *Session, maxClients int) bool {
	r.Lock()
	defer r.Unlock()
	if len(r.sessions) >= maxClients {
		return false
	}
	r.sessions[s.Id] = s
	return true
}

func (r *clientSessionRegistry) unregister(s *Session) {
	r.Lock()
	delete(r.sessions, s.Id)
	r.Unlock()
}

func (r *clientSessionRegistry) count() int64 {
	r.RLock()
	defer r.RUnlock()
	return int64(len(r.sessions))
}

func (r *clientSessionRegistry) markACLStale(config *Config, revision int64) {
	r.RLock()
	sessions := make([]*Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		if s.config == config {
			sessions = append(sessions, s)
		}
	}
	r.RUnlock()

	for _, s := range sessions {
		s.markACLStale(revision)
	}
}

func (r *clientSessionRegistry) clearACLAuthorization(config *Config) {
	r.RLock()
	sessions := make([]*Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		if s.config == config {
			sessions = append(sessions, s)
		}
	}
	r.RUnlock()

	for _, s := range sessions {
		s.clearACLAuthorization()
	}
}

// Caller must not hold the registry lock while reading entries.
// snapshot releases the registry lock before reading each session's fields.
func (r *clientSessionRegistry) snapshot() []*Session {
	r.RLock()
	sessions := make([]*Session, 0, len(r.sessions))
	for _, s := range r.sessions {
		sessions = append(sessions, s)
	}
	r.RUnlock()

	slices.SortFunc(sessions, func(a, b *Session) int {
		return cmp.Compare(a.Id, b.Id)
	})
	return sessions
}

// Caller must not hold the registry lock while reading entries.
// snapshotByIDs releases the registry lock before reading each session's fields.
func (r *clientSessionRegistry) snapshotByIDs(ids []int64) []*Session {
	r.RLock()
	sessions := make([]*Session, 0, len(ids))
	for _, id := range ids {
		if s := r.sessions[id]; s != nil {
			sessions = append(sessions, s)
		}
	}
	r.RUnlock()

	return sessions
}

type clientListEntry struct {
	ID     int64
	Addr   string
	LAddr  string
	Age    int64
	Idle   int64
	Flags  string
	DB     int32
	Events string
	Cmd    string
	User   string
}

func (s *Session) clientListEntry(now time.Time) clientListEntry {
	// The session fields are single-writer (loopReader) and atomic-read, so
	// CLIENT LIST takes no session lock.
	lastOpUnix := s.LastOpUnix.Load()
	lastOpStr := s.lastOpStr()
	database := s.database.Load()
	authorized := s.authorized.Load()

	nowUnix := now.Unix()
	age := nowUnix - s.CreateUnix
	if age < 0 {
		age = 0
	}
	idle := age
	if lastOpUnix != 0 {
		idle = nowUnix - lastOpUnix
		if idle < 0 {
			idle = 0
		}
	}

	cmd := "NULL"
	if lastOpStr != "" {
		cmd = lastOpStr
	}

	user := ""
	if identity := s.getACLIdentity(); identity != nil {
		user = identity.Username
	} else if authorized || s.config == nil || s.config.SessionAuth == "" {
		user = "default"
	}

	entry := clientListEntry{
		ID:     s.Id,
		Age:    age,
		Idle:   idle,
		Flags:  "N",
		DB:     database,
		Events: "r",
		Cmd:    cmd,
		User:   user,
	}
	if s.Conn != nil {
		s.clientAddr.once.Do(func() {
			s.clientAddr.remote = s.Conn.RemoteAddr()
			s.clientAddr.local = s.Conn.LocalAddr()
		})
		entry.Addr = s.clientAddr.remote
		entry.LAddr = s.clientAddr.local
	}
	return entry
}

func (r *clientSessionRegistry) handleRequestClient(caller *Session, req *Request) error {
	if len(req.Multi) < 2 {
		req.Resp = redis.NewErrorf("ERR wrong number of arguments for 'CLIENT' command")
		return nil
	}
	subcmd := strings.ToUpper(string(req.Multi[1].Value))
	switch subcmd {
	case "INFO":
		if len(req.Multi) != 2 {
			req.Resp = redis.NewErrorf("ERR wrong number of arguments for 'client|info' command")
		} else {
			req.Resp = redis.NewBulkBytes(formatClientList([]clientListEntry{caller.clientListEntry(time.Now())}))
		}
		return nil
	case "LIST":
		return r.handleRequestClientList(req)
	default:
		req.Resp = redis.NewErrorf("ERR unsupported CLIENT subcommand '%s'", string(req.Multi[1].Value))
		return nil
	}
}

func (r *clientSessionRegistry) handleRequestClientList(req *Request) error {
	now := time.Now()
	sessions, ok := r.parseClientListEntries(req)
	if !ok {
		return nil
	}
	buf := newClientListBuffer(len(sessions))
	for _, s := range sessions {
		buf = appendClientListEntry(buf, s.clientListEntry(now))
	}
	req.Resp = redis.NewBulkBytes(buf)
	return nil
}

func (r *clientSessionRegistry) parseClientListEntries(req *Request) ([]*Session, bool) {
	switch {
	case len(req.Multi) == 2:
		return r.snapshot(), true
	case len(req.Multi) == 4 && strings.EqualFold(string(req.Multi[2].Value), "TYPE"):
		switch typ := strings.ToLower(string(req.Multi[3].Value)); typ {
		case "normal":
			return r.snapshot(), true
		case "master", "replica", "pubsub":
			return nil, true
		default:
			req.Resp = redis.NewErrorf("ERR Unknown client type '%s'", string(req.Multi[3].Value))
			return nil, false
		}
	case len(req.Multi) > 3 && strings.EqualFold(string(req.Multi[2].Value), "ID"):
		ids := make([]int64, 0, len(req.Multi)-3)
		for _, x := range req.Multi[3:] {
			id, err := redis.Btoi64(x.Value)
			if err != nil {
				req.Resp = redis.NewErrorf("ERR Invalid client ID")
				return nil, false
			}
			ids = append(ids, id)
		}
		return r.snapshotByIDs(ids), true
	default:
		req.Resp = redis.NewErrorf("ERR syntax error")
		return nil, false
	}
}

func newClientListBuffer(n int) []byte {
	if n == 0 {
		// 与原 bytes.Buffer 零值一致，空结果在 RESP2 中编码为 null bulk。
		return nil
	}
	// 常见 IPv4 连接每行约 200 字节，长地址和用户名按需扩容。
	return make([]byte, 0, n*208)
}

func formatClientList(entries []clientListEntry) []byte {
	b := newClientListBuffer(len(entries))
	for _, e := range entries {
		b = appendClientListEntry(b, e)
	}
	return b
}

func appendClientListEntry(b []byte, e clientListEntry) []byte {
	b = append(b, "id="...)
	b = strconv.AppendInt(b, e.ID, 10)
	b = append(b, " addr="...)
	b = append(b, e.Addr...)
	b = append(b, " laddr="...)
	b = append(b, e.LAddr...)
	b = append(b, " name= age="...)
	b = strconv.AppendInt(b, e.Age, 10)
	b = append(b, " idle="...)
	b = strconv.AppendInt(b, e.Idle, 10)
	b = append(b, " flags="...)
	b = append(b, e.Flags...)
	b = append(b, " db="...)
	b = strconv.AppendInt(b, int64(e.DB), 10)
	b = append(b, " sub=0 psub=0 ssub=0 multi=-1 qbuf=0 qbuf-free=0 obl=0 oll=0 omem=0 events="...)
	b = append(b, e.Events...)
	b = append(b, " cmd="...)
	b = append(b, e.Cmd...)
	b = append(b, " user="...)
	b = append(b, e.User...)
	return append(b, " redir=-1 resp=2\n"...)
}
