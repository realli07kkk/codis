// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
	"github.com/CodisLabs/codis/pkg/utils/sync2/atomic2"
)

// sessionWriteBatchSize is the maximum number of already-queued requests the
// session writer drains from the SPSC request queue in one go. Responses are
// still ordered one by one; batching only amortizes the queue handoff.
const sessionWriteBatchSize = 128

// Session is one client connection.
//
// The per-request state below is written by a single goroutine (loopReader) and
// read atomically by whoever reports it (Session.String, CLIENT LIST, the stats
// collector), so a request no longer takes the session lock. Keep it that way:
// a plain field would need a mutex again, and a plain read of one of these
// fields would race with loopReader.
type Session struct {
	Id   int64
	Conn *redis.Conn

	Ops atomic.Int64

	CreateUnix int64
	LastOpUnix atomic.Int64
	// lastOp holds a read-only pointer to the last command name (see
	// setLastOpStr); nil means no command has been recorded yet.
	lastOp atomic.Pointer[string]

	clientAddr struct {
		once          sync.Once
		remote, local string
	}
	localReplies struct {
		sync.Mutex
		pending int
		drained *sync.Cond
	}

	database atomic.Int32

	// seedBase is the random per-session offset of the request rotation seed
	// and seedSeq gives every request of the session its own seed.
	seedBase uint64
	seedSeq  atomic.Uint64

	quit bool
	exit sync.Once

	stats struct {
		// table holds the op counters of the commands in opTable, one fixed
		// slot per command. It is created on the first known command, so a
		// session that only sees other names never pays for it. Both
		// goroutines of the session write into it through atomic cells.
		table atomic.Pointer[sessionOpTable]
		// opmap holds the op counters of the command names outside opTable.
		// Such a name can be reached from loopReader and loopWriter, so mu
		// guards it; known commands never take mu on the request path.
		opmap map[string]*opStats
		mu    sync.Mutex

		total atomic2.Int64
		fails atomic2.Int64
		flush struct {
			n    atomic.Uint64
			nano atomic.Int64
		}
	}
	start sync.Once

	broken         atomic2.Bool
	config         *Config
	authBruteforce *AuthBruteforceGuard

	authorized  atomic.Bool
	aclIdentity *SessionACLIdentity

	// frameDecoder decodes an AST out of an already scanned frame. Only
	// loopReader uses it; replyDecoder is the loopWriter counterpart for a
	// non-canonical raw reply. One decoder per goroutine keeps their scratch
	// buffers private.
	frameDecoder *redis.FrameDecoder
	replyDecoder *redis.FrameDecoder
}

func (s *Session) String() string {
	o := &struct {
		Ops        int64  `json:"ops"`
		CreateUnix int64  `json:"create"`
		LastOpUnix int64  `json:"lastop,omitempty"`
		RemoteAddr string `json:"remote"`
	}{
		s.Ops.Load(), s.CreateUnix, s.LastOpUnix.Load(),
		s.Conn.RemoteAddr(),
	}
	b, _ := json.Marshal(o)
	return string(b)
}

func NewSession(sock net.Conn, config *Config) *Session {
	return NewSessionWithAuthBruteforceGuard(sock, config, nil)
}

func NewSessionWithAuthBruteforceGuard(sock net.Conn, config *Config, guard *AuthBruteforceGuard) *Session {
	c := redis.NewConn(sock,
		config.SessionRecvBufsize.AsInt(),
		config.SessionSendBufsize.AsInt(),
	)
	c.ReaderTimeout = config.SessionRecvTimeout.Duration()
	c.WriterTimeout = config.SessionSendTimeout.Duration()
	c.SetKeepAlivePeriod(config.SessionKeepAlivePeriod.Duration())

	s := &Session{
		Id:             clientSessions.nextID(),
		Conn:           c,
		config:         config,
		authBruteforce: guard,
		CreateUnix:     time.Now().Unix(),
		seedBase:       rand.Uint64(),
	}
	s.stats.opmap = make(map[string]*opStats, 16)
	log.Infof("session [%p] create: %s", s, s)
	return s
}

func (s *Session) CloseReaderWithError(err error) error {
	s.exit.Do(func() {
		if err != nil {
			log.Infof("session [%p] closed: %s, error: %s", s, s, err)
		} else {
			log.Infof("session [%p] closed: %s, quit", s, s)
		}
	})
	return s.Conn.CloseReader()
}

func (s *Session) CloseWithError(err error) error {
	s.exit.Do(func() {
		if err != nil {
			log.Infof("session [%p] closed: %s, error: %s", s, s, err)
		} else {
			log.Infof("session [%p] closed: %s, quit", s, s)
		}
	})
	s.clearACLIdentity()
	s.broken.Set(true)
	// writer 退出时会等待 reader 关闭队列，先唤醒因大回复暂停的 reader。
	s.localReplies.Lock()
	if s.localReplies.drained != nil {
		s.localReplies.drained.Signal()
	}
	s.localReplies.Unlock()
	return s.Conn.Close()
}

var (
	ErrRouterNotOnline          = errors.New("router is not online")
	ErrTooManySessions          = errors.New("too many sessions")
	ErrTooManyPipelinedRequests = errors.New("too many pipelined requests")

	// errSessionClosed ends the reader when the SPSC queue is already closed,
	// i.e. the writer left and nobody can consume another request.
	errSessionClosed = errors.New("session closed")
)

var RespOK = redis.NewString([]byte("OK"))

func (s *Session) Start(d *Router) {
	s.start.Do(func() {
		incrSessions()

		if !clientSessions.register(s, s.config.ProxyMaxClients) {
			go func() {
				s.Conn.Encode(redis.NewErrorf("ERR max number of clients reached"), true)
				s.CloseWithError(ErrTooManySessions)
				s.incrOpFails(nil, nil)
				s.flushOpStats(true)
			}()
			return
		}

		if !d.isOnline() {
			clientSessions.unregister(s)
			go func() {
				s.Conn.Encode(redis.NewErrorf("ERR router is not online"), true)
				s.CloseWithError(ErrRouterNotOnline)
				s.incrOpFails(nil, nil)
				s.flushOpStats(true)
			}()
			return
		}

		tasks := NewRequestChanBuffer(1024)

		// Both halves are about to start. Mark them before the goroutines exist
		// so a side that exits early and closes the connection never frees a
		// buffer the other side is still using (see backend.newBackendReader
		// for the same rule). Each goroutine still releases its own buffer when
		// it stops.
		s.Conn.BeginWriter()
		s.Conn.BeginReader()

		go func() {
			defer clientSessions.unregister(s)
			defer utils.Recover("session writer")
			s.loopWriter(tasks, d)
		}()

		go func() {
			defer utils.Recover("session reader")
			defer tasks.Close()
			// If the writer already left, nobody will drain the queue any
			// more: the reader owns the remaining requests and releases the
			// buffers they hold.
			defer func() {
				if tasks.ConsumerGone() {
					tasks.PopFrontAllVoid(func(r *Request) {
						s.abandonRequest(r)
					})
				}
			}()
			s.loopReader(tasks, d)
		}()
	})
}

