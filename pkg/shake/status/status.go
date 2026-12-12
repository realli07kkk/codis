package status

import (
	"sync"
	"sync/atomic"
	"time"
)

type Statusable interface {
	Status() interface{}
	StatusString() string
	StatusConsistent() bool
}

type Stat struct {
	Completed     bool   `json:"completed,omitempty"`
	MisplacedKeys int64  `json:"misplaced_keys,omitempty"`
	ExtraKeys     int64  `json:"extra_keys,omitempty"`
	Time          string `json:"start_time"`
	Consistent    bool   `json:"consistent"`
	// function
	TotalEntriesCount  EntryCount            `json:"total_entries_count"`
	PerCmdEntriesCount map[string]EntryCount `json:"per_cmd_entries_count"`
	// reader
	Reader interface{} `json:"reader"`
	// writer
	Writer interface{} `json:"writer"`
}

// fixedCmdCount is the number of hot commands that get a dedicated slot in the
// lock-free counter tables. A command outside this table falls back to
// otherCmdCounters.
const fixedCmdCount = 128

// fixedCmdNames is the slot order of fixedReadCount / fixedWriteCount. It must
// hold exactly fixedCmdCount distinct, upper-case Redis command names.
var fixedCmdNames = [fixedCmdCount]string{
	"SET", "GET", "GETSET", "GETDEL", "GETEX", "SETNX", "SETEX", "PSETEX",
	"MSET", "MSETNX", "MGET", "APPEND", "STRLEN", "SETRANGE", "GETRANGE",
	"INCR", "DECR", "INCRBY", "DECRBY", "INCRBYFLOAT",
	"DEL", "UNLINK", "EXISTS", "EXPIRE", "EXPIREAT", "PEXPIRE", "PEXPIREAT",
	"EXPIRETIME", "PEXPIRETIME", "TTL", "PTTL", "PERSIST", "TYPE", "KEYS",
	"SCAN", "RANDOMKEY", "RENAME", "RENAMENX", "DUMP", "RESTORE",
	"RESTORE-ASKING", "TOUCH", "COPY", "MOVE",
	"HSET", "HSETNX", "HMSET", "HGET", "HMGET", "HGETALL", "HDEL", "HLEN",
	"HKEYS", "HVALS", "HEXISTS", "HINCRBY", "HINCRBYFLOAT", "HSCAN", "HSETEX",
	"HGETEX", "HGETDEL", "HRANDFIELD", "HSTRLEN",
	"LPUSH", "RPUSH", "LPUSHX", "RPUSHX", "LPOP", "RPOP", "LLEN", "LRANGE",
	"LINDEX", "LSET", "LREM", "LTRIM", "LINSERT", "LMOVE", "RPOPLPUSH",
	"BLPOP", "BRPOP",
	"SADD", "SREM", "SMEMBERS", "SISMEMBER", "SMISMEMBER", "SCARD", "SPOP",
	"SRANDMEMBER", "SSCAN", "SMOVE", "SUNION", "SINTER", "SDIFF",
	"SUNIONSTORE", "SINTERSTORE", "SDIFFSTORE",
	"ZADD", "ZREM", "ZSCORE", "ZMSCORE", "ZINCRBY", "ZCARD", "ZCOUNT",
	"ZRANGE", "ZRANGEBYSCORE", "ZRANGEBYLEX", "ZREVRANGE", "ZRANK",
	"ZREVRANK", "ZSCAN", "ZPOPMIN", "ZPOPMAX", "ZRANGESTORE",
	"PFADD", "PFCOUNT", "PFMERGE",
	"GEOADD", "GEOPOS", "GEODIST", "GEOSEARCH",
	"XADD", "XLEN", "XRANGE",
	"PUBLISH",
	"SELECT", "MULTI", "EXEC", "PING",
}

// fixedCmdIndex maps a command name to its slot in the fixed counter tables.
var fixedCmdIndex = func() map[string]int {
	m := make(map[string]int, fixedCmdCount)
	for i, name := range fixedCmdNames {
		m[name] = i
	}
	return m
}()

var (
	fixedReadCount  [fixedCmdCount]atomic.Uint64
	fixedWriteCount [fixedCmdCount]atomic.Uint64

	// otherCmdCounters holds counters for commands outside the fixed table.
	otherCmdCounters sync.Map // map[string]*cmdCounter
)

type cmdCounter struct {
	readCount  atomic.Uint64
	writeCount atomic.Uint64
}

var (
	stateMu sync.RWMutex

	theReader Statusable
	theWriter Statusable

	startTime                string
	totalOps                 EntryCount
	oneShot                  bool
	extraKeys, misplacedKeys int64

	// tickInterval is a variable so tests can neutralize the background ticker.
	tickInterval = time.Second
)

