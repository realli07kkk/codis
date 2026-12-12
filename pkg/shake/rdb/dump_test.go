package rdb

import (
	"strings"
	"testing"
)

func TestConvertStreamRequiresLosslessEncoding(t *testing.T) {
	// 空 listpack、长度、最后 ID、首个 ID、最大删除 ID、累计数以及空消费组。
	base := make([]byte, 10)
	data := append(base, 0x40, 100, 0x40, 100, 0, 0, 0)
	src := makeDump(26, data, 14)
	out, err := ConvertDump(src, true)
	if err != nil || out != makeDump(21, base, 11) {
		t.Fatalf("empty stream: %v", err)
	}
	data[len(data)-1] = 1
	withIDMP := makeDump(26, data, 14)
	if _, err := ConvertDump(withIDMP, true); err == nil || !strings.Contains(err.Error(), "IDMP") {
		t.Fatal("lost stream IDMP state")
	}
	if got, err := ConvertDump(withIDMP, false); err != nil || got != withIDMP {
		t.Fatal("changed same-engine stream")
	}
	corrupt := []byte(src)
	corrupt[1] ^= 1
	if _, err := ConvertDump(string(corrupt), true); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatal("reframed invalid stream")
	}
	if _, err := ConvertDump(makeDump(23, nil, 80), false); err == nil {
		t.Fatal("accepted Valkey path hash as Redis hash")
	}
}