// loopReader cuts one command frame at a time out of the client stream.
//
// A frame that is a plain array-form command, whose slot is not locally
// handled and whose reply can be passed through verbatim, is written to the
// backend as raw bytes: no []*redis.Resp AST is built at all. Everything else
// (MGET/MSET/DEL/EXISTS, local commands, migration wrappers, the hot key cache
// and the mirror) decodes the AST from the scanned bytes and takes the old
// path. With proxy_raw_passthrough = false the scanner is not even created and
// the loop decodes the AST straight from the connection, exactly as before P6.
func (s *Session) loopReader(tasks *RequestChan, d *Router) (err error) {
	defer func() {
		s.CloseReaderWithError(err)
		// This goroutine is the only reader: its buffer can go back now.
		s.Conn.ReleaseReader()
	}()

	var (
		breakOnFailure = s.config.SessionBreakOnFailure
		maxPipelineLen = s.config.SessionMaxPipeline
		rawEnabled     = s.config.ProxyRawPassthrough
	)

	var scanner *redis.FrameScanner
	if rawEnabled {
		scanner = redis.NewFrameScanner(s.Conn.Decoder)
		s.frameDecoder = redis.NewFrameDecoder(8192)
	}

	for !s.quit {
		var (
			frame redis.ScannedFrame
			multi []*redis.Resp
		)
		if rawEnabled {
			var err error
			frame, err = scanner.Scan()
			if err != nil {
				return err
			}
			if frame.NArgs == 0 {
				frame.Raw.Release()
				continue
			}
		} else {
			// The switch is off: decode exactly as before P6, with no frame
			// scanner and no borrowed buffer in the play.
			var err error
			multi, err = s.Conn.DecodeMultiBulk()
			if err != nil {
				return err
			}
			if len(multi) == 0 {
				continue
			}
		}
		s.incrOpTotal()

		if tasks.Buffered() > maxPipelineLen {
			if rawEnabled {
				frame.Raw.Release()
			}
			return s.incrOpFails(nil, ErrTooManyPipelinedRequests)
		}

		// One coarse clock read per request feeds both the session accounting
		// and the request timestamp; the duration is later derived from the
		// same clock in incrOpStats, so no time.Now() remains on this path.
		now := redis.NowUnixNano()
		s.recordOperationStart(now)

		r := newRequest()
		r.seed = s.nextSeed()
		r.Database = s.getDatabase()
		r.UnixNano = now

		var err error
		if rawEnabled {
			if opstr, flag, raw := s.rawFrameInfo(d, frame); raw {
				r.rawRequest = true
				r.RawKey = frame.HashKey
				// Ownership of the scanned frame moves to the request; the
				// backend writer (or setResponse on a drop) releases it.
				r.RawReq.Store(frame.Raw)
				err = s.handleRequestOp(r, d, opstr, flag)
			} else {
				m, derr := s.frameDecoder.DecodeMultiBulk(frame.Raw.Bytes())
				frame.Raw.Release()
				if derr != nil {
					return derr
				}
				r.Multi = m
				err = s.handleRequest(r, d)
			}
		} else {
			r.Multi = multi
			err = s.handleRequest(r, d)
		}

		if err != nil {
			r.Resp = requestErrorResponse(err)
			// A local reply: the scanned frame was never handed to a backend.
			r.releaseRawReq()
			r.rawRequest = false
			if !tasks.PushBackTracked(r) {
				s.abandonRequest(r)
				return err
			}
			if breakOnFailure {
				return err
			}
		} else if !s.enqueueResponse(tasks, r) {
			s.abandonRequest(r)
			return errSessionClosed
		}
	}
	return nil
}

func (c *Config) sessionWriteHighWater() int {
	return max(256<<10, c.SessionSendBufsize.AsInt()*2)
}

// 只计入 reader 已经生成的本地大回复。转发请求的 Resp 由后端异步
// 填写，不能在 reader 中读取。CLIENT 按实际保留的缓冲区容量计费。
func (r *Request) localReplyBytes() int {
	if r.mirrorRouted {
		return 0
	}
	if r.slotsMapping != nil {
		return len(r.slotsMapping.rawBytes)
	}
	switch r.OpStr {
	case "CLIENT", "CLUSTER", "ACL":
		if r.Resp != nil && r.Resp.IsBulkBytes() {
			return cap(r.Resp.Value)
		}
	}
	return 0
}

func (s *Session) enqueueResponse(tasks *RequestChan, r *Request) bool {
	n := r.localReplyBytes()
	if n == 0 {
		return tasks.PushBackTracked(r)
	}
	b := &s.localReplies
	b.Lock()
	defer b.Unlock()
	if s.broken.IsTrue() || !tasks.PushBackTracked(r) {
		return false
	}
	// 先入队再暂停，保证超过高水位的单条回复也能由 writer 消费。
	b.pending += n
	high := s.config.sessionWriteHighWater()
	if b.pending >= high {
		if b.drained == nil {
			b.drained = sync.NewCond(&b.Mutex)
		}
		for b.pending > high/2 && !s.broken.IsTrue() {
			b.drained.Wait()
		}
	}
	return true
}

func (s *Session) loopWriter(tasks *RequestChan, d *Router) (err error) {
	defer func() {
		s.CloseWithError(err)
		tasks.PopFrontAllVoid(func(r *Request) {
			s.abandonRequest(r)
		})
		s.flushOpStats(true)
		// Only now is the write half finished; the buffer belongs to this
		// goroutine and can go back to the allocator.
		s.Conn.ReleaseWriter()
		// Tell the producer it owns any request that is still queued.
		tasks.SetConsumerGone()
	}()

	var (
		breakOnFailure = s.config.SessionBreakOnFailure
		maxPipelineLen = s.config.SessionMaxPipeline
	)

	p := s.Conn.FlushEncoder()
	p.MaxInterval = time.Millisecond
	p.MaxBuffered = maxPipelineLen / 2

	buf := make([]*Request, sessionWriteBatchSize)
	for {
		n := tasks.PopBatch(buf)
		if n == 0 {
			return nil
		}
		for i := 0; i < n; i++ {
			r := buf[i]
			buf[i] = nil
			if e := s.writeResponse(r, d, p, tasks, i == n-1, breakOnFailure); e != nil {
				// The rest of this batch was already popped from the queue, so
				// the deferred PopFrontAllVoid drain cannot see it. Release
				// what they still own and account for them exactly as the
				// drain would. r itself was already accounted by
				// writeResponse, so it only needs its buffers released.
				s.releaseAbandoned(r)
				for j := i + 1; j < n; j++ {
					s.abandonRequest(buf[j])
					buf[j] = nil
				}
				return e
			}
			size := r.localReplyBytes()
			releaseRequest(r)
			if size > 0 {
				s.localReplyWritten(size)
			}
		}
	}
}

func (s *Session) localReplyWritten(size int) {
	b := &s.localReplies
	b.Lock()
	b.pending -= size
	if b.drained != nil && b.pending <= s.config.sessionWriteHighWater()/2 {
		b.drained.Signal()
	}
	b.Unlock()
}

