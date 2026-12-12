// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

// reactorSlowOps are the commands the reactor never executes on its own fast
// path. They either answer locally from router state, split over several
// backends, use stream blocking semantics, or run a synchronous backend-side
// check; all of them are handed to the slow-path pool, where the unmodified
// Session logic runs (doc §4.2 P8 item 5).
var reactorSlowOps = map[string]struct{}{
	"SELECT": {}, "PING": {}, "INFO": {}, "CLIENT": {}, "CLUSTER": {},
	"QUIT": {}, "AUTH": {}, "ACL": {},
	"MGET": {}, "MSET": {}, "DEL": {}, "EXISTS": {},
	"SLOTSINFO": {}, "SLOTSSCAN": {}, "SLOTSMAPPING": {},
}

// readClient drains one socket read into the client's input buffer and then
// dispatches whatever complete commands it holds.
func (rt *reactor) readClient(c *reactorClient) {
	if c.closed || rt.stopping.Load() {
		return
	}
	n, err := c.conn.Read(rt.readBuf)
	if n > 0 {
		c.in = append(c.in, rt.readBuf[:n]...)
	}
	switch {
	case err == errWouldBlock:
	case err != nil:
		rt.closeClient(c, err)
		return
	}
	c.lastRead = rt.now
	rt.processClientInput(c)
}

// processClientInput cuts commands out of the input buffer in order. It stops as
// soon as the in-flight ring is full, the client is paused (slow path in
// flight, shutdown) or the buffer holds no complete frame; the pendingRing
// high-water then removes EPOLLIN so the client cannot outrun the limit.
func (rt *reactor) processClientInput(c *reactorClient) {
	if c.parked || c.dispatching || rt.stopping.Load() {
		return
	}
	c.dispatching = true
	defer func() { c.dispatching = false }()
	sess := c.session
	d := rt.router
	dispatched := 0
	// 慢路径完成后也会直接处理已缓存的命令，不能只依赖 EPOLLIN 暂停。
	for !c.closed && !c.closing && !c.slowInFlight && !c.writePaused {
		if c.count >= c.ringMax {
			break
		}
		b := c.in[c.inOff:]
		if len(b) == 0 {
			break
		}
		cmd, err := scanCommandFrame(b)
		if err == errNeedMore {
			if len(b) > reactorMaxInput {
				rt.closeClient(c, errReactorInputTooLarge)
			}
			break
		}
		if err != nil {
			rt.closeClient(c, err)
			return
		}
		frame := b[:cmd.n]
		c.inOff += cmd.n
		if !cmd.empty {
			rt.dispatchCommand(c, sess, d, cmd, frame)
		}
		dispatched++
		if dispatched >= reactorMaxCommandsPerPass && len(c.in)-c.inOff > 0 {
			c.parked = true
			rt.holding = append(rt.holding, c)
			break
		}
	}
	rt.compactClientInput(c)
	rt.updateInterest(c)
}

func (rt *reactor) compactClientInput(c *reactorClient) {
	switch {
	case c.inOff == 0:
	case c.inOff == len(c.in):
		c.in = c.in[:0]
		c.inOff = 0
	case c.inOff > 4096:
		copy(c.in, c.in[c.inOff:])
		c.in = c.in[:len(c.in)-c.inOff]
		c.inOff = 0
	}
}

