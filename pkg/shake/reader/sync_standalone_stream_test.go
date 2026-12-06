package reader

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/client/proto"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// ---------------------------------------------------------------------------
// Shake config helpers
// ---------------------------------------------------------------------------

func useShakeConfig(t *testing.T, mutate func(*config.ShakeOptions)) {
	t.Helper()
	prev := config.Opt
	opt := config.Default()
	if mutate != nil {
		mutate(&opt)
	}
	config.Opt = opt
	t.Cleanup(func() { config.Opt = prev })
}

// ---------------------------------------------------------------------------
// Synthetic RDB fixtures
// ---------------------------------------------------------------------------

func rdbLen(n int) []byte {
	switch {
	case n < 1<<6:
		return []byte{byte(n)}
	case n < 1<<14:
		return []byte{byte(0x40 | (n >> 8)), byte(n)}
	default:
		var buf [5]byte
		buf[0] = 0x80 // 32-bit length, big endian
		binary.BigEndian.PutUint32(buf[1:], uint32(n))
		return buf[:]
	}
}

func writeRDBString(b *bytes.Buffer, s []byte) {
	b.Write(rdbLen(len(s)))
	b.Write(s)
}

// buildTestRDB synthesizes a valid RDB with the parser paths the sync reader
// exercises: AUX fields (including a lua library), two DBs, an expired key (the
// past timestamp is clamped, so the RESTORE pttl stays deterministic across
// runs), an integer-encoded value and rounded payloads whose total size can
// exceed the streaming pipe.
func buildTestRDB(t *testing.T, keys, valueSize int) []byte {
	t.Helper()
	var b bytes.Buffer
	b.WriteString("REDIS0011")

	b.WriteByte(0xFA) // AUX
	writeRDBString(&b, []byte("redis-ver"))
	writeRDBString(&b, []byte("7.2.0"))
	b.WriteByte(0xFA)
	writeRDBString(&b, []byte("repl-stream-db"))
	writeRDBString(&b, []byte("0"))
	b.WriteByte(0xFA)
	writeRDBString(&b, []byte("lua"))
	writeRDBString(&b, []byte("return 1"))

	b.WriteByte(0xFE) // SELECTDB 0
	b.Write(rdbLen(0))
	b.WriteByte(0xFB) // RESIZEDB
	b.Write(rdbLen(keys))
	b.Write(rdbLen(1))

	payload := bytes.Repeat([]byte("x"), valueSize)
	for i := 0; i < keys; i++ {
		if i == 0 {
			b.WriteByte(0xFC) // EXPIRE_MS in the past -> clamped to 1ms
			var ts [8]byte
			binary.LittleEndian.PutUint64(ts[:], uint64(1000))
			b.Write(ts[:])
		}
		if i == 1 {
			b.WriteByte(0xFD) // EXPIRE (seconds) in the past -> clamped to 1ms
			var ts [4]byte
			binary.LittleEndian.PutUint32(ts[:], uint32(1))
			b.Write(ts[:])
		}
		b.WriteByte(0x00) // RDB_TYPE_STRING
		writeRDBString(&b, []byte(fmt.Sprintf("k:%08d", i)))
		writeRDBString(&b, payload)
	}

	b.WriteByte(0xFE) // SELECTDB 1
	b.Write(rdbLen(1))
	b.WriteByte(0x00)
	writeRDBString(&b, []byte("intkey"))
	b.WriteByte(0xC0) // RDB_ENC_INT8
	b.WriteByte(42)

	b.WriteByte(0xFF) // EOF (the loader stops here; the checksum is ignored)
	b.Write(make([]byte, 8))
	return b.Bytes()
}

// ---------------------------------------------------------------------------
// Fake replication source
// ---------------------------------------------------------------------------

type fakeSource struct {
	ln       net.Listener
	rdb      []byte
	diskless bool
	marker   string
	aof      []byte
	offset   int

	mu    sync.Mutex
	conns []net.Conn
	cmds  [][]string
	wg    sync.WaitGroup
}

