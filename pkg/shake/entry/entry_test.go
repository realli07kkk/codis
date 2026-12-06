package entry_test

import (
	"bufio"
	"bytes"
	"io"
	"math/rand"
	"net"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/client/proto"
	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// legacySerializeEntry is the pre-K4 Entry.Serialize implementation
// (bytes.Buffer + proto.Writer + []interface{}), frozen here as the reference
// for the RESP wire format.
func legacySerializeEntry(argv []string) []byte {
	buf := new(bytes.Buffer)
	writer := proto.NewWriter(buf)
	argvInterface := make([]interface{}, len(argv))
	for inx, item := range argv {
		argvInterface[inx] = item
	}
	if err := writer.WriteArgs(argvInterface); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

func entryTestPayload(n int) string {
	payload := make([]byte, n)
	r := rand.New(rand.NewSource(20261206))
	if _, err := r.Read(payload); err != nil {
		panic(err)
	}
	return string(payload)
}

func entryCases() []struct {
	name string
	argv []string
} {
	allBytes := make([]byte, 256)
	for i := range allBytes {
		allBytes[i] = byte(i)
	}
	return []struct {
		name string
		argv []string
	}{
		{"simple", []string{"SET", "user:1", "hello"}},
		{"nil argv", nil},
		{"empty argv", []string{}},
		{"empty args", []string{"SET", "", ""}},
		{"crlf", []string{"SET", "a\r\nb", "x\ry\nz"}},
		{"binary", []string{"RESTORE", "k\x00\xff", string(allBytes)}},
		{"embedded spaces", []string{"SET", "key with space", "value with space"}},
		{"restore large", []string{"RESTORE", "big:key", "0", entryTestPayload(512 * 1024), "REPLACE", "ABSTTL"}},
	}
}

func TestEntrySerializeMatchesLegacy(t *testing.T) {
	for _, tt := range entryCases() {
		t.Run(tt.name, func(t *testing.T) {
			e := entry.NewEntry()
			e.Argv = tt.argv

			want := legacySerializeEntry(tt.argv)
			got := e.Serialize()

			if !bytes.Equal(got, want) {
				t.Fatalf("Serialize bytes differ\ngot  %q\nwant %q", got, want)
			}
			if e.SerializedSize != int64(len(want)) {
				t.Fatalf("SerializedSize = %d, want %d", e.SerializedSize, len(want))
			}
		})
	}
}

func TestEntryWriteToMatchesLegacy(t *testing.T) {
	for _, bufSize := range []int{16, 1 << 20} {
		for _, tt := range entryCases() {
			t.Run(tt.name, func(t *testing.T) {
				e := entry.NewEntry()
				e.Argv = tt.argv

				want := legacySerializeEntry(tt.argv)

				var sink bytes.Buffer
				bw := bufio.NewWriterSize(&sink, bufSize)
				n, err := e.WriteTo(proto.NewWriter(bw))
				if err != nil {
					t.Fatalf("WriteTo error: %v", err)
				}
				if err := bw.Flush(); err != nil {
					t.Fatalf("flush error: %v", err)
				}

				if !bytes.Equal(sink.Bytes(), want) {
					t.Fatalf("WriteTo bytes differ\ngot  %q\nwant %q", sink.Bytes(), want)
				}
				if n != int64(len(want)) {
					t.Fatalf("WriteTo returned %d bytes, want %d", n, len(want))
				}
				// WriteTo must not store the size on the Entry: a key-less entry
				// is broadcast to every target shard, so a field write here
				// races with the reply goroutines of the other shards.
				if e.SerializedSize != 0 {
					t.Fatalf("WriteTo wrote SerializedSize = %d; the size must be returned to the caller only", e.SerializedSize)
				}
			})
		}
	}
}

// TestEntryWriteToPipe performs an end-to-end write through a real net.Conn and
// checks the exact bytes a server would receive.
func TestEntryWriteToPipe(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	e := entry.NewEntry()
	e.DbId = 3
	e.Argv = []string{"RESTORE", "k\r\n", "0", entryTestPayload(128 * 1024), "REPLACE"}
	want := legacySerializeEntry(e.Argv)

	received := make(chan []byte, 1)
	go func() {
		buf := make([]byte, len(want))
		if _, err := io.ReadFull(serverConn, buf); err != nil {
			received <- nil
			return
		}
		received <- buf
	}()

	bw := bufio.NewWriterSize(clientConn, 256*1024)
	n, err := e.WriteTo(proto.NewWriter(bw))
	if err != nil {
		t.Fatalf("WriteTo error: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("flush error: %v", err)
	}
	if n != int64(len(want)) {
		t.Fatalf("WriteTo returned %d bytes, want %d", n, len(want))
	}

	select {
	case got := <-received:
		if !bytes.Equal(got, want) {
			t.Fatalf("server received %d bytes, want %d; bytes differ", len(got), len(want))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for server to receive the entry")
	}
}

var serializeSink []byte

func TestEntrySerializeAllocations(t *testing.T) {
	e := entry.NewEntry()
	e.Argv = []string{"RESTORE", "big:key", "0", entryTestPayload(4096), "REPLACE", "ABSTTL"}

	allocs := testing.AllocsPerRun(100, func() {
		serializeSink = e.Serialize()
	})
	t.Logf("Entry.Serialize allocations per call: %.1f", allocs)
	// One allocation for the returned slice; the old bytes.Buffer +
	// proto.Writer + []interface{} path cost several.
	if allocs > 1 {
		t.Fatalf("Entry.Serialize allocates %.1f times per call, want <= 1", allocs)
	}
}

func TestEntryWriteToAllocations(t *testing.T) {
	e := entry.NewEntry()
	e.Argv = []string{"RESTORE", "big:key", "0", entryTestPayload(4096), "REPLACE", "ABSTTL"}

	bw := bufio.NewWriterSize(io.Discard, 64*1024)
	w := proto.NewWriter(bw)

	allocs := testing.AllocsPerRun(1000, func() {
		if _, err := e.WriteTo(w); err != nil {
			panic(err)
		}
	})
	if err := bw.Flush(); err != nil {
		t.Fatalf("flush error: %v", err)
	}
	t.Logf("Entry.WriteTo allocations per call: %.1f", allocs)
	if allocs != 0 {
		t.Fatalf("Entry.WriteTo allocates %.1f times per call, want 0", allocs)
	}
}
