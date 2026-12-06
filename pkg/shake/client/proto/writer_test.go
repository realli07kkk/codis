package proto_test

import (
	"bufio"
	"bytes"
	"io"
	"math/rand"
	"strconv"
	"strings"
	"testing"

	"github.com/CodisLabs/codis/pkg/shake/client/proto"
)

// legacyWriteArgs is the pre-K4 serialization path (bytes.Buffer + proto.Writer
// + []interface{}) kept as a frozen reference for the wire format.
func legacyWriteArgs(argv []string) []byte {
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

func binaryPayload(n int) string {
	payload := make([]byte, n)
	r := rand.New(rand.NewSource(20261206))
	if _, err := r.Read(payload); err != nil {
		panic(err)
	}
	return string(payload)
}

func argvCases() []struct {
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
		{"empty argv", []string{}},
		{"single arg", []string{"PING"}},
		{"empty args", []string{"SET", "", ""}},
		{"crlf", []string{"SET", "a\r\nb", "x\ry\nz"}},
		{"binary", []string{"RESTORE", "k\x00\xff", string(allBytes)}},
		{"embedded spaces", []string{"SET", "key with space", "value with space"}},
		{"dollar and star", []string{"*3\r\n$3\r\n", "$0\r\n"}},
		{"large restore", []string{"RESTORE", "big:key", "0", binaryPayload(512 * 1024), "REPLACE", "ABSTTL"}},
		{"many args", append([]string{"MSET"}, repeatArgs(1000)...)},
	}
}

func repeatArgs(n int) []string {
	argv := make([]string, 0, n)
	for i := 0; i < n; i++ {
		argv = append(argv, "key:"+strings.Repeat("k", i%32), "value")
	}
	return argv
}

func TestWriteStringSliceMatchesWriteArgs(t *testing.T) {
	sizes := []int{16, 4 * 1024, 1 << 20}
	for _, bufSize := range sizes {
		for _, tt := range argvCases() {
			t.Run(tt.name+"/buf"+strconv.Itoa(bufSize), func(t *testing.T) {
				want := legacyWriteArgs(tt.argv)

				var sink bytes.Buffer
				bw := bufio.NewWriterSize(&sink, bufSize)
				w := proto.NewWriter(bw)
				n, err := w.WriteStringSlice(tt.argv)
				if err != nil {
					t.Fatalf("WriteStringSlice(%v) error: %v", tt.name, err)
				}
				if err := bw.Flush(); err != nil {
					t.Fatalf("flush error: %v", err)
				}

				if !bytes.Equal(sink.Bytes(), want) {
					t.Fatalf("wire bytes differ\ngot  %q\nwant %q", sink.Bytes(), want)
				}
				if n != int64(len(want)) {
					t.Fatalf("WriteStringSlice returned %d bytes, want %d", n, len(want))
				}
			})
		}
	}
}

// TestWireFormatLiteral pins the RESP encoding to literal bytes so that the
// reference implementation cannot drift together with the code under test.
func TestWireFormatLiteral(t *testing.T) {
	tests := []struct {
		name string
		argv []string
		want string
	}{
		{"simple", []string{"SET", "k", "v"}, "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1\r\nv\r\n"},
		{"empty argv", []string{}, "*0\r\n"},
		{"empty args", []string{"SET", "", ""}, "*3\r\n$3\r\nSET\r\n$0\r\n\r\n$0\r\n\r\n"},
		{"crlf payload", []string{"SET", "a\r\nb"}, "*2\r\n$3\r\nSET\r\n$4\r\na\r\nb\r\n"},
		{"binary payload", []string{"GET", "\x00\xff"}, "*2\r\n$3\r\nGET\r\n$2\r\n\x00\xff\r\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := legacyWriteArgs(tt.argv); string(got) != tt.want {
				t.Fatalf("WriteArgs bytes = %q, want %q", got, tt.want)
			}

			var sink bytes.Buffer
			bw := bufio.NewWriterSize(&sink, 16)
			if _, err := proto.NewWriter(bw).WriteStringSlice(tt.argv); err != nil {
				t.Fatalf("WriteStringSlice error: %v", err)
			}
			if err := bw.Flush(); err != nil {
				t.Fatalf("flush error: %v", err)
			}
			if got := sink.String(); got != tt.want {
				t.Fatalf("WriteStringSlice bytes = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestAppendStringSliceMatchesWriteArgs(t *testing.T) {
	for _, tt := range argvCases() {
		t.Run(tt.name, func(t *testing.T) {
			want := legacyWriteArgs(tt.argv)

			dst := make([]byte, 0, proto.StringSliceSize(tt.argv))
			got := proto.AppendStringSlice(dst, tt.argv)
			if !bytes.Equal(got, want) {
				t.Fatalf("AppendStringSlice bytes differ\ngot  %q\nwant %q", got, want)
			}
			if gotSize := proto.StringSliceSize(tt.argv); gotSize != len(want) {
				t.Fatalf("StringSliceSize = %d, want %d", gotSize, len(want))
			}
		})
	}
}

func TestWriteStringSliceAllocations(t *testing.T) {
	argv := []string{"RESTORE", "big:key", "0", binaryPayload(4096), "REPLACE", "ABSTTL"}

	// A preallocated writer over io.Discard exercises the steady-state path:
	// the bufio buffer flushes to io.Discard, which never allocates.
	bw := bufio.NewWriterSize(io.Discard, 64*1024)
	w := proto.NewWriter(bw)

	allocs := testing.AllocsPerRun(1000, func() {
		if _, err := w.WriteStringSlice(argv); err != nil {
			panic(err)
		}
	})
	if err := bw.Flush(); err != nil {
		t.Fatalf("flush error: %v", err)
	}
	t.Logf("WriteStringSlice allocations per call: %.1f", allocs)
	if allocs != 0 {
		t.Fatalf("WriteStringSlice allocates %.1f times per call, want 0", allocs)
	}
}

// failingWriter accepts at most limit bytes and then fails, to pin the byte
// count returned on a partial write.
type failingWriter struct {
	limit   int
	written int
}

func (f *failingWriter) write(p []byte) (int, error) {
	remaining := f.limit - f.written
	if len(p) > remaining {
		f.written = f.limit
		return remaining, io.ErrShortWrite
	}
	f.written += len(p)
	return len(p), nil
}

func (f *failingWriter) Write(p []byte) (int, error) {
	return f.write(p)
}

func (f *failingWriter) WriteString(s string) (int, error) {
	return f.write([]byte(s))
}

func (f *failingWriter) WriteByte(b byte) error {
	_, err := f.write([]byte{b})
	return err
}

func TestWriteStringSlicePartialWriteCount(t *testing.T) {
	// "*3\r\n" (4 bytes) + "$" (1 byte) fit, then "$3\r\n" cannot be written.
	fw := &failingWriter{limit: 5}
	w := proto.NewWriter(fw)
	n, err := w.WriteStringSlice([]string{"SET", "k", "v"})
	if err == nil {
		t.Fatal("WriteStringSlice returned nil error on a short write")
	}
	if n != 5 {
		t.Fatalf("WriteStringSlice returned %d bytes on short write, want 5", n)
	}
}