func startFakeSource(t *testing.T, f *fakeSource) *fakeSource {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	f.ln = ln
	if f.marker == "" {
		f.marker = strings.Repeat("m", RDB_EOF_MARKER_LEN)
	}
	f.wg.Add(1)
	go func() {
		defer f.wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			f.mu.Lock()
			f.conns = append(f.conns, conn)
			f.mu.Unlock()
			f.wg.Add(1)
			go func() {
				defer f.wg.Done()
				f.serve(conn)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		f.mu.Lock()
		for _, c := range f.conns {
			_ = c.Close()
		}
		f.mu.Unlock()
		f.wg.Wait()
	})
	return f
}

func (f *fakeSource) addr() string { return f.ln.Addr().String() }

func writeBulk(w io.Writer, s string) error {
	_, err := fmt.Fprintf(w, "$%d\r\n%s\r\n", len(s), s)
	return err
}

func (f *fakeSource) serve(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	pr := proto.NewReader(br)
	for {
		reply, err := pr.ReadReply()
		if err != nil {
			return
		}
		cmd := client.ArrayString(reply, nil)
		if len(cmd) == 0 {
			continue
		}
		f.mu.Lock()
		f.cmds = append(f.cmds, cmd)
		f.mu.Unlock()

		switch strings.ToLower(cmd[0]) {
		case "ping":
			if _, err := io.WriteString(conn, "+PONG\r\n"); err != nil {
				return
			}
		case "info":
			var err error
			if len(cmd) > 1 && strings.EqualFold(cmd[1], "server") {
				err = writeBulk(conn, "redis_version:7.2.0\r\n")
			} else {
				err = writeBulk(conn, "role:master\r\nrdb_bgsave_in_progress:0\r\n")
			}
			if err != nil {
				return
			}
		case "replconf":
			// REPLCONF ACK is a one-way heartbeat: real servers never reply.
			if len(cmd) > 1 && strings.EqualFold(cmd[1], "ack") {
				continue
			}
			if _, err := io.WriteString(conn, "+OK\r\n"); err != nil {
				return
			}
		case "psync", "sync":
			if _, err := fmt.Fprintf(conn, "+FULLRESYNC %s %d\r\n", strings.Repeat("r", 40), f.offset); err != nil {
				return
			}
			if f.diskless {
				if _, err := io.WriteString(conn, "$EOF:"+f.marker+"\r\n"); err != nil {
					return
				}
				if _, err := conn.Write(f.rdb); err != nil {
					return
				}
				if _, err := io.WriteString(conn, f.marker); err != nil {
					return
				}
			} else {
				if _, err := fmt.Fprintf(conn, "$%d\r\n", len(f.rdb)); err != nil {
					return
				}
				if _, err := conn.Write(f.rdb); err != nil {
					return
				}
			}
			if len(f.aof) > 0 {
				if _, err := conn.Write(f.aof); err != nil {
					return
				}
			}
			// Keep the connection open (the client may still ACK offsets or
			// read the incremental stream) and drain incoming commands.
			_, _ = io.Copy(io.Discard, br)
			return
		default:
			if _, err := io.WriteString(conn, "+OK\r\n"); err != nil {
				return
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Reader drivers
// ---------------------------------------------------------------------------

// startSyncReader builds a real sync reader against the fake source. The
// caller must have chdir'ed into a temp dir: the reader keeps its state next to
// the working directory. setup runs after construction and before the reader
// goroutine starts, so it can install test hooks without racing.
func startSyncReader(t *testing.T, src *fakeSource, opts *SyncReaderOptions, setup func(*syncStandaloneReader)) (*syncStandaloneReader, <-chan *entry.Entry) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := NewSyncStandaloneReader(ctx, opts).(*syncStandaloneReader)
	if setup != nil {
		setup(r)
	}
	chans := r.StartRead(ctx)
	if len(chans) != 1 {
		t.Fatalf("sync reader returned %d channels, want 1", len(chans))
	}
	t.Cleanup(cancel)
	return r, chans[0]
}

func collectEntries(t *testing.T, ch <-chan *entry.Entry, timeout time.Duration) []*entry.Entry {
	t.Helper()
	var out []*entry.Entry
	deadline := time.After(timeout)
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				return out
			}
			out = append(out, e)
		case <-deadline:
			t.Fatalf("timed out waiting for entries (got %d)", len(out))
		}
	}
}

