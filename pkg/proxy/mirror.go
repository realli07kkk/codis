// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"context"
	stderrors "errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/utils/bufio2"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

// Mirror is the command-level, fire-and-forget shadow traffic transport
// described in doc/proxy_mirror_design_zh.md. It is not replication: replies
// are decoded and discarded, failures never reach the client session.
const (
	// mirrorPreEncodeThreshold is the wire size under which a command is
	// encoded once into a compact []byte before it enters the queue. Encoding
	// small payloads up front avoids pinning the 8 KiB slab a sub-512B bulk
	// value came from (see bufio2.sliceAlloc), which would otherwise let a
	// slow mirror amplify heap usage by hundreds of times.
	mirrorPreEncodeThreshold = 4096

	mirrorMaxOps       = 256
	mirrorOtherOp      = "<OTHER>"
	mirrorMaxLastError = 256

	// mirrorMaxConsecutiveFailures is the number of consecutive dial/handshake
	// failures after which a stale queue is actively drained. It lets a queue
	// survive a short blip while guaranteeing that writes older than a
	// prolonged outage are never replayed.
	mirrorMaxConsecutiveFailures = 3

	mirrorConnReadBuffer  = 128 * 1024
	mirrorConnWriteBuffer = 128 * 1024

	// mirrorFlushInterval is the FlushEncoder MaxInterval parity: buffered
	// commands are flushed after at most this long even when the pipeline
	// window is not full yet.
	mirrorFlushInterval = time.Millisecond

	mirrorBackoffMin = 50
	mirrorBackoffMax = 5000

	mirrorErrorLogInterval = 10 * time.Second
)

// errMirrorRoundWithoutProgress marks a round that died without the target
// ever answering, e.g. a target that closes right after accept or a black
// hole that accepts bytes and never replies.
var errMirrorRoundWithoutProgress = stderrors.New("mirror connection closed before any command was written")

// mirrorDeniedOps are never mirrored, regardless of mode. Session/control
// commands, Codis-only commands and internal debug commands would either
// corrupt the mirror connection (AUTH/SELECT), leak diagnostics, or hit
// commands kept out of opTable (blocking commands such as BLMOVE), whose
// blocking semantics would stall a mirror connection until the read timeout.
var mirrorDeniedOps = []string{
	"QUIT", "AUTH", "ACL", "SELECT", "CLIENT", "CLUSTER", "PING", "INFO",
	"ECHO", "COMMAND", "ROLE", "PUBSUB",
	"SLOTSMAPPING", "SLOTSINFO", "SLOTSSCAN", "SLOTSHASHKEY", "SLOTSRESTORE",
	"PFDEBUG", "PFSELFTEST",
	"BLMOVE", "BLMPOP", "BZPOPMIN", "BZPOPMAX", "BZMPOP", "WAIT", "WAITAOF",
}

// mirrorOpInfo is the immutable per-command mirror bookkeeping: where to count
// it and whether it is denied. The table is frozen once by initMirrorOpTables,
// so reading it needs neither a lock nor an allocation.
type mirrorOpInfo struct {
	id     int
	denied bool
}

var (
	mirrorKnownOps  []string
	mirrorKnownOpID map[string]*mirrorOpInfo
)

// initMirrorOpTables is called from opTable's init as soon as every command is
// registered. It sets FlagMirrorDeny on the denied known commands (so their
// decision is an O(1) bit test) and assigns every known command a stable slot
// in the sink's fixed counter array.
func initMirrorOpTables() {
	denied := make(map[string]struct{}, len(mirrorDeniedOps))
	for _, name := range mirrorDeniedOps {
		denied[name] = struct{}{}
	}

	mirrorKnownOps = make([]string, 0, len(opTable))
	for name := range opTable {
		mirrorKnownOps = append(mirrorKnownOps, name)
	}
	slices.Sort(mirrorKnownOps)

	mirrorKnownOpID = make(map[string]*mirrorOpInfo, len(mirrorKnownOps))
	for id, name := range mirrorKnownOps {
		_, isDenied := denied[name]
		if isDenied {
			info := opTable[name]
			info.Flag |= FlagMirrorDeny
			opTable[name] = info
		}
		mirrorKnownOpID[name] = &mirrorOpInfo{id: id, denied: isDenied}
	}
}

// mirrorDenied decides whether a command must be kept off the mirror.
//
// Known commands carry FlagMirrorDeny when they are denied, so a request that
// went through getOpInfo is decided by a single bit test. The table entry
// repeats the decision for requests built outside getOpInfo (tests, callers
// that copy flags by hand). Unknown commands live outside opTable, so they have
// no bit and fall back to the case-insensitive denylist scan.
func mirrorDenied(opstr string, flag OpFlag) (info *mirrorOpInfo, denied bool) {
	info = mirrorKnownOpID[opstr]
	if flag&FlagMirrorDeny != 0 || (info != nil && info.denied) {
		return info, true
	}
	if info == nil && mirrorDeniedUnknown(opstr) {
		return nil, true
	}
	return info, false
}

// mirrorDeniedUnknown reports whether an unknown command is on the denylist.
// It is cold: unknown commands are rare and never hot-path traffic.
func mirrorDeniedUnknown(opstr string) bool {
	for _, deny := range mirrorDeniedOps {
		if len(opstr) == len(deny) && strings.EqualFold(opstr, deny) {
			return true
		}
	}
	return false
}

