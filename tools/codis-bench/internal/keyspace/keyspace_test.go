package keyspace

import (
	"hash/crc32"
	"testing"
)

func TestCodisHashAndSlotCompatibility(t *testing.T) {
	// Verify {tag} extraction and CRC32-IEEE mod 1024 match pkg/proxy/mapper.go.
	plain := []byte("cb:000000042")
	if got, want := Hash(plain), crc32.ChecksumIEEE(plain); got != want {
		t.Fatalf("Hash(%q)=%d want %d", plain, got, want)
	}
	tagged := []byte("prefix:{same-tag}:suffix")
	if got, want := Hash(tagged), crc32.ChecksumIEEE([]byte("same-tag")); got != want {
		t.Fatalf("Hash(%q)=%d want %d", tagged, got, want)
	}
	if Slot(tagged) != Slot([]byte("other:{same-tag}:key")) {
		t.Fatalf("keys with identical hash tag must map to the same slot")
	}
	// Unclosed brace falls back to full key.
	unclosed := []byte("prefix:{unclosed")
	if got, want := Hash(unclosed), crc32.ChecksumIEEE(unclosed); got != want {
		t.Fatalf("unclosed brace hash=%d want %d", got, want)
	}
}

func TestKeyGenerationNoPlaceholdersAndDeterministic(t *testing.T) {
	keys := make([]string, 200)
	for i := 0; i < len(keys); i++ {
		k := KeyString("cb:", uint64(i))
		if k != KeyString("cb:", uint64(i)) {
			t.Fatalf("KeyString must be deterministic")
		}
		keys[i] = k
	}
	if err := ValidateKeys(keys); err != nil {
		t.Fatalf("ValidateKeys failed on valid keys: %v", err)
	}
	// P-02 regression: placeholder tokens must be rejected.
	for _, bad := range [][]string{
		{"key:__rand_int__"},
		{"cb:000000001", "prefix:__key__"},
		{"cb:%d"},
		{"cb:000000001", "cb:000000001"}, // collapsed single key
	} {
		if err := ValidateKeys(bad); err == nil {
			t.Fatalf("ValidateKeys(%v) unexpectedly succeeded", bad)
		}
	}
}

func TestSlotCoverageUniformAndImbalanceDetection(t *testing.T) {
	shards := []ShardInfo{
		{ID: 1, Label: "group-1", Target: "127.0.0.1:6379"},
		{ID: 2, Label: "group-2", Target: "127.0.0.1:6380"},
		{ID: 3, Label: "group-3", Target: "127.0.0.1:6381"},
		{ID: 4, Label: "group-4", Target: "127.0.0.1:6382"},
	}
	sm := EqualShardMap(shards)

	// Uniform 50,000 keys must cover all 1024 slots and balance across all 4 shards.
	var uniformCounts [MaxSlotNum]uint64
	var buf [64]byte
	for id := uint64(0); id < 50_000; id++ {
		sl := Slot(FormatKey(buf[:0], "cb:", id))
		uniformCounts[sl]++
	}
	rep := AnalyzeSlotCoverage(uniformCounts, sm)
	if rep.CoveredSlots != MaxSlotNum {
		t.Fatalf("expected all %d slots covered, got %d", MaxSlotNum, rep.CoveredSlots)
	}
	if !rep.Balanced {
		t.Fatalf("expected balanced uniform distribution, got imbalance: %s", rep.ImbalanceReason)
	}
	for _, sh := range rep.PerShard {
		if sh.Share < 0.22 || sh.Share > 0.28 {
			t.Fatalf("shard %s share=%.4f outside expected ~0.25", sh.Label, sh.Share)
		}
	}

	// Simulate P-02 single-key collapse: every request hits one slot (1 shard gets 100%, 3 shards get 0%).
	var collapsed [MaxSlotNum]uint64
	collapsed[Slot([]byte("key:__rand_int__"))] = 100_000
	badRep := AnalyzeSlotCoverage(collapsed, sm)
	if badRep.Balanced {
		t.Fatalf("expected P-02 collapsed distribution to be flagged imbalanced")
	}
	if badRep.ImbalanceReason == "" {
		t.Fatalf("expected non-empty ImbalanceReason")
	}
}

func TestCrossSlotMultikeyTable(t *testing.T) {
	tbl := BuildCrossSlotTable("cb:", 10_000)
	dst := make([]uint64, 100)
	uniq := tbl.FillBatch(dst, 0, 0)
	if uniq < 90 {
		t.Fatalf("expected 100-key batch to span >= 90 distinct slots, got %d", uniq)
	}
	// Verify all 4 shards are hit by a single 100-key batch.
	sm := EqualShardMap([]ShardInfo{
		{ID: 1, Label: "g1"}, {ID: 2, Label: "g2"}, {ID: 3, Label: "g3"}, {ID: 4, Label: "g4"},
	})
	var counts [MaxSlotNum]uint64
	for _, id := range dst {
		counts[Slot([]byte(KeyString("cb:", id)))]++
	}
	rep := AnalyzeSlotCoverage(counts, sm)
	if !rep.Balanced {
		t.Fatalf("100-key cross-slot batch not balanced across 4 shards: %s", rep.ImbalanceReason)
	}
}

func TestZipfSelectorSkew(t *testing.T) {
	sel, err := NewSelector(10_000, DistZipf, 1.2, 42)
	if err != nil {
		t.Fatal(err)
	}
	hotHits := 0
	const total = 20_000
	for i := 0; i < total; i++ {
		if sel.Next() < 100 {
			hotHits++
		}
	}
	// Top 1% of keyspace should receive far more than 1% of requests under Zipf(s=1.2).
	if hotHits < total/4 {
		t.Fatalf("expected zipf hot-100 hits >= %d, got %d", total/4, hotHits)
	}
}