// abandonRequest gives up on a request the session writer will never read. The
// backend may still own it, so only the atomic handoff fields are touched: the
// reply (if it already arrived) is released, and a later reply releases itself
// when it sees abandoned. The Request itself is left to the garbage collector.
func (s *Session) abandonRequest(r *Request) {
	s.incrOpFails(r, nil)
	s.releaseAbandoned(r)
}

// releaseAbandoned is abandonRequest without the fail accounting, for a request
// whose failure was already recorded.
func (s *Session) releaseAbandoned(r *Request) {
	r.abandoned.Store(true)
	r.releaseRawReq()
	if rb := r.RawResp.Swap(nil); rb != nil {
		rb.Release()
	}
}

// writeResponse writes one already-ordered backend reply to the client. isLast
// reports whether r is the last request of the current drained batch; the reply
// is flushed eagerly only when nothing else is queued behind it.
func (s *Session) writeResponse(r *Request, d *Router, p *redis.FlushEncoder, tasks *RequestChan, isLast, breakOnFailure bool) error {
	if r.rawReplyPending.Load() {
		// A raw request was handed to a backend: its reply arrives as frame
		// bytes that can go straight to the client.
		return s.writeRawResponse(r, p, tasks, isLast, breakOnFailure)
	}
	// A locally answered request never handed its scanned frame to a backend.
	r.releaseRawReq()
	resp, err := s.handleResponse(r)
	if err != nil {
		resp = redis.NewErrorf("ERR handle response, %s", err)
		if breakOnFailure {
			s.Conn.Encode(resp, true)
			return s.incrOpFails(r, err)
		}
	}
	// 主端结果已完成合并。镜像提交不依赖客户端 socket 可写或本批次 flush。
	if d != nil {
		d.mirrorResponded(r, resp)
	}
	fflush := isLast && tasks.IsEmpty()
	if raw := r.slotsMappingCachedRaw(resp); raw != nil {
		// The no-argument SLOTSMAPPING reply already has its complete
		// pre-encoded RESP2 bytes. Flush anything buffered for this client
		// first so wire order is preserved, then write the bytes without
		// walking the 4000+ node RESP tree.
		if err := p.Flush(true); err != nil {
			return s.incrOpFails(r, err)
		}
		if err := s.writeRawResponseBytes(raw); err != nil {
			return s.incrOpFails(r, err)
		}
	} else {
		if err := p.Encode(resp); err != nil {
			return s.incrOpFails(r, err)
		}
		fflush = isLast && tasks.IsEmpty()
		if err := p.Flush(fflush); err != nil {
			return s.incrOpFails(r, err)
		}
	}
	s.incrOpStats(r, resp.Type)
	if fflush {
		s.flushOpStats(false)
	}
	return nil
}

// writeRawResponse writes one backend reply frame to the client verbatim. Any
// reply the connection framed non-canonically is decoded and re-encoded so the
// client-visible bytes match the AST path exactly.
func (s *Session) writeRawResponse(r *Request, p *redis.FlushEncoder, tasks *RequestChan, isLast, breakOnFailure bool) error {
	r.Batch.Wait()
	if err := r.Err; err != nil {
		resp := redis.NewErrorf("ERR handle response, %s", err)
		if breakOnFailure {
			s.Conn.Encode(resp, true)
			return s.incrOpFails(r, err)
		}
		if err := p.Encode(resp); err != nil {
			return s.incrOpFails(r, err)
		}
		fflush := isLast && tasks.IsEmpty()
		if err := p.Flush(fflush); err != nil {
			return s.incrOpFails(r, err)
		}
		s.incrOpStats(r, resp.Type)
		if fflush {
			s.flushOpStats(false)
		}
		return nil
	}

	rb := r.RawResp.Swap(nil)
	if rb == nil {
		return s.incrOpFails(r, ErrRespIsRequired)
	}
	fflush := isLast && tasks.IsEmpty()
	if !rb.Canonical {
		if s.replyDecoder == nil {
			// Only a non-canonical reply needs it, so the switch-off path and
			// the common canonical case never allocate the scratch buffer.
			s.replyDecoder = redis.NewFrameDecoder(8192)
		}
		resp, err := s.replyDecoder.DecodeResp(rb.Bytes())
		if err != nil {
			rb.Release()
			return s.incrOpFails(r, err)
		}
		if err := p.Encode(resp); err != nil {
			rb.Release()
			return s.incrOpFails(r, err)
		}
		rb.Release()
		if err := p.Flush(fflush); err != nil {
			return s.incrOpFails(r, err)
		}
		s.incrOpStats(r, resp.Type)
		if fflush {
			s.flushOpStats(false)
		}
		return nil
	}
	typ, frame := rb.Type, rb.Bytes()
	// Copy the frame into the client's write buffer. Raw and AST-encoded
	// replies then share one ordered batch and one Flush, so a pipelined burst
	// costs one write instead of one per reply, and request order is preserved
	// by construction (the encoder is FIFO).
	if err := p.WriteRaw(frame); err != nil {
		rb.Release()
		return s.incrOpFails(r, err)
	}
	// The bytes now live in the encoder buffer: the reply frame can go back to
	// the pool before the flush happens.
	rb.Release()
	if err := p.Flush(fflush); err != nil {
		return s.incrOpFails(r, err)
	}
	s.incrOpStats(r, typ)
	if fflush {
		s.flushOpStats(false)
	}
	return nil
}

// writeRawResponseBytes writes pre-encoded RESP bytes straight to the client
// socket. The write goes through redis.Conn.WriteRaw, which keeps the same lazy
// write-deadline handling as the regular encoder path, so a cached reply keeps
// the same slow-client protection.
func (s *Session) writeRawResponseBytes(raw []byte) error {
	return s.Conn.WriteRaw(raw)
}

func (s *Session) handleResponse(r *Request) (*redis.Resp, error) {
	r.Batch.Wait()
	if r.Coalesce != nil {
		if err := r.Coalesce(); err != nil {
			return nil, err
		}
	}
	if err := r.Err; err != nil {
		return nil, err
	} else if r.Resp == nil {
		return nil, ErrRespIsRequired
	}
	return r.Resp, nil
}

func requestErrorResponse(err error) *redis.Resp {
	if err == errSlotLocked {
		return redis.NewErrorf("%s", err)
	}
	return redis.NewErrorf("ERR handle request, %s", err)
}

func (s *Session) handleRequest(r *Request, d *Router) error {
	opstr, flag, err := getOpInfo(r.Multi)
	if err != nil {
		return err
	}
	return s.handleRequestOp(r, d, opstr, flag)
}

