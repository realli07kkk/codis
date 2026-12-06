package client

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client/proto"
)

// legacyEncodeArgv is the pre-K4 serialization path (bytes.Buffer +
// proto.Writer + []interface{}) kept as a frozen reference for the wire format.
func legacyEncodeArgv(argv []string) []byte {
	buf := new(bytes.Buffer)
	writer := proto.NewWriter(buf)
	argsInterface := make([]interface{}, len(argv))
	for inx, item := range argv {
		argsInterface[inx] = item
	}
	if err := writer.WriteArgs(argsInterface); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func saveRedisBufferSizes(t *testing.T) {
	t.Helper()
	saved := RedisBufferConfig()
	t.Cleanup(func() { SetRedisBufferSizes(saved) })
}

func TestRedisBufferSizeConstants(t *testing.T) {
	if DefaultRedisBufferSize != 256*1024 {
		t.Fatalf("DefaultRedisBufferSize = %d, want %d", DefaultRedisBufferSize, 256*1024)
	}
	if MaxRedisBufferSize != 1<<20 {
		t.Fatalf("MaxRedisBufferSize = %d, want %d", MaxRedisBufferSize, 1<<20)
	}
	if LegacyRedisBufferSizes != (RedisBufferSizes{ReaderSize: 4 << 10, WriterSize: 32 << 10}) {
		t.Fatalf("LegacyRedisBufferSizes = %+v, want 4KiB reader / 32KiB writer", LegacyRedisBufferSizes)
	}
}

func TestRedisBufferConfigDefaultsTo256KiB(t *testing.T) {
	saveRedisBufferSizes(t)
	SetRedisBufferSizes(RedisBufferSizes{})

	want := RedisBufferSizes{ReaderSize: DefaultRedisBufferSize, WriterSize: DefaultRedisBufferSize}
	if got := RedisBufferConfig(); got != want {
		t.Fatalf("RedisBufferConfig() = %+v, want %+v", got, want)
	}
}

func TestSetRedisBufferSizes(t *testing.T) {
	saveRedisBufferSizes(t)

	const (
		k64 = 64 * 1024
		mi1 = 1 << 20
	)
	tests := []struct {
		name string
		in   RedisBufferSizes
		want RedisBufferSizes
	}{
		{"zeros fall back to default", RedisBufferSizes{0, 0}, RedisBufferSizes{DefaultRedisBufferSize, DefaultRedisBufferSize}},
		{"negatives fall back to default", RedisBufferSizes{-1, -4096}, RedisBufferSizes{DefaultRedisBufferSize, DefaultRedisBufferSize}},
		{"default", RedisBufferSizes{DefaultRedisBufferSize, DefaultRedisBufferSize}, RedisBufferSizes{DefaultRedisBufferSize, DefaultRedisBufferSize}},
		{"mixed", RedisBufferSizes{k64, 512 * 1024}, RedisBufferSizes{k64, 512 * 1024}},
		{"max 1MiB", RedisBufferSizes{mi1, mi1}, RedisBufferSizes{mi1, mi1}},
		{"clamped to 1MiB", RedisBufferSizes{2 * mi1, 16 * mi1}, RedisBufferSizes{mi1, mi1}},
		{"legacy sizes stay reachable", LegacyRedisBufferSizes, RedisBufferSizes{4 << 10, 32 << 10}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			applied := SetRedisBufferSizes(tt.in)
			if applied != tt.want {
				t.Fatalf("SetRedisBufferSizes(%+v) = %+v, want %+v", tt.in, applied, tt.want)
			}
			if got := RedisBufferConfig(); got != tt.want {
				t.Fatalf("RedisBufferConfig() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestNewRedisClientBufferSizes checks that NewRedisClient really applies the
// configured sizes to the bufio.Reader / bufio.Writer it creates.
func TestNewRedisClientBufferSizes(t *testing.T) {
	saveRedisBufferSizes(t)
	srv := startFakeRedis(t)

	tests := []RedisBufferSizes{
		{ReaderSize: DefaultRedisBufferSize, WriterSize: DefaultRedisBufferSize},
		{ReaderSize: LegacyRedisReaderBufferSize, WriterSize: LegacyRedisWriterBufferSize},
		{ReaderSize: MaxRedisBufferSize, WriterSize: MaxRedisBufferSize},
	}
	for _, sizes := range tests {
		SetRedisBufferSizes(sizes)
		c := NewRedisClient(context.Background(), srv.addr(), "", "", false, TlsConfig{}, false)
		if got := c.reader.Size(); got != sizes.ReaderSize {
			t.Fatalf("reader.Size() = %d, want %d", got, sizes.ReaderSize)
		}
		if got := c.writer.Size(); got != sizes.WriterSize {
			t.Fatalf("writer.Size() = %d, want %d", got, sizes.WriterSize)
		}
		c.Close()
	}
}

// TestNewRedisClientWritePathWireBytes writes an entry-shaped argv through a
// real connection and checks the exact bytes the fake server receives.
func TestNewRedisClientWritePathWireBytes(t *testing.T) {
	saveRedisBufferSizes(t)
	SetRedisBufferSizes(RedisBufferSizes{ReaderSize: DefaultRedisBufferSize, WriterSize: DefaultRedisBufferSize})
	srv := startFakeRedis(t)
	c := NewRedisClient(context.Background(), srv.addr(), "", "", false, TlsConfig{}, false)
	defer c.Close()

	payload := make([]byte, 128*1024)
	r := rand.New(rand.NewSource(20261206))
	if _, err := r.Read(payload); err != nil {
		t.Fatal(err)
	}
	argv := []string{"RESTORE", "k\r\n\x00", "0", string(payload), "REPLACE", "ABSTTL"}
	want := legacyEncodeArgv(argv)

	n, err := c.protoWriter.WriteStringSlice(argv)
	if err != nil {
		t.Fatalf("WriteStringSlice error: %v", err)
	}
	if n != int64(len(want)) {
		t.Fatalf("WriteStringSlice returned %d bytes, want %d", n, len(want))
	}

	// Nothing may reach the server before Flush: the 256KiB writer buffer keeps
	// the entry in userspace, preserving the existing pipeline semantics.
	time.Sleep(20 * time.Millisecond)
	if got := srv.capturedBytes(); len(got) != 0 {
		t.Fatalf("server received %d bytes before Flush, want 0", len(got))
	}

	c.Flush()
	got := srv.waitForBytes(t, len(want))
	if !bytes.Equal(got, want) {
		t.Fatalf("server received %d bytes, want %d; wire bytes differ", len(got), len(want))
	}
}

// fakeRedisServer is a minimal RESP server: it answers PING with +PONG and every
// other command with +OK while recording the raw bytes it received.
type fakeRedisServer struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn
	raw   bytes.Buffer
	wg    sync.WaitGroup
}

func startFakeRedis(t *testing.T) *fakeRedisServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &fakeRedisServer{ln: ln}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(func() {
		ln.Close()
		s.mu.Lock()
		for _, conn := range s.conns {
			conn.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
	return s
}

func (s *fakeRedisServer) addr() string {
	return s.ln.Addr().String()
}

func (s *fakeRedisServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns = append(s.conns, conn)
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer conn.Close()
			s.handle(conn)
		}()
	}
}

func (s *fakeRedisServer) handle(conn net.Conn) {
	br := bufio.NewReaderSize(conn, 64*1024)
	for {
		argv, raw, err := readRESPCommand(br)
		if err != nil {
			return
		}
		reply := "+OK\r\n"
		if len(argv) > 0 && strings.EqualFold(argv[0], "ping") {
			reply = "+PONG\r\n"
		} else {
			s.mu.Lock()
			s.raw.Write(raw)
			s.mu.Unlock()
		}
		if _, err := io.WriteString(conn, reply); err != nil {
			return
		}
	}
}

func (s *fakeRedisServer) capturedBytes() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]byte(nil), s.raw.Bytes()...)
}

func (s *fakeRedisServer) waitForBytes(t *testing.T, n int) []byte {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := s.capturedBytes(); len(got) >= n {
			return got[:n]
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d bytes, got %d", n, len(s.capturedBytes()))
	return nil
}

func readRESPCommand(br *bufio.Reader) ([]string, []byte, error) {
	var raw []byte
	line, err := br.ReadString('\n')
	if err != nil {
		return nil, raw, err
	}
	raw = append(raw, line...)
	if len(line) < 3 || line[0] != '*' || !strings.HasSuffix(line, "\r\n") {
		return nil, raw, fmt.Errorf("fake redis: expected array header, got %q", line)
	}
	count, err := strconv.Atoi(line[1 : len(line)-2])
	if err != nil {
		return nil, raw, fmt.Errorf("fake redis: bad array length in %q: %w", line, err)
	}
	argv := make([]string, 0, count)
	for i := 0; i < count; i++ {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, raw, err
		}
		raw = append(raw, line...)
		if len(line) < 4 || line[0] != '$' || !strings.HasSuffix(line, "\r\n") {
			return nil, raw, fmt.Errorf("fake redis: expected bulk header, got %q", line)
		}
		size, err := strconv.Atoi(line[1 : len(line)-2])
		if err != nil {
			return nil, raw, fmt.Errorf("fake redis: bad bulk length in %q: %w", line, err)
		}
		payload := make([]byte, size+2)
		if _, err := io.ReadFull(br, payload); err != nil {
			return nil, raw, err
		}
		raw = append(raw, payload...)
		argv = append(argv, string(payload[:size]))
	}
	return argv, raw, nil
}
