package reader

import (
	"context"
	"errors"
	"fmt"
	"math/bits"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/client/proto"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
	"github.com/CodisLabs/codis/pkg/shake/rdb/types"
	"github.com/CodisLabs/codis/pkg/shake/utils"
)

// K2 defaults. The SCAN reader used to ask for one key per cursor round trip and
// buffered the keys it had not dumped yet in a chan interface{} preallocated for
// 100,000,000 keys (~1.6 GB per shard); both are replaced below.
const (
	// DefaultScanCount is the SCAN COUNT hint: one cursor round trip returns a
	// whole batch of keys instead of a single one.
	DefaultScanCount = 2000
	// DefaultScanQueueSize bounds the dump queue. 65536 dbKey slots cost about
	// 1.6 MB, versus ~1.6 GB for the legacy chan interface{} with capacity
	// 100,000,000.
	DefaultScanQueueSize = 65536
	// DefaultScanDumpParallel is the number of connections that issue DUMP/PTTL
	// in parallel.
	DefaultScanDumpParallel = 4
	// MaxScanDumpParallel caps ScanReaderOptions.DumpParallel.
	MaxScanDumpParallel = 16
	// scanDumpBatchSize is the number of queued keys one dump connection sends
	// before flushing, i.e. one write syscall per 128..256 keys instead of two
	// per key.
	scanDumpBatchSize = 256
	// scanPingDB marks a queue item that only asks a dump connection to PING.
	// Real database ids are >= 0, so it can never collide with a key.
	scanPingDB = -1
)

type ScanReaderOptions struct {
	QueueBytes        int64
	PreferAbsoluteTTL bool
	Cluster           bool             `mapstructure:"cluster" default:"false"`
	Address           string           `mapstructure:"address" default:""`
	Username          string           `mapstructure:"username" default:""`
	Password          string           `mapstructure:"password" default:""`
	Tls               bool             `mapstructure:"tls" default:"false"`
	TlsConfig         client.TlsConfig `mapstructure:"tls_config" default:"{}"`
	Scan              bool             `mapstructure:"scan" default:"true"`
	KSN               bool             `mapstructure:"ksn" default:"false"`
	DBS               []int            `mapstructure:"dbs"`
	ReadOnly          bool
	PreferReplica     bool `mapstructure:"prefer_replica" default:"false"`
	// Count is the SCAN COUNT hint. It defaults to DefaultScanCount (2000).
	Count int `mapstructure:"count" default:"2000"`
	// QueueSize bounds how many keys wait for DUMP. It defaults to
	// DefaultScanQueueSize (65536) and is the per-shard memory bound of the
	// reader.
	QueueSize int `mapstructure:"queue_size" default:"65536"`
	// DumpParallel is the number of DUMP/PTTL connections. It defaults to
	// DefaultScanDumpParallel (4) and is clamped to [1, MaxScanDumpParallel].
	DumpParallel    int      `mapstructure:"dump_parallel" default:"4"`
	SkipUnknownType []string `mapstructure:"skip_unknown_type" default:"[]"`
}

func (o *ScanReaderOptions) scanCount() int {
	if o.Count > 0 {
		return o.Count
	}
	return DefaultScanCount
}

func (o *ScanReaderOptions) queueSize() int {
	if o.QueueSize > 0 {
		return o.QueueSize
	}
	return DefaultScanQueueSize
}

func (o *ScanReaderOptions) dumpParallel() int {
	parallel := o.DumpParallel
	if parallel <= 0 {
		parallel = DefaultScanDumpParallel
	}
	if parallel > MaxScanDumpParallel {
		parallel = MaxScanDumpParallel
	}
	return parallel
}

// dbKey is one unit of dump work: a key of a database, or a ping marker when db
// is scanPingDB.
type dbKey struct {
	db  int
	key string
}

func (k dbKey) isPing() bool { return k.db == scanPingDB }

