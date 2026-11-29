package core

import (
	"bytes"
	"os"
	"testing"

	"github.com/hdt3213/rdb/model"
)

// TestParseValkey92RDB parses a mixed-type snapshot written by the Valkey 9.2
// based codis-server (magic "VALKEY", version 81). The fixture was produced by
// BGSAVE after loading:
//
//	str:plain, {tag}:str:1, expire:seconds (EX 31536000), list:small, list:big,
//	zset:small (listpack), zset:btree (OBJ_ENCODING_BTREE, saved as ZSET_2),
//	hash:small (listpack), hash:big (hashtable), hfe:fields (HPEXPIRE on one
//	field, saved as HASH_2 type 22), set:small (listpack), set:ints (intset),
//	set:big (hashtable), ph:tree (Path Hash with two paths, type 23),
//	stream:events (XADD with MAXLEN 3, saved as STREAM_LISTPACKS_3 type 21).
func TestParseValkey92RDB(t *testing.T) {
	f, err := os.Open("testdata/valkey92.rdb")
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	defer f.Close()

	types := map[string]int{}
	var expiring int
	var hfe *model.HashObject
	var pathHash *model.PathHashObject
	var btreeZSet *model.ZSetObject
	var stream *model.StreamObject

	dec := NewDecoder(f)
	if err := dec.Parse(func(object model.RedisObject) bool {
		types[object.GetType()]++
		if object.GetExpiration() != nil {
			expiring++
		}
		switch o := object.(type) {
		case *model.HashObject:
			if len(o.FieldExpirations) != 0 {
				hfe = o
			}
		case *model.PathHashObject:
			pathHash = o
		case *model.ZSetObject:
			if o.GetKey() == "zset:btree" {
				btreeZSet = o
			}
		case *model.StreamObject:
			stream = o
		}
		return true
	}); err != nil {
		t.Fatalf("parse Valkey 9.2 RDB: %v", err)
	}

	if got, want := types[model.StringType], 3; got != want {
		t.Errorf("string keys = %d, want %d", got, want)
	}
	if got, want := types[model.ListType], 2; got != want {
		t.Errorf("list keys = %d, want %d", got, want)
	}
	if got, want := types[model.ZSetType], 2; got != want {
		t.Errorf("zset keys = %d, want %d", got, want)
	}
	if got, want := types[model.HashType], 3; got != want {
		t.Errorf("hash keys = %d, want %d", got, want)
	}
	if got, want := types[model.SetType], 3; got != want {
		t.Errorf("set keys = %d, want %d", got, want)
	}
	if got, want := types[model.PathHashType], 1; got != want {
		t.Errorf("pathhash keys = %d, want %d", got, want)
	}
	if got, want := types[model.StreamType], 1; got != want {
		t.Errorf("stream keys = %d, want %d", got, want)
	}
	if got, want := expiring, 1; got != want {
		t.Errorf("keys with ttl = %d, want %d", got, want)
	}
	if got, want := len(types), 7; got != want {
		t.Errorf("distinct types = %v, want %d entries", types, want)
	}

	// zset:btree holds 130 members (above zset-max-listpack-entries), so it is
	// stored as RDB_TYPE_ZSET_2 with binary doubles.
	if btreeZSet == nil {
		t.Fatal("zset:btree was not parsed")
	}
	if got, want := btreeZSet.GetElemCount(), 130; got != want {
		t.Errorf("zset:btree members = %d, want %d", got, want)
	}
	if got, want := btreeZSet.GetEncoding(), model.ZSet2Encoding; got != want {
		t.Errorf("zset:btree encoding = %q, want %q", got, want)
	}

	// hfe:fields is saved as RDB_TYPE_HASH_2 (22): every field carries an
	// absolute millisecond expiry, -1 for fields without a TTL.
	if hfe == nil {
		t.Fatal("hash with field TTLs was not parsed")
	}
	if got, want := len(hfe.Hash), 2; got != want {
		t.Errorf("hfe:fields fields = %d, want %d", got, want)
	}
	if got := hfe.FieldExpirations["volatile"]; got <= 0 {
		t.Errorf("hfe:fields volatile expiry = %d, want a positive ms timestamp", got)
	}
	if got, want := hfe.FieldExpirations["persistent"], int64(0); got != want {
		t.Errorf("hfe:fields persistent expiry = %d, want %d", got, want)
	}

	// ph:tree is RDB_TYPE_PATH_HASH (23): both paths and all fields must be read.
	if pathHash == nil {
		t.Fatal("path hash was not parsed")
	}
	if got, want := pathHash.GetKey(), "ph:tree"; got != want {
		t.Errorf("path hash key = %q, want %q", got, want)
	}
	if got, want := len(pathHash.Paths), 2; got != want {
		t.Fatalf("path hash paths = %d, want %d (%v)", got, want, pathHash.Paths)
	}
	if got, want := string(pathHash.Paths["/api/v1"]["worker"]), "worker-a"; got != want {
		t.Errorf("/api/v1 worker = %q, want %q", got, want)
	}
	if got, want := string(pathHash.Paths["/api/v2"]["worker"]), "worker-b"; got != want {
		t.Errorf("/api/v2 worker = %q, want %q", got, want)
	}
	if got, want := pathHash.GetElemCount(), 3; got != want {
		t.Errorf("path hash element count = %d, want %d", got, want)
	}

	// stream:events is RDB_TYPE_STREAM_LISTPACKS_3 (21). XADD ran with MAXLEN 3
	// over five entries, so the listpack trimming leaves exactly three.
	if stream == nil {
		t.Fatal("stream was not parsed")
	}
	if got, want := stream.GetKey(), "stream:events"; got != want {
		t.Errorf("stream key = %q, want %q", got, want)
	}
	if got, want := stream.Version, uint(3); got != want {
		t.Errorf("stream version = %d, want %d", got, want)
	}
	if got, want := stream.GetElemCount(), 3; got != want {
		t.Errorf("stream length = %d, want %d", got, want)
	}
	// Entries are listpacks, not individual messages; the three surviving
	// messages can share one listpack with tombstones from MAXLEN trimming, so
	// count only the non-deleted messages.
	var live int
	for _, entry := range stream.Entries {
		for _, msg := range entry.Msgs {
			if !msg.Deleted {
				live++
			}
		}
	}
	if got, want := live, 3; got != want {
		t.Errorf("live stream messages = %d, want %d", got, want)
	}
	if stream.LastId == nil || stream.LastId.Ms == 0 {
		t.Errorf("stream last id = %+v, want a parsed id", stream.LastId)
	}
}

