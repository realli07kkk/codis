package reader

// Optional streaming RDB path (performance plan K6).
//
// The regular sync reader spools the whole RDB to <dir>/dump.rdb and only then
// re-reads it through rdb.NewLoader, so every byte is written to and read from
// disk once. When StreamRDB is enabled the network payload is instead fed into
// the parser through a bounded in-memory pipe (default 64 MiB) while it is
// still arriving. The RDB never touches the disk, unless the parser cannot keep
// up: then the not-yet-parsed tail is spilled to a temporary file and appended
// to the same byte stream, which is a lossless fallback to the disk path.
//
// rdb.NewLoader only accepts a file path (it opens and reads the file itself),
// so the pipe read end is exposed to it through /dev/fd/<n> on Unix. When that
// is unavailable the reader logs a warning and uses the classic disk path, so
// the feature degrades instead of failing.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/log"
	"github.com/CodisLabs/codis/pkg/shake/rdb"
)

const (
	// rdbStreamChunkSize is the granularity at which the receiver queues bytes
	// into the bounded pipe. The pipe holds bufferSize/rdbStreamChunkSize
	// chunks, so the buffered byte count never exceeds the configured size.
	rdbStreamChunkSize = 256 << 10

	defaultRDBStreamBufferBytes  = 64 << 20
	defaultRDBStreamStallTimeout = 5 * time.Second
)

// errRDBStreamStalled reports that the parser did not drain enough of the
// bounded pipe before the stall deadline. The receiver then switches to the
// disk spill file for the rest of the RDB.
var errRDBStreamStalled = errors.New("rdb stream parser stalled")

// rdbPipe is a bounded in-memory byte FIFO between the network receiver and the
// goroutine feeding the RDB parser. Writes block (or time out) once the
// configured capacity is queued, which is the backpressure that bounds memory.
type rdbPipe struct {
	capacity int
	chunks   chan []byte
	done     chan struct{}

	closeOnce sync.Once
	pool      sync.Pool

	queued    int64
	highWater int64

	// reader-private state; only the single consumer touches these.
	pending    []byte
	pendingOff int
}

func newRDBPipe(size int) *rdbPipe {
	if size < rdbStreamChunkSize {
		size = rdbStreamChunkSize
	}
	// One chunk is reserved for the chunk the reader is currently copying out,
	// so channel slots plus that chunk never exceed the requested size.
	slots := size / rdbStreamChunkSize
	if slots < 1 {
		slots = 1
	}
	p := &rdbPipe{
		capacity: slots * rdbStreamChunkSize,
		chunks:   make(chan []byte, slots-1),
		done:     make(chan struct{}),
	}
	p.pool.New = func() interface{} { return make([]byte, rdbStreamChunkSize) }
	return p
}

func (p *rdbPipe) get() []byte {
	if v := p.pool.Get(); v != nil {
		if buf, ok := v.([]byte); ok && len(buf) == rdbStreamChunkSize {
			return buf
		}
	}
	return make([]byte, rdbStreamChunkSize)
}

func (p *rdbPipe) put(buf []byte) {
	if cap(buf) < rdbStreamChunkSize {
		return
	}
	p.pool.Put(buf[:rdbStreamChunkSize])
}

func (p *rdbPipe) noteHighWater() {
	cur := atomic.LoadInt64(&p.queued)
	for {
		hw := atomic.LoadInt64(&p.highWater)
		if cur <= hw {
			return
		}
		if atomic.CompareAndSwapInt64(&p.highWater, hw, cur) {
			return
		}
	}
}

// Write queues as much of b as fits before deadline (a zero deadline blocks
// until the bytes are queued or the pipe is closed). The returned count may be
// short when the parser falls behind; the caller then spills the remainder.
func (p *rdbPipe) Write(b []byte, deadline time.Time) (int, error) {
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		d := time.Until(deadline)
		if d <= 0 {
			return 0, errRDBStreamStalled
		}
		timer := time.NewTimer(d)
		defer timer.Stop()
		timeout = timer.C
	}
	written := 0
	for len(b) > 0 {
		n := len(b)
		if n > rdbStreamChunkSize {
			n = rdbStreamChunkSize
		}
		chunk := p.get()
		copy(chunk, b[:n])
		select {
		case p.chunks <- chunk[:n]:
			written += n
			b = b[n:]
			atomic.AddInt64(&p.queued, int64(n))
			p.noteHighWater()
		case <-p.done:
			p.put(chunk)
			return written, io.ErrClosedPipe
		case <-timeout:
			p.put(chunk)
			return written, errRDBStreamStalled
		}
	}
	return written, nil
}

// Read copies queued bytes into b. It returns io.EOF once the pipe is closed
// and every queued byte was consumed.
func (p *rdbPipe) Read(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, nil
	}
	for p.pendingOff >= len(p.pending) {
		p.pending = nil
		p.pendingOff = 0
		select {
		case c := <-p.chunks:
			p.pending = c
		case <-p.done:
			// Drain bytes that were queued before Close, then report EOF.
			select {
			case c := <-p.chunks:
				p.pending = c
			default:
				return 0, io.EOF
			}
		}
	}
	n := copy(b, p.pending[p.pendingOff:])
	p.pendingOff += n
	atomic.AddInt64(&p.queued, -int64(n))
	if p.pendingOff >= len(p.pending) {
		p.put(p.pending)
		p.pending = nil
		p.pendingOff = 0
	}
	return n, nil
}

