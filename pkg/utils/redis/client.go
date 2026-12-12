// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package redis

import (
	"container/list"
	"context"
	stderrors "errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/errors"

	goredis "github.com/redis/go-redis/v9"
)

type Client struct {
	parent context.Context
	client *goredis.Client
	conn   *goredis.Conn

	pipe     goredis.Pipeliner
	pipeCmds []goredis.Cmder
	pipeRecv int
	flushed  bool
	broken   bool

	Addr string
	Auth string

	AuthIdentity RedisAuthIdentity

	Database int

	LastUse time.Time
	Timeout time.Duration

	Pipeline struct {
		Send, Recv uint64
	}
}

func NewClientNoAuth(addr string, timeout time.Duration) (*Client, error) {
	return NewClient(addr, "", timeout)
}

func NewClient(addr string, auth string, timeout time.Duration) (*Client, error) {
	return NewClientWithAuthIdentity(addr, PasswordAuthIdentity(auth), timeout)
}

func NewClientWithAuthIdentity(addr string, auth RedisAuthIdentity, timeout time.Duration) (*Client, error) {
	return newClientWithContext(nil, addr, auth, timeout)
}

func newClientWithContext(parent context.Context, addr string, auth RedisAuthIdentity, timeout time.Duration) (*Client, error) {
	if err := auth.Validate(); err != nil {
		return nil, err
	}
	c := &Client{
		Addr: addr, Auth: auth.Password,
		AuthIdentity: auth,
		LastUse:      time.Now(), Timeout: timeout,
	}
	opts := &goredis.Options{
		Addr:            addr,
		Username:        auth.Username,
		Password:        auth.Password,
		Protocol:        2,
		DisableIdentity: true,
		MaxRetries:      -1,
		DialerRetries:   1,
		DialTimeout:     min(time.Second, timeout),
		ReadTimeout:     timeout,
		WriteTimeout:    timeout,
		PoolSize:        1,
		MaxActiveConns:  1,
	}
	if parent != nil {
		// Sentinel 的监控连接可能阻塞在握手、管线或订阅。取消只关闭
		// net.Conn，客户端包装器仍由执行命令的协程清理。
		c.parent = parent
		dialer := net.Dialer{Timeout: opts.DialTimeout}
		opts.Dialer = func(_ context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(parent, network, addr)
			if err != nil {
				return nil, err
			}
			context.AfterFunc(parent, func() { _ = conn.Close() })
			return conn, nil
		}
	}
	c.client = goredis.NewClient(opts)
	c.conn = c.client.Conn()
	if _, err := c.Do("PING"); err != nil {
		c.Close()
		return nil, errors.Trace(err)
	}
	return c, nil
}

func (c *Client) Close() error {
	c.broken = true
	var err error
	if c.conn != nil {
		err = c.conn.Close()
		c.conn = nil
	}
	if c.client != nil {
		if e := c.client.Close(); err == nil {
			err = e
		}
		c.client = nil
	}
	return err
}

func (c *Client) isRecyclable() bool {
	switch {
	case c.broken || c.conn == nil || c.client == nil:
		return false
	case c.Pipeline.Send != c.Pipeline.Recv:
		return false
	case c.Timeout != 0 && c.Timeout <= time.Since(c.LastUse):
		return false
	}
	return true
}

func (c *Client) context() (context.Context, context.CancelFunc) {
	parent := c.parent
	if parent == nil {
		parent = context.Background()
	}
	if c.Timeout == 0 {
		return parent, func() {}
	}
	return context.WithTimeout(parent, c.Timeout)
}

// IsRedisCommandError 区分服务端明确回错和传输故障。
func IsRedisCommandError(err error) bool {
	var redisErr goredis.Error
	return stderrors.As(err, &redisErr)
}

func isRedisNil(err error) bool {
	return err == goredis.Nil || stderrors.Is(err, goredis.Nil)
}

func (c *Client) handleCommandError(err error) error {
	c.LastUse = time.Now()
	if IsRedisCommandError(err) {
		return errors.Trace(err)
	}
	c.Close()
	return errors.Trace(err)
}

func (c *Client) Do(cmd string, args ...any) (any, error) {
	if c.pipe != nil {
		if c.flushed && c.pipeRecv != len(c.pipeCmds) {
			return nil, errors.Errorf("redis pipeline has pending replies")
		}
		if err := c.Send(cmd, args...); err != nil {
			return nil, err
		}
		if err := c.Flush(); err != nil {
			return nil, err
		}
		var reply any
		for c.pipe != nil {
			r, err := c.Receive()
			if err != nil {
				return nil, err
			}
			reply = r
		}
		return reply, nil
	}

	ctx, cancel := c.context()
	defer cancel()

	r, err := c.conn.Do(ctx, append([]any{cmd}, args...)...).Result()
	if err != nil {
		if isRedisNil(err) {
			c.LastUse = time.Now()
			return nil, nil
		}
		return nil, c.handleCommandError(err)
	}
	c.LastUse = time.Now()
	return r, nil
}

