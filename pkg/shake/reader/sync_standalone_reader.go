package reader

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client/proto"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
	"github.com/CodisLabs/codis/pkg/shake/rdb"
	"github.com/CodisLabs/codis/pkg/shake/utils"
	rotate "github.com/CodisLabs/codis/pkg/shake/utils/file_rotate"

	"github.com/dustin/go-humanize"
)

type SyncReaderOptions struct {
	QueueBytes int64
	// 由接入支持确认屏障的 worker 启用。
	TrackApplied  bool
	Cluster       bool             `mapstructure:"cluster" default:"false"`
	Address       string           `mapstructure:"address" default:""`
	Username      string           `mapstructure:"username" default:""`
	Password      string           `mapstructure:"password" default:""`
	Tls           bool             `mapstructure:"tls" default:"false"`
	TlsConfig     client.TlsConfig `mapstructure:"tls_config" default:"{}"`
	SyncRdb       bool             `mapstructure:"sync_rdb" default:"true"`
	SyncAof       bool             `mapstructure:"sync_aof" default:"true"`
	PreferReplica bool             `mapstructure:"prefer_replica" default:"false"`
	TryDiskless   bool             `mapstructure:"try_diskless" default:"false"`
	// StreamRDB feeds the incoming RDB straight into the parser through a
	// bounded in-memory pipe instead of spooling it to disk first (K6). nil
	// means "auto": on for RDB-only sync and off for full sync, where the
	// incremental AOF phase follows the snapshot. An explicit true/false wins.
	StreamRDB *bool                  `mapstructure:"stream_rdb"`
	Sentinel  client.SentinelOptions `mapstructure:"sentinel"`
}

const RDB_EOF_MARKER_LEN = 40

type State string

const (
	kHandShake  State = "hand shaking"
	kWaitBgsave State = "waiting bgsave"
	kReceiveRdb State = "receiving rdb"
	kSyncRdb    State = "syncing rdb"
	kSyncAof    State = "syncing aof"
)

type syncStandaloneReaderStat struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Dir     string `json:"dir"`

	// status
	Status State `json:"status"`

	// rdb info
	RdbFileSizeBytes uint64 `json:"rdb_file_size_bytes"` // bytes of the rdb file
	RdbFileSizeHuman string `json:"rdb_file_size_human"`
	RdbReceivedBytes uint64 `json:"rdb_received_bytes"` // bytes of RDB received from master
	RdbReceivedHuman string `json:"rdb_received_human"`
	RdbSentBytes     uint64 `json:"rdb_sent_bytes"` // bytes of RDB sent to chan
	RdbSentHuman     string `json:"rdb_sent_human"`

	// aof info
	ReplID            string `json:"repl_id,omitempty"`
	CutoverOffset     *int64 `json:"cutover_offset,omitempty"`
	RDBApplied        bool   `json:"rdb_applied,omitempty"`
	AofAppliedOffset  int64  `json:"aof_applied_offset,omitempty"`
	AofReceivedOffset int64  `json:"aof_received_offset"` // offset of AOF received from master
	AofSentOffset     int64  `json:"aof_sent_offset"`     // offset of AOF sent to chan
	AofReceivedBytes  uint64 `json:"aof_received_bytes"`  // bytes of AOF received from master
	AofReceivedHuman  string `json:"aof_received_human"`

	// rdb stream info (K6)
	RdbStreaming      bool `json:"rdb_streaming"`       // RDB parsed from the bounded in-memory pipe
	RdbStreamFallback bool `json:"rdb_stream_fallback"` // parser stalled, the RDB tail was spilled to disk
}

func (s syncStandaloneReaderStat) MarshalJSON() ([]byte, error) {
	if s.RdbFileSizeBytes != 0 {
		s.RdbFileSizeHuman = humanize.IBytes(s.RdbFileSizeBytes)
	}
	if s.RdbReceivedBytes != 0 {
		s.RdbReceivedHuman = humanize.IBytes(s.RdbReceivedBytes)
	}
	if s.RdbSentBytes != 0 {
		s.RdbSentHuman = humanize.IBytes(s.RdbSentBytes)
	}
	if s.AofReceivedBytes != 0 {
		s.AofReceivedHuman = humanize.IBytes(s.AofReceivedBytes)
	}

	type aliasStat syncStandaloneReaderStat // alias to avoid infinite recursion
	return json.Marshal(aliasStat(s))
}

