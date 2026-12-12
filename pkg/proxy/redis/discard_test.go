package redis

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestDiscardReply(t *testing.T) {
	// 让错误行的 CR 和 LF 分别落在两个缓冲区。
	wire := "-12345678901234\r\n*4\r\n$-1\r\n*2\r\n-ERR nested\r\n:12\r\n$3\r\nabc\r\n*-1\r\n+OK\r\n"
	dec := NewDecoderSize(strings.NewReader(wire), 16)
	for _, want := range []struct {
		typ     RespType
		summary string
	}{
		{TypeError, "12345"}, {TypeArray, ""}, {TypeString, ""},
	} {
		typ, summary, err := dec.DiscardReply(5)
		if err != nil || typ != want.typ || string(summary) != want.summary {
			t.Fatalf("type=%v summary=%q error=%v", typ, summary, err)
		}
	}
	for _, malformed := range []string{"$3\r\nabcZZ", "*2\r\n+OK\r\n", "-bad\n", "$-2\r\n", "*-2\r\n", "$536870913\r\n", "*1048577\r\n", "?\r\n"} {
		d := NewDecoder(strings.NewReader(malformed))
		if _, _, err := d.DiscardReply(4); err == nil {
			t.Fatalf("accepted %q", malformed)
		}
		if _, _, err := d.DiscardReply(4); err != ErrFailedDecoder {
			t.Fatalf("decoder not failed: %v", err)
		}
	}
}

func TestDiscardLargeReplyAllocations(t *testing.T) {
	const n = 2 << 20
	wire := []byte(fmt.Sprintf("*2\r\n$%d\r\n%s\r\n+OK\r\n", n, strings.Repeat("x", n)))
	reader := bytes.NewReader(wire)
	dec := NewDecoderSize(reader, 4096)
	if allocs := testing.AllocsPerRun(10, func() {
		reader.Reset(wire)
		if typ, _, err := dec.DiscardReply(256); typ != TypeArray || err != nil {
			t.Fatal(typ, err)
		}
	}); allocs != 0 {
		t.Fatalf("discarding a 2 MiB reply allocated %.1f objects", allocs)
	}
}