func (c *Client) Send(cmd string, args ...any) error {
	if c.pipe != nil && c.flushed && c.pipeRecv != len(c.pipeCmds) {
		return errors.Errorf("redis pipeline has pending replies")
	}
	if c.pipe == nil {
		c.pipe = c.conn.Pipeline()
		c.pipeCmds = nil
		c.pipeRecv = 0
		c.flushed = false
	}
	ctx, cancel := c.context()
	defer cancel()
	c.pipeCmds = append(c.pipeCmds, c.pipe.Do(ctx, append([]any{cmd}, args...)...))
	c.Pipeline.Send++
	return nil
}

func (c *Client) Flush() error {
	if c.pipe == nil || c.flushed {
		return nil
	}
	ctx, cancel := c.context()
	defer cancel()
	if _, err := c.pipe.Exec(ctx); err != nil && !IsRedisCommandError(err) {
		return c.handleCommandError(err)
	}
	c.flushed = true
	return nil
}

func (c *Client) Receive() (any, error) {
	if c.pipe == nil || c.pipeRecv == len(c.pipeCmds) {
		return nil, errors.New("redis pipeline has no pending replies")
	}
	if !c.flushed {
		if err := c.Flush(); err != nil {
			return nil, err
		}
	}
	cmd := c.pipeCmds[c.pipeRecv]
	c.pipeRecv++
	c.Pipeline.Recv++
	c.LastUse = time.Now()

	if err := cmd.Err(); err != nil {
		if c.pipeRecv == len(c.pipeCmds) {
			c.resetPipeline()
		}
		if isRedisNil(err) {
			return nil, nil
		}
		return nil, c.handleCommandError(err)
	}
	if c.pipeRecv == len(c.pipeCmds) {
		c.resetPipeline()
	}
	if cmd, ok := cmd.(*goredis.Cmd); ok {
		return cmd.Val(), nil
	}
	return nil, errors.Errorf("invalid response = %v", cmd)
}

func (c *Client) resetPipeline() {
	c.pipe = nil
	c.pipeCmds = nil
	c.pipeRecv = 0
	c.flushed = false
}

func (c *Client) Select(database int) error {
	if c.Database == database {
		return nil
	}
	_, err := c.Do("SELECT", database)
	if err != nil {
		c.Close()
		return errors.Trace(err)
	}
	c.Database = database
	return nil
}

func (c *Client) Shutdown() error {
	_, err := c.Do("SHUTDOWN")
	if err != nil {
		c.Close()
		return errors.Trace(err)
	}
	return nil
}

func (c *Client) Info() (map[string]string, error) {
	reply, err := c.Do("INFO")
	if err != nil {
		return nil, errors.Trace(err)
	}
	return parseInfoReply(reply)
}

// InfoOnly returns the parsed INFO reply without the extra CONFIG GET
// maxmemory round trip. Use InfoFull when the maxmemory setting is needed.
func (c *Client) InfoOnly() (map[string]string, error) {
	return c.Info()
}

func parseInfoReply(reply any) (map[string]string, error) {
	text, err := replyString(reply)
	if err != nil {
		return nil, errors.Trace(err)
	}
	info := make(map[string]string)
	for line := range strings.SplitSeq(text, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if key = strings.TrimSpace(key); key != "" {
			info[key] = strings.TrimSpace(value)
		}
	}
	return info, nil
}

func (c *Client) InfoKeySpace() (map[int]string, error) {
	text, err := replyString(c.Do("INFO", "keyspace"))
	if err != nil {
		return nil, errors.Trace(err)
	}
	info := make(map[int]string)
	for line := range strings.SplitSeq(text, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		if key = strings.TrimSpace(key); key != "" && strings.HasPrefix(key, "db") {
			n, err := strconv.Atoi(key[2:])
			if err != nil {
				return nil, errors.Trace(err)
			}
			info[n] = strings.TrimSpace(value)
		}
	}
	return info, nil
}