type syncStandaloneReader struct {
	budget *entry.Budget
	ctx    context.Context
	opts   *SyncReaderOptions
	client *client.Redis

	ch   chan *entry.Entry
	DbId int

	// stat is written by the receive/send goroutines and read by the status
	// goroutine (and by sendReplconfAck), so every access must hold statMu.
	statMu sync.Mutex
	stat   syncStandaloneReaderStat

	// version info
	isDiskless bool

	// stream is set by receiveRDB when the RDB is parsed from the network
	// stream; sendRDB then only waits for the concurrent parser instead of
	// reading a file. Both fields are touched by the reader goroutine only.
	stream *rdbStream
	// streamFeedDelay and streamStallTimeout are test hooks: the feeder pauses
	// between writes (simulating a parser that cannot keep up) and the stall
	// timeout is shortened so the fallback can be exercised quickly. Both are
	// zero in production.
	streamFeedDelay    time.Duration
	streamStallTimeout time.Duration
}

// updateStat applies f to the reader stat while holding statMu.
func (r *syncStandaloneReader) updateStat(f func(*syncStandaloneReaderStat)) {
	r.statMu.Lock()
	f(&r.stat)
	r.statMu.Unlock()
}

// snapshotStat returns a consistent copy of the reader stat.
func (r *syncStandaloneReader) snapshotStat() syncStandaloneReaderStat {
	r.statMu.Lock()
	s := r.stat
	r.statMu.Unlock()
	return s
}

// isDisklessSync reports whether the source streams a diskless (EOF-framed) RDB.
func (r *syncStandaloneReader) isDisklessSync() bool {
	r.statMu.Lock()
	defer r.statMu.Unlock()
	return r.isDiskless
}

func NewSyncStandaloneReader(ctx context.Context, opts *SyncReaderOptions) Reader {
	r := new(syncStandaloneReader)
	r.opts = opts
	r.budget = entry.NewBudget(opts.QueueBytes)
	r.client = client.NewRedisClient(ctx, opts.Address, opts.Username, opts.Password, opts.Tls, opts.TlsConfig, opts.PreferReplica)
	r.stat.Name = "reader_" + strings.Replace(opts.Address, ":", "_", -1)
	r.stat.Address = opts.Address
	r.stat.Status = kHandShake
	r.stat.Dir = utils.GetAbsPath(r.stat.Name)
	utils.CreateEmptyDir(r.stat.Dir)

	return r
}

func (r *syncStandaloneReader) supportPSync() bool {
	reply := r.client.DoWithStringReply("info", "server")
	for _, line := range strings.Split(reply, "\n") {
		if strings.HasPrefix(line, "redis_version:") {
			version := strings.Split(line, ":")[1]
			parts := strings.Split(version, ".")
			if len(parts) > 2 {
				v1, _ := strconv.Atoi(parts[0])
				v2, _ := strconv.Atoi(parts[1])
				if v1*1000+v2 < 2008 {
					return false
				}
			}

		}
	}

	return true
}

func (r *syncStandaloneReader) StartRead(ctx context.Context) []chan *entry.Entry {
	if r.supportPSync() { // Redis version >= 2.8
		return r.StartReadWithPSync(ctx)
	} else { // Redis version < 2.8
		return r.StartReadWithSync(ctx)
	}
}