func assertSameEntries(t *testing.T, want, got []*entry.Entry) {
	t.Helper()
	if len(want) != len(got) {
		t.Fatalf("entry count differs: disk=%d stream=%d", len(want), len(got))
	}
	for i := range want {
		if want[i].DbId != got[i].DbId {
			t.Fatalf("entry %d db differs: disk=%d stream=%d", i, want[i].DbId, got[i].DbId)
		}
		if len(want[i].Argv) != len(got[i].Argv) {
			t.Fatalf("entry %d argv len differs: disk=%v stream=%v", i, want[i].Argv, got[i].Argv)
		}
		for j := range want[i].Argv {
			if want[i].Argv[j] != got[i].Argv[j] {
				t.Fatalf("entry %d arg %d differs: disk=%q stream=%q", i, j, want[i].Argv[j], got[i].Argv[j])
			}
		}
	}
}

// runRDBOnlySync drives one RDB-only sync (ModeRDB shape) and returns the full
// entry stream.
func runRDBOnlySync(t *testing.T, data []byte, diskless, stream bool) (*syncStandaloneReader, []*entry.Entry) {
	t.Helper()
	src := startFakeSource(t, &fakeSource{rdb: data, diskless: diskless})
	streamFlag := stream
	r, ch := startSyncReader(t, src, &SyncReaderOptions{
		Address:     src.addr(),
		SyncRdb:     true,
		SyncAof:     false,
		TryDiskless: diskless,
		StreamRDB:   &streamFlag,
	}, nil)
	return r, collectEntries(t, ch, 60*time.Second)
}

// ---------------------------------------------------------------------------
// (b) StreamRDB switch defaults
// ---------------------------------------------------------------------------

func TestStreamRDBDefaults(t *testing.T) {
	useShakeConfig(t, nil)

	opt := config.Default()
	if opt.Advanced.StreamRDB != nil {
		t.Fatalf("StreamRDB default = %v, want nil (auto)", *opt.Advanced.StreamRDB)
	}
	if got, want := opt.Advanced.StreamRDBBufferBytes, 64<<20; got != want {
		t.Fatalf("StreamRDBBufferBytes default = %d, want %d", got, want)
	}
	if got, want := opt.Advanced.StreamRDBStallTimeoutSecs, 5; got != want {
		t.Fatalf("StreamRDBStallTimeoutSecs default = %d, want %d", got, want)
	}

	rdbMode := &syncStandaloneReader{opts: &SyncReaderOptions{SyncRdb: true, SyncAof: false}}
	if !rdbMode.streamRDBEnabled() {
		t.Fatal("ModeRDB (SyncAof=false) must default to streaming")
	}
	syncMode := &syncStandaloneReader{opts: &SyncReaderOptions{SyncRdb: true, SyncAof: true}}
	if syncMode.streamRDBEnabled() {
		t.Fatal("ModeSync (SyncAof=true) must default to the disk path")
	}

	on := true
	explicitOn := &syncStandaloneReader{opts: &SyncReaderOptions{SyncRdb: true, SyncAof: true, StreamRDB: &on}}
	if !explicitOn.streamRDBEnabled() {
		t.Fatal("explicit StreamRDB=true must win in ModeSync")
	}
	off := false
	explicitOff := &syncStandaloneReader{opts: &SyncReaderOptions{SyncRdb: true, SyncAof: false, StreamRDB: &off}}
	if explicitOff.streamRDBEnabled() {
		t.Fatal("explicit StreamRDB=false must win in ModeRDB")
	}
	if noRDB := (&syncStandaloneReader{opts: &SyncReaderOptions{SyncRdb: false, SyncAof: false}}); noRDB.streamRDBEnabled() {
		t.Fatal("SyncRdb=false must never stream")
	}

	// The global config switch can explicitly enable it for ModeSync.
	useShakeConfig(t, func(o *config.ShakeOptions) { o.Advanced.StreamRDB = &on })
	if !syncMode.streamRDBEnabled() {
		t.Fatal("config.Advanced.StreamRDB=true must enable streaming in ModeSync")
	}
}