// dumpQueue is the bounded queue between scan()/subscribe() and the dump
// workers. Unlike the legacy utils.UniqueQueue it carries typed dbKey values
// (nothing is boxed into interface{}) and it has no bridging goroutine: the dump
// workers receive directly from the channel.
//
// dedup, when enabled, coalesces keys that are still waiting in the queue: an
// entry leaves the set as soon as a dump worker dequeues it, which is exactly
// the window of the legacy in-flight dedup. Because the set only holds queued
// items its size is bounded by the channel capacity, so it can no longer grow
// into gigabytes. K2 drops the set where it cannot change the outcome, i.e. for
// a pure SCAN reader whose RESTORE carries REPLACE (RESTORE ... REPLACE is
// idempotent, so re-dumping a key is harmless).
type dumpQueue struct {
	ch    chan dbKey
	dedup map[dbKey]struct{}
	mu    sync.Mutex
}

func newDumpQueue(size int, dedup bool) *dumpQueue {
	if size <= 0 {
		size = DefaultScanQueueSize
	}
	q := &dumpQueue{ch: make(chan dbKey, size)}
	if dedup {
		q.dedup = make(map[dbKey]struct{})
	}
	return q
}

// put enqueues one item, blocking while the queue is full. The producers are the
// SCAN loop and the KSN subscriber, so a full queue slows the read side down
// instead of growing the heap.
func (q *dumpQueue) put(item dbKey) {
	if q.dedup != nil {
		q.mu.Lock()
		if _, ok := q.dedup[item]; ok {
			q.mu.Unlock()
			return
		}
		q.dedup[item] = struct{}{}
		q.mu.Unlock()
	}
	q.ch <- item
}

// finish closes the queue. Only the producer that owns the last write may call
// it (scan(), or the KSN subscriber once scan() returned), exactly like the
// legacy Close.
func (q *dumpQueue) finish() { close(q.ch) }

// len is the number of items waiting for a dump worker.
func (q *dumpQueue) len() int { return len(q.ch) }

// dedupEnabled reports whether the queue coalesces in-flight keys.
func (q *dumpQueue) dedupEnabled() bool { return q.dedup != nil }

// nextBatch blocks until one item is available and then takes whatever else is
// already queued, up to scanDumpBatchSize items. open is false when the queue
// was closed while collecting; dst then still holds the items taken before the
// close and the caller must process them.
func (q *dumpQueue) nextBatch(dst []dbKey) (batch []dbKey, open bool) {
	dst = dst[:0]
	item, ok := <-q.ch
	if !ok {
		return dst, false
	}
	dst = append(dst, item)
	q.forget(item)
	for len(dst) < scanDumpBatchSize {
		select {
		case item, ok = <-q.ch:
			if !ok {
				return dst, false
			}
			dst = append(dst, item)
			q.forget(item)
		default:
			return dst, true
		}
	}
	return dst, true
}

// forget drops a drained key from the dedup set. It mirrors the legacy bridging
// goroutine, which deleted an item from its set when the item left the inner
// channel.
func (q *dumpQueue) forget(item dbKey) {
	if q.dedup == nil {
		return
	}
	q.mu.Lock()
	delete(q.dedup, item)
	q.mu.Unlock()
}

type scanStandaloneReaderStat struct {
	Name              string `json:"name"`
	DumpFinished      bool   `json:"dump_finished"`
	ScanFinished      bool   `json:"scan_finished"`
	ScanDbId          int    `json:"scan_dbId"`
	ScanCursor        uint64 `json:"scan_cursor"`
	ScanPercentByDbId string `json:"scan_percent"`
	NeedUpdateCount   int64  `json:"need_update_count"`
	// Dump pipeline counters. DumpConnections is fixed once the dump workers
	// start; DumpBatches/DumpFlushes count the flushed DUMP/PTTL batches, so
	// dump_keys/dump_flushes is the keys-per-write-syscall ratio K2 targets.
	DumpConnections int   `json:"dump_connections"`
	DumpBatches     int64 `json:"dump_batches"`
	DumpFlushes     int64 `json:"dump_flushes"`
	DumpKeys        int64 `json:"dump_keys"`
}