// StartReadWithPSync is used in Redis version >= 2.8
func (r *syncStandaloneReader) StartReadWithPSync(ctx context.Context) []chan *entry.Entry {
	r.ctx = ctx
	r.ch = make(chan *entry.Entry, 1024)
	go func() {
		r.sendReplconfListenPort()
		r.sendPSync()
		rdbFilePath := r.receiveRDB()
		startOffset := r.snapshotStat().AofReceivedOffset
		if r.opts.SyncAof {
			go r.sendReplconfAck() // start sent replconf ack
			go r.receiveAOF()
		} else {
			r.client.Close()
		}
		if r.opts.SyncRdb {
			r.sendRDB(rdbFilePath)
		}
		if r.opts.SyncAof {
			// K5: emit an explicit phase boundary so the multi-connection writer
			// drains every lane before the incremental replay starts. This is
			// what stops an old snapshot value from overwriting a newer AOF
			// value on the target.
			r.sendPhaseBarrier(startOffset)
			r.updateStat(func(s *syncStandaloneReaderStat) { s.Status = kSyncAof })
			r.sendAOF(startOffset)
		}
		close(r.ch)
	}()

	return []chan *entry.Entry{r.ch}
}

// 屏障在所有目标分片确认此前的写入后才回调，不能用最快连接的进度代替。
func (r *syncStandaloneReader) checkpoint(offset int64) {
	e := entry.NewBarrierEntry(r.DbId)
	if r.opts.TrackApplied {
		e.Applied = func() {
			r.updateStat(func(s *syncStandaloneReaderStat) {
				s.RDBApplied = true
				s.AofAppliedOffset = offset
			})
		}
	}
	r.ch <- e
}

func (r *syncStandaloneReader) sendPhaseBarrier(offset int64) {
	if r.opts.SyncRdb {
		r.updateStat(func(s *syncStandaloneReaderStat) { s.AofSentOffset = offset })
		r.checkpoint(offset)
	}
}

// StartReadWithSync is only used in Redis version < 2.8
func (r *syncStandaloneReader) StartReadWithSync(ctx context.Context) []chan *entry.Entry {
	r.ctx = ctx
	r.ch = make(chan *entry.Entry, 1024)
	go func() {
		r.sendSync()
		rdbFilePath := r.receiveRDB()
		startOffset := r.snapshotStat().AofReceivedOffset
		if r.opts.SyncAof {
			go r.receiveAOF()
		} else {
			r.client.Close()
		}
		if r.opts.SyncRdb {
			r.sendRDB(rdbFilePath)
		}
		if r.opts.SyncAof {
			// K5 phase boundary, see StartReadWithPSync.
			r.sendPhaseBarrier(startOffset)
			r.updateStat(func(s *syncStandaloneReaderStat) { s.Status = kSyncAof })
			r.sendAOF(startOffset)
		}
		close(r.ch)
	}()

	return []chan *entry.Entry{r.ch}
}

func (r *syncStandaloneReader) sendReplconfListenPort() {
	// use status_port as redis-shake port
	argv := []interface{}{"replconf", "listening-port", strconv.Itoa(config.Opt.Advanced.StatusPort)}
	r.client.Send(argv...)
	_, err := r.client.Receive()
	if err != nil {
		log.Warnf("[%s] send replconf command to redis server failed. error=[%v]", r.stat.Name, err)
	}
}

// When BGSAVE is triggered by the source Redis itself, synchronization is blocked, so need to check it
func (r *syncStandaloneReader) checkBgsaveInProgress() {
	for {
		select {
		case <-r.ctx.Done():
			close(r.ch)
			runtime.Goexit() // stop goroutine
		default:
			argv := []interface{}{"INFO", "persistence"}
			r.client.Send(argv...)
			receiveString := r.client.ReceiveString()
			if strings.Contains(receiveString, "rdb_bgsave_in_progress:1") || strings.Contains(receiveString, "aof_rewrite_in_progress:1") {
				log.Warnf("[%s] source db is doing bgsave, waiting for a while.", r.stat.Name)
			} else {
				log.Infof("[%s] source db is not doing bgsave! continue.", r.stat.Name)
				return
			}
			time.Sleep(1 * time.Second)
		}
	}
}

