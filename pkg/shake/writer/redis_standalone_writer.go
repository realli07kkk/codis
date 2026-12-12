package writer

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/client/proto"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
)

const (
	// DefaultWriterParallel is the default number of ordered write connections
	// per target shard (K5).
	DefaultWriterParallel = 4
	// MaxWriterParallel bounds the configurable parallelism.
	MaxWriterParallel = 16

	// flushBytesThreshold and flushEntriesThreshold are the accumulated write
	// buffer limits that trigger an immediate Flush of a lane.
	flushBytesThreshold   = 64 * 1024
	flushEntriesThreshold = 256

	// flushFallbackInterval is the safety net of the smart flush: a partial
	// batch that reaches neither threshold is flushed after this delay.
	flushFallbackInterval = time.Millisecond
)

type RedisWriterOptions struct {
	Cluster   bool                   `mapstructure:"cluster" default:"false"`
	Address   string                 `mapstructure:"address" default:""`
	Username  string                 `mapstructure:"username" default:""`
	Password  string                 `mapstructure:"password" default:""`
	Tls       bool                   `mapstructure:"tls" default:"false"`
	TlsConfig client.TlsConfig       `mapstructure:"tls_config" default:"{}"`
	Sentinel  client.SentinelOptions `mapstructure:"sentinel"`

	// OffReply is kept for compatibility with existing configuration only. It
	// is deliberately ignored: CLIENT REPLY OFF loses target-side write errors
	// and made Close() skip the exit drain, so the writer always verifies every
	// reply and always drains on close (K5).
	OffReply bool `mapstructure:"off_reply" default:"false"`

	// WriterParallel is the number of ordered write connections per target
	// shard (K5, 1..16, default 4). Single-key commands are routed to a fixed
	// lane by hash(key) % WriterParallel, so a key keeps a strict FIFO order.
	WriterParallel int `mapstructure:"writer_parallel" default:"4"`
}

type redisStandaloneWriterStat struct {
	Name              string `json:"name"`
	UnansweredBytes   int64  `json:"unanswered_bytes"`
	UnansweredEntries int64  `json:"unanswered_entries"`
	PendingEntries    int64  `json:"pending_entries"`
}

// pendingReply is one write handed to the target whose reply has not been read
// yet. The serialized size travels with the slot instead of living on the
// shared *entry.Entry: a key-less entry (the periodic keep-alive PING, FLUSHALL
// of empty_db_before_sync) is broadcast to every target shard, so several lanes
// hold the same Entry pointer at once. Storing the size on the Entry made
// processWrite, WriteTo and the reply goroutines race on it.
type pendingReply struct {
	entry   *entry.Entry
	size    int64
	confirm chan any
}

// writerLane is one connection of a target shard. A lane owns its connection,
// its write goroutine and its reply goroutine, so commands on it are written
// and acknowledged strictly in the order the lane received them.
type writerLane struct {
	name        string
	client      *client.Redis
	rateLimiter *shardRateLimiter

	ch          chan *entry.Entry
	chWaitReply chan pendingReply

	// pending counts entries handed to the lane (by the dispatcher or by the
	// lane's own SELECT) whose reply is still outstanding. A barrier waits for
	// it to reach zero, i.e. for the target to have executed every one of them.
	pending int64
	// unansweredBytes/Entries are the same counters as before K5, now kept per
	// connection: the query-buffer backpressure limit applies to one connection.
	unansweredBytes   int64
	unansweredEntries int64

	// bpMu guards the condition variable used for query-buffer backpressure and
	// for the barrier's idle wait. The counters above are atomics so Status can
	// read them without contending with the write path.
	bpMu   sync.Mutex
	bpCond *sync.Cond

	// db is this connection's currently selected database (lane goroutine only).
	db int

	// pendingBytes/pendingEntries are the commands sitting in the connection's
	// write buffer since the last flush (lane goroutine only).
	pendingBytes   int64
	pendingEntries int

	// flushCount counts real Flush calls, for the smart-flush tests and the V7
	// measurements.
	flushCount int64

	writeWg sync.WaitGroup
	replyWg sync.WaitGroup
}

func newWriterLane(name string, conn *client.Redis) *writerLane {
	l := &writerLane{
		name:        name,
		client:      conn,
		ch:          make(chan *entry.Entry, config.Opt.Advanced.PipelineCountLimit),
		chWaitReply: make(chan pendingReply, config.Opt.Advanced.PipelineCountLimit*2),
	}
	l.bpCond = sync.NewCond(&l.bpMu)
	return l
}