// handleRequestOp runs one command whose name and flags are already known. It
// is shared by the AST path (which gets them from getOpInfo) and the raw path
// (which gets them from the frame scanner).
func (s *Session) handleRequestOp(r *Request, d *Router, opstr string, flag OpFlag) error {
	r.OpStr = opstr
	r.OpFlag = flag
	r.Broken = &s.broken
	// Pin the request to this session's routing stripe: every request of a
	// session is accounted on the same per-slot in-flight counter.
	r.SessionID = s.Id
	s.setLastOpStr(opstr)

	if opstr == "CLUSTER" && d.clusterNodesDisabled() {
		return fmt.Errorf("command '%s' is not allowed", opstr)
	}
	if flag.IsNotAllowed() {
		return fmt.Errorf("command '%s' is not allowed", opstr)
	}

	switch opstr {
	case "QUIT":
		return s.handleQuit(r)
	case "AUTH":
		return s.handleAuth(r, d)
	}

	if d.aclAuthEnabled() {
		if !s.isACLAuthorized(d) {
			r.Resp = redis.NewErrorf("NOAUTH Authentication required")
			return nil
		}
		r.ACLIdentity = s.getACLIdentity()
	} else if !s.isAuthorized() {
		if s.config.SessionAuth != "" {
			r.Resp = redis.NewErrorf("NOAUTH Authentication required")
			return nil
		}
		s.setAuthorized(true)
	}

	if !d.qpsLimiter.Allow(redis.Now()) {
		r.Resp = redis.NewErrorf(qpsLimitExceededMessage)
		r.SkipRedisErrorStats = true
		s.incrOpFails(r, nil)
		return nil
	}

	if opstr == "ACL" {
		return s.handleRequestACL(r, d)
	}

	err := s.handleRequestRoute(r, d)
	if err == nil && r.mirrorRouted {
		// The command passed every local check and was really handed to a
		// backend. Locally answered commands (SELECT, SLOTSMAPPING, hot key
		// cache hits, arity errors, ...) never set mirrorRouted and therefore
		// never reach the mirror.
		d.mirrorForwarded(r)
	}
	return err
}

// handleRequestRoute routes one already authorized command. It is the switch
// that used to live in handleRequest; handleRequest wraps it to hook the
// mirror on the forwarded path only.
func (s *Session) handleRequestRoute(r *Request, d *Router) error {
	switch opstr := r.OpStr; opstr {
	case "SELECT":
		// DB-bound session: SELECT must return OK but never change the
		// routing db. ForcedDB is only set on ACL identities, so legacy
		// auth sessions are unaffected (their ACLIdentity is nil).
		if r.ACLIdentity != nil && r.ACLIdentity.ForcedDB != nil {
			r.Resp = RespOK
			return nil
		}
		if err := d.aclDryRunLocal(r); err != nil || r.Resp != nil {
			return err
		}
		return s.handleSelect(r)
	case "PING":
		return s.handleRequestPing(r, d)
	case "INFO":
		return s.handleRequestInfo(r, d)
	case "CLIENT":
		if err := d.aclDryRunLocal(r); err != nil || r.Resp != nil {
			return err
		}
		return clientSessions.handleRequestClient(s, r)
	case "CLUSTER":
		if err := d.aclDryRunLocal(r); err != nil || r.Resp != nil {
			return err
		}
		return d.handleRequestCluster(r)
	case "GET":
		if r.rawRequest {
			return s.dispatchRaw(r, d)
		}
		return d.handleRequestGet(r)
	case "MGET":
		return s.handleRequestMGetWithHotKeyCache(r, d)
	case "MSET":
		return d.handleRequestWithHotKeyCacheInvalidation(r, func() error {
			return s.handleRequestMSet(r, d)
		})
	case "DEL":
		return d.handleRequestWithHotKeyCacheInvalidation(r, func() error {
			return s.handleRequestDel(r, d)
		})
	case "EXISTS":
		return s.handleRequestExists(r, d)
	case "SLOTSINFO":
		return s.handleRequestSlotsInfo(r, d)
	case "SLOTSSCAN":
		return s.handleRequestSlotsScan(r, d)
	case "SLOTSMAPPING":
		if err := d.aclDryRunLocal(r); err != nil || r.Resp != nil {
			return err
		}
		return s.handleRequestSlotsMapping(r, d)
	default:
		if isStreamCommand(opstr) {
			return d.handleRequestStream(r)
		}
		if r.rawRequest {
			return s.dispatchRaw(r, d)
		}
		return d.handleRequestWithHotKeyCacheInvalidation(r, func() error {
			return d.dispatch(r)
		})
	}
}

// rawExcludedOps lists the commands that must keep the AST path even though
// they look like ordinary single-key commands. The first group is handled
// locally by Session; the second reads its hash key from a different argument
// index than argv[1] (see getHashKey), so the scanned HashKey would route it to
// the wrong slot.
var rawExcludedOps = map[string]struct{}{
	"SELECT": {}, "PING": {}, "INFO": {}, "CLIENT": {}, "CLUSTER": {},
	"QUIT": {}, "AUTH": {}, "ACL": {},
	"MGET": {}, "MSET": {}, "DEL": {}, "EXISTS": {},
	"SLOTSINFO": {}, "SLOTSSCAN": {}, "SLOTSMAPPING": {},
	"EVAL": {}, "EVALSHA": {}, "ZINTERSTORE": {}, "ZUNIONSTORE": {},
}

// rawFrameInfo decides whether the scanned frame may skip the AST. It returns
// the command identity the AST path would have derived, and whether the raw
// path applies.
//
// The raw path is disabled by proxy_raw_passthrough and whenever a feature that
// needs the argv would change the client-visible result: the hot key cache
// (lookup, backfill and invalidation) and the command mirror. Both keep the
// exact old behavior instead of being partially reimplemented here.
func (s *Session) rawFrameInfo(d *Router, frame redis.ScannedFrame) (string, OpFlag, bool) {
	if d == nil || s.config == nil || !s.config.ProxyRawPassthrough {
		return "", 0, false
	}
	if !frame.Canonical || len(frame.Op) == 0 {
		return "", 0, false
	}
	opstr, flag, ok := lookupOpInfo(frame.Op)
	if !ok || flag.IsNotAllowed() {
		return "", 0, false
	}
	if _, excluded := rawExcludedOps[opstr]; excluded || isStreamCommand(opstr) {
		return "", 0, false
	}
	if d.hotKeyCacheEnabled() {
		return "", 0, false
	}
	if d.mirror.Enabled() && d.mirror.acceptsKnown(flag) {
		return "", 0, false
	}
	if rawStats.enabled.Load() {
		rawStats.decided.Add(1)
	}
	return opstr, flag, true
}

// rawStats is the optional instrumentation the P6/P7 tests use to prove the raw
// path was really taken. It is off in production (one predictable atomic load
// per command).
var rawStats struct {
	enabled atomic.Bool
	decided atomic.Int64
}

func enableRawPassthroughStats() {
	rawStats.decided.Store(0)
	rawStats.enabled.Store(true)
}

func disableRawPassthroughStats() { rawStats.enabled.Store(false) }

func rawPassthroughDecisions() int64 { return rawStats.decided.Load() }

// lookupOpInfo is the raw-path twin of getOpInfo: it upper-cases the command
// name into a stack buffer and returns the interned table entry, so it neither
// allocates nor accepts a name the AST path would treat as unknown.
func lookupOpInfo(op []byte) (string, OpFlag, bool) {
	var upper [MaxOpStrLen]byte
	if len(op) == 0 || len(op) > len(upper) {
		return "", 0, false
	}
	for i := range op {
		c := charmap[op[i]]
		if c == 0 {
			return "", 0, false
		}
		upper[i] = c
	}
	if info, ok := opTable[string(upper[:len(op)])]; ok {
		return info.Name, info.Flag, true
	}
	return "", 0, false
}