func (r *syncStandaloneReader) sendPSync() {
	// Filtered RDBs require EOF framing, even when diskless sync was not requested.
	var isDiskless bool
	if r.opts.TryDiskless || !r.opts.SyncRdb {
		var err error
		isDiskless, err = r.sendOptionalReplconf("CAPA", "EOF")
		if err != nil {
			log.Panicf("[%s] %v", r.stat.Name, err)
		}
		r.statMu.Lock()
		r.isDiskless = isDiskless
		r.statMu.Unlock()
	}
	if !r.opts.SyncRdb && isDiskless {
		if _, err := r.sendOptionalReplconf("rdb-filter-only", ""); err != nil {
			log.Panicf("[%s] %v", r.stat.Name, err)
		}
	}
	if !r.opts.SyncAof {
		r.sendReplconfRDBOnly()
	}
	r.checkBgsaveInProgress()
	// send PSync
	argv := []interface{}{"PSYNC", "?", "-1"}
	if config.Opt.Advanced.AwsPSync != "" {
		argv = []interface{}{config.Opt.Advanced.GetPSyncCommand(r.stat.Address), "?", "-1"}
	}
	r.client.Send(argv...)

	// format: \n\n\n+<reply>\r\n
	for {
		select {
		case <-r.ctx.Done():
			close(r.ch)
			runtime.Goexit() // stop goroutine
		default:
		}
		peakByte, err := r.client.Peek()
		if err != nil {
			log.Panicf("%v", err)
		}
		if peakByte != '\n' {
			break
		}
		_, err = r.client.ReadByte()
		if err != nil {
			log.Panicf("[%s] pop byte failed. error=[%v]", r.stat.Name, err)
		}
	}
	reply := r.client.ReceiveString()
	parts := strings.Fields(reply)
	if len(parts) < 3 || !strings.EqualFold(parts[0], "FULLRESYNC") {
		log.Panicf("invalid PSYNC reply")
	}
	masterOffset, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil {
		log.Panicf("%v", err)
	}
	r.updateStat(func(s *syncStandaloneReaderStat) { s.AofReceivedOffset = masterOffset; s.ReplID = parts[1] })
}

// sendOptionalReplconf falls back on server-side rejection, but not on a broken
// connection or an unexpected response. Probe capabilities rather than versions
// because Redis-compatible servers may implement different REPLCONF options.
func (r *syncStandaloneReader) sendOptionalReplconf(option, value string) (bool, error) {
	r.client.Send("REPLCONF", option, value)
	reply, err := r.client.Receive()
	if err != nil {
		var redisErr proto.RedisError
		if errors.As(err, &redisErr) && !errors.Is(err, proto.Nil) {
			log.Infof("[%s] source rejected REPLCONF %s, continuing without this optimization. error=[%v]", r.stat.Name, option, err)
			return false, nil
		}
		return false, fmt.Errorf("send replconf %s failed: %w", option, err)
	}
	if reply != "OK" {
		return false, fmt.Errorf("unexpected replconf %s reply: %v", option, reply)
	}
	return true, nil
}

func (r *syncStandaloneReader) sendReplconfRDBOnly() {
	argv := []interface{}{"REPLCONF", "rdb-only", "1"}
	r.client.Send(argv...)
	_, err := r.client.Receive()
	if err != nil {
		var redisErr proto.RedisError
		if errors.As(err, &redisErr) {
			return
		}
		log.Panicf("[%s] send replconf rdb-only to redis server failed. error=[%v]", r.stat.Name, err)
	}
}

func (r *syncStandaloneReader) sendSync() {
	if r.opts.TryDiskless {
		argv := []interface{}{"REPLCONF", "CAPA", "EOF"}
		reply := r.client.DoWithStringReply(argv...)
		if reply != "OK" {
			log.Warnf("[%s] send replconf capa eof to redis server failed. reply=[%v]", r.stat.Name, reply)
		}
	}
	r.checkBgsaveInProgress()
	// send SYNC
	argv := []interface{}{"SYNC"}
	if config.Opt.Advanced.AwsPSync != "" {
		argv = []interface{}{config.Opt.Advanced.GetPSyncCommand(r.stat.Address), "?", "-1"}
	}
	r.client.Send(argv...)

	// format: \n\n\n+<reply>\r\n
	for {
		select {
		case <-r.ctx.Done():
			close(r.ch)
			runtime.Goexit() // stop goroutine
		default:
		}
		peekByte, err := r.client.Peek()
		if err != nil {
			log.Panicf("%v", err)
		}
		if peekByte != '\n' {
			break
		}
		_, err = r.client.ReadByte()
		if err != nil {
			log.Panicf("[%s] pop byte failed. error=[%v]", r.stat.Name, err)
		}
	}
}