type MirrorStats struct {
	Enabled       bool               `json:"enabled"`
	Addr          string             `json:"addr"`
	Mode          string             `json:"mode"`
	Trigger       string             `json:"trigger"`
	Queued        int64              `json:"queued"`
	QueuedBytes   int64              `json:"queued_bytes"`
	Inflight      int64              `json:"inflight"`
	Commands      int64              `json:"commands"`
	Written       int64              `json:"written"`
	Replies       int64              `json:"replies"`
	RedisErrors   int64              `json:"redis_errors"`
	Dropped       int64              `json:"dropped"`
	Lost          int64              `json:"lost"`
	ConnectErrors int64              `json:"connect_errors"`
	Reconnects    int64              `json:"reconnects"`
	LastError     string             `json:"last_error,omitempty"`
	LastErrorAt   string             `json:"last_error_at,omitempty"` // RFC3339
	Conns         []*MirrorConnStats `json:"conns,omitempty"`
	Cmd           []*MirrorOpStats   `json:"cmd,omitempty"`
}

type MirrorConnStats struct {
	DB       int32  `json:"db"`
	State    string `json:"state"` // "connecting" | "connected" | "disconnected"
	Queued   int64  `json:"queued"`
	Inflight int64  `json:"inflight"`
}

type MirrorOpStats struct {
	OpStr string `json:"opstr"`
	Calls int64  `json:"calls"`
}

// Visible reports whether the mirror block should appear in stats output. It
// is false only when the mirror is disabled and has never seen activity, so
// the existing JSON shape is unchanged for configurations without a mirror.
func (s *MirrorStats) Visible() bool {
	if s == nil {
		return false
	}
	return s.Enabled || s.Commands != 0 || s.Dropped != 0 || s.Lost != 0 || s.ConnectErrors != 0
}

// mirrorEntry is one queued command. Exactly one of raw/multi is set: raw
// holds a pre-encoded compact RESP payload for small commands, multi holds a
// shallow copy of the original argv slice for large ones (the pump encodes it
// later). size is the amount charged against the process-wide byte budget.
type mirrorEntry struct {
	opstr string
	raw   []byte
	multi []*redis.Resp
	size  int64
}

const (
	mirrorStateDisconnected int32 = iota
	mirrorStateConnecting
	mirrorStateConnected
)

func mirrorStateString(v int32) string {
	switch v {
	case mirrorStateConnecting:
		return "connecting"
	case mirrorStateConnected:
		return "connected"
	default:
		return "disconnected"
	}
}

type mirrorSink struct {
	enabled bool

	addr     string
	username string
	password string
	mode     string
	trigger  string

	queueSize   int
	maxBytes    int64
	maxPipeline int
	dialTimeout time.Duration
	ioTimeout   time.Duration
	pingPeriod  time.Duration
	dbCount     int32

	// dialFunc optionally overrides the TCP dial used by connect. Production
	// leaves it nil (net.Dialer); tests wrap the returned socket to observe
	// the deadline syscalls of a live mirror connection.
	dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

	ctx    context.Context
	cancel context.CancelFunc
	done   <-chan struct{}

	conns   []atomic.Pointer[mirrorConn]
	initMu  sync.Mutex
	lifeMu  sync.RWMutex
	closed  atomic.Bool
	closeOK sync.Once
	closeCh chan struct{}
	wg      sync.WaitGroup

	commands      atomic.Int64
	written       atomic.Int64
	replies       atomic.Int64
	redisErrors   atomic.Int64
	dropped       atomic.Int64
	lost          atomic.Int64
	connectErrors atomic.Int64
	reconnects    atomic.Int64
	queuedBytes   atomic.Int64

	// Known commands increment one fixed counter each, so the hot path never
	// takes opMu. opmap only holds unknown command names and "<OTHER>".
	opKnown []atomic.Int64
	opMu    sync.Mutex
	opmap   map[string]*atomic.Int64

	errMu     sync.Mutex
	lastErr   string
	lastErrAt time.Time

	addrMu   sync.Mutex
	seenAddr map[string]bool
}

// newMirrorSink builds the sink without dialing anything. The connection for
// db 0 is started by Start; other databases are created lazily on first use.
func newMirrorSink(config *Config) *mirrorSink {
	ctx, cancel := context.WithCancel(context.Background())
	m := &mirrorSink{
		ctx:     ctx,
		cancel:  cancel,
		done:    ctx.Done(),
		closeCh: make(chan struct{}),
		opKnown: make([]atomic.Int64, len(mirrorKnownOps)),
		opmap:   make(map[string]*atomic.Int64),
	}
	if config == nil {
		return m
	}
	m.addr = config.MirrorAddr
	m.username = config.MirrorUsername
	m.password = config.MirrorPassword
	m.mode = config.MirrorMode
	m.trigger = config.MirrorTrigger
	m.queueSize = config.MirrorQueueSize
	m.maxBytes = config.MirrorQueueMaxBytes.Int64()
	m.maxPipeline = config.MirrorMaxPipeline
	m.dialTimeout = config.MirrorDialTimeout.Duration()
	m.ioTimeout = config.MirrorIOTimeout.Duration()
	m.pingPeriod = config.MirrorPingPeriod.Duration()
	m.dbCount = config.BackendNumberDatabases

	if !config.MirrorEnabled {
		return m
	}
	m.enabled = true

	if m.queueSize < 1 {
		m.queueSize = 1
	}
	if m.maxBytes <= 0 {
		m.maxBytes = 64 << 20
	}
	if m.maxPipeline < 1 {
		m.maxPipeline = 1
	}
	if m.dialTimeout <= 0 {
		m.dialTimeout = 2 * time.Second
	}
	if m.ioTimeout <= 0 {
		m.ioTimeout = 5 * time.Second
	}
	if m.pingPeriod < 0 {
		m.pingPeriod = 0
	}
	if m.dbCount < 1 {
		m.dbCount = 1
	}
	m.conns = make([]atomic.Pointer[mirrorConn], int(m.dbCount))
	return m
}