type scanStandaloneReader struct {
	budget        *entry.Budget
	ctx           context.Context
	dbs           []int
	opts          *ScanReaderOptions
	ch            chan *entry.Entry
	needDumpQueue *dumpQueue
	subWG         sync.WaitGroup
	scanWG        sync.WaitGroup
	// isValkey is written by dump() before the dump workers start and only read
	// by them afterwards.
	isValkey bool

	// stat is written by the scan() and dump() goroutines and read by the
	// status goroutine, so every access must hold statMu.
	statMu sync.Mutex
	stat   scanStandaloneReaderStat
}

// updateStat applies f to the reader stat while holding statMu.
func (r *scanStandaloneReader) updateStat(f func(*scanStandaloneReaderStat)) {
	r.statMu.Lock()
	f(&r.stat)
	r.statMu.Unlock()
}

// snapshotStat returns a consistent copy of the reader stat.
func (r *scanStandaloneReader) snapshotStat() scanStandaloneReaderStat {
	r.statMu.Lock()
	s := r.stat
	r.statMu.Unlock()
	return s
}

// usesRestoreReplace reports whether RESTORE carries REPLACE (restore_behavior =
// rewrite), which makes a repeated RESTORE of the same key harmless.
func usesRestoreReplace() bool {
	return config.Opt.Advanced.RDBRestoreCommandBehavior == "rewrite"
}

func NewScanStandaloneReader(ctx context.Context, opts *ScanReaderOptions) Reader {
	r := new(scanStandaloneReader)
	r.dbs = opts.DBS
	r.opts = opts
	r.budget = entry.NewBudget(opts.QueueBytes)
	r.ch = make(chan *entry.Entry, 1024)
	r.stat.Name = "reader_" + strings.Replace(opts.Address, ":", "_", -1)
	// KSN has to keep coalescing in-flight key events. A pure SCAN reader without
	// REPLACE keeps the (now bounded) dedup set too, because a duplicate key that
	// SCAN legitimately returns would otherwise make the target answer BUSYKEY and
	// abort restore_behavior = panic. With REPLACE the set cannot change the
	// outcome and is dropped.
	dedup := opts.KSN || !usesRestoreReplace()
	r.needDumpQueue = newDumpQueue(opts.queueSize(), dedup)
	log.Infof("[%s] scanStandaloneReader init finished. dbs=[%v], count=[%d], dump_parallel=[%d], queue_size=[%d], dedup=[%v]",
		r.stat.Name, r.dbs, opts.scanCount(), opts.dumpParallel(), opts.queueSize(), dedup)
	return r
}

func (r *scanStandaloneReader) StartRead(ctx context.Context) []chan *entry.Entry {
	r.ctx = ctx
	if r.opts.Scan {
		r.scanWG.Add(1)
	}
	if r.opts.KSN {
		r.subWG.Add(1)
		go r.subscribe()
		r.subWG.Wait()
	}
	if r.opts.Scan {
		go r.scan()
	}
	go r.dump()
	return []chan *entry.Entry{r.ch}
}