func (r *syncStandaloneReader) receiveRDB() string {
	log.Debugf("[%s] source db is doing bgsave.", r.stat.Name)
	r.updateStat(func(s *syncStandaloneReaderStat) { s.Status = kWaitBgsave })
	timeStart := time.Now()
	// format: \n\n\n$<length>\r\n<rdb>
	// if source support repl-diskless-sync: \n\n\n$EOF:<40 characters EOF marker>\r\nstream data<EOF marker>
	for {
		b, err := r.client.ReadByte()
		if err != nil {
			log.Panicf("%v", err)
		}
		if b == '\n' { // heartbeat
			continue
		}
		if b != '$' {
			log.Panicf("[%s] invalid rdb format. b=[%s]", r.stat.Name, string(b))
		}
		break
	}
	log.Debugf("[%s] source db bgsave finished. timeUsed=[%.2f]s", r.stat.Name, time.Since(timeStart).Seconds())
	marker, err := r.client.ReadString('\n')
	if err != nil {
		log.Panicf("%v", err)
	}
	marker = strings.TrimSpace(marker)

	r.updateStat(func(s *syncStandaloneReaderStat) { s.Status = kReceiveRdb })

	// When sync_rdb is disabled, we still must receive the RDB payload from the source
	// (required by Redis replication protocol), but we discard it instead of writing to disk.
	if !r.opts.SyncRdb {
		log.Infof("[%s] sync_rdb is disabled. Receiving and discarding RDB payload (required by replication protocol).", r.stat.Name)
		if strings.HasPrefix(marker, "EOF") {
			r.receiveRDBWithDiskless(marker, io.Discard)
		} else {
			r.receiveRDBWithoutDiskless(marker, io.Discard)
		}
		log.Infof("[%s] RDB payload discarded. timeUsed=[%.2f]s", r.stat.Name, time.Since(timeStart).Seconds())
		return ""
	}

	// Optional streaming path (K6): parse the RDB while it is still arriving
	// instead of spooling the whole file to disk first. startRDBStream returns
	// false when the platform cannot expose the pipe to the parser, in which
	// case the classic disk path below is used unchanged.
	if r.streamRDBEnabled() {
		spillPath, err := filepath.Abs(r.stat.Name + "/stream.rdb.spill")
		if err != nil {
			log.Panicf("%v", err)
		}
		if stream, ok := r.startRDBStream(spillPath); ok {
			log.Infof("[%s] streaming RDB from the network into the parser through a bounded %s pipe",
				r.stat.Name, humanize.IBytes(uint64(stream.pipe.capacity)))
			r.stream = stream
			timeStart = time.Now()
			if strings.HasPrefix(marker, "EOF") {
				log.Infof("[%s] source db supoort diskless sync capability.", r.stat.Name)
				r.receiveRDBWithDiskless(marker, stream.sink)
			} else {
				r.receiveRDBWithoutDiskless(marker, stream.sink)
			}
			stream.sink.Close()
			log.Debugf("[%s] receive RDB stream finished. timeUsed=[%.2f]s", r.stat.Name, time.Since(timeStart).Seconds())
			return ""
		}
		log.Warnf("[%s] streaming RDB unavailable, using the disk path", r.stat.Name)
	}

	// create rdb file
	rdbFilePath, err := filepath.Abs(r.stat.Name + "/dump.rdb")
	if err != nil {
		log.Panicf("%v", err)
	}
	timeStart = time.Now()
	log.Debugf("[%s] start receiving RDB. path=[%s]", r.stat.Name, rdbFilePath)
	rdbFileHandle, err := os.OpenFile(rdbFilePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		log.Panicf("%v", err)
	}

	// receive rdb
	if strings.HasPrefix(marker, "EOF") {
		log.Infof("[%s] source db supoort diskless sync capability.", r.stat.Name)
		r.receiveRDBWithDiskless(marker, rdbFileHandle)
	} else {
		r.receiveRDBWithoutDiskless(marker, rdbFileHandle)
	}
	err = rdbFileHandle.Close()
	if err != nil {
		log.Panicf("%v", err)
	}
	log.Debugf("[%s] save RDB finished. timeUsed=[%.2f]s", r.stat.Name, time.Since(timeStart).Seconds())
	return rdbFilePath
}