func (c *Client) InfoFull() (map[string]string, error) {
	// INFO and CONFIG GET are independent, so send them in a single pipeline
	// and read both replies after one round trip.
	if err := c.Send("INFO"); err != nil {
		return nil, errors.Trace(err)
	}
	if err := c.Send("CONFIG", "GET", "maxmemory"); err != nil {
		return nil, errors.Trace(err)
	}
	if err := c.Flush(); err != nil {
		return nil, errors.Trace(err)
	}
	infoReply, err := c.Receive()
	if err != nil {
		return nil, errors.Trace(err)
	}
	configReply, err := c.Receive()
	if err != nil {
		return nil, errors.Trace(err)
	}

	info, err := parseInfoReply(infoReply)
	if err != nil {
		return nil, errors.Trace(err)
	}
	host := info["master_host"]
	port := info["master_port"]
	if host != "" || port != "" {
		info["master_addr"] = net.JoinHostPort(host, port)
	}
	p, err := replyValues(configReply)
	if err != nil || len(p) != 2 {
		return nil, errors.Errorf("invalid response = %v", configReply)
	}
	v, err := replyInt(p[1])
	if err != nil {
		return nil, errors.Errorf("invalid response = %v", configReply)
	}
	info["maxmemory"] = strconv.Itoa(v)
	return info, nil
}

func (c *Client) SetMaster(master string) error {
	host, port, err := net.SplitHostPort(master)
	if err != nil {
		return errors.Trace(err)
	}
	hasMasterUser := c.AuthIdentity.Username != ""
	if !hasMasterUser {
		if err := c.clearMasterUserIfSupported(); err != nil {
			return err
		}
	}
	c.Send("MULTI")
	if hasMasterUser {
		c.Send("CONFIG", "SET", "masteruser", c.AuthIdentity.Username)
	}
	c.Send("CONFIG", "SET", "masterauth", c.AuthIdentity.Password)
	c.Send("SLAVEOF", host, port)
	c.Send("CONFIG", "REWRITE")
	c.Send("CLIENT", "KILL", "TYPE", "normal")
	values, err := replyValues(c.Do("EXEC"))
	if err != nil {
		return errors.Trace(err)
	}
	for _, r := range values {
		if err := replyError(r); err != nil {
			return errors.Trace(err)
		}
	}
	return nil
}

func (c *Client) clearMasterUserIfSupported() error {
	_, err := c.Do("CONFIG", "SET", "masteruser", "")
	if err != nil {
		if isUnsupportedMasterUserConfigError(err.Error()) {
			return nil
		}
		return errors.Trace(err)
	}
	return nil
}

func isUnsupportedMasterUserConfigError(msg string) bool {
	msg = strings.ToLower(msg)
	return strings.Contains(msg, "unsupported") || strings.Contains(msg, "unknown")
}

func (c *Client) MigrateSlot(slot int, target string) (int, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return 0, errors.Trace(err)
	}
	mseconds := int(c.Timeout / time.Millisecond)
	if reply, err := c.Do("SLOTSMGRTTAGSLOT", host, port, mseconds, slot); err != nil {
		return 0, errors.Trace(err)
	} else {
		p, err := replyInts(reply)
		if err != nil || len(p) != 2 {
			return 0, errors.Errorf("invalid response = %v", reply)
		}
		return p[1], nil
	}
}

type MigrateSlotAsyncOption struct {
	MaxBulks int
	MaxBytes int
	NumKeys  int
	Timeout  time.Duration
}

func (c *Client) MigrateSlotAsync(slot int, target string, option *MigrateSlotAsyncOption) (int, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return 0, errors.Trace(err)
	}
	if reply, err := c.Do("SLOTSMGRTTAGSLOT-ASYNC", host, port, int(option.Timeout/time.Millisecond),
		option.MaxBulks, option.MaxBytes, slot, option.NumKeys); err != nil {
		return 0, errors.Trace(err)
	} else {
		p, err := replyInts(reply)
		if err != nil || len(p) != 2 {
			return 0, errors.Errorf("invalid response = %v", reply)
		}
		return p[1], nil
	}
}

func (c *Client) SlotsInfo() (map[int]int, error) {
	if reply, err := c.Do("SLOTSINFO"); err != nil {
		return nil, errors.Trace(err)
	} else {
		infos, err := replyValues(reply)
		if err != nil {
			return nil, errors.Trace(err)
		}
		slots := make(map[int]int)
		for i, info := range infos {
			p, err := replyInts(info)
			if err != nil || len(p) != 2 {
				return nil, errors.Errorf("invalid response[%d] = %v", i, info)
			}
			slots[p[0]] = p[1]
		}
		return slots, nil
	}
}

func (c *Client) Role() (string, error) {
	if reply, err := c.Do("ROLE"); err != nil {
		return "", err
	} else {
		values, err := replyValues(reply)
		if err != nil {
			return "", errors.Trace(err)
		}
		if len(values) == 0 {
			return "", errors.Errorf("invalid response = %v", reply)
		}
		role, err := replyString(values[0])
		if err != nil {
			return "", errors.Errorf("invalid response[0] = %v", values[0])
		}
		return strings.ToUpper(role), nil
	}
}

var ErrClosedPool = errors.New("use of closed redis pool")