// ---------------------------------------------------------------------------
// (a) + (c) + (f) streaming and disk produce identical entries
// ---------------------------------------------------------------------------

func TestStreamRDBMatchesDiskParse(t *testing.T) {
	useShakeConfig(t, func(o *config.ShakeOptions) {
		// Small pipe so the fixture is larger than the configured window.
		o.Advanced.StreamRDBBufferBytes = 256 << 10
	})
	t.Chdir(t.TempDir())

	data := buildTestRDB(t, 400, 4<<10) // ~1.7MB
	if len(data) <= 256<<10 {
		t.Fatalf("fixture too small: %d bytes", len(data))
	}

	for _, diskless := range []bool{false, true} {
		name := "length-framed"
		if diskless {
			name = "diskless-eof-framed"
		}
		t.Run(name, func(t *testing.T) {
			_, diskEntries := runRDBOnlySync(t, data, diskless, false)
			if len(diskEntries) == 0 {
				t.Fatal("disk mode produced no entries")
			}

			// Status readers race with the receive/parse goroutines on purpose:
			// under -race this checks the statMu/snapshot discipline.
			stop := make(chan struct{})
			var wg sync.WaitGroup
			streamReader, streamEntries := func() (*syncStandaloneReader, []*entry.Entry) {
				src := startFakeSource(t, &fakeSource{rdb: data, diskless: diskless})
				streamFlag := true
				r, ch := startSyncReader(t, src, &SyncReaderOptions{
					Address:     src.addr(),
					SyncRdb:     true,
					SyncAof:     false,
					TryDiskless: diskless,
					StreamRDB:   &streamFlag,
				}, nil)
				for i := 0; i < 3; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						for {
							select {
							case <-stop:
								return
							default:
							}
							_ = r.Status()
							_ = r.StatusString()
							_ = r.StatusConsistent()
						}
					}()
				}
				entries := collectEntries(t, ch, 60*time.Second)
				close(stop)
				wg.Wait()
				return r, entries
			}()

			if len(streamEntries) == 0 {
				t.Fatal("stream mode produced no entries")
			}
			assertSameEntries(t, diskEntries, streamEntries)

			stat := streamReader.snapshotStat()
			if !stat.RdbStreaming {
				t.Fatal("status must report the streaming RDB path")
			}
			if stat.RdbStreamFallback {
				t.Fatal("fast parser must not trigger the disk fallback")
			}
			if stat.RdbSentBytes == 0 {
				t.Fatal("streaming must report parsed bytes in rdb_sent_bytes")
			}
			if streamReader.stream == nil {
				t.Fatal("stream state missing")
			}
			pipe := streamReader.stream.pipe
			if hw := atomic.LoadInt64(&pipe.highWater); hw > int64(pipe.capacity) {
				t.Fatalf("pipe high-water %d exceeds capacity %d", hw, pipe.capacity)
			}
			// The whole RDB is larger than the pipe: memory stayed bounded.
			if pipe.capacity >= len(data) {
				t.Fatalf("test setup invalid: pipe %d >= rdb %d", pipe.capacity, len(data))
			}
		})
	}
}