// enqueue hands one entry to the lane. pending is bumped while holding bpMu so
// a concurrent waitIdle can never miss the new work.
func (l *writerLane) enqueue(e *entry.Entry) {
	l.bpMu.Lock()
	atomic.AddInt64(&l.pending, 1)
	l.bpMu.Unlock()
	l.ch <- e
}

// waitIdle blocks until every entry handed to the lane has been acknowledged by
// the target. It is the second half of a barrier: once it returns, the target
// has executed everything the lane was given.
func (l *writerLane) waitIdle() {
	l.bpMu.Lock()
	for atomic.LoadInt64(&l.pending) > 0 {
		l.bpCond.Wait()
	}
	l.bpMu.Unlock()
}

// flush writes the lane's buffered commands to the socket and counts the call.
func (l *writerLane) flush() {
	if l.pendingEntries == 0 {
		return
	}
	l.client.Flush()
	l.pendingBytes = 0
	l.pendingEntries = 0
	atomic.AddInt64(&l.flushCount, 1)
}

// shouldFlush implements the smart flush: flush as soon as the queue runs dry,
// and immediately when the 64KiB / 256 entry thresholds are reached. Otherwise
// the caller arms the 1ms fallback timer.
func (l *writerLane) shouldFlush() bool {
	return len(l.ch) == 0 ||
		l.pendingBytes >= flushBytesThreshold ||
		l.pendingEntries >= flushEntriesThreshold
}

// expectReply registers the entry and its serialized size before its bytes are
// written, so the reply goroutine reads replies in exactly the order the lane
// sent them. The size travels in the reply slot because the entry itself may be
// shared by every target shard.
func (l *writerLane) expectReply(e *entry.Entry, size int64) {
	select {
	case l.chWaitReply <- pendingReply{entry: e, size: size}:
	default:
		l.flush()
		l.chWaitReply <- pendingReply{entry: e, size: size}
	}
	atomic.AddInt64(&l.unansweredBytes, size)
	atomic.AddInt64(&l.unansweredEntries, 1)
}

// waitForRoom applies the target_redis_client_max_querybuf_len backpressure to
// this connection. The old implementation polled with time.Sleep(1ms); the
// reply goroutine now signals a condition variable after every acknowledged
// reply, and this waits on it after flushing the pending bytes so replies can
// actually arrive.
func (l *writerLane) waitForRoom(size int64) {
	max := config.Opt.Advanced.TargetRedisClientMaxQuerybufLen
	l.bpMu.Lock()
	for {
		unanswered := atomic.LoadInt64(&l.unansweredBytes)
		if unanswered <= 0 || size+unanswered <= max {
			break
		}
		l.bpMu.Unlock()
		l.flush()
		l.bpMu.Lock()
		if unanswered = atomic.LoadInt64(&l.unansweredBytes); unanswered > 0 && size+unanswered > max {
			l.bpCond.Wait()
		}
	}
	l.bpMu.Unlock()
}

// 每条连接只有应答协程读取 socket。控制命令发送后等待对应应答，
// 避免 SELECT 失败时后面的写入落在旧库。当前条目本身仍计入 pending。
func (l *writerLane) confirmed(e *entry.Entry) any {
	l.flush()
	done := make(chan any, 1)
	l.chWaitReply <- pendingReply{entry: e, confirm: done}
	l.client.SendStringsNoFlush(e.Argv)
	l.client.Flush()
	atomic.AddInt64(&l.flushCount, 1)
	return <-done
}

func (l *writerLane) switchDbTo(db int) {
	reply := l.confirmed(&entry.Entry{CmdName: "SELECT", DbId: db, Argv: []string{"SELECT", strconv.Itoa(db)}})
	if reply != "OK" {
		log.Panicf("[%s] SELECT %d rejected", l.name, db)
	}
	l.db = db
}

// 整个事务占用同一连接。所有子命令在投递前已经完成过滤和路由检查。
func (l *writerLane) transaction(e *entry.Entry, rate *laneRate) {
	if l.confirmed(&entry.Entry{CmdName: "MULTI", Argv: []string{"MULTI"}}) != "OK" {
		log.Panicf("[%s] MULTI rejected", l.name)
	}
	for _, sub := range e.Transaction {
		rate.wait()
		if l.confirmed(sub) != "QUEUED" {
			log.Panicf("[%s] transaction command %s rejected", l.name, sub.CmdName)
		}
	}
	replies, ok := l.confirmed(&entry.Entry{CmdName: "EXEC", Argv: []string{"EXEC"}}).([]interface{})
	if !ok || len(replies) != len(e.Transaction) {
		log.Panicf("[%s] invalid EXEC reply", l.name)
	}
	for i, reply := range replies {
		if err, ok := reply.(error); ok {
			log.Panicf("[%s] EXEC failed at command %d (%s): %v", l.name, i, e.Transaction[i].CmdName, err)
		}
	}
	l.finish(0, false)
	e.Acknowledge()
}

