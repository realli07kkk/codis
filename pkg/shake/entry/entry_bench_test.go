package entry_test

import (
	"bufio"
	"bytes"
	"io"
	"math/rand"
	"strconv"
	"testing"

	"github.com/CodisLabs/codis/pkg/shake/client/proto"
	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// legacySerializeEntryBench is a frozen copy of the pre-K4 Entry.Serialize
// implementation (bytes.Buffer + proto.Writer + []interface{}), used to measure
// the "before" numbers. It must not be changed or replaced by the new code path.
func legacySerializeEntryBench(argv []string) []byte {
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

func benchRestoreEntry(payloadSize int) *entry.Entry {
	payload := make([]byte, payloadSize)
	r := rand.New(rand.NewSource(20261206))
	if _, err := r.Read(payload); err != nil {
		panic(err)
	}
	e := entry.NewEntry()
	e.DbId = 0
	e.Argv = []string{"RESTORE", "bench:key:0000001", "0", string(payload), "REPLACE", "ABSTTL"}
	return e
}

var (
	benchBytesSink []byte
	benchN         int64
)

func BenchmarkEntrySerializeLegacy(b *testing.B) {
	for _, size := range []int{1 << 10, 1 << 18} {
		b.Run("payload="+sizeName(size), func(b *testing.B) {
			e := benchRestoreEntry(size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				benchBytesSink = legacySerializeEntryBench(e.Argv)
			}
		})
	}
}

func BenchmarkEntrySerialize(b *testing.B) {
	for _, size := range []int{1 << 10, 1 << 18} {
		b.Run("payload="+sizeName(size), func(b *testing.B) {
			e := benchRestoreEntry(size)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				benchBytesSink = e.Serialize()
			}
		})
	}
}

func BenchmarkEntryWriteTo(b *testing.B) {
	for _, size := range []int{1 << 10, 1 << 18} {
		b.Run("payload="+sizeName(size), func(b *testing.B) {
			e := benchRestoreEntry(size)
			bw := bufio.NewWriterSize(io.Discard, 256*1024)
			writer := proto.NewWriter(bw)
			b.SetBytes(int64(size))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				n, err := e.WriteTo(writer)
				if err != nil {
					b.Fatal(err)
				}
				benchN = n
			}
			b.StopTimer()
			if err := bw.Flush(); err != nil {
				b.Fatal(err)
			}
		})
	}
}

func sizeName(size int) string {
	if size >= 1<<10 {
		return strconv.Itoa(size>>10) + "KiB"
	}
	return strconv.Itoa(size) + "B"
}
