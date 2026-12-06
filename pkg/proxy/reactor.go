// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	stderrors "errors"
	"math/rand/v2"
	"net"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

// The reactor engine is the sharded event loop of doc §4.2 P8. It is selected
// by proxy_engine = "reactor" and is off by default.
//
// Shape of one reactor (one OS thread, one goroutine):
//
//	client fd ──read──▶ frame scanner ──▶ routing (Striped-RCU Slot)
//	                                           │
//	                          in-core backend pool (non-blocking, exclusive)
//	                                           │
//	                     reply ──▶ pendingRing[slotIdx] ──▶ ordered client write
//
// The engine reuses every cross-cutting primitive of the legacy engine: Router,
// the Striped-RCU Slot snapshots (including blockAndWait's in-flight fence), the
// ACL snapshot and user pools, the QPS limiter, the hot key cache, the mirror,
// the CLUSTER NODES and SLOTSMAPPING caches, and the whole command handling of
// Session (handleRequestOp / handleRequestRoute / handleResponse).
const (
	// reactorReadChunk is the per-reactor read buffer used for every socket.
	reactorReadChunk = 64 * 1024
	// reactorEventBuf is how many readiness events one Wait may return.
	reactorEventBuf = 4096
	// reactorBackendWriteBatch bounds how many requests one backend encodes
	// into one writev-equivalent batch.
	reactorBackendWriteBatch = 256
	// reactorSweepPeriod is the periodic housekeeping tick: slow-client
	// timeouts, idle client timeouts, backend retries, idle backend reaping.
	reactorSweepPeriod = 100 * time.Millisecond
	// reactorIdleBackendTimeout closes an in-core backend connection that has
	// had no work for this long, so a topology change cannot leak descriptors.
	reactorIdleBackendTimeout = 5 * time.Minute
	// reactorMaxInput bounds the bytes buffered for one client between two
	// complete commands. It is far above any real pipeline burst.
	reactorMaxInput = 64 << 20
	// reactorMaxCommandsPerPass bounds how many pipelined commands one client
	// may have dispatched before the reactor serves other clients.
	reactorMaxCommandsPerPass = 128
	// reactorSlowWorkers is the minimum size of the slow-path pool.
	reactorMinSlowWorkers = 4
	// reactorSlowQueue is the production bound on queued slow-path jobs. It
	// is deliberately finite so a saturated pool rejects a job instead of
	// blocking the event-loop thread that submitted it.
	reactorSlowQueue = 65536
	// reactorDefaultWriteHighWater is the minimum send-buffer high-water mark.
	reactorDefaultWriteHighWater = 256 * 1024
)

var (
	// errReactorSlowPath asks the caller to run this command on the slow path.
	errReactorSlowPath = errors.New("reactor: command needs the slow path")
	// errReactorSlowClient reports the session_send_timeout slow-client cut.
	errReactorSlowClient = errors.New("reactor: slow client, write blocked for too long")
	// errReactorIdleClient reports the session_recv_timeout idle cut.
	errReactorIdleClient = errors.New("reactor: client idle for too long")
	// errReactorInputTooLarge reports a client buffering an unfinished frame
	// larger than reactorMaxInput.
	errReactorInputTooLarge = errors.New("reactor: client input buffer is too large")
	// errReactorSlowPanic reports a panic inside the slow-path worker serving a
	// client; the client is closed and its requests are released by the backend
	// path like any other broken session.
	errReactorSlowPanic = errors.New("reactor: slow path panic")
	// errReactorSlowUnavailable reports that the bounded slow-path queue could
	// not accept a job (saturated, or the pool is shutting down). The request
	// is answered with an error and the client closed instead of stalling the
	// event loop.
	errReactorSlowUnavailable = errors.New("reactor: slow path unavailable")
)

// reactorOptions parameterizes an engine. Production uses the defaults; the
// tests use it to pin one reactor, a pre-bound listener, a smaller slow-path
// queue and a test-only hook.
type reactorOptions struct {
	reactors    int
	listeners   []net.Listener
	primary     net.Listener
	poller      func() (reactorPoller, error)
	slowWorkers int
	// slowQueue bounds the pending slow-path jobs. Zero selects the
	// production default; tests use a small value to exercise saturation.
	slowQueue int
}

// reactorEngine owns the client listeners, the reactors and the slow-path pool.
type reactorEngine struct {
	config         *Config
	router         *Router
	authBruteforce *AuthBruteforceGuard
	opts           reactorOptions

	listeners []net.Listener
	reactors  []*reactor
	slow      *slowPathPool

	closed    atomic.Bool
	done      chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
	dialWG    sync.WaitGroup
}