// dispatchCommand turns one scanned frame into a Request and executes it.
func (rt *reactor) dispatchCommand(c *reactorClient, sess *Session, d *Router, cmd scannedCommand, frame []byte) {
	now := redis.NowUnixNano()
	// Exactly one OpTotal per scanned command, matching the legacy loopReader.
	// dispatchCommand is the single entry point for both the fast and the slow
	// path, so this counts each request exactly once.
	sess.incrOpTotal()
	sess.recordOperationStart(now)

	r := newRequest()
	r.seed = sess.nextSeed()
	r.Database = sess.getDatabase()
	r.UnixNano = now
	r.SessionID = sess.Id

	// The raw path is decided exactly like Session.rawFrameInfo decides it, so
	// the reactor sends the same bytes the legacy engine would.
	if cmd.canonical && cmd.op != nil {
		sf := redis.ScannedFrame{
			NArgs: cmd.nargs, Op: cmd.op, HashKey: cmd.key, Canonical: cmd.canonical,
		}
		if opstr, flag, raw := sess.rawFrameInfo(d, sf); raw {
			r.rawRequest = true
			// RawKey must survive compactClientInput (and the reuse of c.in by
			// the next commands): cmd.key aliases c.in, so copy it. The frame
			// itself is already copied into RawReq.
			r.RawKey = append(make([]byte, 0, len(cmd.key)), cmd.key...)
			r.RawReq.Store(redis.NewRawBuffer(frame))
			idx := c.reserveSlot(r)
			rt.execute(c, r, idx, opstr, flag, cmd.key)
			return
		}
	}

	if c.frameDecoder == nil {
		c.frameDecoder = redis.NewFrameDecoder(8192)
	}
	multi, err := c.frameDecoder.DecodeMultiBulk(frame)
	if err != nil {
		// A malformed command closes the connection, exactly like the legacy
		// loopReader returning the decoder error.
		releaseRequest(r)
		rt.closeClient(c, err)
		return
	}
	if len(multi) == 0 {
		releaseRequest(r)
		return
	}
	opstr, flag, err := getOpInfo(multi)
	if err != nil {
		idx := c.reserveSlot(r)
		rt.finishLocalError(c, r, idx, err)
		return
	}
	r.Multi = multi
	idx := c.reserveSlot(r)
	rt.execute(c, r, idx, opstr, flag, getHashKey(multi, opstr))
}

// execute picks the fast path or the slow path for one command. The decision is
// advisory: if the fast path finds that the slot moved to a forward method it
// cannot drive in-core, it hands the (already authorized) request to the slow
// path without repeating any side effect.
func (rt *reactor) execute(c *reactorClient, r *Request, idx int, opstr string, flag OpFlag, hkey []byte) {
	if opstr == "QUIT" {
		c.session.setLastOpStr(opstr)
		r.OpStr, r.OpFlag = opstr, flag
		r.Resp = RespOK
		c.closing = true
		rt.completeLocal(c, r, idx)
		return
	}
	if rt.nativeEligible(r, opstr, hkey) {
		queued, err := rt.execNative(c, r, idx, opstr, flag, hkey)
		switch {
		case err == errReactorSlowPath:
			rt.execSlow(c, r, idx, opstr, flag, false)
		case err != nil:
			rt.finishLocalError(c, r, idx, err)
		case !queued:
			rt.completeLocal(c, r, idx)
		}
		return
	}
	rt.execSlow(c, r, idx, opstr, flag, true)
}

// nativeEligible reports whether the reactor can run this command itself. The
// engine deliberately keeps its fast path narrow: only commands routed by a
// single hash key to a stable, non-migrating ForwardSync primary, in a session
// without an ACL identity and with the hot key cache disabled. Everything else
// keeps the byte-exact legacy execution path on the slow-path pool.
func (rt *reactor) nativeEligible(r *Request, opstr string, hkey []byte) bool {
	if len(hkey) == 0 {
		return false
	}
	if _, ok := reactorSlowOps[opstr]; ok {
		return false
	}
	if isStreamCommand(opstr) {
		return false
	}
	d := rt.router
	if d.hotKeyCacheEnabled() {
		return false
	}
	if st := d.slots[int(Hash(hkey)%MaxSlotNum)].state.Load(); st.locked ||
		st.backendBC == nil || st.migrateBC != nil ||
		st.method.GetId() != models.ForwardSync ||
		(len(st.replicaGroups) != 0 && !r.IsMasterOnly()) {
		return false
	}
	return true
}