func (r *syncStandaloneReader) receiveRDBWithDiskless(marker string, wt io.Writer) {
	const bufSize int64 = 32 * 1024 * 1024 // 32MB
	buf := make([]byte, bufSize)

	marker = strings.Split(marker, ":")[1]
	if len(marker) != RDB_EOF_MARKER_LEN {
		log.Panicf("[%s] invalid len of EOF marker. value=[%s]", r.stat.Name, marker)
	}
	log.Infof("meet EOF begin marker: %s", marker)
	bMarker := []byte(marker)
	var lastBytes []byte
	for {
		copy(buf, lastBytes) // copy previous tail bytes to head of buf

		nread, err := r.client.Read(buf[len(lastBytes):])
		if err != nil {
			log.Panicf("%v", err)
		}

		bufLen := len(lastBytes) + nread
		nwrite := 0
		if bufLen >= RDB_EOF_MARKER_LEN && bytes.Equal(buf[bufLen-RDB_EOF_MARKER_LEN:bufLen], bMarker) {
			log.Infof("meet EOF end marker.")
			// Write all buf without EOF marker and break
			if nwrite, err = wt.Write(buf[:bufLen-RDB_EOF_MARKER_LEN]); err != nil {
				log.Panicf("%v", err)
			}
			break
		}

		if bufLen >= RDB_EOF_MARKER_LEN {
			// left RDB_EOF_MARKER_LEN bytes to next round
			if nwrite, err = wt.Write(buf[:bufLen-RDB_EOF_MARKER_LEN]); err != nil {
				log.Panicf("%v", err)
			}
			lastBytes = buf[bufLen-RDB_EOF_MARKER_LEN : bufLen] // save last RDB_EOF_MARKER_LEN bytes into lastBytes for next round
		} else {
			// save all bytes into lastBytes for next round if less than RDB_EOF_MARKER_LEN
			lastBytes = buf[:bufLen]
		}

		r.updateStat(func(s *syncStandaloneReaderStat) {
			s.RdbFileSizeBytes += uint64(nwrite)
			s.RdbReceivedBytes += uint64(nwrite)
		})
	}
}

func (r *syncStandaloneReader) receiveRDBWithoutDiskless(marker string, wt io.Writer) {
	length, err := strconv.ParseInt(marker, 10, 64)
	if err != nil {
		log.Panicf("%v", err)
	}
	log.Debugf("[%s] rdb file size: [%v]", r.stat.Name, humanize.IBytes(uint64(length)))
	r.updateStat(func(s *syncStandaloneReaderStat) { s.RdbFileSizeBytes = uint64(length) })

	remainder := length
	const bufSize int64 = 32 * 1024 * 1024 // 32MB
	buf := make([]byte, bufSize)
	for remainder != 0 {
		readOnce := bufSize
		if remainder < readOnce {
			readOnce = remainder
		}
		n, err := r.client.Read(buf[:readOnce])
		if err != nil {
			log.Panicf("%v", err)
		}
		remainder -= int64(n)
		_, err = wt.Write(buf[:n])
		if err != nil {
			log.Panicf("%v", err)
		}

		r.updateStat(func(s *syncStandaloneReaderStat) { s.RdbReceivedBytes += uint64(n) })
	}
}