func (r *scanStandaloneReader) subscribe() {
	c := client.NewRedisClient(r.ctx, r.opts.Address, r.opts.Username, r.opts.Password, r.opts.Tls, r.opts.TlsConfig, r.opts.PreferReplica)
	log.Infof("[%s] scanStandaloneReader subscribe started. dbs=[%v]", r.stat.Name, r.dbs)
	if len(r.dbs) == 0 {
		c.Send("psubscribe", "__keyevent@*__:*")
		_, err := c.Receive()
		if err != nil {
			log.Panicf("%v", err)
		}
	} else {
		args := []interface{}{"psubscribe"}
		for _, db := range r.dbs {
			args = append(args, fmt.Sprintf("__keyevent@%v__:*", db))
		}
		c.Send(args...)
		for range r.dbs {
			_, err := c.Receive()
			if err != nil {
				log.Panicf("%v", err)
			}
		}
	}

	// wait
	r.subWG.Done()

	// PING keeps the subscription alive through gateways and proxies that drop silent flows.
	// Each PONG also makes a dump connection ping itself, which idles while no keys change.
	go func() {
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				c.Close() // unblocks Receive below
				return
			case <-ticker.C:
				c.Send("PING")
			}
		}
	}()

	regex := regexp.MustCompile(`\d+`)
	for {
		select {
		case <-r.ctx.Done():
			log.Infof("[%s] scanStandaloneReader subscribe finished.", r.stat.Name)
			r.scanWG.Wait() // scan keeps putting keys until it sees ctx.Done
			r.needDumpQueue.finish()
			return
		default:
			resp, err := c.Receive()
			if err != nil {
				if r.ctx.Err() != nil {
					continue // the connection was closed above on shutdown
				}
				log.Panicf("%v", err)
			}
			respSlice := resp.([]interface{})
			if len(respSlice) == 2 { // reply to PING: ["pong", ""]
				r.needDumpQueue.put(dbKey{db: scanPingDB})
				continue
			}
			key := respSlice[3].(string)
			dbId := regex.FindString(respSlice[2].(string))
			dbIdInt, err := strconv.Atoi(dbId)
			if err != nil {
				log.Panicf("%v", err)
			}
			// handle del action
			eventSlice := strings.Split(respSlice[2].(string), ":")
			if eventSlice[1] == "del" {
				e := entry.NewEntry()
				e.DbId = dbIdInt
				e.Argv = []string{"DEL", key}
				r.budget.Send(r.ch, e)
				continue
			}
			r.needDumpQueue.put(dbKey{db: dbIdInt, key: key})
		}
	}
}

func (r *scanStandaloneReader) scan() {
	defer r.scanWG.Done()
	c := client.NewRedisClient(r.ctx, r.opts.Address, r.opts.Username, r.opts.Password, r.opts.Tls, r.opts.TlsConfig, r.opts.PreferReplica)
	defer c.Close()
	dbs := r.dbs
	if len(r.dbs) == 0 {
		c.Send("info", "keyspace")
		info, err := c.Receive()
		if err != nil {
			log.Panicf("%v", err)
		}
		dbs = utils.ParseDBs(info.(string))
	}
	for _, dbId := range dbs {
		c.Send("SELECT", strconv.Itoa(dbId))
		reply, err := c.Receive()
		// Redis Cluster and some databases do not support SELECT.
		if dbId != 0 && (err != nil || reply != "OK") {
			log.Panicf("scanStandaloneReader select db failed. db=[%d], err=[%v], reply=[%v]", dbId, err, reply)
		}

		var cursor uint64 = 0
		count := r.opts.scanCount()
		for {
			select {
			case <-r.ctx.Done():
				log.Infof("[%s] scanStandaloneReader scan finished.", r.stat.Name)
				if !r.opts.KSN {
					r.needDumpQueue.finish()
				}
				return
			default:
			}

			var keys []string
			cursor, keys = c.Scan(cursor, count)
			for _, key := range keys {
				r.needDumpQueue.put(dbKey{db: dbId, key: key}) // pass value not pointer
			}

			// stat
			r.updateStat(func(s *scanStandaloneReaderStat) {
				s.ScanCursor = cursor
				s.ScanDbId = dbId
				s.ScanPercentByDbId = fmt.Sprintf("%.2f%%", float64(bits.Reverse64(cursor))/float64(^uint(0))*100)
			})

			if cursor == 0 {
				break
			}
		}
	}
	r.updateStat(func(s *scanStandaloneReaderStat) { s.ScanFinished = true })
	if !r.opts.KSN {
		r.needDumpQueue.finish()
	}
}