// execNative runs one command on the reactor's fast path. The pre-routing checks
// mirror Session.handleRequestOp line by line; everything after them is
// reactorForward, which is Slot.forward for the subset nativeEligible accepts.
func (rt *reactor) execNative(c *reactorClient, r *Request, idx int, opstr string, flag OpFlag, hkey []byte) (bool, error) {
	sess, d := c.session, rt.router
	r.OpStr, r.OpFlag = opstr, flag
	r.Broken = &sess.broken
	r.SessionID = sess.Id
	sess.setLastOpStr(opstr)

	if opstr == "CLUSTER" && d.clusterNodesDisabled() {
		return false, errCommandNotAllowed(opstr)
	}
	if flag.IsNotAllowed() {
		return false, errCommandNotAllowed(opstr)
	}
	if d.aclAuthEnabled() {
		if !sess.isACLAuthorized(d) {
			r.Resp = redis.NewErrorf("NOAUTH Authentication required")
			return false, nil
		}
		r.ACLIdentity = sess.getACLIdentity()
	} else if !sess.isAuthorized() {
		if sess.config.SessionAuth != "" {
			r.Resp = redis.NewErrorf("NOAUTH Authentication required")
			return false, nil
		}
		sess.setAuthorized(true)
	}
	if !d.qpsLimiter.Allow(redis.Now()) {
		r.Resp = redis.NewErrorf(qpsLimitExceededMessage)
		r.SkipRedisErrorStats = true
		sess.incrOpFails(r, nil)
		return false, nil
	}
	// An ACL identity can only appear through the AUTH slow path, but re-check
	// it here so a race with that path can never bypass a user backend pool.
	if r.ACLIdentity != nil {
		return false, errReactorSlowPath
	}
	queued, err := rt.reactorForward(c, r, idx, hkey)
	if err == nil && queued {
		d.mirrorForwarded(r)
	}
	return queued, err
}

// reactorForward is Slot.forward for the fast path: it takes the Striped-RCU
// routing snapshot exactly like the legacy router, picks the in-core backend
// connection, and arms the request so the snapshot is released when the reply
// arrives. Holding the stripe account until then is what keeps Slot.blockAndWait
// a correct fence for reactor traffic.
//
// It must never block: Slot.forward's acquireRoutingSnapshot parks a caller in
// waitUnlocked while a FillSlot is draining, and on the single-threaded event
// loop that would deadlock the slot (the reply that releases the in-flight
// account it waits for can no longer be read). A locked slot therefore returns
// errReactorSlowPath, and the caller moves the request to the slow path, where
// an auxiliary worker may block without stopping the core.
func (rt *reactor) reactorForward(c *reactorClient, r *Request, idx int, hkey []byte) (bool, error) {
	if hook := reactorForwardTestHook.Load(); hook != nil {
		(*hook)()
	}
	d := rt.router
	slot := &d.slots[int(Hash(hkey)%MaxSlotNum)]
	st, stripe, ok := slot.tryAcquireRoutingSnapshot(r)
	if !ok {
		return false, errReactorSlowPath
	}
	if st.backendBC == nil {
		stripe.inflight.Add(-1)
		return false, ErrSlotIsNotReady
	}
	if st.migrateBC != nil || st.method.GetId() != models.ForwardSync ||
		(len(st.replicaGroups) != 0 && !r.IsMasterOnly()) {
		stripe.inflight.Add(-1)
		return false, errReactorSlowPath
	}
	be := rt.backend(st.backendBC.Addr(), r.Database)
	r.SlotStripe = stripe
	r.Batch.Add(1)
	r.mirrorRouted = true
	be.push(r, c, idx)
	return true, nil
}

// reactorForwardTestHook, when non-nil, runs on the reactor goroutine right
// before the fast path takes its routing snapshot. Tests use it to interleave a
// FillSlot lock with the pre-check/acquire window deterministically. It is nil
// in production.
var reactorForwardTestHook atomic.Pointer[func()]

func errCommandNotAllowed(opstr string) error {
	return errors.Errorf("command '%s' is not allowed", opstr)
}

