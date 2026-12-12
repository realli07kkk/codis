// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"fmt"
	"net"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

// reactorReplyStats is the optional instrumentation the reply-path tests use to
// prove which raw-reply branch ran. It is off in production (one predictable
// atomic load per raw reply).
var reactorReplyStats struct {
	enabled atomic.Bool
	raw     atomic.Int64
	decoded atomic.Int64
}

func enableReactorReplyStats() {
	reactorReplyStats.raw.Store(0)
	reactorReplyStats.decoded.Store(0)
	reactorReplyStats.enabled.Store(true)
}

func disableReactorReplyStats() { reactorReplyStats.enabled.Store(false) }

func reactorReplyCounts() (raw, decoded int64) {
	return reactorReplyStats.raw.Load(), reactorReplyStats.decoded.Load()
}

// reactorBackend is one in-core, exclusive backend connection. It is owned by a
// single reactor: the reactor dials it (through an auxiliary goroutine, so a
// dead backend never stalls the core), encodes the queued requests, writes them
// in one batch, and routes each reply to the pendingRing slot that requested it.
type backendKey struct {
	addr string
	db   int32
}

// backendPending is one request on the way to a backend, or waiting for its
// reply. Entries are strictly FIFO: the backend answers in order, so entry N of
// the reply side always belongs to entry N of the request side.
type backendPending struct {
	req    *Request
	client *reactorClient
	slot   int
}

type reactorBackend struct {
	rt  *reactor
	key backendKey
	bc  *BackendConn

	conn              *reactorConn
	enc               *redis.Encoder
	releaseMirrorPeer func()

	dialing   bool
	dialFails int
	nextDial  time.Time

	out    []byte
	outOff int

	in      []byte
	inOff   int
	decoder *redis.FrameDecoder

	pending []backendPending
	head    int
	sent    int

	dirty        bool
	closed       bool
	lastActivity time.Time

	interest struct{ read, write bool }
}

// appendWriter lets redis.Encoder append straight into a reactor byte buffer.
type appendWriter struct {
	buf *[]byte
}

func (w appendWriter) Write(p []byte) (int, error) {
	*w.buf = append(*w.buf, p...)
	return len(p), nil
}

// newReactorBackendConn builds the response-completion half of a BackendConn
// without starting its run goroutine and without its input ring: the reactor
// drives the socket itself and only needs setResponse / setRawResponse (which
// release the routing snapshot, the aggregation fences and the request buffer)
// plus observeErrorFrame for the MASTERDOWN/LOADING state machine.
func newReactorBackendConn(addr string, db int32, config *Config) *BackendConn {
	bc := &BackendConn{
		addr: addr, config: config, auth: config.BackendAuthIdentity(), database: int(db),
	}
	bc.state.Set(stateConnected)
	return bc
}

func (rt *reactor) backend(addr string, db int32) *reactorBackend {
	key := backendKey{addr: addr, db: db}
	if be := rt.backends[key]; be != nil {
		return be
	}
	be := newReactorBackend(rt, key)
	rt.backends[key] = be
	rt.dialBackend(be)
	return be
}

func newReactorBackend(rt *reactor, key backendKey) *reactorBackend {
	be := &reactorBackend{
		rt: rt, key: key,
		bc:       newReactorBackendConn(key.addr, key.db, rt.config),
		decoder:  redis.NewFrameDecoder(8192),
		nextDial: time.Now(),
	}
	be.enc = redis.NewEncoderSize(appendWriter{&be.out}, 4096)
	return be
}

func (be *reactorBackend) outstanding() int { return len(be.pending) - be.head }

// idle reports whether the backend owes nothing: no queued requests and no
// encoded bytes the socket has not accepted yet.
func (be *reactorBackend) idle() bool {
	return be.outstanding() == 0 && len(be.out) == be.outOff
}