// ---------------------------------------------------------------------------
// (c) bounded pipe applies backpressure without deadlocking
// ---------------------------------------------------------------------------

func TestRDBPipeBackpressure(t *testing.T) {
	p := newRDBPipe(4 * rdbStreamChunkSize)
	payload := make([]byte, 4<<20)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	writerDone := make(chan int, 1)
	go func() {
		written := 0
		for written < len(payload) {
			n, err := p.Write(payload[written:], time.Time{})
			written += n
			if err != nil {
				t.Errorf("pipe write: %v", err)
				break
			}
		}
		p.Close()
		writerDone <- written
	}()

	// No reader yet: the writer must block with at most capacity queued.
	time.Sleep(100 * time.Millisecond)
	select {
	case <-writerDone:
		t.Fatal("writer finished without a reader; backpressure missing")
	default:
	}
	if q := atomic.LoadInt64(&p.queued); q > int64(p.capacity) {
		t.Fatalf("queued %d exceeds capacity %d", q, p.capacity)
	}
	if hw := atomic.LoadInt64(&p.highWater); hw > int64(p.capacity) {
		t.Fatalf("high-water %d exceeds capacity %d", hw, p.capacity)
	}

	var out bytes.Buffer
	buf := make([]byte, 64<<10)
	for {
		n, err := p.Read(buf)
		if n > 0 {
			out.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("pipe read: %v", err)
		}
	}
	if got := <-writerDone; got != len(payload) {
		t.Fatalf("writer reported %d bytes, want %d", got, len(payload))
	}
	if !bytes.Equal(out.Bytes(), payload) {
		t.Fatal("pipe reordered or lost bytes")
	}
	if q := atomic.LoadInt64(&p.queued); q != 0 {
		t.Fatalf("queued after drain = %d, want 0", q)
	}
}

// ---------------------------------------------------------------------------
// (d) automatic fallback to the disk spill when the parser cannot keep up
// ---------------------------------------------------------------------------

func TestStreamRDBFallbackOnSlowParser(t *testing.T) {
	useShakeConfig(t, func(o *config.ShakeOptions) {
		o.Advanced.StreamRDBBufferBytes = 256 << 10
	})
	t.Chdir(t.TempDir())

	data := buildTestRDB(t, 600, 4<<10) // ~2.5MB
	_, diskEntries := runRDBOnlySync(t, data, false, false)

	src := startFakeSource(t, &fakeSource{rdb: data})
	streamFlag := true
	r, ch := startSyncReader(t, src, &SyncReaderOptions{
		Address:   src.addr(),
		SyncRdb:   true,
		SyncAof:   false,
		StreamRDB: &streamFlag,
	}, func(r *syncStandaloneReader) {
		// Simulate a parser that cannot keep up: the feeder drains 128KiB every
		// 100ms, so the 256KiB pipe fills and the receiver hits the stall timeout.
		r.streamFeedDelay = 100 * time.Millisecond
		r.streamStallTimeout = 50 * time.Millisecond
	})

	entries := collectEntries(t, ch, 120*time.Second)
	assertSameEntries(t, diskEntries, entries)

	stat := r.snapshotStat()
	if !stat.RdbStreaming {
		t.Fatal("status must report the streaming RDB path")
	}
	if !stat.RdbStreamFallback {
		t.Fatal("slow parser must trigger the automatic disk fallback")
	}
	stream := r.stream
	if stream == nil {
		t.Fatal("stream state missing")
	}
	if !stream.sink.fellBack.Load() {
		t.Fatal("sink did not record the fallback")
	}
	if stream.sink.fed == 0 || stream.sink.spilled == 0 {
		t.Fatalf("fallback must mix streamed (%d) and spilled (%d) bytes", stream.sink.fed, stream.sink.spilled)
	}
	if total := stream.sink.fed + stream.sink.spilled; total != int64(len(data)) {
		t.Fatalf("streamed+spilled = %d bytes, want %d (no byte lost or duplicated)", total, len(data))
	}
	// Both streaming goroutines must have ended (sendRDB waits for them).
	select {
	case <-stream.parseDone:
	default:
		t.Fatal("parser goroutine still running")
	}
	select {
	case <-stream.feedDone:
	default:
		t.Fatal("feeder goroutine still running")
	}
	if _, err := os.Stat(stream.spillPath); !os.IsNotExist(err) {
		t.Fatalf("spill file was not removed: %v", err)
	}
}

