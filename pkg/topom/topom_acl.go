// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"cmp"
	stdcontext "context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
	"github.com/CodisLabs/codis/pkg/utils/redis"
)

const aclRedisSyncTimeout = time.Second * 5

// aclPublishConcurrency bounds how many backend Redis nodes are synced in
// parallel. Each node turns its whole user list into a single pipeline, so this
// is a cap on concurrent connections, not on commands.
const aclPublishConcurrency = 16

// 记录最近一次发布尝试的各阶段，不能从已落盘的 revision 推断外部动作成功。
type ACLApplyStatus struct {
	Revision int64  `json:"revision"`
	Backend  string `json:"backend"`
	Store    string `json:"store"`
	Proxy    string `json:"proxy"`
}

// 同一 token 重新注册后，只接受当前进程的确认。每次发布整张替换，供快照共享。
type aclProxyResult struct {
	addr, start string
	revision    int64
	at          time.Time
	failed      bool
}

type ACLView struct {
	ProxyTotal     int             `json:"proxy_total"`
	ProxySynced    int             `json:"proxy_synced"`
	ProxyReported  int             `json:"proxy_reported"`
	ProxyEnforcing int             `json:"proxy_enforcing"`
	BackendPending bool            `json:"backend_pending,omitempty"`
	LastApply      *ACLApplyStatus `json:"last_apply,omitempty"`
	UpdatedAt      string          `json:"updated_at,omitempty"`
	Revision       int64           `json:"revision"`
	Enabled        bool            `json:"enabled"`
	SyncStatus     string          `json:"sync_status"`
	Users          []*ACLUserView  `json:"users"`
}

type ACLUserView struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// DB echoes the user's DB binding back to operators. nil = unbound.
	DB            *int     `json:"db,omitempty"`
	PasswordCount int      `json:"password_count"`
	Rules         []string `json:"rules"`
	LastError     string   `json:"last_error,omitempty"`
}

type ACLUpdateRequest struct {
	// 旧客户端省略时保留原行为。0 表示仅允许首次写入。
	ExpectedRevision *int64           `json:"expected_revision,omitempty"`
	Enabled          bool             `json:"enabled"`
	Users            []*ACLUserUpdate `json:"users"`
}

type ACLUserUpdate struct {
	Name    string `json:"name"`
	Enabled bool   `json:"enabled"`
	// DB, when non-nil, binds the user to a fixed backend DB. nil = unbound.
	DB             *int     `json:"db,omitempty"`
	NewPassword    string   `json:"new_password,omitempty"`
	PasswordHashes []string `json:"password_hashes,omitempty"`
	Rules          []string `json:"rules"`
}