// push queues one request. The caller has already armed the request's routing
// snapshot account and its batch reference.
func (be *reactorBackend) push(r *Request, c *reactorClient, slot int) {
	be.pending = append(be.pending, backendPending{req: r, client: c, slot: slot})
	if be.head > 1024 && be.head*2 >= len(be.pending) {
		n := copy(be.pending, be.pending[be.head:])
		for i := n; i < len(be.pending); i++ {
			be.pending[i] = backendPending{}
		}
		be.pending = be.pending[:n]
		be.head = 0
	}
	be.rt.markBackendDirty(be)
}

func (be *reactorBackend) retryDelay() time.Duration {
	shift := min(be.dialFails, 7)
	return min(5*time.Second, 50*time.Millisecond<<shift)
}

// dialBackend starts one auxiliary dial. The reactor never blocks on connect.
func (rt *reactor) dialBackend(be *reactorBackend) {
	if be.dialing || be.closed {
		return
	}
	be.dialing = true
	key := be.key
	bc := be.bc
	rt.engine.dialWG.Add(1)
	go func() {
		defer rt.engine.dialWG.Done()
		rc, err := dialReactorBackend(key, bc, rt.config)
		rt.post(reactorMsg{kind: msgDial, addr: key.addr, db: key.db, rc: rc, err: err})
	}()
}

// dialReactorBackend connects, authenticates and selects the database with the
// legacy helpers, then hands the raw socket over to the reactor.
func dialReactorBackend(key backendKey, bc *BackendConn, config *Config) (*reactorConn, error) {
	nc, err := net.DialTimeout("tcp", key.addr, time.Second*5)
	if err != nil {
		return nil, errors.Trace(err)
	}
	if tc, ok := nc.(*net.TCPConn); ok {
		if d := config.BackendKeepAlivePeriod.Duration(); d > 0 {
			tc.SetKeepAlive(true)
			tc.SetKeepAlivePeriod(d)
		}
	}
	rc, err := newReactorConn(nc)
	if err != nil {
		nc.Close()
		return nil, err
	}
	c := redis.NewConn(nc, 4096, 4096)
	c.ReaderTimeout = config.BackendRecvTimeout.Duration()
	c.WriterTimeout = config.BackendSendTimeout.Duration()
	if err := bc.verifyAuthIdentity(c, bc.auth); err != nil {
		c.ReleaseReader()
		c.ReleaseWriter()
		nc.Close()
		return nil, err
	}
	if err := bc.selectDatabase(c, int(key.db)); err != nil {
		c.ReleaseReader()
		c.ReleaseWriter()
		nc.Close()
		return nil, err
	}
	c.ReleaseReader()
	c.ReleaseWriter()
	// The handshake ran through redis.Conn, whose read/write helpers install
	// backend_recv_timeout / backend_send_timeout deadlines on the socket. The
	// reactor drives the descriptor with raw syscalls from now on, so the
	// deadline must not be inherited: a stale, already expired one would make
	// the connection look dead on a later write.
	if err := nc.SetDeadline(time.Time{}); err != nil {
		nc.Close()
		return nil, errors.Trace(err)
	}
	return rc, nil
}

func (rt *reactor) onDial(addr string, db int32, rc *reactorConn, err error) {
	be := rt.backends[backendKey{addr: addr, db: db}]
	if be == nil || be.closed {
		if rc != nil {
			rc.Close()
		}
		return
	}
	be.dialing = false
	if err != nil {
		be.dialFails++
		be.nextDial = rt.now.Add(be.retryDelay())
		// Nothing can drain the requests that were queued while the dial was in
		// flight: fail them now so their routing-snapshot accounts are released
		// (sweep's backendTimeout skips a backend with conn == nil, so without
		// this a queued request would hang Slot.blockAndWait forever).
		rt.failBackendRequests(be, err)
		log.WarnErrorf(err, "backend conn to %s, db-%d connect failed", addr, db)
		return
	}
	if rc == nil {
		rt.failBackendRequests(be, ErrBackendConnReset)
		return
	}
	if e := rt.poller.Add(rc, true, false); e != nil {
		rc.Close()
		be.dialFails++
		be.nextDial = rt.now.Add(be.retryDelay())
		rt.failBackendRequests(be, e)
		log.WarnErrorf(e, "backend conn to %s, db-%d register failed", addr, db)
		return
	}
	be.conn = rc
	be.releaseMirrorPeer = rt.router.mirror.protectBackendPeer(rc.nc.RemoteAddr())
	be.interest.read = true
	be.dialFails = 0
	be.lastActivity = rt.now
	be.bc.state.Set(stateConnected)
	rt.byFD[rc.fd] = be
	rt.markBackendDirty(be)
	log.Warnf("backend conn [reactor-%d] to %s, db-%d connected", rt.id, addr, db)
}