// dispatchRaw routes a raw request. It takes the routing snapshot itself so the
// decision "raw bytes are safe here" is made against exactly the snapshot the
// request is forwarded under.
//
// Only the synchronous method is safe with r.Multi == nil: the semi-async
// migration wrapper reads r.Multi. The AST is therefore decoded from the
// already scanned frame only when the snapshot says the slot is semi-async,
// which keeps migration fencing and wrapper responses byte-identical.
func (s *Session) dispatchRaw(r *Request, d *Router) error {
	hkey := r.RawKey
	slot := &d.slots[int(Hash(hkey)%MaxSlotNum)]
	st, stripe := slot.acquireRoutingSnapshot(r)
	if st == nil {
		return errSlotLocked
	}
	if st.method.GetId() != models.ForwardSync {
		multi, err := s.rawMulti(r)
		if err != nil {
			stripe.inflight.Add(-1)
			return err
		}
		r.Multi = multi
		hkey = getHashKey(multi, r.OpStr)
	}
	r.SlotStripe = stripe
	queued, err := st.method.forward(slot, st, r, hkey)
	if !queued {
		r.SlotStripe = nil
		stripe.inflight.Add(-1)
	}
	if err == nil {
		r.mirrorRouted = true
		if queued {
			r.rawReplyPending.Store(true)
		}
	}
	return err
}

// rawMulti decodes the AST from the request frame that is still owned by r. It
// is only used on the semi-async fallback; the decoded values are independent
// copies, so releasing the frame afterwards is safe.
func (s *Session) rawMulti(r *Request) ([]*redis.Resp, error) {
	rb := r.RawReq.Load()
	if rb == nil {
		return nil, ErrRespIsRequired
	}
	return s.frameDecoder.DecodeMultiBulk(rb.Bytes())
}

func (s *Session) handleQuit(r *Request) error {
	s.quit = true
	r.Resp = RespOK
	return nil
}

func (s *Session) handleSelect(r *Request) error {
	if len(r.Multi) != 2 {
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'SELECT' command")
		return nil
	}
	switch db, err := strconv.Atoi(string(r.Multi[1].Value)); {
	case err != nil:
		r.Resp = redis.NewErrorf("ERR invalid DB index")
	case db < 0 || db >= int(s.config.BackendNumberDatabases):
		r.Resp = redis.NewErrorf("ERR invalid DB index, only accept DB [0,%d)", s.config.BackendNumberDatabases)
	default:
		r.Resp = RespOK
		s.setDatabase(int32(db))
	}
	return nil
}

func (s *Session) handleRequestPing(r *Request, d *Router) error {
	var addr string
	var nblks = len(r.Multi) - 1
	switch {
	case nblks == 0:
		slot := uint32(time.Now().Nanosecond()) % MaxSlotNum
		return d.dispatchSlot(r, int(slot))
	default:
		addr = string(r.Multi[1].Value)
		copy(r.Multi[1:], r.Multi[2:])
		r.Multi = r.Multi[:nblks]
	}
	if !d.dispatchAddr(r, addr) {
		r.Resp = redis.NewErrorf("ERR backend server '%s' not found", addr)
		return nil
	}
	return nil
}

func (s *Session) handleRequestInfo(r *Request, d *Router) error {
	var addr string
	var nblks = len(r.Multi) - 1
	switch {
	case nblks == 0:
		slot := uint32(time.Now().Nanosecond()) % MaxSlotNum
		return d.dispatchSlot(r, int(slot))
	default:
		addr = string(r.Multi[1].Value)
		copy(r.Multi[1:], r.Multi[2:])
		r.Multi = r.Multi[:nblks]
	}
	if !d.dispatchAddr(r, addr) {
		r.Resp = redis.NewErrorf("ERR backend server '%s' not found", addr)
		return nil
	}
	return nil
}

// resolveMultiKey builds the P4 aggregation plan for n units of a multi-key
// command, unitKey returning the routing key of unit i. It returns nil when the
// switch is off or any unit cannot be aggregated, in which case the caller runs
// the ordinary per-key split unchanged: nothing has been queued at that point
// and no routing account is left behind.
//
// No sub-request is needed to plan: the units are resolved against the parent
// request, so a command that takes the zero-split fast path (or that falls back
// to the split path) never allocates the sub-request slice.
func (s *Session) resolveMultiKey(r *Request, d *Router, n int, unitKey func(i int) []byte) *multiKeyPlan {
	if !d.multikeyAggregateEnabled() {
		return nil
	}
	plan := newMultiKeyPlan(d, r.Seed16())
	for i := 0; i < n; i++ {
		plan.add(i, r, unitKey(i))
	}
	if len(plan.failed) != 0 || len(plan.groups) == 0 {
		plan.release()
		return nil
	}
	return plan
}

// forwardParentAsOneShard is the zero-split fast path: every key of the parent
// request resolved to one stable backend, so the parent argv is forwarded as-is
// on that connection (0 sub-requests, no Coalesce). The first routing account
// becomes the request's SlotStripe, exactly what slot.forward would have armed,
// and the remaining keys' accounts travel in aggFences; setResponse releases
// all of them, so the P2 fence still covers every key. The mirror sees the
// original argv once because the parent itself is the request that was routed.
func (s *Session) forwardParentAsOneShard(r *Request, g *multiKeyGroup) {
	r.aggFences = g.fences[1:]
	r.SlotStripe = g.fences[0]
	g.fences = nil
	g.bc.PushBack(r)
	r.mirrorRouted = true
}

// dispatchMGetAggregated routes the missed keys of an MGET, assembling the
// reply into values (already holding any hot key cache hit) and backfilling the
// cache through tokens when it is non-nil. allowParentForward permits the
// zero-split fast path; it is off as soon as a key needs a cache backfill.
// sub and values may be nil: the command allocates them only when it really
// splits, so the fast path stays at 0 sub-requests and no Coalesce.
// handled=false means the caller must use the ordinary per-key split.
func (s *Session) dispatchMGetAggregated(r *Request, d *Router, sub []Request, missed []int, values []*redis.Resp, tokens []hotKeyCacheToken, allowParentForward bool) (bool, error) {
	plan := newMultiKeyPlan(d, r.Seed16())
	for _, i := range missed {
		plan.add(i, r, r.Multi[i+1].Value)
	}
	if len(plan.failed) != 0 {
		plan.release()
		return false, nil
	}
	if allowParentForward && len(plan.groups) == 1 {
		s.forwardParentAsOneShard(r, plan.groups[0])
		return true, nil
	}
	// The command really splits: only now are the sub-requests and the reply
	// assembly buffer allocated.
	if sub == nil {
		sub = r.MakeSubRequest(len(r.Multi) - 1)
	}
	if values == nil {
		values = make([]*redis.Resp, len(r.Multi)-1)
	}
	if err := plan.dispatch(sub, func(dst *Request, idx []int) {
		dst.Multi = make([]*redis.Resp, 0, 1+len(idx))
		dst.Multi = append(dst.Multi, r.Multi[0])
		for _, i := range idx {
			dst.Multi = append(dst.Multi, r.Multi[i+1])
		}
	}); err != nil {
		return true, err
	}
	r.mirrorRouted = true
	r.Coalesce = func() error {
		for _, g := range plan.groups {
			res := &sub[g.idx[0]]
			if err := res.Err; err != nil {
				return err
			}
			resp := res.Resp
			switch {
			case resp == nil:
				return ErrRespIsRequired
			case resp.IsError():
				// A merged command keeps the backend's native error, the
				// same shape a single-key MGET already returns.
				r.Resp = resp
				return nil
			case !resp.IsArray() || len(resp.Array) != len(g.idx):
				return fmt.Errorf("bad mget resp: %s array.len = %d", resp.Type, len(resp.Array))
			}
			for j, i := range g.idx {
				values[i] = resp.Array[j]
				if tokens != nil {
					d.hotKeyCacheStore(tokens[i], resp.Array[j])
				}
			}
		}
		r.Resp = redis.NewArray(values)
		return nil
	}
	return true, nil
}