var (
	aclUserNameRe     = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.@-]*$`)
	aclPasswordHashRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// GetACL renders the ACL from the published snapshot, lock-free.
func (s *Topom) GetACL() (*ACLView, error) {
	snap, err := s.readTopoSnapshot()
	if err != nil {
		return nil, err
	}
	view := newACLView(snap.acl, "ready", snap.aclApply)
	view.BackendPending = snap.aclPending
	view.ProxyTotal = len(snap.proxy)
	if !shouldSyncACLRuntime(snap.acl) {
		return view, nil
	}
	stats := s.readStatsView()
	updated, _ := time.Parse(time.RFC3339Nano, snap.acl.UpdatedAt)
	fresh := time.Now().Add(-2 * s.statsCollectTimeout())
	var failed []string
	for token, p := range snap.proxy {
		ack, ok := snap.aclProxies[token]
		if !ok || ack.revision != view.Revision || ack.addr != p.AdminAddr || ack.start != p.StartTime {
			ack = aclProxyResult{}
		}
		st := stats.proxies[token]
		if st == nil || st.Stats == nil || st.Stats.ACLRevision == nil || st.sampled.Before(fresh) || st.sampled.Before(updated) || st.sampled.Before(ack.at) {
			if ack.failed {
				failed = append(failed, token)
			} else if !ack.at.Before(fresh) {
				view.ProxySynced++
			}
			continue
		}
		if *st.Stats.ACLRevision != view.Revision {
			failed = append(failed, token)
			continue
		}
		view.ProxySynced++
		if enabled := st.Stats.ACLAuthEnabled; enabled != nil {
			view.ProxyReported++
			if *enabled {
				view.ProxyEnforcing++
			}
		}
	}
	if len(failed) > 0 {
		slices.Sort(failed)
		view.SyncStatus = "proxy_sync_failed:" + strings.Join(failed, ",")
	} else if view.ProxySynced < view.ProxyTotal {
		view.SyncStatus = "unknown"
	}
	return view, nil
}

func (s *Topom) UpdateACL(req *ACLUpdateRequest) (*ACLView, error) {
	s.aclWriteMu.Lock()
	defer s.aclWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	ctx, err := s.newContext()
	if err != nil {
		return nil, err
	}
	acl, err := s.buildACL(ctx.acl, req)
	if err != nil {
		return nil, err
	}
	return s.applyACL(ctx, acl, true)
}

func (s *Topom) SyncACL() (*ACLView, error) {
	s.aclWriteMu.Lock()
	defer s.aclWriteMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()

	ctx, err := s.newContext()
	if err != nil {
		return nil, err
	}
	return s.applyACL(ctx, ctx.acl, false)
}

func (s *Topom) applyACL(ctx *context, acl *models.ACL, persist bool) (*ACLView, error) {
	result := ACLApplyStatus{Revision: acl.Revision, Backend: "failed", Store: "not_attempted", Proxy: "not_attempted"}
	if !persist {
		result.Store = "loaded"
	}
	defer func() {
		s.aclSync.lastApply = result
		s.publishTopoSnapshot()
	}()
	if persist {
		if err := s.prepareACLRecovery(ctx, acl); err != nil {
			return nil, err
		}
	}
	if err := s.syncACLToRedis(ctx, acl); err != nil {
		return nil, err
	}
	result.Backend = "ok"
	if persist {
		if err := s.storeUpdateACL(acl); err != nil {
			result.Store = "unknown"
			if models.IsRejected(err) {
				result.Store = "rejected"
			}
			return nil, err
		}
		result.Store = "confirmed"
		s.dirtyACLCache()
	}
	if len(s.aclSync.pending) > 0 {
		if err := s.store.Client().Delete(models.PendingACLPath(s.config.ProductName)); err != nil {
			return nil, errors.Errorf("clear pending ACL users: %w", err)
		}
		s.aclSync.pending = nil
	}
	// 后端和存储完成后用不可变快照下发，ACL 版本间仍由 aclWriteMu 串行化。
	snap := s.topo.Load()
	failed, err := func() ([]string, error) {
		s.mu.Unlock()
		defer s.mu.Lock()
		return s.syncACLToProxies(snap.newContext(), snap.acl)
	}()
	results := make(map[string]aclProxyResult, len(snap.proxy))
	now := time.Now()
	for token, p := range snap.proxy {
		results[token] = aclProxyResult{addr: p.AdminAddr, start: p.StartTime, revision: acl.Revision, at: now}
	}
	for _, token := range failed {
		r := results[token]
		r.failed = true
		results[token] = r
	}
	s.aclSync.proxies = results
	if err != nil {
		result.Proxy = "failed"
		return nil, err
	}
	result.Proxy = "ok"
	view := newACLView(acl, "ready", result)
	view.ProxyTotal, view.ProxySynced = len(results), len(results)
	return view, nil
}

func shouldSyncACLRuntime(acl *models.ACL) bool {
	return acl != nil && (acl.Revision != 0 || acl.Enabled || len(acl.Users) != 0)
}

func (s *Topom) syncACLToRedisAddr(addr string, acl *models.ACL) error {
	if !shouldSyncACLRuntime(acl) {
		return nil
	}
	return s.syncACLToRedisServer(addr, acl, nil)
}

func (s *Topom) buildACL(current *models.ACL, req *ACLUpdateRequest) (*models.ACL, error) {
	if req == nil {
		return nil, errors.New("missing acl request")
	}
	// UpdateACL 在锁内调用；必须在向任何后端下发前检查版本。
	if req.ExpectedRevision != nil {
		var revision int64
		if current != nil {
			revision = current.Revision
		}
		if *req.ExpectedRevision != revision {
			return nil, errors.Errorf("acl revision conflict: expected %d, current %d", *req.ExpectedRevision, revision)
		}
	}
	currentUsers := make(map[string]*models.ACLUser)
	if current != nil {
		for _, user := range current.Users {
			if user != nil {
				currentUsers[user.Name] = user
			}
		}
	}
	seen := make(map[string]bool)
	users := make([]*models.ACLUser, 0, len(req.Users))
	for _, input := range req.Users {
		user, err := s.buildACLUser(currentUsers, input)
		if err != nil {
			return nil, err
		}
		if seen[user.Name] {
			return nil, errors.Errorf("duplicate acl user %s", user.Name)
		}
		seen[user.Name] = true
		users = append(users, user)
	}
	slices.SortFunc(users, func(a, b *models.ACLUser) int {
		return cmp.Compare(a.Name, b.Name)
	})
	revision := int64(1)
	if current != nil && current.Revision >= revision {
		revision = current.Revision + 1
	}
	return &models.ACL{
		Revision:  revision,
		Enabled:   req.Enabled,
		Users:     users,
		UpdatedAt: time.Now().Format(time.RFC3339Nano),
	}, nil
}

func (s *Topom) buildACLUser(current map[string]*models.ACLUser, input *ACLUserUpdate) (*models.ACLUser, error) {
	if input == nil {
		return nil, errors.New("nil acl user")
	}
	name := strings.TrimSpace(input.Name)
	if name == "" || !aclUserNameRe.MatchString(name) {
		return nil, errors.Errorf("invalid acl user name %q", input.Name)
	}
	if serviceUser := s.config.BackendAuthUsername; serviceUser != "" && name == serviceUser {
		return nil, errors.Errorf("acl user %s is reserved for backend service identity", name)
	}

	hashes := append([]string(nil), input.PasswordHashes...)
	rules, ruleHashes, err := normalizeACLRules(input.Rules)
	if err != nil {
		return nil, errors.Errorf("acl user %s: %s", name, err)
	}
	hashes = append(hashes, ruleHashes...)
	if input.NewPassword != "" {
		hashes = []string{models.ACLPasswordHash([]byte(input.NewPassword))}
	} else if len(hashes) == 0 {
		if old := current[name]; old != nil {
			hashes = append([]string(nil), old.PasswordHashes...)
		}
	}
	for i, hash := range hashes {
		hash = strings.TrimPrefix(strings.TrimSpace(hash), "#")
		if !aclPasswordHashRe.MatchString(hash) {
			return nil, errors.Errorf("acl user %s: invalid password hash", name)
		}
		hashes[i] = strings.ToLower(hash)
	}
	if len(rules) == 0 {
		return nil, errors.Errorf("acl user %s: empty acl rules", name)
	}
	if len(hashes) == 0 && !hasACLRule(rules, "nopass") {
		return nil, errors.Errorf("acl user %s: missing password hash", name)
	}
	// DB binding: topom can only validate db>=0; the proxy enforces the
	// upper bound against backend_number_databases at AUTH time.
	var dbBinding *int
	if input.DB != nil {
		db := *input.DB
		if db < 0 {
			return nil, errors.Errorf("acl user %s: invalid db %d", name, db)
		}
		dbBinding = &db
	}
	return &models.ACLUser{
		Name:           name,
		Enabled:        input.Enabled,
		DB:             dbBinding,
		PasswordHashes: hashes,
		Rules:          rules,
	}, nil
}

func normalizeACLRules(input []string) ([]string, []string, error) {
	var rules []string
	var hashes []string
	for _, raw := range input {
		token := strings.TrimSpace(raw)
		if token == "" {
			continue
		}
		lower := strings.ToLower(token)
		switch {
		case strings.HasPrefix(token, ">"):
			return nil, nil, errors.New("plain password token is not allowed")
		case strings.HasPrefix(token, "#"):
			hashes = append(hashes, token[1:])
		case lower == "on" || lower == "off":
			continue
		case lower == "reset" || lower == "resetpass":
			return nil, nil, errors.Errorf("rule token %s is managed by codis", token)
		default:
			rules = append(rules, token)
		}
	}
	return rules, hashes, nil
}

func hasACLRule(rules []string, rule string) bool {
	for _, r := range rules {
		if strings.EqualFold(r, rule) {
			return true
		}
	}
	return false
}

func newACLView(acl *models.ACL, status string, last ACLApplyStatus) *ACLView {
	view := &ACLView{SyncStatus: status}
	if last.Backend != "" {
		view.LastApply = &last
	}
	if acl == nil {
		view.SyncStatus = "not_configured"
		return view
	}
	view.Revision = acl.Revision
	view.UpdatedAt = acl.UpdatedAt
	view.Enabled = acl.Enabled
	if acl.Revision == 0 && !acl.Enabled && len(acl.Users) == 0 {
		view.SyncStatus = "not_configured"
	}
	for _, user := range acl.Users {
		if user == nil {
			continue
		}
		uv := &ACLUserView{
			Name:          user.Name,
			Enabled:       user.Enabled,
			PasswordCount: len(user.PasswordHashes),
			Rules:         append([]string(nil), user.Rules...),
		}
		if user.DB != nil {
			db := *user.DB
			uv.DB = &db
		}
		view.Users = append(view.Users, uv)
	}
	return view
}

func (s *Topom) syncACLToRedis(ctx *context, acl *models.ACL) error {
	if !shouldSyncACLRuntime(acl) && len(s.aclSync.pending) == 0 {
		return nil
	}
	return s.syncACLToRedisAddrs(aclTargetServerAddrs(ctx), acl, ctx.acl, aclPublishConcurrency)
}

// aclRedisPool returns the persistent backend pool used for ACL fan-out. It is
// shared with the stats collector so repeated publishes (and --acl-sync
// recoveries) reuse established connections instead of dialing + PINGing every
// node again. Both use the backend auth identity and the same 5s timeout.
func (s *Topom) aclRedisPool() *redis.Pool {
	return s.stats.redisp
}

// syncACLToRedisAddrs pushes acl to every addr with bounded concurrency. Each
// node receives its whole command set as one pipeline. As soon as one node
// fails no new node is started (in-flight ones are awaited), so the caller —
// which persists the etcd revision only after this returns nil — never advances
// the stored revision while a backend is known to have failed.
func (s *Topom) syncACLToRedisAddrs(addrs []string, acl, current *models.ACL, limit int) error {
	return forACLServers(addrs, limit, func(_ int, addr string) error {
		return s.syncACLToRedisServerPooled(s.aclRedisPool(), addr, acl, s.aclBeforePublish(addr, current))
	})
}

func forACLServers(addrs []string, limit int, call func(int, string) error) error {
	if len(addrs) == 0 {
		return nil
	}
	if limit <= 0 {
		limit = aclPublishConcurrency
	}
	ctx, cancel := stdcontext.WithCancel(stdcontext.Background())
	defer cancel()

	// Each index is written by exactly one goroutine and only read after
	// Wait, so no further synchronization is needed.
	errs := make([]error, len(addrs))
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup

	for i, addr := range addrs {
		if ctx.Err() != nil {
			break
		}
		sem <- struct{}{}
		if ctx.Err() != nil {
			<-sem
			break
		}
		wg.Add(1)
		go func(i int, addr string) {
			defer wg.Done()
			defer func() { <-sem }()
			if err := call(i, addr); err != nil {
				errs[i] = err
				cancel()
			}
		}(i, addr)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			log.ErrorErrorf(err, "redis %s sync acl failed", addrs[i])
			return errors.Errorf("redis %s sync acl failed: %s", addrs[i], err)
		}
	}
	return nil
}

func aclTargetServerAddrs(ctx *context) []string {
	seen := make(map[string]bool)
	var addrs []string
	for _, group := range ctx.group {
		if group == nil {
			continue
		}
		for _, server := range group.Servers {
			if server == nil || server.Addr == "" || seen[server.Addr] {
				continue
			}
			seen[server.Addr] = true
			addrs = append(addrs, server.Addr)
		}
	}
	slices.Sort(addrs)
	return addrs
}

// aclPipelineCommand is one RESP command of a node's ACL pipeline plus a short
// description used to pinpoint the failing command in errors.
type aclPipelineCommand struct {
	args []string
	desc string
}

// aclServerCommands builds the ordered command set for one backend Redis node:
// the service identity first (so the dashboard/proxy account never loses
// access), then ACL SETUSER for every target user, then ACL DELUSER for users
// removed since current. The order matches the historical serial executor.
func (s *Topom) aclServerCommands(acl, current *models.ACL) []aclPipelineCommand {
	var cmds []aclPipelineCommand
	if s.config.BackendAuthUsername != "" && s.config.BackendAuthPassword != "" {
		hash := models.ACLPasswordHash([]byte(s.config.BackendAuthPassword))
		cmds = append(cmds, aclPipelineCommand{
			args: []string{"ACL", "SETUSER", s.config.BackendAuthUsername, "reset", "on", "#" + hash, "+@all", "~*"},
			desc: "ACL SETUSER " + s.config.BackendAuthUsername,
		})
	}
	for _, user := range acl.Users {
		cmds = append(cmds, aclSetUserCommand(user))
	}
	for _, name := range removedACLUsers(current, acl) {
		if serviceUser := s.config.BackendAuthUsername; serviceUser != "" && name == serviceUser {
			continue
		}
		if name == "default" {
			cmds = append(cmds, aclSetUserCommand(&models.ACLUser{Name: name, Enabled: false, Rules: []string{"nopass"}}))
			continue
		}
		cmds = append(cmds, aclPipelineCommand{
			args: []string{"ACL", "DELUSER", name},
			desc: "ACL DELUSER " + name,
		})
	}
	return cmds
}

func aclSetUserCommand(user *models.ACLUser) aclPipelineCommand {
	args := []string{"ACL", "SETUSER", user.Name, "reset"}
	if user.Enabled {
		args = append(args, "on")
	} else {
		args = append(args, "off")
	}
	for _, hash := range user.PasswordHashes {
		args = append(args, "#"+hash)
	}
	args = append(args, user.Rules...)
	return aclPipelineCommand{args: args, desc: "ACL SETUSER " + user.Name}
}

// syncACLToRedisServerPooled syncs one node over a pooled connection in a
// single pipeline round trip. The returned error carries the failing command
// but no node prefix; the fan-out adds it.
func (s *Topom) syncACLToRedisServerPooled(pool *redis.Pool, addr string, acl, current *models.ACL) error {
	cmds := s.aclServerCommands(acl, current)
	if len(cmds) == 0 {
		return nil
	}
	c, err := pool.GetClient(addr)
	if err != nil {
		return errors.Trace(err)
	}
	_, flushed, err := executeACLPipeline(c, cmds)
	pool.PutClient(c)
	if err == nil || flushed {
		return err
	}
	// Send only buffers, so a Flush failure means nothing reached the server:
	// the pooled connection was stale (e.g. the node restarted after a stats
	// probe). Retry the same idempotent pipeline once on a fresh connection.
	fc, ferr := redis.NewClientWithAuthIdentity(addr, s.config.BackendAuthIdentity(), aclRedisSyncTimeout)
	if ferr != nil {
		return errors.Trace(err)
	}
	defer fc.Close()
	if _, _, err := executeACLPipeline(fc, cmds); err != nil {
		return err
	}
	return nil
}

// executeACLPipeline sends every command, flushes once and verifies every reply
// individually. flushed reports whether the batch was actually written (a
// Flush error is a transport failure before any reply); roundTrips is 1 once a
// batch was flushed.
func executeACLPipeline(c *redis.Client, cmds []aclPipelineCommand) (roundTrips int, flushed bool, err error) {
	if len(cmds) == 0 {
		return 0, true, nil
	}
	for _, cmd := range cmds {
		if err := c.Send(cmd.args[0], aclCommandArgs(cmd.args[1:])...); err != nil {
			return 0, false, errors.Errorf("%s: %s", cmd.desc, err)
		}
	}
	if err := c.Flush(); err != nil {
		return 0, false, errors.Trace(err)
	}
	for _, cmd := range cmds {
		if _, err := c.Receive(); err != nil {
			return 1, true, errors.Errorf("%s: %s", cmd.desc, err)
		}
	}
	return 1, true, nil
}

func aclCommandArgs(args []string) []any {
	out := make([]any, len(args))
	for i, arg := range args {
		out[i] = arg
	}
	return out
}

// syncACLToRedisServer applies the full command set to a single node over a
// freshly dialed connection. Used when a server first joins a group, where a
// dedicated verified connection is preferable to a shared pooled one.
func (s *Topom) syncACLToRedisServer(addr string, acl *models.ACL, current *models.ACL) error {
	cmds := s.aclServerCommands(acl, current)
	if len(cmds) == 0 {
		return nil
	}
	c, err := redis.NewClientWithAuthIdentity(addr, s.config.BackendAuthIdentity(), aclRedisSyncTimeout)
	if err != nil {
		return errors.Trace(err)
	}
	defer c.Close()
	if _, _, err := executeACLPipeline(c, cmds); err != nil {
		return err
	}
	return nil
}

func removedACLUsers(current, next *models.ACL) []string {
	if current == nil {
		return nil
	}
	nextUsers := make(map[string]bool)
	for _, user := range next.Users {
		if user != nil {
			nextUsers[user.Name] = true
		}
	}
	var removed []string
	for _, user := range current.Users {
		if user != nil && !nextUsers[user.Name] {
			removed = append(removed, user.Name)
		}
	}
	slices.Sort(removed)
	return removed
}

func (s *Topom) syncACLToProxies(ctx *context, acl *models.ACL) ([]string, error) {
	var tokens []string
	for token := range ctx.proxy {
		tokens = append(tokens, token)
	}
	slices.Sort(tokens)
	if len(tokens) == 0 {
		return nil, nil
	}
	failed := proxyFanout(tokens, 3*time.Second, func(token string, timeout time.Duration) bool {
		p := ctx.proxy[token]
		if p == nil {
			return true
		}
		c := s.newProxyClient(p)
		c.SetTimeout(timeout)
		if err := c.SetACL(acl); err != nil {
			log.ErrorErrorf(err, "proxy-[%s] sync acl failed", token)
			return false
		}
		return true
	})
	if len(failed) != 0 {
		return failed, errors.Errorf("acl proxy sync failed: %s", strings.Join(failed, ","))
	}
	return nil, nil
}