// disconnectBackend drops the socket. With fail set, every queued or in-flight
// request is completed with cause, which also releases the routing snapshot each
// of them holds, so Slot.blockAndWait can never wait on a dead backend.
func (rt *reactor) disconnectBackend(be *reactorBackend, cause error, fail bool) {
	if be.conn != nil {
		rt.poller.Del(be.conn)
		delete(rt.byFD, be.conn.fd)
		be.conn.Close()
		be.conn = nil
		if be.releaseMirrorPeer != nil {
			be.releaseMirrorPeer()
			be.releaseMirrorPeer = nil
		}
	}
	be.interest.read, be.interest.write = false, false
	be.dirty = false
	be.out, be.outOff = nil, 0
	be.in, be.inOff = nil, 0
	// The encoder is sticky after a failure; rebuild it around the reset buffer.
	be.enc = redis.NewEncoderSize(appendWriter{&be.out}, 4096)
	be.bc.state.Set(0)
	if fail {
		rt.failBackendRequests(be, cause)
	}
	if cause != nil {
		be.dialFails++
		be.nextDial = rt.now.Add(be.retryDelay())
		log.WarnErrorf(cause, "backend conn [reactor-%d] to %s, db-%d closed", rt.id, be.key.addr, be.key.db)
	} else {
		be.nextDial = rt.now
	}
}

// dropBackend removes an idle backend connection and forgets it, so an address
// that disappears from the topology cannot leak a descriptor.
func (rt *reactor) dropBackend(be *reactorBackend, cause error, fail bool) {
	if be.closed {
		return
	}

	rt.disconnectBackend(be, cause, fail)
	be.closed = true
	be.dirty = false
	delete(rt.backends, be.key)
}

func (rt *reactor) failBackendRequests(be *reactorBackend, cause error) {
	if cause == nil {
		cause = ErrBackendConnReset
	}
	for be.head < len(be.pending) {
		p := be.pending[be.head]
		be.head++
		if be.sent > 0 {
			be.sent--
		}
		rt.failBackendRequest(be, p, cause)
	}
	for i := range be.pending {
		be.pending[i] = backendPending{}
	}
	be.pending = be.pending[:0]
	be.head, be.sent = 0, 0
}

func (rt *reactor) failBackendRequest(be *reactorBackend, p backendPending, cause error) {
	r := p.req
	if r.rawRequest {
		be.bc.setRawResponse(r, nil, cause)
	} else {
		be.bc.setResponse(r, nil, cause)
	}
	c := p.client
	if c == nil || c.closed {
		r.releaseRawReq()
		releaseRequest(r)
		return
	}
	resp := redis.NewErrorf("ERR handle response, %s", cause)
	out, _ := redis.EncodeToBytes(resp)
	rt.deliverSlot(c, p.slot, out, resp.Type, resp)
	// session_break_on_failure is the same bookkeeping the legacy writer does
	// for a backend failure: count the failure and close the session after the
	// error frame is flushed, instead of leaving it open.
	if c.session != nil && c.session.config != nil && c.session.config.SessionBreakOnFailure {
		c.session.incrOpFails(r, cause)
		c.closing = true
		rt.updateInterest(c)
	}
}