// dump starts the DUMP/PTTL workers. Each worker owns one connection and both
// writes and reads it, so a batch of keys never waits for another connection
// while every key is still restored exactly once.
func (r *scanStandaloneReader) dump() {
	parallel := r.opts.dumpParallel()
	conns := make([]*client.Redis, 0, parallel)
	for i := 0; i < parallel; i++ {
		conns = append(conns, client.NewRedisClient(r.ctx, r.opts.Address, r.opts.Username, r.opts.Password, r.opts.Tls, r.opts.TlsConfig, r.opts.PreferReplica))
	}
	// Support prefer_replica=true in both Cluster and Standalone mode
	if (r.opts.ReadOnly || r.opts.PreferReplica) && r.opts.Cluster {
		for _, c := range conns {
			c.Do("READONLY")
		}
		log.Infof("running dump() in read-only mode")
	}
	r.isValkey = conns[0].IsValkey()
	log.Infof("[%s] detected server type: %s", r.stat.Name, map[bool]string{true: "Valkey", false: "Redis"}[r.isValkey])
	r.updateStat(func(s *scanStandaloneReaderStat) { s.DumpConnections = len(conns) })

	var wg sync.WaitGroup
	for _, c := range conns {
		wg.Add(1)
		go func(c *client.Redis) {
			defer wg.Done()
			r.dumpWorker(c)
		}(c)
	}
	wg.Wait()
	for _, c := range conns {
		c.Close()
	}
	log.Infof("[%s] scanStandaloneReader dump finished.", r.stat.Name)
	r.updateStat(func(s *scanStandaloneReaderStat) { s.NeedUpdateCount = 0; s.DumpFinished = true })
	// The dump workers forward the restored entries themselves, so the output
	// channel is closed here instead of in the old restore() goroutine.
	close(r.ch)
	log.Infof("[%s] scanStandaloneReader restore finished.", r.stat.Name)
}

// dumpWorker takes batches from the queue, pipelines their DUMP/PTTL (and TYPE)
// commands into one flush, then reads the replies in the same order. A batch is
// flushed when it holds scanDumpBatchSize keys or when the queue ran empty.
func (r *scanStandaloneReader) dumpWorker(c *client.Redis) {
	sendDb, recvDb := 0, 0
	pending := make([]dbKey, 0, scanDumpBatchSize)
	argv := make([]string, 2)
	hasType := len(r.opts.SkipUnknownType) > 0
	ttlCommand := "PTTL"
	probeExpiry := r.opts.PreferAbsoluteTTL
	for {
		var open bool
		pending, open = r.needDumpQueue.nextBatch(pending)
		if len(pending) > 0 {
			// 每条连接用首个实际 key 探测一次。旧版本或 ACL 不支持时沿用 PTTL。
			if probeExpiry {
				for _, item := range pending {
					if item.isPing() {
						continue
					}
					c.Send("PEXPIRETIME", item.key)
					reply, err := c.Receive()
					if _, ok := reply.(int64); err == nil && ok {
						ttlCommand = "PEXPIRETIME"
					}
					probeExpiry = false
					break
				}
			}
			keys := int64(0)
			var sampledAt int64
			if ttlCommand == "PTTL" {
				sampledAt = time.Now().UnixMilli()
			}
			for _, item := range pending {
				if item.isPing() {
					c.SendNoFlush("PING")
					continue
				}
				if sendDb != item.db {
					c.SendNoFlush("SELECT", strconv.Itoa(item.db))
					sendDb = item.db
				}
				argv[0], argv[1] = "DUMP", item.key
				c.SendStringsNoFlush(argv)
				argv[0] = ttlCommand
				c.SendStringsNoFlush(argv)
				if hasType {
					argv[0] = "TYPE"
					c.SendStringsNoFlush(argv)
				}
				keys++
			}
			c.Flush()
			r.restoreBatch(c, pending, &recvDb, sampledAt)
			queued := r.needDumpQueue.len()
			r.updateStat(func(s *scanStandaloneReaderStat) {
				s.NeedUpdateCount = int64(queued)
				s.DumpBatches++
				s.DumpFlushes++
				s.DumpKeys += keys
			})
		}
		if !open {
			return
		}
	}
}