func newReactorEngine(config *Config, router *Router, guard *AuthBruteforceGuard, opts reactorOptions) (*reactorEngine, error) {
	if opts.reactors <= 0 {
		opts.reactors = runtime.GOMAXPROCS(0)
	}
	if opts.reactors < 1 {
		opts.reactors = 1
	}
	if opts.poller == nil {
		opts.poller = newPlatformPoller
	}
	if opts.slowWorkers <= 0 {
		opts.slowWorkers = max(reactorMinSlowWorkers, runtime.GOMAXPROCS(0))
	}
	if opts.slowQueue <= 0 {
		opts.slowQueue = reactorSlowQueue
	}
	e := &reactorEngine{
		config: config, router: router, authBruteforce: guard,
		opts: opts, done: make(chan struct{}),
	}
	log.Warnf("[reactor] EXPERIMENTAL ENGINE ENABLED: proxy_engine = %q is opt-in and has NOT been validated on a real Linux machine; do not run it in production without the checks described in doc/validation/README.md", EngineReactor)
	for i := 0; i < opts.reactors; i++ {
		p, err := opts.poller()
		if err != nil {
			for _, rt := range e.reactors {
				rt.poller.Close()
			}
			return nil, errors.Trace(err)
		}
		e.reactors = append(e.reactors, newReactor(e, i, p))
	}
	return e, nil
}

// serve binds the listeners, starts the reactors and blocks until Close.
func (e *reactorEngine) serve() error {
	if err := e.start(); err != nil {
		return err
	}
	<-e.done
	return nil
}

func (e *reactorEngine) start() error {
	switch {
	case len(e.opts.listeners) != 0:
		e.listeners = e.opts.listeners
		switch {
		case len(e.listeners) > len(e.reactors):
			e.listeners = e.listeners[:len(e.reactors)]
		case len(e.listeners) > 1 && len(e.listeners) != len(e.reactors):
			// One acceptor round-robins over every reactor.
			e.listeners = e.listeners[:1]
		}
	case e.opts.primary != nil:
		// The proxy already bound its advertised address with SO_REUSEPORT, so
		// every additional per-core listener can join the same port and the
		// kernel distributes accepted connections across them.
		e.listeners = append(e.listeners, e.opts.primary)
		// Bind on the address the primary socket actually resolved to, so a
		// configured port of 0 does not put every extra listener on a
		// different, unpublished port.
		addr := e.opts.primary.Addr().String()
		for i := 1; i < len(e.reactors); i++ {
			l, err := listenProxy(e.config.ProtoType, addr)
			if err != nil {
				log.WarnErrorf(err, "[reactor] bind extra listener %d failed, all reactors share one listening socket", i)
				break
			}
			e.listeners = append(e.listeners, l)
		}
	default:
		for i := 0; i < len(e.reactors); i++ {
			l, err := listenProxy(e.config.ProtoType, e.config.ProxyAddr)
			if err != nil {
				for _, l := range e.listeners {
					l.Close()
				}
				e.listeners = nil
				return errors.Trace(err)
			}
			e.listeners = append(e.listeners, l)
		}
	}
	e.slow = newSlowPathPool(e.opts.slowWorkers, e.opts.slowQueue)
	for _, rt := range e.reactors {
		e.wg.Add(1)
		go rt.serve()
	}
	if len(e.listeners) == len(e.reactors) {
		for i, l := range e.listeners {
			e.acceptOn(l, e.reactors[i])
		}
	} else {
		for _, l := range e.listeners {
			e.acceptRoundRobin(l)
		}
	}
	return nil
}

func (e *reactorEngine) acceptOn(l net.Listener, rt *reactor) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.acceptLoop(l, func(c net.Conn) { e.postAccepted(rt, c) })
	}()
}

func (e *reactorEngine) acceptRoundRobin(l net.Listener) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		var i uint64
		e.acceptLoop(l, func(c net.Conn) {
			i++
			rt := e.reactors[i%uint64(len(e.reactors))]
			e.postAccepted(rt, c)
		})
	}()
}