// flushBackend encodes the unsent requests into one batch, writes it, and keeps
// whatever the socket did not accept for the next EPOLLOUT.
func (rt *reactor) flushBackend(be *reactorBackend) bool {
	if be.closed || be.conn == nil {
		return false
	}
	progressed := false
	encoded := 0
	// Nothing is encoded while the socket still owes bytes from an earlier
	// batch: that backlog is what a write-blocked peer cannot absorb, and
	// encoding more requests on top of it would grow be.out for as long as
	// the peer stays blocked (one batch per write-ready event).
	if len(be.out) == be.outOff {
		for be.sent < be.outstanding() && encoded < reactorBackendWriteBatch {
			p := &be.pending[be.head+be.sent]
			r := p.req
			if rb := r.RawReq.Load(); rb != nil {
				be.enc.EncodeRaw(rb.Bytes())
			} else {
				be.enc.EncodeMultiBulk(r.Multi, false)
			}
			if be.enc.Err != nil {
				err := be.enc.Err
				rt.disconnectBackend(be, fmt.Errorf("backend conn failure, %s", err), true)
				return progressed
			}
			be.sent++
			encoded++
		}
		if encoded > 0 {
			if err := be.enc.Flush(); err != nil {
				rt.disconnectBackend(be, fmt.Errorf("backend conn failure, %s", err), true)
				return progressed
			}
			for i := be.head + be.sent - encoded; i < be.head+be.sent; i++ {
				be.pending[i].req.releaseRawReq()
			}
			be.lastActivity = rt.now
			progressed = true
		}
	}
	for {
		pending := len(be.out) - be.outOff
		if pending == 0 {
			be.out = be.out[:0]
			be.outOff = 0
			break
		}
		n, err := be.conn.Write(be.out[be.outOff:])
		if n > 0 {
			be.outOff += n
			progressed = true
			be.lastActivity = rt.now
		}
		if err == errWouldBlock {
			break
		}
		if err != nil {
			rt.disconnectBackend(be, fmt.Errorf("backend conn failure, %s", err), true)
			return progressed
		}
		if n == 0 {
			break
		}
	}
	if be.outOff > 4096 && be.outOff*2 >= len(be.out) {
		copy(be.out, be.out[be.outOff:])
		be.out = be.out[:len(be.out)-be.outOff]
		be.outOff = 0
	}
	wantWrite := len(be.out)-be.outOff > 0
	if wantWrite != be.interest.write {
		be.interest.write = wantWrite
		if err := rt.poller.Mod(be.conn, true, wantWrite); err != nil {
			rt.disconnectBackend(be, err, true)
			return progressed
		}
	}
	// One wake-up encodes at most reactorBackendWriteBatch requests. If the
	// socket drained the batch in a single write while more requests are still
	// un-encoded, nothing else would make progress: no further push marks the
	// backend dirty (it already is not) and the socket is writable right now,
	// so no new EPOLLOUT edge would arrive either. Re-arm the encode pass so the
	// remainder is sent immediately instead of stalling until a timeout.
	//
	// Only re-arm when the socket is not waiting for writability. If it is,
	// EPOLLOUT drives the next flush: re-arming here would let one wake-up
	// encode every queued request into be.out while the peer is not draining.
	if !wantWrite && be.sent < be.outstanding() {
		rt.markBackendDirty(be)
	}
	return progressed
}

// readBackend reads whatever the backend sent and turns complete reply frames
// into completed requests.
func (rt *reactor) readBackend(be *reactorBackend) {
	if be.closed || be.conn == nil {
		return
	}
	n, err := be.conn.Read(rt.readBuf)
	if n > 0 {
		be.in = append(be.in, rt.readBuf[:n]...)
		be.lastActivity = rt.now
	}
	switch {
	case err == errWouldBlock:
	case err != nil:
		rt.disconnectBackend(be, fmt.Errorf("backend conn failure, %s", err), true)
		return
	}
	rt.processBackendReplies(be)
}

func (rt *reactor) processBackendReplies(be *reactorBackend) {
	for {
		if be.inOff >= len(be.in) {
			break
		}
		n, typ, canonical, err := scanReplyFrame(be.in[be.inOff:])
		if err == errNeedMore {
			break
		}
		if err != nil {
			rt.disconnectBackend(be, err, true)
			return
		}
		frame := be.in[be.inOff : be.inOff+n]
		be.inOff += n
		if be.head >= len(be.pending) {
			rt.disconnectBackend(be, errors.New("reactor: unexpected backend reply"), true)
			return
		}
		p := be.pending[be.head]
		be.head++
		if be.sent > 0 {
			be.sent--
		}
		rt.deliverReply(be, p, frame, typ, canonical)
		if be.closed {
			return
		}
	}
	switch {
	case be.inOff == 0:
	case be.inOff == len(be.in):
		be.in = be.in[:0]
		be.inOff = 0
	case be.inOff > 4096:
		copy(be.in, be.in[be.inOff:])
		be.in = be.in[:len(be.in)-be.inOff]
		be.inOff = 0
	}
}