// sampledAt 为 0 表示收到源端绝对时间，否则以批次发出时间换算 PTTL。
func (r *scanStandaloneReader) restoreBatch(c *client.Redis, batch []dbKey, nowDbId *int, sampledAt int64) {
	for _, item := range batch {
		if item.isPing() {
			reply, err := c.Receive()
			if err != nil || reply != "PONG" {
				log.Panicf("scanStandaloneReader ping failed. reply=[%v], err=[%v]", reply, err)
			}
			continue
		}
		dbId := item.db
		key := item.key
		if *nowDbId != dbId {
			reply, err := c.Receive()
			if err != nil || reply != "OK" {
				log.Panicf("scanStandaloneReader select db failed. db=[%d]", dbId)
			}
			*nowDbId = dbId
		}
		iDump, err1 := c.Receive()
		iPttl, err2 := c.Receive()
		if len(r.opts.SkipUnknownType) > 0 {
			iType, err3 := c.Receive()
			if err3 != nil {
				log.Panicf("%v", err3)
			}
			typeStr := iType.(string)
			// type in SkipUnknownType
			skip := false
			for _, skipType := range r.opts.SkipUnknownType {
				if strings.EqualFold(typeStr, skipType) {
					skip = true
				}
			}
			if skip {
				log.Infof("skip restore key=[%s] type=[%s]", key, typeStr)
				continue
			}
		}
		if errors.Is(err1, proto.Nil) {
			continue // key not exist
		} else if err1 != nil {
			log.Panicf("%v", err1)
		} else if err2 != nil {
			log.Panicf("%v", err2)
		}
		dump := iDump.(string)
		ttl, ok := iPttl.(int64)
		if !ok || ttl < -2 {
			log.Panicf("invalid key expiry, reply type=%T", iPttl)
		}
		if ttl == -2 {
			continue
		}
		var expires int64
		if ttl >= 0 {
			expires = max(1, sampledAt+ttl)
		}
		if uint64(len(dump)) > config.Opt.Advanced.TargetRedisProtoMaxBulkLen {
			if config.Opt.Advanced.RDBRestoreCommandBehavior != "rewrite" {
				log.Panicf("oversized object cannot preserve restore policy")
			}
			log.Warnf("key=[%s] dump len=[%d] exceeds target_redis_proto_max_bulk_len, falling back to individual commands. "+
				"rdb_restore_command_behavior setting may not work correctly for this key.", key, len(dump))
			typeByte := dump[0]
			anotherReader := strings.NewReader(dump[1 : len(dump)-10])
			o := types.ParseObject(anotherReader, typeByte, key, r.isValkey)
			cmdC := o.Rewrite()
			for cmd := range cmdC {
				e := entry.NewEntry()
				e.DbId = dbId
				e.Snapshot = true
				e.Argv = cmd
				r.budget.Send(r.ch, e)
			}
			if expires != 0 {
				e := entry.NewEntry()
				e.DbId = dbId
				e.Snapshot = true
				e.Argv = []string{"PEXPIREAT", key, strconv.FormatInt(expires, 10)}
				r.budget.Send(r.ch, e)
			}
		} else {
			argv := []string{"RESTORE", key, strconv.FormatInt(expires, 10), dump}
			if expires > 0 {
				argv = append(argv, "ABSTTL")
			}
			if config.Opt.Advanced.RDBRestoreCommandBehavior == "rewrite" {
				argv = append(argv, "replace")
			}
			r.budget.Send(r.ch, &entry.Entry{
				DbId:     dbId,
				Argv:     argv,
				Snapshot: true,
			})
		}
	}
}

func (r *scanStandaloneReader) Status() interface{} {
	return r.snapshotStat()
}

func (r *scanStandaloneReader) StatusString() string {
	stat := r.snapshotStat()
	if stat.ScanFinished {
		return fmt.Sprintf("need_update_count=[%d]", stat.NeedUpdateCount)
	}
	return fmt.Sprintf("scan_dbid=[%d], scan_percent=[%s], need_update_count=[%d]", stat.ScanDbId, stat.ScanPercentByDbId, stat.NeedUpdateCount)
}

func (r *scanStandaloneReader) StatusConsistent() bool {
	stat := r.snapshotStat()
	return stat.ScanFinished && stat.DumpFinished && len(r.ch) == 0
}