func (r *syncStandaloneReader) receiveAOF() {
	log.Debugf("[%s] start receiving aof data, and save to file", r.stat.Name)
	aofWriter := rotate.NewAOFWriter(r.stat.Name, r.stat.Dir, r.snapshotStat().AofReceivedOffset)
	defer aofWriter.Close()
	buf := make([]byte, 16*1024) // 16KB is enough for writing file
	for {
		select {
		case <-r.ctx.Done():
			return
		default:
			n, err := r.client.Read(buf)
			if err != nil {
				// A cancelled context is the normal way to stop a sync task; the
				// read only fails once the source connection is torn down. Exit
				// quietly instead of taking the process down through Panicf.
				if r.ctx.Err() != nil {
					log.Infof("[%s] receive aof stopped. error=[%v]", r.stat.Name, err)
					return
				}
				log.Panicf("%v", err)
			}
			r.updateStat(func(s *syncStandaloneReaderStat) { s.AofReceivedBytes += uint64(n) })
			aofWriter.Write(buf[:n])
			r.updateStat(func(s *syncStandaloneReaderStat) {
				before := s.AofReceivedOffset - s.AofAppliedOffset
				s.AofReceivedOffset += int64(n)
				if s.RDBApplied && before>>30 < (before+int64(n))>>30 {
					log.Warnf("[%s] AOF received but not yet applied: %d bytes", s.Name, before+int64(n))
				}
			})
		}
	}
}

func (r *syncStandaloneReader) sendRDB(rdbFilePath string) {
	// start parse rdb
	log.Debugf("[%s] start sending RDB to target", r.stat.Name)
	r.updateStat(func(s *syncStandaloneReaderStat) { s.Status = kSyncRdb })
	if stream := r.stream; stream != nil {
		// The parser has been consuming the network stream since receiveRDB
		// started; only wait for it and release the spill file (if any).
		r.waitRDBStream(stream)
		log.Debugf("[%s] send RDB finished", r.stat.Name)
		return
	}
	updateFunc := func(offset int64) {
		r.updateStat(func(s *syncStandaloneReaderStat) { s.RdbSentBytes = uint64(offset) })
	}
	rdbLoader := rdb.NewLoader(r.stat.Name, updateFunc, rdbFilePath, r.ch)
	rdbLoader.Budget = r.budget
	r.DbId = rdbLoader.ParseRDB(r.ctx)
	log.Debugf("[%s] send RDB finished", r.stat.Name)
	// delete file
	_ = os.Remove(rdbFilePath)
	log.Debugf("[%s] delete RDB file", r.stat.Name)
}

func (r *syncStandaloneReader) sendAOF(offset int64) {
	aofReader := rotate.NewAOFReader(r.ctx, r.stat.Name, r.stat.Dir, offset)
	defer aofReader.Close()
	protoReader := proto.NewReader(bufio.NewReader(aofReader))
	last := offset
	var txn []*entry.Entry
	var txnBytes int64
	for {
		if r.ctx.Err() != nil {
			return
		}
		raw, err := protoReader.ReadReply()
		if errors.Is(err, context.Canceled) {
			return
		}
		if err != nil {
			log.Panicf("[%s] read aof failed: %v", r.stat.Name, err)
		}
		// 文件位置包含 bufio 预读，只有完整命令末尾才是可确认的位置。
		pos := aofReader.Offset() - int64(protoReader.Buffered())
		argv := client.ArrayString(raw, nil)
		if len(argv) > 0 && strings.EqualFold(argv[0], "ARS") && len(argv) > 2 {
			argv = argv[2:]
		}
		if len(argv) == 0 {
			log.Panicf("empty replication command")
		}
		switch strings.ToUpper(argv[0]) {
		case "SELECT":
			if len(argv) != 2 {
				log.Panicf("invalid SELECT")
			}
			id, err := strconv.Atoi(argv[1])
			if err != nil || id < 0 {
				log.Panicf("invalid SELECT db")
			}
			r.DbId = id
		case "PING", "REPLCONF", "OPINFO":
		case "MULTI":
			if txn != nil {
				log.Panicf("nested MULTI")
			}
			txn = make([]*entry.Entry, 0, 4)
			txnBytes = 0
		case "EXEC":
			if txn == nil {
				log.Panicf("EXEC without MULTI")
			}
			if len(txn) > 0 {
				r.budget.Send(r.ch, &entry.Entry{DbId: txn[0].DbId, CmdName: "MULTI", Transaction: txn})
			}
			txn = nil
		default:
			if strings.EqualFold(argv[0], "PUBLISH") && len(argv) > 1 && argv[1] == "__sentinel__:hello" {
				break
			}
			e := &entry.Entry{DbId: r.DbId, Argv: argv}
			if txn != nil {
				txnBytes += int64(proto.StringSliceSize(argv))
				if txnBytes > 64<<20 || len(txn) >= 65536 {
					log.Panicf("replication transaction exceeds 64 MiB or 65536 commands")
				}
				txn = append(txn, e)
			} else {
				r.budget.Send(r.ch, e)
			}
		}
		if txn != nil {
			continue
		}
		r.updateStat(func(s *syncStandaloneReaderStat) { s.AofSentOffset = pos })
		if r.opts.TrackApplied && (pos-last >= 1<<20 || protoReader.Buffered() == 0 && pos >= r.snapshotStat().AofReceivedOffset) {
			r.checkpoint(pos)
			last = pos
		}
	}
}

