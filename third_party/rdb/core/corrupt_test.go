package core

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"

	"github.com/hdt3213/rdb/model"
)

// rdbLenBytes encodes an RDB length the way rdbSaveLen does: 6-bit, 14-bit,
// 32-bit (0x80) or 64-bit (0x81) preceded length.
func rdbLenBytes(n uint64) []byte {
	switch {
	case n < 1<<6:
		return []byte{byte(n)}
	case n < 1<<14:
		return []byte{byte(n>>8) | 0x40, byte(n)}
	case n <= 0xFFFFFFFF:
		return []byte{0x80, byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)}
	default:
		buf := make([]byte, 9)
		buf[0] = 0x81
		binary.BigEndian.PutUint64(buf[1:], n)
		return buf
	}
}

// rdbStrBytes encodes a plain string value (length prefix + payload).
func rdbStrBytes(s string) []byte {
	b := rdbLenBytes(uint64(len(s)))
	return append(b, s...)
}

func corruptHeader() []byte {
	return []byte("VALKEY081")
}

// parseErr parses buf and returns the parse error; a nil return means the
// decoder accepted corrupt input.
func parseErr(buf []byte) error {
	return NewDecoder(bytes.NewReader(buf)).Parse(func(model.RedisObject) bool {
		return true
	})
}

// TestPathHashRejectsTruncatedReads: the declared path_count/field_count are
// loop bounds only. A file that declares two paths but stops in the middle of
// the first field/value pair must fail the parse, not silently succeed.
func TestPathHashRejectsTruncatedReads(t *testing.T) {
	buf := corruptHeader()
	buf = append(buf, typePathHash)
	buf = append(buf, rdbStrBytes("ph")...)      // key
	buf = append(buf, rdbLenBytes(2)...)         // path_count = 2 (declared)
	buf = append(buf, rdbStrBytes("/api/v1")...) // first path
	buf = append(buf, rdbLenBytes(1)...)         // field_count = 1
	buf = append(buf, rdbStrBytes("worker")...)  // field name, value truncated

	if err := parseErr(buf); err == nil {
		t.Fatal("truncated path hash was accepted")
	}
}

// TestPathHashHugeCountsFailFast: declaring 2^40 paths (or 2^40 fields) with
// almost no data must fail on the first short read instead of preallocating
// gigabytes. The elapsed bound catches a regression to size-hinted maps.
func TestPathHashHugeCountsFailFast(t *testing.T) {
	const huge = uint64(1) << 40

	cases := map[string]func() []byte{
		"huge path_count": func() []byte {
			buf := corruptHeader()
			buf = append(buf, typePathHash)
			buf = append(buf, rdbStrBytes("ph")...)
			buf = append(buf, rdbLenBytes(huge)...)
			return buf
		},
		"huge field_count": func() []byte {
			buf := corruptHeader()
			buf = append(buf, typePathHash)
			buf = append(buf, rdbStrBytes("ph")...)
			buf = append(buf, rdbLenBytes(1)...)
			buf = append(buf, rdbStrBytes("/api/v1")...)
			buf = append(buf, rdbLenBytes(huge)...)
			return buf
		},
	}

	for name, build := range cases {
		t.Run(name, func(t *testing.T) {
			buf := build()
			start := time.Now()
			if err := parseErr(buf); err == nil {
				t.Fatal("corrupt path hash with a huge declared count was accepted")
			}
			if elapsed := time.Since(start); !testing.Short() && elapsed > 2*time.Second {
				t.Fatalf("corrupt path hash took %v, want a fast failure", elapsed)
			}
		})
	}
}

// TestStreamRejectsTruncatedReads: a stream that declares one listpack but
// carries no payload must fail the parse rather than return a partial object.
func TestStreamRejectsTruncatedReads(t *testing.T) {
	buf := corruptHeader()
	buf = append(buf, typeStreamListPacks3)
	buf = append(buf, rdbStrBytes("stream:cut")...)
	buf = append(buf, rdbLenBytes(1)...) // one listpack declared, nothing follows

	if err := parseErr(buf); err == nil {
		t.Fatal("truncated stream was accepted")
	}
}