func (m *mirrorSink) Enabled() bool {
	return m != nil && m.enabled
}

// Start begins the db-0 connection loop. It is a no-op when disabled or after
// Close and safe to call more than once.
func (m *mirrorSink) Start() {
	if m == nil || !m.enabled {
		return
	}
	m.lifeMu.RLock()
	defer m.lifeMu.RUnlock()
	if !m.closed.Load() {
		m.getConn(0)
	}
}

// Close stops the sink. It is idempotent, closes idle sockets so blocked reads
// wake up immediately, waits for every pump/reader goroutine and drains the
// remaining queues so the global byte budget returns to zero.
func (m *mirrorSink) Close() {
	if m == nil {
		return
	}
	m.closeOK.Do(func() {
		m.lifeMu.Lock()
		m.closed.Store(true)
		m.cancel()
		m.lifeMu.Unlock()

		conns := m.snapshotConns()
		for _, mc := range conns {
			mc.closeConn()
		}
		m.wg.Wait()
		for _, mc := range conns {
			m.drainQueue(mc)
		}
		close(m.closeCh)
	})
	<-m.closeCh
}

// Submit forwards one request to the mirror. It never blocks the caller and
// never panics. Filtering (denylist then mode) is done here so callers only
// hand over requests that were genuinely forwarded to a backend.
func (m *mirrorSink) Submit(r *Request) {
	if m == nil || !m.enabled || r == nil {
		return
	}
	opInfo, denied := mirrorDenied(r.OpStr, r.OpFlag)
	if denied {
		return
	}
	if m.mode != MirrorModeAll && r.OpFlag.IsReadOnly() {
		return
	}
	multi := r.Multi
	if len(multi) == 0 {
		return
	}
	for _, x := range multi {
		if x == nil {
			m.dropped.Add(1)
			return
		}
	}

	m.lifeMu.RLock()
	defer m.lifeMu.RUnlock()
	if m.closed.Load() {
		m.dropped.Add(1)
		return
	}

	db := r.Database
	if db < 0 || db >= m.dbCount {
		m.dropped.Add(1)
		return
	}

	est := mirrorEstimateSize(multi)
	if est <= 0 {
		m.dropped.Add(1)
		return
	}
	// Pre-check against the budget so an oversized command is rejected before
	// even the small pre-encoding allocation happens.
	if est > m.maxBytes || m.queuedBytes.Load()+est > m.maxBytes {
		m.dropped.Add(1)
		return
	}

	var entry *mirrorEntry
	if est <= mirrorPreEncodeThreshold {
		raw, err := mirrorEncodeSmall(multi, est)
		if err != nil {
			m.dropped.Add(1)
			return
		}
		entry = &mirrorEntry{opstr: r.OpStr, raw: raw, size: int64(len(raw))}
	} else {
		entry = &mirrorEntry{
			opstr: r.OpStr,
			multi: append([]*redis.Resp(nil), multi...),
			size:  est,
		}
	}
	if m.queuedBytes.Add(entry.size) > m.maxBytes {
		m.queuedBytes.Add(-entry.size)
		m.dropped.Add(1)
		return
	}

	mc := m.getConn(db)
	if mc == nil {
		m.queuedBytes.Add(-entry.size)
		m.dropped.Add(1)
		return
	}
	select {
	case mc.queue <- entry:
		m.commands.Add(1)
		m.recordOp(r.OpStr, opInfo)
	default:
		m.queuedBytes.Add(-entry.size)
		m.dropped.Add(1)
	}
}

func (m *mirrorSink) isDone() bool {
	select {
	case <-m.done:
		return true
	default:
		return false
	}
}

// getConn returns the connection for db, creating and starting it on first use.
func (m *mirrorSink) getConn(db int32) *mirrorConn {
	if m.conns == nil {
		return nil
	}
	if p := m.conns[db].Load(); p != nil {
		return p
	}
	m.initMu.Lock()
	defer m.initMu.Unlock()
	if p := m.conns[db].Load(); p != nil {
		return p
	}
	mc := &mirrorConn{sink: m, db: db, queue: make(chan *mirrorEntry, m.queueSize)}
	mc.state.Store(mirrorStateDisconnected)
	m.conns[db].Store(mc)
	if m.closed.Load() || m.isDone() {
		return mc
	}
	m.wg.Add(1)
	go mc.pump()
	return mc
}

func (m *mirrorSink) snapshotConns() []*mirrorConn {
	m.initMu.Lock()
	defer m.initMu.Unlock()
	out := make([]*mirrorConn, 0, len(m.conns))
	for i := range m.conns {
		if mc := m.conns[i].Load(); mc != nil {
			out = append(out, mc)
		}
	}
	return out
}