// AddReadCount records one read of cmd. It is safe for concurrent use and has
// no allocation and no cross-goroutine serialization point on the hot path.
func AddReadCount(cmd string) {
	if i, ok := fixedCmdIndex[cmd]; ok {
		fixedReadCount[i].Add(1)
		return
	}
	counterFor(cmd).readCount.Add(1)
}

// AddWriteCount records one write of cmd, with the same properties as
// AddReadCount.
func AddWriteCount(cmd string) {
	if i, ok := fixedCmdIndex[cmd]; ok {
		fixedWriteCount[i].Add(1)
		return
	}
	counterFor(cmd).writeCount.Add(1)
}

func counterFor(cmd string) *cmdCounter {
	if v, ok := otherCmdCounters.Load(cmd); ok {
		return v.(*cmdCounter)
	}
	v, _ := otherCmdCounters.LoadOrStore(cmd, new(cmdCounter))
	return v.(*cmdCounter)
}

// totalCounts sums every counter atomically.
func totalCounts() (readCount, writeCount uint64) {
	for i := 0; i < fixedCmdCount; i++ {
		readCount += fixedReadCount[i].Load()
		writeCount += fixedWriteCount[i].Load()
	}
	otherCmdCounters.Range(func(_, v interface{}) bool {
		c := v.(*cmdCounter)
		readCount += c.readCount.Load()
		writeCount += c.writeCount.Load()
		return true
	})
	return
}

// perCmdCounts rebuilds the per-command map. Commands that were never counted
// are omitted, exactly like the former in-place map.
func perCmdCounts() map[string]EntryCount {
	counts := make(map[string]EntryCount, fixedCmdCount)
	for i, name := range fixedCmdNames {
		readCount, writeCount := fixedReadCount[i].Load(), fixedWriteCount[i].Load()
		if readCount == 0 && writeCount == 0 {
			continue
		}
		counts[name] = EntryCount{ReadCount: readCount, WriteCount: writeCount}
	}
	otherCmdCounters.Range(func(k, v interface{}) bool {
		c := v.(*cmdCounter)
		counts[k.(string)] = EntryCount{ReadCount: c.readCount.Load(), WriteCount: c.writeCount.Load()}
		return true
	})
	return counts
}

// 进度和判定在同一次请求内采样，OPS 保持每秒刷新。
func buildStat() *Stat {
	totalReadCount, totalWriteCount := totalCounts()
	perCmd := perCmdCounts()

	stateMu.RLock()
	stat := &Stat{
		Time: startTime,
		TotalEntriesCount: EntryCount{
			ReadCount:  totalReadCount,
			ReadOps:    totalOps.ReadOps,
			WriteCount: totalWriteCount,
			WriteOps:   totalOps.WriteOps,
		},
		PerCmdEntriesCount: perCmd,
		ExtraKeys:          extraKeys,
		MisplacedKeys:      misplacedKeys,
	}
	r, w, snapshot := theReader, theWriter, oneShot
	stateMu.RUnlock()

	if r != nil && w != nil {
		stat.Reader, stat.Writer = r.Status(), w.Status()
		// 一次性任务可能正从临时文件回放，只有 worker 排空后生成的最终快照才能证明完成。
		stat.Consistent = !snapshot && stat.ExtraKeys == 0 && r.StatusConsistent() && w.StatusConsistent()
	}
	return stat
}

// 只有 OPS 需要按秒刷新。
func tick() {
	readCount, writeCount := totalCounts()

	stateMu.Lock()
	totalOps.ReadCount, totalOps.WriteCount = readCount, writeCount
	totalOps.UpdateOPS()
	stateMu.Unlock()
}

// Snapshot 在本进程直接取得最终统计，不依赖状态端口是否已经监听。
func Snapshot() *Stat { return buildStat() }

func Init(r Statusable, w Statusable) {
	InitMigration(r, w, false, 0)
}

func InitMigration(r Statusable, w Statusable, snapshot bool, extra int64) {
	InitMigrationWithPlacement(r, w, snapshot, extra, 0)
}

// InitMigrationWithPlacement 的 misplaced 是 extra 中归属分片不匹配的子集。
func InitMigrationWithPlacement(r Statusable, w Statusable, snapshot bool, extra, misplaced int64) {
	stateMu.Lock()
	oneShot, extraKeys, misplacedKeys = snapshot, extra, misplaced
	theReader = r
	theWriter = w
	startTime = time.Now().Format("2006-01-02 15:04:05")
	stateMu.Unlock()

	setStatusPort()

	interval := tickInterval
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for range ticker.C {
			tick()
		}
	}()
}