// TestParseValkey92UpdateOpcodeRejected: RDB_OPCODE_UPDATE (242) carries an
// inline dataset-mutating command from Valkey 9.2 forkless sync. Our analyzer
// does not replay commands (Valkey's loader applies them, see rdb.c), so a file
// containing the opcode is rejected rather than skipped and reported as a
// successful analysis.
func TestParseValkey92UpdateOpcodeRejected(t *testing.T) {
	buf := []byte("VALKEY081")
	buf = append(buf, opCodeUpdate)
	buf = append(buf, "*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1\r\nv\r\n"...)
	buf = append(buf, 0, 2, 'k', '2', 2, 'v', '2') // string key "k2" = "v2"
	buf = append(buf, 255)
	buf = append(buf, make([]byte, 8)...)

	dec := NewDecoder(bytes.NewReader(buf))
	err := dec.Parse(func(model.RedisObject) bool { return true })
	if err == nil {
		t.Fatal("RDB with opcode UPDATE was accepted")
	}
	const want = "rdb: opcode UPDATE (dataset mutation) is not supported by static analysis"
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

// TestParseValkey92Header pins the accepted magic/version window.
func TestParseValkey92Header(t *testing.T) {
	valid := []string{"VALKEY080", "VALKEY081"}
	for _, magic := range valid {
		buf := []byte(magic)
		buf = append(buf, 255)
		buf = append(buf, make([]byte, 8)...)
		if err := NewDecoder(bytes.NewReader(buf)).Parse(func(model.RedisObject) bool { return true }); err != nil {
			t.Errorf("%s: parse failed: %v", magic, err)
		}
	}
	buf := append([]byte("VALKEY082"), 255)
	buf = append(buf, make([]byte, 8)...)
	if err := NewDecoder(bytes.NewReader(buf)).Parse(func(model.RedisObject) bool { return true }); err == nil {
		t.Fatal("VALKEY082 should be rejected")
	}
	// The same version under the REDIS magic stays rejected: Redis has no 81.
	buf82 := append([]byte("REDIS0081"), 255)
	buf82 = append(buf82, make([]byte, 8)...)
	if err := NewDecoder(bytes.NewReader(buf82)).Parse(func(model.RedisObject) bool { return true }); err == nil {
		t.Fatal("REDIS0081 should be rejected")
	}
}