// debugSendCmd and debugReceiveReply wrap the two per-command debug log lines.
// Both format the command with e.String(), which joins the whole argv — for a
// RESTORE that is the entire binary payload. The level check must happen before
// the call so that argument is never built when debug logging is off.
func debugSendCmd(name string, e *entry.Entry) {
	if !log.IsDebugEnabled() {
		return
	}
	log.Debugf("[%s] send cmd. cmd=[%s]", name, e.String())
}

func debugReceiveReply(name string, reply interface{}, e *entry.Entry) {
	if !log.IsDebugEnabled() {
		return
	}
	log.Debugf("[%s] receive reply. reply=[%v], cmd=[%s]", name, reply, e.String())
}

// stopTimer stops t and discards a value that may already be pending.
func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

func (l *writerLane) processWrite(ctx context.Context) {
	defer l.writeWg.Done()

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	var fallback <-chan time.Time

	rate := laneRate{limiter: l.rateLimiter}

	// ctxDone disables the cancellation case after the first signal. A
	// cancelled context must not discard queued writes before the graceful
	// drain, but it must also not busy-spin: if the case stayed enabled the
	// select would fire on the already-closed channel forever. Disabling it
	// leaves the lane blocked on ch / the fallback timer until Close closes
	// ch, which is both the graceful-drain and the zero-CPU path.
	ctxDone := ctx.Done()
	for {
		select {
		case <-ctxDone:
			ctxDone = nil
		case <-fallback:
			l.flush()
			fallback = nil
		case e, ok := <-l.ch:
			if !ok {
				l.flush()
				close(l.chWaitReply)
				return
			}
			if !e.KeepAlive && l.db != e.DbId {
				l.switchDbTo(e.DbId)
			}
			if len(e.Transaction) != 0 {
				l.transaction(e, &rate)
				continue
			}
			// The serialized size is needed before the bytes are written (the
			// query-buffer backpressure and expectReply both use it), so compute
			// it from the exact size formula instead of allocating via Serialize.
			// It stays a local: a key-less entry is the same *Entry in every
			// target shard, so storing it on the Entry races (see pendingReply).
			size := int64(proto.StringSliceSize(e.Argv))
			// Wait only while the target has in-flight bytes; otherwise a single
			// oversized entry would spin forever (processReply can't drain what
			// it never gets).
			l.waitForRoom(size)
			if size > config.Opt.Advanced.TargetRedisClientMaxQuerybufLen {
				key := ""
				if len(e.Keys) > 0 {
					key = e.Keys[0]
				}
				log.Warnf("[%s] entry serialized size=%d exceeds target_redis_client_max_querybuf_len=%d, sending anyway. cmd=[%s] key=[%s]",
					l.name, size, config.Opt.Advanced.TargetRedisClientMaxQuerybufLen, e.CmdName, key)
			}
			if !e.KeepAlive {
				rate.wait()
			}
			debugSendCmd(l.name, e)
			l.expectReply(e, size)
			// K4 zero-copy path: encode the argv directly into the connection's
			// bufio.Writer. The wire bytes are identical to Serialize() +
			// SendBytesBuff(), but there is no intermediate []byte allocation.
			n, err := e.WriteTo(l.client.ProtoWriter())
			if err != nil {
				log.Panicf("[%s] write entry failed. error=[%v]", l.name, err)
			}
			l.pendingBytes += n
			l.pendingEntries++
			if l.shouldFlush() {
				l.flush()
				if fallback != nil {
					stopTimer(timer)
					fallback = nil
				}
			} else if fallback == nil {
				timer.Reset(flushFallbackInterval)
				fallback = timer.C
			}
		}
	}
}