// finishLocalError answers one command with the same error frame the legacy
// loopReader writes when handleRequest returns an error.
func (rt *reactor) finishLocalError(c *reactorClient, r *Request, idx int, err error) {
	r.Resp = redis.NewErrorf("ERR handle request, %s", err)
	r.releaseRawReq()
	r.rawRequest = false
	rt.completeLocal(c, r, idx)
}

// completeLocal encodes a locally produced reply into the request's ring slot.
func (rt *reactor) completeLocal(c *reactorClient, r *Request, idx int) {
	resp := r.Resp
	if resp == nil {
		resp = redis.NewErrorf("ERR handle response, %s", ErrRespIsRequired)
	}
	out, err := redis.EncodeToBytes(resp)
	if err != nil {
		out, resp = nil, redis.NewErrorf("ERR encode response, %s", err)
		if raw, e := redis.EncodeToBytes(resp); e == nil {
			out = raw
		}
	}
	rt.deliverSlot(c, idx, out, resp.Type, resp)
}

// deliverSlot parks one encoded reply in its pendingRing slot and advances the
// head as far as the contiguous ready run allows. idx is the absolute slot
// index reserveSlot returned, so it is valid across a ring growth.
func (rt *reactor) deliverSlot(c *reactorClient, idx int, out []byte, typ redis.RespType, resp *redis.Resp) {
	if c.closed {
		return
	}
	if idx < c.head || idx >= c.tail {
		log.Panicf("reactor: reply for slot %d outside [%d,%d)", idx, c.head, c.tail)
	}
	s := &c.slots[idx&c.ringMask()]
	if s.state != slotInflight {
		log.Panicf("reactor: reply for slot %d (abs %d) in state %d", idx&c.ringMask(), idx, s.state)
	}
	s.out = out
	s.typ = typ
	s.resp = resp
	s.state = slotReady
	c.readyBytes += len(out)
	rt.flushReady(c)
}

func (rt *reactor) flushReady(c *reactorClient) {
	for c.count > 0 {
		s := &c.slots[c.head&c.ringMask()]
		if s.state != slotReady {
			break
		}
		c.appendOutput(s.out)
		c.readyBytes -= len(s.out)
		if c.readyBytes < 0 {
			c.readyBytes = 0
		}
		r, typ, resp := s.req, s.typ, s.resp
		*s = pendingSlot{}
		c.head++
		c.count--
		if r != nil {
			// 此处按 session 回复顺序处理，各 socket 的实际写出时机可以不同。
			if rt.router != nil {
				rt.router.mirrorResponded(r, resp)
			}
			stat := deferredStat{req: r, typ: typ}
			if c.slowInFlight {
				// A slow-path worker is mutating the session; defer the
				// session accounting until the job completed.
				c.deferred = append(c.deferred, stat)
			} else {
				rt.applyStat(c, stat)
				releaseRequest(r)
			}
		}
	}
	rt.markClientDirty(c)
	rt.updateInterest(c)
}

// deferredStat is the per-reply accounting that touches session
// state. It is kept out of the reactor's reply path while a slow-path worker owns
// the session.
type deferredStat struct {
	req *Request
	typ redis.RespType
}

func (rt *reactor) applyStat(c *reactorClient, stat deferredStat) {
	sess := c.session
	sess.incrOpStats(stat.req, stat.typ)
	sess.flushOpStats(false)
}

// updateInterest recomputes the client's poller interests, applying the
// high-water/low-water hysteresis of doc §4.2 P8 item 4: EPOLLIN is dropped as
// soon as the pendingRing or the pending write buffer reaches its high-water
// mark and restored only when the level falls back to 50%.
func (rt *reactor) updateInterest(c *reactorClient) {
	if c.closed || c.conn == nil {
		return
	}
	level := c.level()
	if level >= c.writeHighWater {
		c.writePaused = true
	} else if c.writePaused && level <= c.writeHighWater/2 {
		c.writePaused = false
	}
	if c.count >= c.ringMax {
		c.ringPaused = true
	} else if c.ringPaused && c.count <= c.ringMax/2 {
		c.ringPaused = false
	}
	wantRead := !c.slowInFlight && !c.closing && !c.writePaused && !c.ringPaused
	wantWrite := c.pendingOutput() > 0
	if wantRead == c.interest.read && wantWrite == c.interest.write {
		return
	}
	c.interest.read, c.interest.write = wantRead, wantWrite
	if err := rt.poller.Mod(c.conn, wantRead, wantWrite); err != nil {
		rt.closeClient(c, err)
	}
}