func (m *mirrorSink) drainQueue(mc *mirrorConn) {
	if p := mc.pending.Swap(nil); p != nil {
		// A parked entry still holds its byte budget: the pump only releases
		// it once the command is written or dropped.
		m.queuedBytes.Add(-p.size)
		m.dropped.Add(1)
	}
	for {
		select {
		case e := <-mc.queue:
			m.queuedBytes.Add(-e.size)
			m.dropped.Add(1)
		default:
			return
		}
	}
}

// recordOp bumps the per-command mirror counter. Known commands have a fixed
// slot (opInfo) and are counted with one atomic add and no lock; only unknown
// command names take opMu and the historical mirrorMaxOps cap.
func (m *mirrorSink) recordOp(opstr string, opInfo *mirrorOpInfo) {
	if opstr == "" {
		opstr = mirrorOtherOp
	}
	if opInfo != nil {
		m.opKnown[opInfo.id].Add(1)
		return
	}
	m.opMu.Lock()
	defer m.opMu.Unlock()
	if c := m.opmap[opstr]; c != nil {
		c.Add(1)
		return
	}
	if opstr != mirrorOtherOp {
		realOps := m.knownOpsUsed() + len(m.opmap)
		if _, ok := m.opmap[mirrorOtherOp]; ok {
			realOps--
		}
		if realOps >= mirrorMaxOps {
			opstr = mirrorOtherOp
		}
	}
	c := m.opmap[opstr]
	if c == nil {
		c = new(atomic.Int64)
		m.opmap[opstr] = c
	}
	c.Add(1)
}

// knownOpsUsed counts the fixed slots that have been touched. It is only
// consulted by the unknown-command slow path so the mirrorMaxOps cap keeps its
// historical meaning (known and unknown names share the same budget).
func (m *mirrorSink) knownOpsUsed() int {
	used := 0
	for i := range m.opKnown {
		if m.opKnown[i].Load() > 0 {
			used++
		}
	}
	return used
}

func (m *mirrorSink) noteError(mc *mirrorConn, err error) {
	if err == nil {
		return
	}
	msg := mirrorTruncate(err.Error())
	m.errMu.Lock()
	m.lastErr = msg
	m.lastErrAt = time.Now()
	m.errMu.Unlock()
	if mc != nil {
		mc.logError(err)
	}
}

// noteBackendAddr logs a warning once per backend address that equals
// MirrorAddr, so a misconfigured slot pointing at the mirror target is visible
// without flooding the log on every slot update.
func (m *mirrorSink) noteBackendAddr(addr string) {
	if m == nil || !m.enabled || addr == "" || m.addr == "" || addr != m.addr {
		return
	}
	m.addrMu.Lock()
	if m.seenAddr == nil {
		m.seenAddr = make(map[string]bool)
	}
	first := !m.seenAddr[addr]
	m.seenAddr[addr] = true
	m.addrMu.Unlock()
	if first {
		log.Warnf("mirror target %s is also a backend address; mirroring to it will amplify writes", addr)
	}
}

// Stats snapshots the mirror counters. Cmd is filled only when includeCmds is
// true, to keep the 1s metrics payload small.
func (m *mirrorSink) Stats(includeCmds bool) *MirrorStats {
	if m == nil {
		return nil
	}
	s := &MirrorStats{
		Enabled:       m.enabled,
		Addr:          m.addr,
		Mode:          m.mode,
		Trigger:       m.trigger,
		Commands:      m.commands.Load(),
		Written:       m.written.Load(),
		Replies:       m.replies.Load(),
		RedisErrors:   m.redisErrors.Load(),
		Dropped:       m.dropped.Load(),
		Lost:          m.lost.Load(),
		ConnectErrors: m.connectErrors.Load(),
		Reconnects:    m.reconnects.Load(),
		QueuedBytes:   m.queuedBytes.Load(),
	}
	m.errMu.Lock()
	s.LastError = m.lastErr
	if !m.lastErrAt.IsZero() {
		s.LastErrorAt = m.lastErrAt.Format(time.RFC3339)
	}
	m.errMu.Unlock()

	for _, mc := range m.snapshotConns() {
		queued := int64(len(mc.queue))
		if mc.pending.Load() != nil {
			queued++
		}
		inflight := mc.inflight.Load()
		s.Queued += queued
		s.Inflight += inflight
		s.Conns = append(s.Conns, &MirrorConnStats{
			DB:       mc.db,
			State:    mirrorStateString(mc.state.Load()),
			Queued:   queued,
			Inflight: inflight,
		})
	}
	if includeCmds {
		for id, opstr := range mirrorKnownOps {
			if calls := m.opKnown[id].Load(); calls > 0 {
				s.Cmd = append(s.Cmd, &MirrorOpStats{OpStr: opstr, Calls: calls})
			}
		}
		m.opMu.Lock()
		for opstr, c := range m.opmap {
			s.Cmd = append(s.Cmd, &MirrorOpStats{OpStr: opstr, Calls: c.Load()})
		}
		m.opMu.Unlock()
		slices.SortFunc(s.Cmd, func(a, b *MirrorOpStats) int {
			return strings.Compare(a.OpStr, b.OpStr)
		})
	}
	return s
}

// ResetStats clears cumulative counters and the per-command map. Queue depth,
// queued bytes, in-flight count and connection state are preserved.
func (m *mirrorSink) ResetStats() {
	if m == nil {
		return
	}
	m.commands.Store(0)
	m.written.Store(0)
	m.replies.Store(0)
	m.redisErrors.Store(0)
	m.dropped.Store(0)
	m.lost.Store(0)
	m.connectErrors.Store(0)
	m.reconnects.Store(0)
	for i := range m.opKnown {
		m.opKnown[i].Store(0)
	}
	m.opMu.Lock()
	m.opmap = make(map[string]*atomic.Int64)
	m.opMu.Unlock()
}