func (l *writerLane) processReply() {
	defer l.replyWg.Done()
	for pr := range l.chWaitReply {
		e := pr.entry
		reply, err := l.client.Receive()
		debugReceiveReply(l.name, reply, e)

		if pr.confirm != nil {
			if err != nil {
				log.Panicf("[%s] %s failed in db %d: %v", l.name, e.CmdName, e.DbId, err)
			}
			pr.confirm <- reply
			continue
		}
		if err != nil && !errors.Is(err, proto.Nil) {
			// 只允许显式 skip 的全量 RESTORE 跳过冲突，增量冲突必须失败。
			if !e.Snapshot || !strings.EqualFold(e.CmdName, "RESTORE") ||
				config.Opt.Advanced.RDBRestoreCommandBehavior != "skip" || !strings.HasPrefix(err.Error(), "BUSYKEY ") {
				log.Panicf("[%s] receive reply failed. cmd=[%s] db=%d, error=[%v]", l.name, e.CmdName, e.DbId, err)
			}
		}
		l.finish(pr.size, true)
		e.Acknowledge()
	}
}

func (l *writerLane) finish(size int64, counted bool) {
	l.bpMu.Lock()
	if counted {
		atomic.AddInt64(&l.unansweredBytes, -size)
		atomic.AddInt64(&l.unansweredEntries, -1)
	}
	atomic.AddInt64(&l.pending, -1)
	l.bpCond.Broadcast()
	l.bpMu.Unlock()
}

type redisStandaloneWriter struct {
	lanes    []*writerLane
	limiter  *shardRateLimiter
	parallel int

	ch chan *entry.Entry
	// dispatchWg tracks the routing goroutine; every lane tracks its own write
	// and reply goroutines.
	dispatchWg      sync.WaitGroup
	dispatchPending atomic.Int64

	// keepAliveSeq is the round-robin cursor of the keep-alive PING over the
	// lanes. Only the dispatcher goroutine (processWrite) touches it, so it
	// needs no lock.
	keepAliveSeq int

	// Name is immutable after construction; the counters reported by Status are
	// summed from the lanes.
	stat redisStandaloneWriterStat
}

func normalizeWriterParallel(n int) int {
	switch {
	case n <= 0:
		return DefaultWriterParallel
	case n > MaxWriterParallel:
		return MaxWriterParallel
	default:
		return n
	}
}

func NewRedisStandaloneWriter(ctx context.Context, opts *RedisWriterOptions) Writer {
	rw := new(redisStandaloneWriter)
	rw.stat.Name = "writer_" + strings.Replace(opts.Address, ":", "_", -1)
	rw.parallel = normalizeWriterParallel(opts.WriterParallel)
	if opts.OffReply {
		log.Warnf("[%s] off_reply is ignored: the writer always verifies target replies and always drains on close", rw.stat.Name)
	}
	// One limiter per target shard, shared by every lane: the operator's QPS cap
	// is never multiplied by the connection count.
	rw.limiter = newShardRateLimiter(config.Opt.Advanced.TargetRedisMaxQPS)
	for i := 0; i < rw.parallel; i++ {
		conn := client.NewRedisClient(ctx, opts.Address, opts.Username, opts.Password, opts.Tls, opts.TlsConfig, false)
		lane := newWriterLane(rw.stat.Name, conn)
		lane.rateLimiter = rw.limiter
		rw.lanes = append(rw.lanes, lane)
	}
	rw.ch = make(chan *entry.Entry, config.Opt.Advanced.PipelineCountLimit)
	return rw
}

// Close stops routing, then waits for every lane to flush its buffer and for
// every in-flight reply to be received before returning. No write is dropped
// and no reply is left unverified. The lane connections are closed afterwards,
// so a one-shot task does not leak its target sockets.
func (w *redisStandaloneWriter) Close() {
	close(w.ch)
	w.dispatchWg.Wait()
	for _, l := range w.lanes {
		l.writeWg.Wait()
		l.replyWg.Wait()
	}
	for _, l := range w.lanes {
		if l.client != nil {
			l.client.Close()
		}
	}
}

func (w *redisStandaloneWriter) StartWrite(ctx context.Context) chan *entry.Entry {
	log.Infof("set target redis max qps to %d", config.Opt.Advanced.TargetRedisMaxQPS)
	if w.parallel > 1 {
		log.Infof("[%s] writer parallel = %d", w.stat.Name, w.parallel)
	}
	w.dispatchWg.Add(1)
	go w.processWrite(ctx)
	for _, l := range w.lanes {
		l.writeWg.Add(1)
		go l.processWrite(ctx)
		l.replyWg.Add(1)
		go l.processReply()
	}
	return w.ch
}

func (w *redisStandaloneWriter) Write(e *entry.Entry) {
	w.dispatchPending.Add(1)
	w.ch <- e
}

// laneIndex maps a key to its write lane. Every command that touches the key
// uses the same lane, which is what makes single-key order strict.
func laneIndex(key string, lanes int) int {
	const (
		offset64 = 14695981039346656037
		prime64  = 1099511628211
	)
	var h uint64 = offset64
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= prime64
	}
	return int(h % uint64(lanes))
}