// flushClient writes as much of the client's pending output as the socket
// accepts. A client that cannot drain a single byte for session_send_timeout is
// closed by the sweep, never allowed to stall the reactor.
func (rt *reactor) flushClient(c *reactorClient) bool {
	if c.closed {
		return false
	}
	progressed := false
	for {
		pending := c.pendingOutput()
		if pending == 0 {
			c.out = c.out[:0]
			c.outOff = 0
			c.blockedSince = time.Time{}
			break
		}
		n, err := c.conn.Write(c.out[c.outOff:])
		if n > 0 {
			c.outOff += n
			progressed = true
			c.blockedSince = time.Time{}
		}
		if err == errWouldBlock {
			if c.blockedSince.IsZero() {
				c.blockedSince = rt.now
			}
			break
		}
		if err != nil {
			rt.closeClient(c, err)
			return progressed
		}
		if n == 0 {
			break
		}
	}
	rt.updateInterest(c)
	if c.closing && c.count == 0 && !c.slowInFlight && c.pendingOutput() == 0 {
		rt.closeClient(c, nil)
		return progressed
	}
	// The ring may have drained while the client still holds complete commands
	// that were read before EPOLLIN was removed; with level-triggered epoll
	// there is no new read event to re-trigger the scan. This is the safe point
	// for it: it is a top-level per-client step, so no slow-path worker can be
	// mutating this session while the reactor dispatches the next command.
	if !c.closed && !c.closing && !c.slowInFlight &&
		!c.ringPaused && !c.writePaused && len(c.in)-c.inOff > 0 {
		rt.processClientInput(c)
	}
	return progressed
}

// execSlow hands one command to the slow-path pool and pauses this client's
// EPOLLIN until the completion arrives through the reactor's notification path.
// full selects whether the worker starts at handleRequestOp or resumes after the
// reactor's already-applied pre-routing checks.
func (rt *reactor) execSlow(c *reactorClient, r *Request, idx int, opstr string, flag OpFlag, full bool) {
	job := &slowJob{
		rt: rt, client: c, idx: idx, req: r, full: full,
		opstr: opstr, flag: flag, raw: r.rawRequest,
	}
	c.slowInFlight = true
	rt.updateInterest(c)
	// submit is bounded and non-blocking: it must never park the event-loop
	// thread behind a full queue, and it must never panic on a pool that
	// Close already closed. When it cannot accept the job, the request never
	// touched the session's routing state, so it is safe to answer it here
	// and close the client instead of leaking it.
	if !rt.engine.slow.submit(job) {
		c.slowInFlight = false
		rt.finishLocalError(c, r, idx, errReactorSlowUnavailable)
		c.closing = true
		rt.updateInterest(c)
		return
	}
}

func (rt *reactor) onSlowDone(res *slowResult) {
	if res == nil {
		return
	}
	c := res.client
	if c == nil {
		if res.req != nil {
			res.req.releaseRawReq()
			releaseRequest(res.req)
		}
		return
	}
	c.slowInFlight = false
	if c.closed {
		if res.req != nil {
			res.req.releaseRawReq()
			releaseRequest(res.req)
		}
		return
	}
	if res.quit {
		c.closing = true
	}
	if res.req != nil {
		rt.deliverSlot(c, res.idx, res.out, res.typ, res.resp)
	}
	for i := range c.deferred {
		rt.applyStat(c, c.deferred[i])
		releaseRequest(c.deferred[i].req)
	}
	c.deferred = nil
	if c.closePending {
		rt.closeClient(c, c.closeCause)
		return
	}
	rt.updateInterest(c)
	rt.processClientInput(c)
}