// mirrorConn owns one pipelined connection for one database.
type mirrorConn struct {
	sink  *mirrorSink
	db    int32
	queue chan *mirrorEntry

	state    atomic.Int32
	inflight atomic.Int64

	connMu sync.Mutex
	sock   net.Conn

	// progress records whether the target ever answered on the current
	// connection (a handshake reply or any command/keepalive reply). A round
	// that dies without a single reply is not a real session: buffered writes
	// into a socket the peer already closed still "succeed" locally, so
	// "something was written" is not evidence that the target is alive.
	progress atomic.Bool

	// pending holds the entry that was dequeued but could not get an
	// in-flight token before the round died. Only the pump goroutine changes
	// it; it is replayed as the head of the next round to preserve FIFO order.
	pending atomic.Pointer[mirrorEntry]

	// readDeadline/writeDeadline are the lazy deadlines of the current socket,
	// one state per side. connect replaces them for every new socket (the
	// state is per socket) before the pump starts using them; the write side
	// is only touched by the pump and the read side only by the reader, which
	// round starts after connect returns.
	readDeadline  *redis.SocketDeadline
	writeDeadline *redis.SocketDeadline

	lastLogAt atomic.Int64
}

func (mc *mirrorConn) bindSock(sock net.Conn) {
	mc.connMu.Lock()
	mc.sock = sock
	mc.connMu.Unlock()
}

func (mc *mirrorConn) closeConn() {
	mc.connMu.Lock()
	sock := mc.sock
	mc.sock = nil
	mc.connMu.Unlock()
	if sock != nil {
		_ = sock.Close()
	}
}

func (mc *mirrorConn) logError(err error) {
	now := time.Now().UnixNano()
	prev := mc.lastLogAt.Load()
	if now-prev < int64(mirrorErrorLogInterval) {
		return
	}
	if mc.lastLogAt.CompareAndSwap(prev, now) {
		log.WarnErrorf(err, "mirror db %d error", mc.db)
	}
}

func (mc *mirrorConn) pump() {
	m := mc.sink
	defer m.wg.Done()

	var backoff = &DelayExp2{Min: mirrorBackoffMin, Max: mirrorBackoffMax, Unit: time.Millisecond}
	consecutive := 0
	connectedOnce := false

	for {
		if m.isDone() {
			return
		}
		mc.progress.Store(false)
		sock, bw, enc, dec, err := mc.connect()
		if err != nil {
			if m.isDone() {
				return
			}
			m.connectErrors.Add(1)
			m.noteError(mc, err)
			consecutive++
			if consecutive >= mirrorMaxConsecutiveFailures {
				// Long outage: never replay stale writes once the target
				// recovers, and release their byte budget immediately.
				m.drainQueue(mc)
			}
			if !mc.sleep(backoff) {
				return
			}
			continue
		}
		if sock == nil {
			// connect observed the sink closing between dial and handshake.
			return
		}
		if connectedOnce {
			m.reconnects.Add(1)
		}
		connectedOnce = true
		mc.state.Store(mirrorStateConnected)

		graceful := mc.round(sock, bw, enc, dec)
		mc.state.Store(mirrorStateDisconnected)
		if graceful || m.isDone() {
			return
		}
		if mc.progress.Load() {
			// The target answered at least once on this connection, so it was
			// a real session: a later failure is a new incident, not a dead
			// target.
			consecutive = 0
			backoff.Reset()
		} else {
			// The connection died without a single reply: close-on-accept, a
			// black hole, or a target that never completes a round trip.
			// Buffered writes into such a socket still succeed locally, so
			// treat the round like a connect failure: the backoff keeps
			// growing and a stale queue is eventually drained instead of
			// hot-looping at the 50ms floor.
			// The precise cause (read timeout, EOF, flush error) was already
			// recorded by whoever ended the round; do not overwrite last_error
			// with this coarse classification.
			log.Debugf("mirror db %d: %s", mc.db, errMirrorRoundWithoutProgress)
			consecutive++
			if consecutive >= mirrorMaxConsecutiveFailures {
				m.drainQueue(mc)
			}
		}
		if !mc.sleep(backoff) {
			return
		}
	}
}

func (mc *mirrorConn) sleep(backoff *DelayExp2) bool {
	d := time.Duration(backoff.NextValue()) * backoff.Unit
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-mc.sink.done:
		return false
	}
}