// route returns the lane an entry must use, or nil when the entry is a barrier
// boundary: a command without keys (FLUSHALL / FLUSHDB / SWAPDB / SCRIPT ...),
// or a multi-key command whose keys hash to different lanes (MSET / DEL /
// RENAME ...).
func (w *redisStandaloneWriter) route(e *entry.Entry) *writerLane {
	if len(e.Transaction) != 0 || len(e.Keys) == 0 {
		return nil
	}
	idx := laneIndex(e.Keys[0], len(w.lanes))
	for _, key := range e.Keys[1:] {
		if laneIndex(key, len(w.lanes)) != idx {
			return nil
		}
	}
	return w.lanes[idx]
}

// drain waits until every lane of the target shard has been flushed and every
// in-flight reply has been received.
func (w *redisStandaloneWriter) drain() {
	for _, l := range w.lanes {
		l.waitIdle()
	}
}

// processWrite is the dispatcher: it preserves the order of the inbound channel
// by routing single-lane commands straight to their lane, and by turning every
// boundary into a full barrier (drain all lanes, then execute the boundary
// command and wait for its reply before routing anything else).
func (w *redisStandaloneWriter) processWrite(ctx context.Context) {
	defer w.dispatchWg.Done()
	for e := range w.ch {
		if e.Barrier {
			// Barrier class 4: the RDB -> AOF phase boundary. No command to
			// send, only the guarantee that the whole snapshot is applied
			// before the incremental replay starts.
			w.drain()
			e.Acknowledge()
			w.dispatchPending.Add(-1)
			continue
		}
		if e.KeepAlive {
			// The periodic keep-alive PING carries no data, so it must not take
			// the global-command barrier (which would drain every lane once per
			// second). It is round-robined over the lanes so every connection is
			// kept warm: routing it to lanes[0] only left lanes[1..] idle, and a
			// target timeout / idle proxy closed them, so the next write on such
			// a lane failed with EOF and killed the worker. Ordering is
			// unaffected: the PING has no keys and no observable effect, and each
			// lane still writes its own entries in FIFO order.
			w.lanes[w.keepAliveSeq].enqueue(e)
			w.dispatchPending.Add(-1)
			w.keepAliveSeq++
			if w.keepAliveSeq == len(w.lanes) {
				w.keepAliveSeq = 0
			}
			continue
		}
		lane := w.route(e)
		if lane != nil {
			lane.enqueue(e)
			w.dispatchPending.Add(-1)
			continue
		}
		// Barrier class 1 and 2: key-less global commands, and multi-key
		// commands whose keys would otherwise be split across lanes.
		w.drain()
		lane = w.lanes[0]
		lane.enqueue(e)
		w.dispatchPending.Add(-1)
		lane.waitIdle()
	}
	for _, l := range w.lanes {
		close(l.ch)
	}
}

func (w *redisStandaloneWriter) statCounters() (bytes, entries int64) {
	for _, l := range w.lanes {
		bytes += atomic.LoadInt64(&l.unansweredBytes)
		entries += atomic.LoadInt64(&l.unansweredEntries)
	}
	return bytes, entries
}

// flushCount returns the total number of Flush calls across the lanes.
func (w *redisStandaloneWriter) flushCount() int64 {
	var n int64
	for _, l := range w.lanes {
		n += atomic.LoadInt64(&l.flushCount)
	}
	return n
}

// 先读分发计数，再读各连接，转交期间允许保守地多计一次。
func (w *redisStandaloneWriter) pendingEntries() int64 {
	n := max(int64(len(w.ch)), w.dispatchPending.Load())
	for _, l := range w.lanes {
		n += atomic.LoadInt64(&l.pending)
	}
	return n
}

func (w *redisStandaloneWriter) Status() interface{} {
	bytes, entries := w.statCounters()
	return redisStandaloneWriterStat{
		Name:              w.stat.Name,
		UnansweredBytes:   bytes,
		UnansweredEntries: entries,
		PendingEntries:    w.pendingEntries(),
	}
}

func (w *redisStandaloneWriter) StatusString() string {
	_, entries := w.statCounters()
	return fmt.Sprintf("[%s]: unanswered_entries=%d", w.stat.Name, entries)
}

func (w *redisStandaloneWriter) StatusConsistent() bool {
	bytes, entries := w.statCounters()
	return bytes == 0 && entries == 0 && w.pendingEntries() == 0
}