// sendReplconfAck sends replconf ack to master to maintain heartbeat between redis-shake and source redis.
func (r *syncStandaloneReader) sendReplconfAck() {
	// 等最后一次 ACK 写完再关闭复制连接，唤醒可能阻塞在 Read 上的接收协程。
	if r.opts.TrackApplied {
		defer r.client.Close()
	}
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-ticker.C:
			// A new replication backlog may start at zero. Diskless sources still
			// need this ACK before they begin sending the incremental stream.
			stat := r.snapshotStat()
			offset := stat.AofReceivedOffset
			if r.opts.TrackApplied {
				offset = stat.AofAppliedOffset
			}
			r.client.Send("replconf", "ack", strconv.FormatInt(offset, 10))
		}
	}
}

// SetCutoverOffset 保留停止时逐分片采样的目标位置，供终态核对。
func (r *syncStandaloneReader) SetCutoverOffset(offset int64) {
	r.updateStat(func(s *syncStandaloneReaderStat) { s.CutoverOffset = &offset })
}

// Progress 与写入屏障的回调共用一份快照。未完成全量确认时不允许切流。
func (r *syncStandaloneReader) Progress() (string, int64, bool) {
	s := r.snapshotStat()
	return s.ReplID, s.AofAppliedOffset, s.Status == kSyncAof && s.RDBApplied
}

func (r *syncStandaloneReader) Status() interface{} {
	return r.snapshotStat()
}

func (r *syncStandaloneReader) StatusString() string {
	stat := r.snapshotStat()
	if stat.Status == kSyncRdb {
		return fmt.Sprintf("%s, size=[%s/%s]", stat.Status, humanize.IBytes(stat.RdbSentBytes), humanize.IBytes(stat.RdbFileSizeBytes))
	}
	if stat.Status == kSyncAof {
		applied := stat.AofSentOffset
		if r.opts != nil && r.opts.TrackApplied {
			applied = stat.AofAppliedOffset
		}
		return fmt.Sprintf("%s, diff=[%v]", stat.Status, stat.AofReceivedOffset-applied)
	}
	if stat.Status == kReceiveRdb {
		if r.isDisklessSync() {
			return fmt.Sprintf("%s diskless, size=[%s]", stat.Status, humanize.IBytes(stat.RdbReceivedBytes))
		}
		return fmt.Sprintf("%s, size=[%s/%s]", stat.Status, humanize.IBytes(stat.RdbReceivedBytes), humanize.IBytes(stat.RdbFileSizeBytes))
	}
	return string(stat.Status)
}

func (r *syncStandaloneReader) StatusConsistent() bool {
	stat := r.snapshotStat()
	if r.opts != nil && r.opts.TrackApplied {
		return stat.Status == kSyncAof && stat.RDBApplied && stat.AofReceivedOffset == stat.AofAppliedOffset && stat.AofReceivedOffset == stat.AofSentOffset
	}
	return stat.AofReceivedOffset != 0 &&
		stat.AofReceivedOffset == stat.AofSentOffset &&
		len(r.ch) == 0
}