func (s *Session) handleRequestMGet(r *Request, d *Router) error {
	var nkeys = len(r.Multi) - 1
	switch {
	case nkeys == 0:
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'MGET' command")
		return nil
	case nkeys == 1:
		return d.dispatch(r)
	}
	// The aggregation decision is made without allocating anything: the fast
	// path forwards the parent argv, and the split path allocates the
	// sub-requests only when it really has to split.
	if d.multikeyAggregateEnabled() {
		missed := make([]int, nkeys)
		for i := range missed {
			missed[i] = i
		}
		if handled, err := s.dispatchMGetAggregated(r, d, nil, missed, nil, nil, true); handled {
			return err
		}
	}
	sub := r.MakeSubRequest(nkeys)
	for i := range sub {
		sub[i].Multi = []*redis.Resp{
			r.Multi[0],
			r.Multi[i+1],
		}
		if err := d.dispatch(&sub[i]); err != nil {
			return err
		}
	}
	// The parent itself never reaches a backend connection, so mark it as
	// routed for the mirror: the original multi-key argv is mirrored once.
	r.mirrorRouted = true
	r.Coalesce = func() error {
		var array = make([]*redis.Resp, len(sub))
		for i := range sub {
			if err := sub[i].Err; err != nil {
				return err
			}
			switch resp := sub[i].Resp; {
			case resp == nil:
				return ErrRespIsRequired
			case resp.IsArray() && len(resp.Array) == 1:
				array[i] = resp.Array[0]
			default:
				return fmt.Errorf("bad mget resp: %s array.len = %d", resp.Type, len(resp.Array))
			}
		}
		r.Resp = redis.NewArray(array)
		return nil
	}
	return nil
}

// dispatchSumPlan queues an aggregated DEL or EXISTS and sums the per-shard
// integer replies with redis.Btoi64, so a merged shard that counts more than
// nine keys is no longer misread as a single digit. The sub-requests are
// allocated here, i.e. only when the command really splits; the zero-split
// fast path forwards the parent argv and allocates nothing.
func (s *Session) dispatchSumPlan(r *Request, plan *multiKeyPlan, name string) error {
	if len(plan.groups) == 1 {
		s.forwardParentAsOneShard(r, plan.groups[0])
		return nil
	}
	sub := r.MakeSubRequest(len(r.Multi) - 1)
	if err := plan.dispatch(sub, func(dst *Request, idx []int) {
		dst.Multi = make([]*redis.Resp, 0, 1+len(idx))
		dst.Multi = append(dst.Multi, r.Multi[0])
		for _, i := range idx {
			dst.Multi = append(dst.Multi, r.Multi[i+1])
		}
	}); err != nil {
		return err
	}
	r.mirrorRouted = true
	r.Coalesce = func() error {
		var n int64
		for _, g := range plan.groups {
			res := &sub[g.idx[0]]
			if err := res.Err; err != nil {
				return err
			}
			resp := res.Resp
			switch {
			case resp == nil:
				return ErrRespIsRequired
			case resp.IsError():
				r.Resp = resp
				return nil
			case !resp.IsInt():
				return fmt.Errorf("bad %s resp: %s value.len = %d", name, resp.Type, len(resp.Value))
			}
			v, err := redis.Btoi64(resp.Value)
			if err != nil {
				return fmt.Errorf("bad %s resp: %s value = %q", name, resp.Type, resp.Value)
			}
			n += v
		}
		r.Resp = redis.NewInt(strconv.AppendInt(nil, n, 10))
		return nil
	}
	return nil
}

func (s *Session) handleRequestMSet(r *Request, d *Router) error {
	var nblks = len(r.Multi) - 1
	switch {
	case nblks == 0 || nblks%2 != 0:
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'MSET' command")
		return nil
	case nblks == 2:
		return d.dispatch(r)
	}
	var npairs = nblks / 2
	if d.multikeyAggregateEnabled() {
		plan := s.resolveMultiKey(r, d, npairs, func(i int) []byte {
			return r.Multi[i*2+1].Value
		})
		if plan != nil {
			if len(plan.groups) == 1 {
				s.forwardParentAsOneShard(r, plan.groups[0])
				return nil
			}
			sub := r.MakeSubRequest(npairs)
			if err := plan.dispatch(sub, func(dst *Request, idx []int) {
				dst.Multi = make([]*redis.Resp, 0, 1+2*len(idx))
				dst.Multi = append(dst.Multi, r.Multi[0])
				for _, i := range idx {
					dst.Multi = append(dst.Multi, r.Multi[i*2+1], r.Multi[i*2+2])
				}
			}); err != nil {
				return err
			}
			r.mirrorRouted = true
			r.Coalesce = func() error {
				var last *redis.Resp
				for _, g := range plan.groups {
					res := &sub[g.idx[0]]
					if err := res.Err; err != nil {
						return err
					}
					resp := res.Resp
					switch {
					case resp == nil:
						return ErrRespIsRequired
					case resp.IsError():
						r.Resp = resp
						return nil
					case resp.IsString():
						last = resp
					default:
						return fmt.Errorf("bad mset resp: %s value.len = %d", resp.Type, len(resp.Value))
					}
				}
				r.Resp = last
				return nil
			}
			return nil
		}
	}
	sub := r.MakeSubRequest(npairs)
	for i := range sub {
		sub[i].Multi = []*redis.Resp{
			r.Multi[0],
			r.Multi[i*2+1],
			r.Multi[i*2+2],
		}
		if err := d.dispatch(&sub[i]); err != nil {
			return err
		}
	}
	// See handleRequestMGet: mirror the original argv once.
	r.mirrorRouted = true
	r.Coalesce = func() error {
		for i := range sub {
			if err := sub[i].Err; err != nil {
				return err
			}
			switch resp := sub[i].Resp; {
			case resp == nil:
				return ErrRespIsRequired
			case resp.IsString():
				r.Resp = resp
			default:
				return fmt.Errorf("bad mset resp: %s value.len = %d", resp.Type, len(resp.Value))
			}
		}
		return nil
	}
	return nil
}