// connect dials, performs the RESP2 AUTH/SELECT handshake and returns the
// socket together with the writer/encoder and decoder used for the command
// stream. The dial is bound to the sink context so Close interrupts it
// immediately instead of waiting for mirror_dial_timeout.
func (mc *mirrorConn) connect() (net.Conn, *bufio2.Writer, *redis.Encoder, *redis.Decoder, error) {
	m := mc.sink
	mc.state.Store(mirrorStateConnecting)

	dialer := &net.Dialer{Timeout: m.dialTimeout}
	dial := m.dialFunc
	if dial == nil {
		dial = dialer.DialContext
	}
	sock, err := dial(m.ctx, "tcp", m.addr)
	if err != nil {
		mc.state.Store(mirrorStateDisconnected)
		return nil, nil, nil, nil, err
	}
	mc.bindSock(sock)
	// A deadline state belongs to one socket: replace both sides before the
	// handshake installs the first deadline.
	mc.readDeadline = redis.NewSocketReadDeadline(m.ioTimeout)
	mc.writeDeadline = redis.NewSocketWriteDeadline(m.ioTimeout)

	bw := bufio2.NewWriterSize(sock, mirrorConnWriteBuffer)
	enc := redis.NewEncoderBuffer(bw)
	dec := redis.NewDecoderSize(sock, mirrorConnReadBuffer)
	if err := mc.handshake(sock, enc, bw, dec); err != nil {
		sock.Close()
		mc.state.Store(mirrorStateDisconnected)
		return nil, nil, nil, nil, err
	}
	if m.isDone() {
		sock.Close()
		mc.state.Store(mirrorStateDisconnected)
		return nil, nil, nil, nil, nil
	}
	return sock, bw, enc, dec, nil
}