// Close wakes the reader and any blocked writer. Queued bytes are still
// readable; Close only marks the end of the stream.
func (p *rdbPipe) Close() {
	p.closeOnce.Do(func() { close(p.done) })
}

// rdbStreamSink is the io.Writer handed to the existing receiveRDBWithDiskless
// / receiveRDBWithoutDiskless framing code. It keeps the byte stream ordered
// across the two storage layers: bytes queued in the pipe are the prefix, bytes
// written to the spill file are the suffix, and the feeder appends the suffix
// after the prefix drains.
type rdbStreamSink struct {
	name       string
	pipe       *rdbPipe
	stall      time.Duration
	parseDone  <-chan struct{}
	spillPath  string
	onFallback func()

	spill    *os.File
	fellBack atomic.Bool
	fed      int64
	spilled  int64
}

func (s *rdbStreamSink) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	select {
	case <-s.parseDone:
		// The parser already finished (EOF opcode consumed, or the task was
		// cancelled). Keep the replication stream aligned by dropping the
		// remaining bytes instead of buffering data nobody will parse.
		return len(p), nil
	default:
	}
	if s.fellBack.Load() {
		return s.writeSpill(p)
	}
	deadline := time.Time{}
	if s.stall > 0 {
		deadline = time.Now().Add(s.stall)
	}
	n, err := s.pipe.Write(p, deadline)
	s.fed += int64(n)
	if err == nil {
		return len(p), nil
	}
	if !errors.Is(err, errRDBStreamStalled) {
		return n, err
	}
	if s.spill == nil {
		if ferr := s.openSpill(); ferr != nil {
			return n, ferr
		}
	}
	s.fellBack.Store(true)
	if s.onFallback != nil {
		s.onFallback()
		s.onFallback = nil
	}
	if _, werr := s.spill.Write(p[n:]); werr != nil {
		return n, werr
	}
	s.spilled += int64(len(p) - n)
	return len(p), nil
}

func (s *rdbStreamSink) openSpill() error {
	_ = os.Remove(s.spillPath)
	f, err := os.OpenFile(s.spillPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("open rdb stream spill file %s: %w", s.spillPath, err)
	}
	s.spill = f
	return nil
}

func (s *rdbStreamSink) writeSpill(p []byte) (int, error) {
	if _, err := s.spill.Write(p); err != nil {
		return 0, err
	}
	s.spilled += int64(len(p))
	return len(p), nil
}

// Close flushes the spill file and then closes the pipe so the feeder drains
// the buffered prefix and appends the spilled suffix.
func (s *rdbStreamSink) Close() {
	if s.spill != nil {
		if err := s.spill.Close(); err != nil {
			log.Panicf("[%s] close rdb stream spill file failed. error=[%v]", s.name, err)
		}
		s.spill = nil
	}
	s.pipe.Close()
}

// streamRDBEnabled resolves the StreamRDB switch: an explicit per-reader
// option wins, then the global config default, and finally the mode-derived
// default (on for RDB-only sync, off for full sync with an AOF phase).
func (r *syncStandaloneReader) streamRDBEnabled() bool {
	if !r.opts.SyncRdb {
		return false
	}
	if r.opts.StreamRDB != nil {
		return *r.opts.StreamRDB
	}
	if v := config.Opt.Advanced.StreamRDB; v != nil {
		return *v
	}
	return !r.opts.SyncAof
}

// rdbStream groups the streaming state of one RDB transfer.
type rdbStream struct {
	name      string
	pipe      *rdbPipe
	out       *os.File // pipe write end, written by the feeder
	readEnd   *os.File // our handle to the read end (the loader opens /dev/fd/<n>)
	path      string   // /dev/fd/<n> path handed to rdb.NewLoader
	spillPath string
	sink      *rdbStreamSink

	parseDone chan struct{}
	feedDone  chan struct{}

	dbId int
}