func (s *Session) handleRequestDel(r *Request, d *Router) error {
	var nkeys = len(r.Multi) - 1
	switch {
	case nkeys == 0:
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'DEL' command")
		return nil
	case nkeys == 1:
		return d.dispatch(r)
	}
	if d.multikeyAggregateEnabled() {
		if plan := s.resolveMultiKey(r, d, nkeys, func(i int) []byte {
			return r.Multi[i+1].Value
		}); plan != nil {
			return s.dispatchSumPlan(r, plan, "del")
		}
	}
	sub := r.MakeSubRequest(nkeys)
	for i := range sub {
		sub[i].Multi = []*redis.Resp{
			r.Multi[0],
			r.Multi[i+1],
		}
		if err := d.dispatch(&sub[i]); err != nil {
			return err
		}
	}
	// See handleRequestMGet: mirror the original argv once.
	r.mirrorRouted = true
	r.Coalesce = func() error {
		var n int64
		for i := range sub {
			if err := sub[i].Err; err != nil {
				return err
			}
			switch resp := sub[i].Resp; {
			case resp == nil:
				return ErrRespIsRequired
			case resp.IsInt():
				v, err := redis.Btoi64(resp.Value)
				if err != nil {
					return fmt.Errorf("bad del resp: %s value = %q", resp.Type, resp.Value)
				}
				n += v
			default:
				return fmt.Errorf("bad del resp: %s value.len = %d", resp.Type, len(resp.Value))
			}
		}
		r.Resp = redis.NewInt(strconv.AppendInt(nil, n, 10))
		return nil
	}
	return nil
}

func (s *Session) handleRequestExists(r *Request, d *Router) error {
	var nkeys = len(r.Multi) - 1
	switch {
	case nkeys == 0:
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'EXISTS' command")
		return nil
	case nkeys == 1:
		return d.dispatch(r)
	}
	if d.multikeyAggregateEnabled() {
		if plan := s.resolveMultiKey(r, d, nkeys, func(i int) []byte {
			return r.Multi[i+1].Value
		}); plan != nil {
			return s.dispatchSumPlan(r, plan, "exists")
		}
	}
	sub := r.MakeSubRequest(nkeys)
	for i := range sub {
		sub[i].Multi = []*redis.Resp{
			r.Multi[0],
			r.Multi[i+1],
		}
		if err := d.dispatch(&sub[i]); err != nil {
			return err
		}
	}
	// See handleRequestMGet: mirror the original argv once.
	r.mirrorRouted = true
	r.Coalesce = func() error {
		var n int64
		for i := range sub {
			if err := sub[i].Err; err != nil {
				return err
			}
			switch resp := sub[i].Resp; {
			case resp == nil:
				return ErrRespIsRequired
			case resp.IsInt():
				v, err := redis.Btoi64(resp.Value)
				if err != nil {
					return fmt.Errorf("bad exists resp: %s value = %q", resp.Type, resp.Value)
				}
				n += v
			default:
				return fmt.Errorf("bad exists resp: %s value.len = %d", resp.Type, len(resp.Value))
			}
		}
		r.Resp = redis.NewInt(strconv.AppendInt(nil, n, 10))
		return nil
	}
	return nil
}

func (s *Session) handleRequestSlotsInfo(r *Request, d *Router) error {
	var addr string
	var nblks = len(r.Multi) - 1
	switch {
	case nblks != 1:
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'SLOTSINFO' command")
		return nil
	default:
		addr = string(r.Multi[1].Value)
		copy(r.Multi[1:], r.Multi[2:])
		r.Multi = r.Multi[:nblks]
	}
	if !d.dispatchAddr(r, addr) {
		r.Resp = redis.NewErrorf("ERR backend server '%s' not found", addr)
		return nil
	}
	return nil
}

func (s *Session) handleRequestSlotsScan(r *Request, d *Router) error {
	var nblks = len(r.Multi) - 1
	switch {
	case nblks <= 1:
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'SLOTSSCAN' command")
		return nil
	}
	switch slot, err := redis.Btoi64(r.Multi[1].Value); {
	case err != nil:
		r.Resp = redis.NewErrorf("ERR parse slotnum '%s' failed, %s", r.Multi[1].Value, err)
		return nil
	case slot < 0 || slot >= MaxSlotNum:
		r.Resp = redis.NewErrorf("ERR parse slotnum '%s' failed, out of range", r.Multi[1].Value)
		return nil
	default:
		return d.dispatchSlot(r, int(slot))
	}
}

func (s *Session) handleRequestSlotsMapping(r *Request, d *Router) error {
	var nblks = len(r.Multi) - 1
	switch {
	case nblks >= 2:
		r.Resp = redis.NewErrorf("ERR wrong number of arguments for 'SLOTSMAPPING' command")
		return nil
	}
	if nblks == 0 {
		r.slotsMapping = d.slotsMappingResponse()
		r.Resp = r.slotsMapping.resp
		return nil
	}
	switch slot, err := redis.Btoi64(r.Multi[1].Value); {
	case err != nil:
		r.Resp = redis.NewErrorf("ERR parse slotnum '%s' failed, %s", r.Multi[1].Value, err)
		return nil
	case slot < 0 || slot >= MaxSlotNum:
		r.Resp = redis.NewErrorf("ERR parse slotnum '%s' failed, out of range", r.Multi[1].Value)
		return nil
	default:
		r.Resp = marshalSlotToResp(d.GetSlot(int(slot)))
		return nil
	}
}

// marshalSlotToResp builds the single-slot SLOTSMAPPING representation. It is
// used both by the argument-taking form and, via marshalSlotsToResp, by the
// cached no-argument form, so all forms stay byte-identical.
func marshalSlotToResp(m *models.Slot) *redis.Resp {
	if m == nil {
		return redis.NewArray(nil)
	}
	var replicaGroups []*redis.Resp
	for i := range m.ReplicaGroups {
		var group []*redis.Resp
		for _, addr := range m.ReplicaGroups[i] {
			group = append(group, redis.NewString([]byte(addr)))
		}
		replicaGroups = append(replicaGroups, redis.NewArray(group))
	}
	return redis.NewArray([]*redis.Resp{
		redis.NewString([]byte(strconv.Itoa(m.Id))),
		redis.NewString([]byte(m.BackendAddr)),
		redis.NewString([]byte(m.MigrateFrom)),
		redis.NewArray(replicaGroups),
	})
}

func marshalSlotsToResp(slots []*models.Slot) *redis.Resp {
	array := make([]*redis.Resp, len(slots))
	for i, m := range slots {
		array[i] = marshalSlotToResp(m)
	}
	return redis.NewArray(array)
}

func (s *Session) incrOpTotal() {
	s.stats.total.Incr()
}

// recordOperationStart accounts one request: the operation counter and the
// second of its last operation. Only loopReader calls it.
func (s *Session) recordOperationStart(unixNano int64) {
	s.Ops.Add(1)
	s.LastOpUnix.Store(unixNano / int64(time.Second))
}

// nextSeed returns the rotation seed for the next request of this session. The
// random per-session base decorrelates concurrent sessions, while the atomic
// sequence keeps every request on its own seed: consecutive requests, and
// requests that happen to share one UnixNano, still get different seeds.
func (s *Session) nextSeed() uint32 {
	return uint32(s.seedBase) + uint32(s.seedSeq.Add(1))
}