// ---------------------------------------------------------------------------
// (e) diskless framing and the AOF phase after the RDB phase
// ---------------------------------------------------------------------------

const testAOF = "*3\r\n$3\r\nSET\r\n$7\r\nafter:1\r\n$1\r\nv\r\n"

// TestStreamRDBModeSyncAOFPhase runs the full-sync shape (RDB then AOF) with
// streaming explicitly enabled and compares it with the disk baseline: the RDB
// entries must be identical and the incremental command must arrive after it.
func TestStreamRDBModeSyncAOFPhase(t *testing.T) {
	useShakeConfig(t, nil)
	t.Chdir(t.TempDir())

	data := buildTestRDB(t, 50, 1024)

	run := func(stream bool) []*entry.Entry {
		src := startFakeSource(t, &fakeSource{rdb: data, aof: []byte(testAOF), offset: 1000})
		streamFlag := stream
		ctx, cancel := context.WithCancel(context.Background())
		r := NewSyncStandaloneReader(ctx, &SyncReaderOptions{
			Address:   src.addr(),
			SyncRdb:   true,
			SyncAof:   true,
			StreamRDB: &streamFlag,
		}).(*syncStandaloneReader)
		ch := r.StartRead(ctx)[0]

		var got []*entry.Entry
		sawAOF := false
		timeout := time.After(60 * time.Second)
		for !sawAOF {
			select {
			case e, ok := <-ch:
				if !ok {
					t.Fatal("reader stopped before the AOF phase")
				}
				got = append(got, e)
				if len(e.Argv) == 3 && strings.EqualFold(e.Argv[0], "set") && e.Argv[1] == "after:1" {
					sawAOF = true
				}
			case <-timeout:
				t.Fatalf("timed out waiting for the AOF entry (stream=%v)", stream)
			}
		}
		cancel()
		// sendAOF returns on cancel and closes the channel; drain the tail.
		for e := range chanWithTimeout(t, ch, 30*time.Second) {
			got = append(got, e)
		}
		// Give the replconf-ack goroutine (100ms ticker) time to observe the
		// cancel before the fake source closes the connection.
		time.Sleep(250 * time.Millisecond)
		stat := r.snapshotStat()
		if stat.RdbStreaming != stream {
			t.Fatalf("rdb_streaming = %v, want %v", stat.RdbStreaming, stream)
		}
		return got
	}

	diskEntries := run(false)
	streamEntries := run(true)
	assertSameEntries(t, diskEntries, streamEntries)

	last := streamEntries[len(streamEntries)-1]
	if !strings.EqualFold(last.Argv[0], "set") || last.Argv[1] != "after:1" {
		t.Fatalf("AOF phase must be last, got %v", last.Argv[0])
	}
}

// chanWithTimeout forwards entries from ch and reports a failure if ch does not
// close in time.
func chanWithTimeout(t *testing.T, ch <-chan *entry.Entry, timeout time.Duration) <-chan *entry.Entry {
	t.Helper()
	out := make(chan *entry.Entry, 1024)
	go func() {
		defer close(out)
		deadline := time.After(timeout)
		for {
			select {
			case e, ok := <-ch:
				if !ok {
					return
				}
				out <- e
			case <-deadline:
				t.Errorf("entries channel did not close after cancel")
				return
			}
		}
	}()
	return out
}