// deliverReply completes one request with the reply frame the backend produced.
// The frame is handed to BackendConn.setResponse/setRawResponse first, which is
// what releases the request's routing snapshot exactly once and keeps
// Slot.blockAndWait's fence honest even for reactor traffic.
func (rt *reactor) deliverReply(be *reactorBackend, p backendPending, frame []byte, typ redis.RespType, canonical bool) {
	r, c := p.req, p.client
	if typ == redis.TypeError && len(frame) >= 2 {
		be.bc.observeErrorFrame(frame[1:])
	}
	if r.rawRequest {
		rb := redis.NewRawBuffer(frame)
		// Carry the scanner's classification into the buffer. Without these
		// two assignments every reply looked non-canonical and fell back to
		// DecodeResp + EncodeToBytes, defeating the zero-copy raw path.
		rb.Canonical = canonical
		rb.Type = typ
		be.bc.setRawResponse(r, rb, nil)
		rb = r.RawResp.Swap(nil)
		if rb == nil {
			if c == nil || c.closed {
				releaseRequest(r)
			}
			return
		}
		defer rb.Release()
		if c == nil || c.closed {
			releaseRequest(r)
			return
		}
		if rb.Canonical {
			if reactorReplyStats.enabled.Load() {
				reactorReplyStats.raw.Add(1)
			}
			out := append([]byte(nil), rb.Bytes()...)
			rt.deliverSlot(c, p.slot, out, rb.Type, nil)
			return
		}
		if reactorReplyStats.enabled.Load() {
			reactorReplyStats.decoded.Add(1)
		}
		resp, err := be.decoder.DecodeResp(rb.Bytes())
		if err != nil {
			rt.deliverError(c, p.slot, err)
			return
		}
		out, _ := redis.EncodeToBytes(resp)
		rt.deliverSlot(c, p.slot, out, resp.Type, resp)
		return
	}
	resp, err := be.decoder.DecodeResp(frame)
	if err != nil {
		be.bc.setResponse(r, nil, err)
		if c == nil || c.closed {
			releaseRequest(r)
		} else {
			rt.deliverError(c, p.slot, err)
		}
		rt.disconnectBackend(be, fmt.Errorf("backend conn failure, %s", err), true)
		return
	}
	if resp != nil && resp.IsError() {
		be.bc.observeErrorFrame(resp.Value)
	}
	be.bc.setResponse(r, resp, nil)
	if c == nil || c.closed {
		releaseRequest(r)
		return
	}
	// handleResponse is the legacy reply completion: it waits for the batch (a
	// no-op here, setResponse just completed it), runs Coalesce and validates
	// the reply shape, so the client sees exactly the legacy bytes.
	final, herr := c.session.handleResponse(r)
	if herr != nil {
		final = redis.NewErrorf("ERR handle response, %s", herr)
	}
	out, eerr := redis.EncodeToBytes(final)
	if eerr != nil {
		final = redis.NewErrorf("ERR encode response, %s", eerr)
		out, _ = redis.EncodeToBytes(final)
	}
	rt.deliverSlot(c, p.slot, out, final.Type, final)
}

func (rt *reactor) deliverError(c *reactorClient, idx int, err error) {
	resp := redis.NewErrorf("ERR handle response, %s", err)
	out, _ := redis.EncodeToBytes(resp)
	rt.deliverSlot(c, idx, out, resp.Type, resp)
	// session_break_on_failure closes the session after a transport-level
	// failure, exactly like the legacy writer's quit path.
	if c.session != nil && c.session.config != nil && c.session.config.SessionBreakOnFailure {
		c.closing = true
		rt.updateInterest(c)
	}
}