// startRDBStream allocates the bounded pipe and starts the parser and feeder.
// It returns false (without side effects) when the platform cannot expose the
// pipe to rdb.NewLoader, in which case the caller uses the disk path.
func (r *syncStandaloneReader) startRDBStream(spillPath string) (*rdbStream, bool) {
	adv := config.Opt.Advanced
	size := adv.StreamRDBBufferBytes
	if size <= 0 {
		size = defaultRDBStreamBufferBytes
	}
	stall := time.Duration(adv.StreamRDBStallTimeoutSecs) * time.Second
	if adv.StreamRDBStallTimeoutSecs <= 0 {
		stall = defaultRDBStreamStallTimeout
	}
	if r.streamStallTimeout > 0 {
		stall = r.streamStallTimeout
	}

	readEnd, out, err := os.Pipe()
	if err != nil {
		log.Warnf("[%s] create streaming RDB pipe failed, using the disk path. error=[%v]", r.stat.Name, err)
		return nil, false
	}
	// rdb.NewLoader takes a path, not a reader; /dev/fd/<n> is a dup of the pipe
	// read end on Unix. Fd() also switches the descriptor to blocking mode,
	// which is what the loader's bufio.Reader expects.
	path := fmt.Sprintf("/dev/fd/%d", readEnd.Fd())
	probe, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		_ = out.Close()
		_ = readEnd.Close()
		log.Warnf("[%s] streaming RDB is not supported on this platform (open %s failed), using the disk path. error=[%v]", r.stat.Name, path, err)
		return nil, false
	}
	_ = probe.Close()

	s := &rdbStream{
		name:      r.stat.Name,
		pipe:      newRDBPipe(size),
		out:       out,
		readEnd:   readEnd,
		path:      path,
		spillPath: spillPath,
		parseDone: make(chan struct{}),
		feedDone:  make(chan struct{}),
	}
	s.sink = &rdbStreamSink{
		name:      r.stat.Name,
		pipe:      s.pipe,
		stall:     stall,
		parseDone: s.parseDone,
		spillPath: spillPath,
		onFallback: func() {
			r.updateStat(func(st *syncStandaloneReaderStat) { st.RdbStreamFallback = true })
			log.Warnf("[%s] RDB parser is not keeping up; spilling the rest of the RDB to disk for this transfer", r.stat.Name)
		},
	}
	r.updateStat(func(st *syncStandaloneReaderStat) { st.RdbStreaming = true })
	go r.feedRDBStream(s)
	go r.parseRDBStream(s)
	return s, true
}

// parseRDBStream runs the real parser against the pipe path. updateFunc is nil
// on purpose: the loader's progress callback seeks the file, which is illegal
// on a pipe. The feeder reports RdbSentBytes instead.
func (r *syncStandaloneReader) parseRDBStream(s *rdbStream) {
	defer close(s.parseDone)
	// Closing our handle after ParseRDB returned unblocks the feeder with EPIPE
	// once the parser stops reading (it opens its own descriptor).
	defer func() { _ = s.readEnd.Close() }()
	loader := rdb.NewLoader(s.name, nil, s.path, r.ch)
	loader.Budget = r.budget
	s.dbId = loader.ParseRDB(r.ctx)
}

// feedRDBStream moves bytes from the bounded pipe into the parser and then
// appends the spilled tail. It always drains the pipe, even after the parser
// stopped, so the receiver can never block on a dead consumer.
func (r *syncStandaloneReader) feedRDBStream(s *rdbStream) {
	defer close(s.feedDone)
	buf := make([]byte, 128<<10)
	alive := true
	var sent int64
	for {
		n, err := s.pipe.Read(buf)
		if n > 0 && alive {
			if _, werr := s.out.Write(buf[:n]); werr != nil {
				// The parser exited (EOF opcode consumed or cancelled). Stop
				// feeding but keep draining so the receiver never stalls.
				alive = false
				_ = s.out.Close()
			} else {
				sent += int64(n)
				total := sent
				r.updateStat(func(st *syncStandaloneReaderStat) { st.RdbSentBytes = uint64(total) })
			}
			if alive && r.streamFeedDelay > 0 {
				// Test hook: simulate a parser that cannot keep up.
				time.Sleep(r.streamFeedDelay)
			}
		}
		if err == io.EOF {
			break
		}
	}
	if alive && s.sink.fellBack.Load() {
		// The sink closed the spill file before closing the pipe, so the file is
		// complete here. Appending it keeps the byte stream identical to the
		// network order: every byte lands exactly once, in order.
		f, err := os.Open(s.spillPath)
		if err != nil {
			log.Panicf("[%s] open rdb stream spill file for parsing failed. error=[%v]", s.name, err)
		}
		spill := make([]byte, 128<<10)
		for {
			n, rerr := f.Read(spill)
			if n > 0 {
				if _, werr := s.out.Write(spill[:n]); werr != nil {
					break
				}
				sent += int64(n)
				total := sent
				r.updateStat(func(st *syncStandaloneReaderStat) { st.RdbSentBytes = uint64(total) })
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				log.Debugf("[%s] read rdb stream spill file stopped: %v", s.name, rerr)
				break
			}
		}
		_ = f.Close()
	}
	if alive {
		_ = s.out.Close()
	}
}

// waitRDBStream blocks until the streamed RDB was parsed and the feeder
// stopped, then releases the temporary spill file.
func (r *syncStandaloneReader) waitRDBStream(s *rdbStream) {
	<-s.parseDone
	<-s.feedDone
	r.DbId = s.dbId
	if s.sink.fellBack.Load() {
		log.Warnf("[%s] streaming RDB completed after falling back to the disk spool for its tail", r.stat.Name)
	}
	if s.sink.spilled > 0 {
		log.Infof("[%s] streaming RDB: %d bytes parsed from memory, %d bytes spilled to disk", r.stat.Name, s.sink.fed, s.sink.spilled)
	}
	_ = os.Remove(s.spillPath)
}