// opStrIntern interns one read-only command name pointer per known command, so
// a session can publish its last command with an atomic pointer store (no lock,
// no per-request string header allocation). It is built once after opTable is
// complete and is only read afterwards.
var opStrIntern struct {
	once sync.Once
	m    map[string]*string
}

func internOpStr(opstr string) *string {
	opStrIntern.once.Do(func() {
		m := make(map[string]*string, len(opTable))
		for name := range opTable {
			m[name] = &name
		}
		opStrIntern.m = m
	})
	if p, ok := opStrIntern.m[opstr]; ok {
		return p
	}
	return unknownOpStr(opstr)
}

// unknownOpStr gives an unknown command its own stable pointer. getOpInfo
// already allocated the name itself, so this adds one string header. It lives
// in its own function so the common path in internOpStr does not make its
// parameter escape.
func unknownOpStr(opstr string) *string {
	return &opstr
}

// setLastOpStr publishes the command name reported by CLIENT LIST. Only
// loopReader calls it; readers load the pointer atomically.
func (s *Session) setLastOpStr(opstr string) {
	if p := s.lastOp.Load(); p != nil && *p == opstr {
		// The command did not change: the published pointer already points at
		// this exact name.
		return
	}
	s.lastOp.Store(internOpStr(opstr))
}

// lastOpStr returns the last command name, or "" if no command was recorded.
func (s *Session) lastOpStr() string {
	if p := s.lastOp.Load(); p != nil {
		return *p
	}
	return ""
}

func (s *Session) getDatabase() int32 {
	return s.database.Load()
}

func (s *Session) setDatabase(database int32) {
	s.database.Store(database)
}

func (s *Session) isAuthorized() bool {
	return s.authorized.Load()
}

func (s *Session) setAuthorized(authorized bool) {
	s.authorized.Store(authorized)
}

// getOpStats returns the counter cell of opstr for this session, creating it on
// first use.
//
// A command known to opTable has a fixed slot, so the request path is an array
// index plus two atomic loads: loopReader (failures) and loopWriter (replies)
// bump the same cell without a lock, which is what keeps the accounting of one
// session race-free. A name outside opTable takes the session's stats lock,
// exactly like the mirror's unknown-command counters.
func (s *Session) getOpStats(opstr string) *opStats {
	if id, ok := opCommandTable()[opstr]; ok {
		return s.knownOpStats(id)
	}
	return s.otherOpStats(opstr)
}

// knownOpStats returns the cell of the command with the given opTable id.
func (s *Session) knownOpStats(id int) *opStats {
	tbl := s.stats.table.Load()
	if tbl == nil {
		tbl = s.initOpStatsTable()
	}
	if e := tbl.slots[id].Load(); e != nil {
		return e
	}
	return s.createOpStats(tbl, id)
}

// initOpStatsTable allocates the session's fixed op-stats table. It runs once,
// on the first known command.
func (s *Session) initOpStatsTable() *sessionOpTable {
	// Publish the command names the table is sized and labelled from.
	opCommandTable()
	s.stats.mu.Lock()
	defer s.stats.mu.Unlock()
	if tbl := s.stats.table.Load(); tbl != nil {
		return tbl
	}
	tbl := newSessionOpTable()
	s.stats.table.Store(tbl)
	return tbl
}

// createOpStats publishes the cell of the command with the given id. Both
// goroutines of a session can reach this on the first use of a command; the
// lock lets one of them create the cell and makes the other observe it, so a
// cell is never replaced and no increment goes to a discarded counter.
func (s *Session) createOpStats(tbl *sessionOpTable, id int) *opStats {
	s.stats.mu.Lock()
	defer s.stats.mu.Unlock()
	if e := tbl.slots[id].Load(); e != nil {
		return e
	}
	// opCommandNames is published by the opCommandTable call in getOpStats,
	// which happens before this on the same goroutine.
	e := &opStats{opstr: opCommandNames[id]}
	tbl.slots[id].Store(e)
	tbl.used = append(tbl.used, e)
	return e
}

// otherOpStats returns the cell of a command name outside opTable.
func (s *Session) otherOpStats(opstr string) *opStats {
	s.stats.mu.Lock()
	defer s.stats.mu.Unlock()
	if e := s.stats.opmap[opstr]; e != nil {
		return e
	}
	if s.stats.opmap == nil {
		s.stats.opmap = make(map[string]*opStats, 16)
	}
	e := &opStats{opstr: opstr}
	s.stats.opmap[opstr] = e
	return e
}

func (s *Session) incrOpStats(r *Request, t redis.RespType) {
	e := s.getOpStats(r.OpStr)
	e.calls.Incr()
	// Both ends of the duration come from the coarse clock, so the difference
	// is quantised to 1ms but unbiased: the tick phase is uniformly distributed
	// over the requests, which keeps the reported average exact over many
	// calls while removing a time.Now() from every response. A non-positive
	// difference (same tick, or a wall-clock step between the two reads) is
	// not credited, so the accumulated total never goes backwards.
	if d := redis.NowUnixNano() - r.UnixNano; d > 0 {
		e.nsecs.Add(d)
	}
	switch t {
	case redis.TypeError:
		if !r.SkipRedisErrorStats {
			e.redis.errors.Incr()
		}
	}
}

func (s *Session) incrOpFails(r *Request, err error) error {
	if r != nil {
		e := s.getOpStats(r.OpStr)
		e.fails.Incr()
	} else {
		s.stats.fails.Incr()
	}
	return err
}

func (s *Session) flushOpStats(force bool) {
	var nano = redis.NowUnixNano()
	if !force {
		const period = int64(time.Millisecond) * 100
		if d := nano - s.stats.flush.nano.Load(); d < period {
			return
		}
	}
	s.stats.flush.nano.Store(nano)

	incrOpTotal(s.stats.total.Swap(0))
	incrOpFails(s.stats.fails.Swap(0))

	// mu keeps the traversal stable while the other goroutine adds a command
	// to the unknown-name map. The cells themselves are atomic, so a request
	// increment that lands during the pass is either counted here or by the
	// next flush, never both and never lost.
	s.stats.mu.Lock()
	var tracked = len(s.stats.opmap)
	if tbl := s.stats.table.Load(); tbl != nil {
		tracked += len(tbl.used)
		for _, e := range tbl.used {
			flushOpStatsCell(e)
		}
	}
	for _, e := range s.stats.opmap {
		flushOpStatsCell(e)
	}
	var n = s.stats.flush.n.Add(1)
	if tracked > 32 && (n%16384) == 0 {
		// Legacy recycle point. The fixed table is bounded by opTable, so only
		// the growable part is dropped, and only cells that are idle after the
		// flush above: recycling is a memory heuristic, it never discards a
		// counter.
		for opstr, e := range s.stats.opmap {
			if e.idle() {
				delete(s.stats.opmap, opstr)
			}
		}
	}
	s.stats.mu.Unlock()
}

// flushOpStatsCell adds one session cell to the process-wide counters when it
// recorded anything since the previous flush.
func flushOpStatsCell(e *opStats) {
	if e.calls.Int64() != 0 || e.fails.Int64() != 0 {
		incrOpStats(e)
	}
}