// postAccepted runs the router online gate on the acceptor goroutine, never on
// the reactor's event loop. FillSlots holds router.mu while it waits for the
// in-flight fence, and the reactor is the goroutine that has to serve the reply
// the fence is waiting for: taking the read lock there would deadlock both.
func (e *reactorEngine) postAccepted(rt *reactor, c net.Conn) {
	if !rt.router.isOnline() {
		raw, _ := redis.EncodeToBytes(redis.NewErrorf("ERR router is not online"))
		_ = c.SetWriteDeadline(time.Now().Add(time.Second))
		for len(raw) > 0 {
			n, err := c.Write(raw)
			if n > 0 {
				raw = raw[n:]
			}
			if err != nil {
				break
			}
		}
		c.Close()
		return
	}
	rt.post(reactorMsg{kind: msgAccept, conn: c})
}

func (e *reactorEngine) acceptLoop(l net.Listener, deliver func(net.Conn)) {
	for {
		c, err := l.Accept()
		if err != nil {
			if e.closed.Load() {
				return
			}
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			if stderrors.Is(err, net.ErrClosed) {
				return
			}
			log.WarnErrorf(err, "[reactor] accept failed")
			select {
			case <-e.done:
				return
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		deliver(c)
	}
}

// Close stops the acceptor goroutines, every reactor and the slow-path pool. It
// is idempotent and bounded: it never waits for a client or a backend.
func (e *reactorEngine) Close() {
	e.closeOnce.Do(func() {
		e.closed.Store(true)
		for _, l := range e.listeners {
			if l == e.opts.primary {
				// The proxy owns the advertised listener (it closes it in its
				// own Close), so a failed reactor start can still hand that
				// socket to the legacy accept loop. Just wake our acceptors.
				if dl, ok := l.(interface{ SetDeadline(time.Time) error }); ok {
					_ = dl.SetDeadline(time.Now())
				}
				continue
			}
			l.Close()
		}
		// Stop dispatching on every reactor first, but keep the loops running:
		// a slow-path worker that is still executing a job posts its completion
		// through the reactor, and a reactor that has already shut its clients
		// down must not race that worker over the session. beginDrain removes
		// the dispatch path (which is what calls submit), so after it no new
		// job can be queued.
		for _, rt := range e.reactors {
			rt.beginDrain()
		}
		// Drain the slow path next: Close waits for every queued and running
		// job, so once it returns no worker owns any session.
		if e.slow != nil {
			e.slow.Close()
		}
		// Now the hard stop. Because the pool is already drained, shutdown()
		// may tear client sessions and backends down without racing a worker.
		for _, rt := range e.reactors {
			rt.stop()
		}
		close(e.done)
		e.wg.Wait()
		e.dialWG.Wait()
		for _, rt := range e.reactors {
			rt.poller.Close()
		}
	})
}

// reactorMsg is one cross-goroutine wakeup: an accepted connection, a connected
// backend socket, or a finished slow-path command.
type reactorMsgKind int

const (
	msgAccept reactorMsgKind = iota + 1
	msgDial
	msgSlow
	// msgCall runs fn on the reactor goroutine. It is the only safe way to
	// observe or drive reactor-owned state from another goroutine.
	msgCall
)

type reactorMsg struct {
	kind reactorMsgKind
	conn net.Conn
	rc   *reactorConn
	addr string
	db   int32
	err  error
	slow *slowResult
	fn   func()
	done chan struct{}
}

// postCall schedules fn on the reactor goroutine without waiting for it.
func (rt *reactor) postCall(fn func()) {
	rt.post(reactorMsg{kind: msgCall, fn: fn, done: make(chan struct{})})
}

// call runs fn on the reactor goroutine and waits for it to finish.
func (rt *reactor) call(fn func()) bool {
	done := make(chan struct{})
	rt.post(reactorMsg{kind: msgCall, fn: fn, done: done})
	select {
	case <-done:
		return true
	case <-rt.engine.done:
		return false
	}
}

// reactor is one share-nothing event loop.
type reactor struct {
	id     int
	engine *reactorEngine
	config *Config
	router *Router
	poller reactorPoller

	clients  map[int]*reactorClient
	order    []*reactorClient
	backends map[backendKey]*reactorBackend
	byFD     map[int]*reactorBackend

	inboxMu sync.Mutex
	inbox   []reactorMsg

	readBuf []byte
	evs     []reactorEvent

	dirtyClients  []*reactorClient
	dirtyBackends []*reactorBackend
	holding       []*reactorClient

	// Double buffers for the three lists above: a flush (or a parked-client
	// run) may append to the list being drained.
	spareClients  []*reactorClient
	spareBackends []*reactorBackend
	spareHolding  []*reactorClient

	now      time.Time
	sweepAt  time.Time
	stopFlag atomic.Bool
	// stopping is the soft, first phase of shutdown: it stops new input from
	// being dispatched (so no new slow job can be queued) while the loop keeps
	// servicing backend replies and slow-path completions.
	stopping   atomic.Bool
	closedOnce sync.Once
}

func newReactor(e *reactorEngine, id int, p reactorPoller) *reactor {
	return &reactor{
		id: id, engine: e, config: e.config, router: e.router, poller: p,
		clients:  make(map[int]*reactorClient),
		backends: make(map[backendKey]*reactorBackend),
		byFD:     make(map[int]*reactorBackend),
		readBuf:  make([]byte, reactorReadChunk),
		evs:      make([]reactorEvent, reactorEventBuf),
	}
}

func (rt *reactor) post(m reactorMsg) {
	rt.inboxMu.Lock()
	rt.inbox = append(rt.inbox, m)
	rt.inboxMu.Unlock()
	rt.poller.Notify()
}

func (rt *reactor) stop() {
	rt.stopFlag.Store(true)
	rt.poller.Notify()
}

// beginDrain is phase one of shutdown: it stops dispatching new commands (the
// only path that can submit a slow job) while leaving the loop alive to finish
// backend replies and slow-path completions.
func (rt *reactor) beginDrain() {
	rt.stopping.Store(true)
	rt.poller.Notify()
}

func (rt *reactor) serve() {
	defer rt.engine.wg.Done()
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	reactorPinCPU(rt.id)
	defer rt.shutdown()
	log.Warnf("[reactor-%d] start service", rt.id)
	rt.loop()
	log.Warnf("[reactor-%d] stop and exit", rt.id)
}

func (rt *reactor) loop() {
	for {
		rt.now = time.Now()
		rt.drainInbox()
		if rt.stopFlag.Load() {
			return
		}
		rt.flushDirty()
		rt.sweep()
		rt.processParkedClients()
		if len(rt.dirtyClients) != 0 || len(rt.dirtyBackends) != 0 || len(rt.holding) != 0 {
			continue
		}
		timeout := rt.nextTimeout()
		n, err := rt.poller.Wait(timeout, rt.evs)
		if err != nil {
			if err == errPollerClosed {
				return
			}
			log.WarnErrorf(err, "[reactor-%d] poll failed", rt.id)
			continue
		}
		for i := 0; i < n; i++ {
			rt.handleEvent(rt.evs[i])
		}
	}
}

func (rt *reactor) nextTimeout() time.Duration {
	d := reactorSweepPeriod
	if rt.now.Before(rt.sweepAt) {
		d = min(d, rt.sweepAt.Sub(rt.now))
	}
	for _, c := range rt.order {
		if c.closed || c.sendTimeout <= 0 || len(c.out)-c.outOff <= 0 || c.blockedSince.IsZero() {
			continue
		}
		if left := c.sendTimeout - rt.now.Sub(c.blockedSince); left > 0 {
			d = min(d, left)
		} else {
			d = 0
		}
	}
	return d
}

func (rt *reactor) drainInbox() {
	rt.inboxMu.Lock()
	if len(rt.inbox) == 0 {
		rt.inboxMu.Unlock()
		return
	}
	msgs := rt.inbox
	rt.inbox = nil
	rt.inboxMu.Unlock()

	for i := range msgs {
		m := &msgs[i]
		switch m.kind {
		case msgAccept:
			rt.addClient(m.conn)
		case msgDial:
			rt.onDial(m.addr, m.db, m.rc, m.err)
		case msgSlow:
			rt.onSlowDone(m.slow)
		case msgCall:
			if m.fn != nil {
				m.fn()
			}
			close(m.done)
		}
	}
}

func (rt *reactor) handleEvent(ev reactorEvent) {
	if c := rt.clients[ev.fd]; c != nil {
		if ev.read && !c.closed {
			rt.readClient(c)
		}
		if ev.write && !c.closed {
			rt.flushClient(c)
		}
		return
	}
	if be := rt.byFD[ev.fd]; be != nil {
		if ev.read {
			rt.readBackend(be)
		}
		if ev.write {
			rt.flushBackend(be)
		}
	}
}

func (rt *reactor) markClientDirty(c *reactorClient) {
	if c.closed || c.dirty {
		return
	}
	c.dirty = true
	rt.dirtyClients = append(rt.dirtyClients, c)
}

func (rt *reactor) markBackendDirty(be *reactorBackend) {
	if be.closed || be.dirty {
		return
	}
	be.dirty = true
	rt.dirtyBackends = append(rt.dirtyBackends, be)
}

// flushDirty drains the dirty lists. A flush may re-mark the same or another
// connection dirty, so each round works on its own slice and the lists are
// double buffered: appending during the round can never overwrite an entry that
// has not been visited yet.
func (rt *reactor) flushDirty() {
	for len(rt.dirtyClients) != 0 {
		batch := rt.dirtyClients
		rt.dirtyClients = rt.spareClients[:0]
		for i := range batch {
			c := batch[i]
			batch[i] = nil
			c.dirty = false
			if !c.closed {
				rt.flushClient(c)
			}
		}
		rt.spareClients = batch[:0]
	}
	for len(rt.dirtyBackends) != 0 {
		batch := rt.dirtyBackends
		rt.dirtyBackends = rt.spareBackends[:0]
		for i := range batch {
			be := batch[i]
			batch[i] = nil
			be.dirty = false
			if !be.closed {
				rt.flushBackend(be)
			}
		}
		rt.spareBackends = batch[:0]
	}
}

func (rt *reactor) processParkedClients() {
	for len(rt.holding) != 0 {
		batch := rt.holding
		rt.holding = rt.spareHolding[:0]
		for i := range batch {
			c := batch[i]
			batch[i] = nil
			c.parked = false
			if !c.closed {
				rt.processClientInput(c)
			}
		}
		rt.spareHolding = batch[:0]
	}
}

func (rt *reactor) shutdown() {
	rt.closedOnce.Do(func() {
		// Pick up anything that was posted but never drained (accepts, dials,
		// slow-path completions) so no descriptor or request is left behind.
		rt.drainInbox()
		// closeClient removes the client from rt.order with a swap-remove, so
		// always close the last entry until the slice is empty.
		for len(rt.order) != 0 {
			c := rt.order[len(rt.order)-1]
			// The slow-path pool has already been drained and closed when the
			// reactors stop, so no worker owns this session any more and the
			// deferred close may run now.
			c.slowInFlight = false
			if c.closed {
				rt.order = rt.order[:len(rt.order)-1]
				continue
			}
			rt.closeClient(c, nil)
		}
		// Failing the outstanding requests is what releases their routing
		// snapshot account, exactly like the legacy engine's BackendConn close.
		for _, be := range rt.backends {
			rt.dropBackend(be, nil, true)
		}
		rt.clients = nil
		rt.backends = nil
		rt.byFD = nil
		rt.order = nil
		rt.dirtyClients = nil
		rt.dirtyBackends = nil
		rt.holding = nil
		rt.spareClients = nil
		rt.spareBackends = nil
		rt.spareHolding = nil
	})
}

// addClient registers one accepted connection with this reactor.
func (rt *reactor) addClient(nc net.Conn) {
	if rt.stopFlag.Load() || rt.stopping.Load() || nc == nil {
		if nc != nil {
			nc.Close()
		}
		return
	}
	if err := nc.SetReadDeadline(time.Time{}); err != nil {
		log.WarnErrorf(err, "[reactor-%d] clear read deadline failed", rt.id)
	}
	if tc, ok := nc.(*net.TCPConn); ok {
		if d := rt.config.SessionKeepAlivePeriod.Duration(); d > 0 {
			tc.SetKeepAlive(true)
			tc.SetKeepAlivePeriod(d)
		}
	}
	rc, err := newReactorConn(nc)
	if err != nil {
		log.WarnErrorf(err, "[reactor-%d] add client failed", rt.id)
		nc.Close()
		return
	}
	// The engine builds the session without the legacy 192 KiB socket buffers
	// (the reactor owns the descriptor) but it must still carry the scratch
	// state the offloaded legacy handlers use, exactly like NewSession does.
	sess := &Session{
		Id:             clientSessions.nextID(),
		Conn:           &redis.Conn{Sock: nc},
		config:         rt.config,
		authBruteforce: rt.engine.authBruteforce,
		CreateUnix:     time.Now().Unix(),
		seedBase:       rand.Uint64(),
	}
	sess.stats.opmap = make(map[string]*opStats, 16)
	sess.frameDecoder = redis.NewFrameDecoder(8192)
	sess.replyDecoder = redis.NewFrameDecoder(8192)
	incrSessions()
	c := newReactorClient(rt, sess, rc)
	if !clientSessions.register(sess, rt.config.ProxyMaxClients) {
		rt.rejectClient(c, redis.NewErrorf("ERR max number of clients reached"), ErrTooManySessions)
		return
	}
	c.registered = true
	if err := rt.poller.Add(rc, true, false); err != nil {
		rt.rejectClient(c, redis.NewErrorf("ERR %s", err), err)
		return
	}
	c.interest.read = true
	c.orderIdx = len(rt.order)
	rt.order = append(rt.order, c)
	rt.clients[rc.fd] = c
	log.Infof("session [%p] create: %s", sess, sess)
}

// rejectClient writes one terminal error frame to a session that cannot be
// served and closes it. The write is bounded and happens before the connection
// is registered with the poller.
func (rt *reactor) rejectClient(c *reactorClient, resp *redis.Resp, err error) {
	log.Infof("session [%p] closed: %s, error: %s", c.session, c.session, err)
	c.closed = true
	if raw, e := redis.EncodeToBytes(resp); e == nil {
		c.conn.nc.SetWriteDeadline(time.Now().Add(time.Second))
		for len(raw) > 0 {
			n, werr := c.conn.Write(raw)
			if n > 0 {
				raw = raw[n:]
			}
			if werr != nil {
				break
			}
		}
	}
	if c.registered {
		clientSessions.unregister(c.session)
		c.registered = false
	}
	c.session.incrOpFails(nil, nil)
	c.session.flushOpStats(true)
	c.conn.Close()
}

// closeClient tears a client down, releases its buffered output and marks every
// in-flight request abandoned. Requests that already reached a backend keep
// their snapshot account until their reply (or the backend failure) releases it
// through BackendConn.setResponse, exactly like the legacy engine.
func (rt *reactor) closeClient(c *reactorClient, err error) {
	if c.closed {
		return
	}
	if c.slowInFlight {
		// A slow-path worker owns this session right now; tearing it down here
		// would race with it. Stop reading and finish once it completes.
		c.closePending = true
		if c.closeCause == nil {
			c.closeCause = err
		}
		c.closing = true
		rt.updateInterest(c)
		return
	}
	c.closed = true
	if err != nil {
		log.Infof("session [%p] closed: %s, error: %s", c.session, c.session, err)
	} else {
		log.Infof("session [%p] closed: %s, quit", c.session, c.session)
	}
	if c.registered {
		rt.poller.Del(c.conn)
		clientSessions.unregister(c.session)
		c.registered = false
	}
	c.conn.Close()

	delete(rt.clients, c.conn.fd)
	if c.orderIdx >= 0 && c.orderIdx < len(rt.order) && rt.order[c.orderIdx] == c {
		last := len(rt.order) - 1
		rt.order[c.orderIdx] = rt.order[last]
		rt.order[c.orderIdx].orderIdx = c.orderIdx
		rt.order = rt.order[:last]
	}
	c.orderIdx = -1
	c.dirty = false

	sess := c.session
	sess.broken.Set(true)
	sess.clearACLIdentity()
	for i := range c.deferred {
		rt.applyStat(c, c.deferred[i])
	}
	c.deferred = nil
	mask := len(c.slots) - 1
	for i := 0; i < c.count; i++ {
		s := &c.slots[(c.head+i)&mask]
		if r := s.req; r != nil {
			if s.state == slotReady {
				sess.incrOpFails(r, nil)
				releaseRequest(r)
			} else {
				r.abandoned.Store(true)
			}
		}
		*s = pendingSlot{}
	}
	c.count, c.head, c.tail = 0, 0, 0
	c.out, c.outOff = nil, 0
	c.in, c.inOff = nil, 0
	c.readyBytes = 0
	sess.flushOpStats(true)
}

func (rt *reactor) sweep() {
	if rt.now.Before(rt.sweepAt) {
		return
	}
	rt.sweepAt = rt.now.Add(reactorSweepPeriod)

	var recvTimeout = rt.config.SessionRecvTimeout.Duration()
	var backendTimeout = rt.config.BackendRecvTimeout.Duration()
	var stale []*reactorBackend
	for i := 0; i < len(rt.order); {
		c := rt.order[i]
		if c.closed {
			i++
			continue
		}
		if len(c.out)-c.outOff > 0 && !c.blockedSince.IsZero() && c.sendTimeout > 0 &&
			rt.now.Sub(c.blockedSince) >= c.sendTimeout {
			rt.closeClient(c, errReactorSlowClient)
			continue
		}
		if recvTimeout > 0 && rt.now.Sub(c.lastRead) >= recvTimeout {
			rt.closeClient(c, errReactorIdleClient)
			continue
		}
		i++
	}
	// The addresses a published routing snapshot still references. It is built
	// at most once per sweep and only when a backend may be reapable: the
	// steady state has nothing to reap, so the scan is not paid for.
	var live map[string]struct{}
	for _, be := range rt.backends {
		if be.closed {
			continue
		}
		// Reap a backend the topology no longer references. The published slot
		// snapshots are the only way a request can still reach it, and the fill
		// that removed it drained every such request before it released the
		// shared connection (Slot.blockAndWait), so nothing can arrive here any
		// more. Doing this for conn == nil too is what stops an unreachable old
		// backend from re-dialling every retryDelay forever.
		if be.conn == nil || be.idle() {
			if live == nil {
				live = rt.liveBackendAddrs()
			}
			if _, ok := live[be.key.addr]; !ok {
				rt.dropBackend(be, nil, true)
				continue
			}
		}
		if be.conn == nil {
			if !be.dialing && !rt.now.Before(be.nextDial) {
				rt.dialBackend(be)
			} else if !be.dialing && be.outstanding() > 0 {
				// Only while parked in the retry backoff: the next dial attempt
				// can be up to retryDelay (5s) away and nothing else can drain
				// these requests before it, so fail them now to release their
				// routing-snapshot accounts and keep Slot.blockAndWait from
				// stalling behind a dead backend. A dial that is actually in
				// flight must NOT be pre-empted here -- a healthy first connect
				// that happens to span a sweep tick would otherwise have its
				// first request killed; if that dial fails, onDial already
				// fails the queued requests immediately.
				rt.failBackendRequests(be, errors.New("backend conn is waiting for a reconnect"))
			}
			continue
		}
		if be.outstanding() == 0 && len(be.out)-be.outOff == 0 &&
			rt.now.Sub(be.lastActivity) >= reactorIdleBackendTimeout {
			stale = append(stale, be)
			continue
		}
		if backendTimeout > 0 && be.outstanding() > 0 &&
			rt.now.Sub(be.lastActivity) >= backendTimeout {
			rt.dropBackend(be, errors.New("backend recv timeout"), true)
		}
	}
	for _, be := range stale {
		rt.dropBackend(be, nil, false)
	}
}

// liveBackendAddrs returns every address a published routing snapshot still
// references as its primary or migration source. A reactor backend whose
// address is missing from the set can never receive another request, so sweep
// may reap it even while it is stuck in dial backoff. Replica groups are not
// considered: the reactor fast path only ever dials the primary connection of
// a slot, and a slot keeps a migration source retained for as long as the
// snapshot names it.
func (rt *reactor) liveBackendAddrs() map[string]struct{} {
	live := make(map[string]struct{}, len(rt.backends))
	if rt.router == nil {
		// No topology to consult: treat every own address as referenced and
		// leave reaping to the idle timeouts.
		for key := range rt.backends {
			live[key.addr] = struct{}{}
		}
		return live
	}
	for i := range rt.router.slots {
		st := rt.router.slots[i].state.Load()
		if st == nil {
			continue
		}
		if st.backendBC != nil {
			live[st.backendBC.addr] = struct{}{}
		}
		if st.migrateBC != nil {
			live[st.migrateBC.addr] = struct{}{}
		}
	}
	return live
}

// ---------------------------------------------------------------------------
// Client connection state and the pendingRing.
// ---------------------------------------------------------------------------

const (
	slotEmpty = iota
	slotInflight
	slotReady
)

// pendingSlot is one fixed slot of the client's FIFO in-flight ring. The
// request takes the tail slot when it is dispatched; the reply is written into
// that same slot by whichever backend produced it, and only a contiguous run of
// ready slots from the head may be appended to the client write buffer. This is
// what keeps one client connection strictly FIFO across several backends.
type pendingSlot struct {
	req   *Request
	out   []byte
	resp  *redis.Resp
	typ   redis.RespType
	state int
}

type reactorClient struct {
	rt         *reactor
	session    *Session
	conn       *reactorConn
	registered bool
	orderIdx   int

	in    []byte
	inOff int

	out    []byte
	outOff int

	slots []pendingSlot
	head  int
	tail  int
	count int

	ringMax int
	// ringCap is the current physical capacity of slots. It is always a power
	// of two so the wrap is a mask, and never larger than nextPowerOfTwo of
	// session_max_pipeline. Slot indices handed to backends/slow jobs are the
	// absolute values of head/tail, never physical positions, so growing the
	// backing array can never move a live slot.
	ringCap        int
	writeHighWater int

	ringPaused   bool
	writePaused  bool
	slowInFlight bool
	closing      bool
	closed       bool
	parked       bool
	dispatching  bool
	dirty        bool

	// closePending remembers a close that had to wait for an in-flight slow-path
	// job: the job mutates session state, so the session may only be torn down
	// after it completes.
	closePending bool
	closeCause   error

	// deferred holds the per-reply accounting (session stats and the mirror
	// hook) that could not run while a slow-path job was mutating the session.
	deferred []deferredStat

	readyBytes   int
	lastRead     time.Time
	blockedSince time.Time
	sendTimeout  time.Duration
	recvTimeout  time.Duration

	interest struct{ read, write bool }

	frameDecoder *redis.FrameDecoder
}

func newReactorClient(rt *reactor, sess *Session, conn *reactorConn) *reactorClient {
	cfg := rt.config
	ringMax := max(1, cfg.SessionMaxPipeline)
	ringCap := nextPowerOfTwo(ringMax)
	high := max(reactorDefaultWriteHighWater, cfg.SessionSendBufsize.AsInt()*2)
	c := &reactorClient{
		rt: rt, session: sess, conn: conn,
		orderIdx:       -1,
		ringMax:        ringMax,
		ringCap:        ringCap,
		writeHighWater: high,
		sendTimeout:    cfg.SessionSendTimeout.Duration(),
		recvTimeout:    cfg.SessionRecvTimeout.Duration(),
		lastRead:       time.Now(),
	}
	// Start small and grow on demand. Both values are powers of two, and the
	// physical capacity never exceeds ringCap.
	c.slots = make([]pendingSlot, min(32, ringCap))
	return c
}

// nextPowerOfTwo rounds n up to a power of two (at least 1).
func nextPowerOfTwo(n int) int {
	if n <= 1 {
		return 1
	}
	p := 1
	for p < n {
		p <<= 1
	}
	return p
}

// ringMask is the wrap mask of the current backing array. It is only valid
// because len(c.slots) is always a power of two (see growRing's assertion).
func (c *reactorClient) ringMask() int { return len(c.slots) - 1 }

// reserveSlot takes the next FIFO slot for a command. The returned index is the
// absolute sequence number (c.tail before the increment), not a physical
// position: everything that holds it (a backendPending, a slowJob) keeps a
// stable reference even if the backing array grows while the request is in
// flight. The physical position is always idx & ringMask().
//
// The ring grows on demand up to session_max_pipeline, so a client that never
// pipelines never pays for the whole ring.
func (c *reactorClient) reserveSlot(r *Request) int {
	if c.count >= len(c.slots) {
		c.growRing()
	}
	if c.count >= len(c.slots) {
		log.Panicf("reactor: pendingRing overflow: count=%d capacity=%d ringMax=%d", c.count, len(c.slots), c.ringMax)
	}
	idx := c.tail
	pos := idx & c.ringMask()
	if c.slots[pos].state != slotEmpty {
		log.Panicf("reactor: pendingRing slot %d (abs %d) reused while %d", pos, idx, c.slots[pos].state)
	}
	c.slots[pos] = pendingSlot{req: r, state: slotInflight}
	c.tail++
	c.count++
	return idx
}

// growRing doubles the backing array without moving any live slot. It copies
// every outstanding entry to the position its absolute index maps to under the
// new mask; head/tail and every stored slot index stay unchanged, so replies
// in flight from a backend or a slow-path worker still land in the right slot.
func (c *reactorClient) growRing() {
	if len(c.slots) >= c.ringCap {
		return
	}
	size := min(len(c.slots)*2, c.ringCap)
	if size <= len(c.slots) {
		return
	}
	if size&(size-1) != 0 {
		log.Panicf("reactor: pendingRing capacity %d is not a power of two", size)
	}
	oldMask, newMask := c.ringMask(), size-1
	next := make([]pendingSlot, size)
	for i := 0; i < c.count; i++ {
		abs := c.head + i
		next[abs&newMask] = c.slots[abs&oldMask]
	}
	c.slots = next
}

func (c *reactorClient) appendOutput(b []byte) {
	if len(b) == 0 {
		return
	}
	switch {
	case c.outOff > 0 && c.outOff == len(c.out):
		c.out = c.out[:0]
		c.outOff = 0
	case c.outOff > 4096 && c.outOff*2 >= len(c.out):
		copy(c.out, c.out[c.outOff:])
		c.out = c.out[:len(c.out)-c.outOff]
		c.outOff = 0
	}
	c.out = append(c.out, b...)
}

func (c *reactorClient) pendingOutput() int { return len(c.out) - c.outOff }

// level is the total buffered reply volume: bytes already in the write buffer
// plus replies parked in ready slots that are waiting for an earlier slot.
func (c *reactorClient) level() int { return c.pendingOutput() + c.readyBytes }