// handshake issues AUTH (username+password or password-only) and SELECT (only
// for db > 0) on the freshly dialed connection. RESP2 only: HELLO is never sent.
//
// AUTH and SELECT are written as two independent commands: a single multi-bulk
// carrying both is a malformed AUTH that every real server rejects with
// "wrong number of arguments for 'auth' command".
func (mc *mirrorConn) handshake(sock net.Conn, enc *redis.Encoder, bw *bufio2.Writer, dec *redis.Decoder) error {
	m := mc.sink

	var commands [][]*redis.Resp
	if m.username != "" {
		commands = append(commands, []*redis.Resp{
			redis.NewBulkBytes([]byte("AUTH")),
			redis.NewBulkBytes([]byte(m.username)),
			redis.NewBulkBytes([]byte(m.password)),
		})
	} else if m.password != "" {
		commands = append(commands, []*redis.Resp{
			redis.NewBulkBytes([]byte("AUTH")),
			redis.NewBulkBytes([]byte(m.password)),
		})
	}
	if mc.db > 0 {
		commands = append(commands, []*redis.Resp{
			redis.NewBulkBytes([]byte("SELECT")),
			redis.NewBulkBytes(strconv.AppendInt(nil, int64(mc.db), 10)),
		})
	}
	if len(commands) == 0 {
		return nil
	}
	// The handshake uses the same lazy deadlines as the command stream, so a
	// connection never installs more than one deadline per side per second.
	if err := mc.writeDeadline.Refresh(sock); err != nil {
		return err
	}
	for _, multi := range commands {
		if err := enc.EncodeMultiBulk(multi, false); err != nil {
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	for range commands {
		if err := mc.readDeadline.Refresh(sock); err != nil {
			return err
		}
		r, err := dec.Decode()
		if err != nil {
			return err
		}
		mc.progress.Store(true)
		if r.IsError() {
			return fmt.Errorf("mirror handshake rejected: %s", mirrorTruncate(string(r.Value)))
		}
	}
	return nil
}

// round runs one connected session. It returns true when the sink is closing
// (graceful); whether the round made progress is reported through
// mc.progress, which the reader and the handshake set when the target answers.
// Every exit path closes the socket, waits for the reader and drains the token
// channel, so the pump and reader can never deadlock each other.
func (mc *mirrorConn) round(sock net.Conn, bw *bufio2.Writer, enc *redis.Encoder, dec *redis.Decoder) (graceful bool) {
	m := mc.sink
	defer mc.closeConn()

	tokens := make(chan bool, m.maxPipeline)
	roundDone := make(chan struct{})
	readerDone := make(chan struct{})

	// Mirror sockets follow the same lazy deadline discipline as the session
	// and backend connections (M3-P1): a deadline is installed at most once
	// per wall-clock second instead of once per flush and once per reply. The
	// state lives on the mirrorConn and connect creates a fresh pair per
	// socket. The effective bound is unchanged: an operation never gets a
	// deadline later than now+ioTimeout, and at most one second earlier.
	// ioTimeout == 0 still installs no deadline.
	readDeadline, writeDeadline := mc.readDeadline, mc.writeDeadline

	var roundOnce sync.Once
	signalRoundDone := func() {
		roundOnce.Do(func() { close(roundDone) })
	}

	var readerWG sync.WaitGroup
	readerWG.Add(1)
	go mc.reader(sock, dec, readDeadline, tokens, roundDone, readerDone, &readerWG)

	maxBuffered := m.maxPipeline / 2
	if maxBuffered < 1 {
		maxBuffered = 1
	}

	var (
		nBuffered     int
		bufferedBytes int
	)
	// The write deadline only matters when bytes actually reach the socket, so
	// it is armed for an explicit flush and for a write large enough to make
	// bufio2 flush internally. Small pipelined commands therefore no longer
	// pay a SetWriteDeadline per command, and the lazy refresh below caps the
	// syscall at one per second per connection.
	armWriteDeadline := func() error {
		return writeDeadline.Refresh(sock)
	}
	flush := func() bool {
		if nBuffered == 0 {
			return true
		}
		if err := armWriteDeadline(); err != nil {
			m.noteError(mc, err)
			return false
		}
		if err := bw.Flush(); err != nil {
			m.noteError(mc, err)
			return false
		}
		nBuffered, bufferedBytes = 0, 0
		return true
	}

	// FlushEncoder parity: buffered commands are flushed after at most
	// mirrorFlushInterval even when the pipeline window is not full.
	var flushTimer *time.Timer
	var flushC <-chan time.Time
	defer func() {
		if flushTimer != nil {
			flushTimer.Stop()
		}
	}()
	armFlushTimer := func() {
		if flushTimer == nil {
			flushTimer = time.NewTimer(mirrorFlushInterval)
		} else {
			resetMirrorTimer(flushTimer, mirrorFlushInterval)
		}
		flushC = flushTimer.C
	}

	var pingTimer *time.Timer
	var pingC <-chan time.Time
	if m.pingPeriod > 0 {
		pingTimer = time.NewTimer(m.pingPeriod)
		pingC = pingTimer.C
		defer pingTimer.Stop()
	}

	end := func(graceful bool) bool {
		signalRoundDone()
		mc.closeConn()
		readerWG.Wait()
		mc.drainTokens(tokens)
		return graceful
	}

	for {
		var e *mirrorEntry
		if p := mc.pending.Load(); p != nil {
			mc.pending.Store(nil)
			e = p
		}
		if e == nil {
			select {
			case <-m.done:
				return end(true)
			case <-readerDone:
				return end(false)
			case <-flushC:
				flushC = nil
				if !flush() {
					return end(false)
				}
				continue
			case <-pingC:
				if !mc.acquireToken(tokens, false, roundDone, readerDone, m.done) {
					return end(false)
				}
				if err := armWriteDeadline(); err != nil {
					m.noteError(mc, err)
					return end(false)
				}
				if err := enc.EncodeMultiBulk(mirrorPingMulti, false); err != nil {
					m.noteError(mc, err)
					return end(false)
				}
				nBuffered++
				if !flush() {
					return end(false)
				}
				resetMirrorTimer(pingTimer, m.pingPeriod)
				continue
			case e = <-mc.queue:
			}
		}

		// Reserve the counters before the token is handed to the reader: the
		// reader may consume the token and fail immediately, and it must never
		// decrement an in-flight count that was not incremented yet.
		m.written.Add(1)
		mc.inflight.Add(1)
		if !mc.acquireToken(tokens, true, roundDone, readerDone, m.done) {
			// The round is ending before the command reached the wire. Roll
			// the reservation back and keep the entry as the head of the next
			// round: its byte budget stays charged, so queued and queued_bytes
			// never disagree while the pump backs off.
			m.written.Add(-1)
			mc.inflight.Add(-1)
			mc.pending.Store(e)
			return end(false)
		}
		m.queuedBytes.Add(-e.size)

		if bufferedBytes+int(e.size) > mirrorConnWriteBuffer {
			if err := armWriteDeadline(); err != nil {
				m.noteError(mc, err)
				return end(false)
			}
		}
		var err error
		if e.raw != nil {
			_, err = bw.Write(e.raw)
		} else {
			err = enc.EncodeMultiBulk(e.multi, false)
		}
		if err != nil {
			m.noteError(mc, err)
			return end(false)
		}
		nBuffered++
		bufferedBytes += int(e.size)
		if nBuffered >= maxBuffered || len(mc.queue) == 0 {
			if !flush() {
				return end(false)
			}
			flushC = nil
		} else {
			armFlushTimer()
		}
		resetMirrorTimer(pingTimer, m.pingPeriod)
	}
}

// acquireToken reserves one in-flight slot. Every blocking send in the pump
// also waits on the reader-done and sink-done signals, so a dead reader can
// never wedge the pump.
func (mc *mirrorConn) acquireToken(tokens chan bool, isCmd bool, roundDone, readerDone <-chan struct{}, sinkDone <-chan struct{}) bool {
	select {
	case tokens <- isCmd:
		return true
	case <-roundDone:
		return false
	case <-readerDone:
		return false
	case <-sinkDone:
		return false
	}
}

// reader decodes and discards replies in FIFO order. The token stream tells it
// whether the next reply belongs to a mirrored command or to an idle keepalive
// PING, so PING replies never pollute Commands/Written/Replies.
func (mc *mirrorConn) reader(sock net.Conn, dec *redis.Decoder, readDeadline *redis.SocketDeadline, tokens chan bool, roundDone, readerDone chan struct{}, wg *sync.WaitGroup) {
	m := mc.sink
	defer wg.Done()
	defer close(readerDone)
	defer mc.closeConn()

	for {
		select {
		case isCmd := <-tokens:
			if err := readDeadline.Refresh(sock); err != nil {
				if isCmd {
					m.lost.Add(1)
					mc.inflight.Add(-1)
				}
				m.noteError(mc, err)
				return
			}
			reply, err := dec.Decode()
			if err != nil {
				if isCmd {
					m.lost.Add(1)
					mc.inflight.Add(-1)
				}
				m.noteError(mc, err)
				return
			}
			mc.progress.Store(true)
			if isCmd {
				m.replies.Add(1)
				mc.inflight.Add(-1)
				if reply.IsError() {
					m.redisErrors.Add(1)
					m.noteError(mc, fmt.Errorf("mirror redis error: %s", mirrorTruncate(string(reply.Value))))
				}
			}
		case <-roundDone:
			return
		case <-m.done:
			return
		}
	}
}

func (mc *mirrorConn) drainTokens(tokens chan bool) {
	m := mc.sink
	for {
		select {
		case isCmd := <-tokens:
			if isCmd {
				m.lost.Add(1)
				mc.inflight.Add(-1)
			}
		default:
			return
		}
	}
}

var mirrorPingMulti = []*redis.Resp{redis.NewBulkBytes([]byte("PING"))}

func resetMirrorTimer(t *time.Timer, d time.Duration) {
	if t == nil {
		return
	}
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
	t.Reset(d)
}

// mirrorEstimateSize returns an upper-bound estimate of the RESP encoding of a
// command array without allocating:
//
//	*<n>\r\n                 = 1 + digits(n) + 2
//	+<s>\r\n, -<s>\r\n, :<n> = 1 + len(value) + 2
//	$<n>\r\n<data>\r\n       = 1 + digits(n) + 2 + len(value) + 2 (nil => $-1\r\n)
//	*<n>...                  = recursive array header plus elements
func mirrorEstimateSize(multi []*redis.Resp) int64 {
	n := int64(1 + mirrorDigits(len(multi)) + 2)
	for _, r := range multi {
		n += mirrorRespSize(r)
	}
	return n
}

func mirrorRespSize(r *redis.Resp) int64 {
	if r == nil {
		return 5 // $-1\r\n
	}
	switch r.Type {
	case redis.TypeString, redis.TypeError, redis.TypeInt:
		return int64(1 + len(r.Value) + 2)
	case redis.TypeBulkBytes:
		if r.Value == nil {
			return 5
		}
		return int64(1 + mirrorDigits(len(r.Value)) + 2 + len(r.Value) + 2)
	case redis.TypeArray:
		n := int64(1 + mirrorDigits(len(r.Array)) + 2)
		for _, x := range r.Array {
			n += mirrorRespSize(x)
		}
		return n
	default:
		return 1
	}
}

func mirrorDigits(n int) int {
	if n < 0 {
		n = -n
	}
	d := 1
	for n >= 10 {
		n /= 10
		d++
	}
	return d
}

// mirrorEncodeSmall encodes a command straight into a pre-sized []byte. It
// deliberately avoids redis.NewEncoder, whose bufio2 writer would allocate and
// immediately discard an 8 KiB buffer for every mirrored command on the
// session hot path.
func mirrorEncodeSmall(multi []*redis.Resp, sizeHint int64) ([]byte, error) {
	capacity := 64
	if sizeHint > 0 {
		capacity = int(sizeHint)
	}
	buf := make([]byte, 0, capacity)
	buf = append(buf, '*')
	buf = strconv.AppendInt(buf, int64(len(multi)), 10)
	buf = append(buf, '\r', '\n')
	for _, r := range multi {
		var err error
		buf, err = mirrorAppendResp(buf, r)
		if err != nil {
			return nil, err
		}
	}
	return buf, nil
}

// mirrorAppendResp appends the RESP2 encoding of r, matching redis.Encoder.
func mirrorAppendResp(buf []byte, r *redis.Resp) ([]byte, error) {
	if r == nil {
		return append(buf, '$', '-', '1', '\r', '\n'), nil
	}
	switch r.Type {
	case redis.TypeString, redis.TypeError, redis.TypeInt:
		buf = append(buf, byte(r.Type))
		buf = append(buf, r.Value...)
		return append(buf, '\r', '\n'), nil
	case redis.TypeBulkBytes:
		buf = append(buf, '$')
		if r.Value == nil {
			return append(buf, '-', '1', '\r', '\n'), nil
		}
		buf = strconv.AppendInt(buf, int64(len(r.Value)), 10)
		buf = append(buf, '\r', '\n')
		buf = append(buf, r.Value...)
		return append(buf, '\r', '\n'), nil
	case redis.TypeArray:
		buf = append(buf, '*')
		if r.Array == nil {
			return append(buf, '-', '1', '\r', '\n'), nil
		}
		buf = strconv.AppendInt(buf, int64(len(r.Array)), 10)
		buf = append(buf, '\r', '\n')
		for _, x := range r.Array {
			var err error
			buf, err = mirrorAppendResp(buf, x)
			if err != nil {
				return nil, err
			}
		}
		return buf, nil
	default:
		return nil, fmt.Errorf("bad resp type %s", r.Type)
	}
}

func mirrorTruncate(s string) string {
	if len(s) <= mirrorMaxLastError {
		return s
	}
	return s[:mirrorMaxLastError]
}

// mirrorForwarded is called by Session.handleRequest once a command passed
// every local check and was really dispatched to a backend, so locally
// rejected commands (bad arity, blocked stream reads, slots that are not
// ready) are never mirrored. With mirror_trigger = "dispatch" the command is
// submitted right away; with "success" it is only marked, and
// mirrorResponded submits it after the client got its reply.
func (s *Router) mirrorForwarded(r *Request) {
	if s == nil || s.mirror == nil || !s.mirror.Enabled() || r == nil {
		return
	}
	switch s.config.MirrorTrigger {
	case MirrorTriggerDispatch:
		s.mirror.Submit(r)
	case MirrorTriggerSuccess:
		r.mirrorEligible = true
	}
}

// mirrorResponded is called by Session.loopWriter after the reply was encoded
// and flushed to the client. Only a non-error reply is mirrored, so a command
// the primary rejected (NOPERM, WRONGTYPE, OOM, ...) never reaches the mirror
// target and the client observes no added latency.
func (s *Router) mirrorResponded(r *Request, resp *redis.Resp) {
	if s == nil || s.mirror == nil || r == nil || !r.mirrorEligible {
		return
	}
	r.mirrorEligible = false
	if resp == nil || resp.IsError() {
		return
	}
	s.mirror.Submit(r)
}