// defaultMaxIdlePerAddr bounds the idle clients the pool keeps for a single
// address. Connections beyond it are closed instead of pooled, so a burst of
// concurrent control-plane calls cannot leave an unbounded number of idle TCP
// connections (and server-side client slots) behind.
const defaultMaxIdlePerAddr = 16

type Pool struct {
	mu sync.Mutex

	auth RedisAuthIdentity
	pool map[string]*list.List

	timeout        time.Duration
	maxIdlePerAddr int

	exit struct {
		C chan struct{}
	}

	closed bool
}

func NewPool(auth string, timeout time.Duration) *Pool {
	return NewPoolWithAuthIdentity(PasswordAuthIdentity(auth), timeout)
}

func NewPoolWithAuthIdentity(auth RedisAuthIdentity, timeout time.Duration) *Pool {
	p := &Pool{
		auth: auth, timeout: timeout,
		maxIdlePerAddr: defaultMaxIdlePerAddr,
		pool:           make(map[string]*list.List),
	}
	p.exit.C = make(chan struct{})

	if timeout != 0 {
		go func() {
			var ticker = time.NewTicker(time.Minute)
			defer ticker.Stop()
			for {
				select {
				case <-p.exit.C:
					return
				case <-ticker.C:
					p.Cleanup()
				}
			}
		}()
	}

	return p
}

func (p *Pool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	close(p.exit.C)

	for addr, list := range p.pool {
		for i := list.Len(); i != 0; i-- {
			c := list.Remove(list.Front()).(*Client)
			c.Close()
		}
		delete(p.pool, addr)
	}
	return nil
}

func (p *Pool) Cleanup() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosedPool
	}

	for addr, list := range p.pool {
		for i := list.Len(); i != 0; i-- {
			c := list.Remove(list.Front()).(*Client)
			if !c.isRecyclable() {
				c.Close()
			} else {
				list.PushBack(c)
			}
		}
		if list.Len() == 0 {
			delete(p.pool, addr)
		}
	}
	return nil
}

func (p *Pool) GetClient(addr string) (*Client, error) {
	c, err := p.getClientFromCache(addr)
	if err != nil || c != nil {
		return c, err
	}
	return NewClientWithAuthIdentity(addr, p.auth, p.timeout)
}

func (p *Pool) getClientFromCache(addr string) (*Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrClosedPool
	}
	if list := p.pool[addr]; list != nil {
		for i := list.Len(); i != 0; i-- {
			c := list.Remove(list.Front()).(*Client)
			if !c.isRecyclable() {
				c.Close()
			} else {
				return c, nil
			}
		}
	}
	return nil, nil
}

func (p *Pool) PutClient(c *Client) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !c.isRecyclable() || p.closed {
		c.Close()
		return
	}
	cache := p.pool[c.Addr]
	if cache == nil {
		cache = list.New()
		p.pool[c.Addr] = cache
	}
	if p.maxIdlePerAddr > 0 && cache.Len() >= p.maxIdlePerAddr {
		c.Close()
		return
	}
	cache.PushFront(c)
}

func (p *Pool) Info(addr string) (_ map[string]string, err error) {
	c, err := p.GetClient(addr)
	if err != nil {
		return nil, err
	}
	defer p.PutClient(c)
	return c.Info()
}

func (p *Pool) InfoFull(addr string) (_ map[string]string, err error) {
	c, err := p.GetClient(addr)
	if err != nil {
		return nil, err
	}
	defer p.PutClient(c)
	return c.InfoFull()
}

type InfoCache struct {
	mu sync.Mutex

	Auth         string
	AuthIdentity RedisAuthIdentity
	data         map[string]map[string]string

	Timeout time.Duration
}

func (s *InfoCache) load(addr string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data != nil {
		return s.data[addr]
	}
	return nil
}

func (s *InfoCache) store(addr string, info map[string]string) map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = make(map[string]map[string]string)
	}
	if info != nil {
		s.data[addr] = info
	} else if s.data[addr] == nil {
		s.data[addr] = make(map[string]string)
	}
	return s.data[addr]
}

func (s *InfoCache) Get(addr string) map[string]string {
	info := s.load(addr)
	if info != nil {
		return info
	}
	info, _ = s.getSlow(addr)
	return s.store(addr, info)
}

func (s *InfoCache) GetRunId(addr string) string {
	return s.Get(addr)["run_id"]
}

func (s *InfoCache) getSlow(addr string) (map[string]string, error) {
	auth := s.AuthIdentity
	if !auth.HasAuth() && s.Auth != "" {
		auth = PasswordAuthIdentity(s.Auth)
	}
	c, err := NewClientWithAuthIdentity(addr, auth, s.Timeout)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	return c.Info()
}
