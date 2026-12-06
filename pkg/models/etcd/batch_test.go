// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// batch_test.go pins the deterministic chunking of ReadBatch/UpdateBatch: the
// operation cap, the byte cap, and the key ordering that makes the split (and
// therefore the etcd round trips) reproducible.
package etcd

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestDefaultBatchLimitsMatchEtcdDefaults(t *testing.T) {
	if defaultMaxTxnOps != 128 {
		t.Fatalf("defaultMaxTxnOps = %d, want 128 (etcd --max-txn-ops)", defaultMaxTxnOps)
	}
	if defaultMaxTxnBytes != 1<<20 {
		t.Fatalf("defaultMaxTxnBytes = %d, want 1 MiB", defaultMaxTxnBytes)
	}
	if got := (&Client{}).txnOpLimit(); got != defaultMaxTxnOps {
		t.Fatalf("zero-value client op limit = %d, want %d", got, defaultMaxTxnOps)
	}
	if got := (&Client{}).txnByteLimit(); got != defaultMaxTxnBytes {
		t.Fatalf("zero-value client byte limit = %d, want %d", got, defaultMaxTxnBytes)
	}
	configured := &Client{maxTxnOps: 7, maxTxnBytes: 1024}
	if got := configured.txnOpLimit(); got != 7 {
		t.Fatalf("configured op limit = %d, want 7", got)
	}
	if got := configured.txnByteLimit(); got != 1024 {
		t.Fatalf("configured byte limit = %d, want 1024", got)
	}
}

func TestPlanReadBatchesSortsDedupesAndChunks(t *testing.T) {
	paths := make([]string, 0, 300)
	for i := 299; i >= 0; i-- {
		paths = append(paths, fmt.Sprintf("/codis3/p/slots/slot-%04d", i))
	}
	// Duplicates and an empty path must not change the split.
	paths = append(paths, paths[0], paths[1], "")

	batches := planReadBatches(paths, 128)
	if len(batches) != 3 {
		t.Fatalf("batches = %d, want 3 (128+128+44)", len(batches))
	}
	sizes := []int{128, 128, 44}
	var flat []string
	for i, batch := range batches {
		if len(batch) != sizes[i] {
			t.Fatalf("batch %d size = %d, want %d", i, len(batch), sizes[i])
		}
		flat = append(flat, batch...)
	}
	if len(flat) != 300 {
		t.Fatalf("total keys = %d, want 300 after dedupe", len(flat))
	}
	for i := 1; i < len(flat); i++ {
		if !(flat[i-1] < flat[i]) {
			t.Fatalf("keys %q then %q are not strictly ascending", flat[i-1], flat[i])
		}
	}
	// Determinism: the same input yields the same chunks even through a
	// different input order.
	reversed := make([]string, len(paths))
	for i := range paths {
		reversed[i] = paths[len(paths)-1-i]
	}
	if got := planReadBatches(reversed, 128); !reflect.DeepEqual(got, batches) {
		t.Fatal("planReadBatches is not deterministic under input reordering")
	}
}

func TestPlanReadBatchesEmptyAndSingle(t *testing.T) {
	if got := planReadBatches(nil, 128); len(got) != 0 {
		t.Fatalf("planReadBatches(nil) = %v, want no batches", got)
	}
	if got := planReadBatches([]string{"", ""}, 128); len(got) != 0 {
		t.Fatalf("planReadBatches(empty paths) = %v, want no batches", got)
	}
	got := planReadBatches([]string{"/b", "/a"}, 128)
	want := [][]string{{"/a", "/b"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("planReadBatches = %v, want %v", got, want)
	}
}

func TestPlanUpdateBatchesOpCapOn1024Slots(t *testing.T) {
	kvs := make(map[string][]byte, 1024)
	for i := 0; i < 1024; i++ {
		kvs[fmt.Sprintf("/codis3/p/slots/slot-%04d", i)] = []byte(`{"id":` + fmt.Sprint(i) + `}`)
	}
	batches, err := planUpdateBatches(kvs, 128, defaultMaxTxnBytes)
	if err != nil {
		t.Fatalf("planUpdateBatches: %v", err)
	}
	if len(batches) != 8 {
		t.Fatalf("batches = %d, want 8", len(batches))
	}
	for i, batch := range batches {
		if len(batch) != 128 {
			t.Fatalf("batch %d size = %d, want 128 (op cap)", i, len(batch))
		}
		for j := 1; j < len(batch); j++ {
			if !(batch[j-1].key < batch[j].key) {
				t.Fatalf("batch %d keys %q then %q are not ascending", i, batch[j-1].key, batch[j].key)
			}
		}
	}
	if batches[0][0].key != "/codis3/p/slots/slot-0000" || batches[7][127].key != "/codis3/p/slots/slot-1023" {
		t.Fatalf("unexpected batch bounds: %q .. %q", batches[0][0].key, batches[7][127].key)
	}

	// A different map iteration order must produce the identical split.
	again, err := planUpdateBatches(kvs, 128, defaultMaxTxnBytes)
	if err != nil {
		t.Fatalf("planUpdateBatches (2nd): %v", err)
	}
	if !reflect.DeepEqual(batches, again) {
		t.Fatal("planUpdateBatches is not deterministic")
	}
}

// TestPlanUpdateBatchesByteCapSplitsBeforeOpCap forces the byte limit to bite
// first: 128 small keys fit the op cap, but 200-byte values make the payload
// cross the byte cap after a handful of keys.
func TestPlanUpdateBatchesByteCapSplitsBeforeOpCap(t *testing.T) {
	const (
		keyLen    = len("/codis3/p/slots/slot-0000")
		valueLen  = 200
		maxBytes  = 1024
		perOpSize = keyLen + valueLen + putOpFramingBytes
	)
	if perOpSize > maxBytes {
		t.Fatalf("per-op size %d already exceeds the byte cap", perOpSize)
	}
	perBatch := maxBytes / perOpSize
	if perBatch >= 128 || perBatch < 2 {
		t.Fatalf("test setup: perBatch = %d, want a value in [2,127]", perBatch)
	}

	kvs := make(map[string][]byte, 1024)
	for i := 0; i < 1024; i++ {
		kvs[fmt.Sprintf("/codis3/p/slots/slot-%04d", i)] = []byte(strings.Repeat("v", valueLen))
	}
	batches, err := planUpdateBatches(kvs, 128, maxBytes)
	if err != nil {
		t.Fatalf("planUpdateBatches: %v", err)
	}

	total := 0
	for i, batch := range batches {
		total += len(batch)
		size := 0
		for _, kv := range batch {
			size += putOpBytes(kv.key, kv.value)
		}
		if size > maxBytes {
			t.Fatalf("batch %d estimated size = %d, over the byte cap %d", i, size, maxBytes)
		}
		if len(batch) > perBatch {
			t.Fatalf("batch %d size = %d, want at most %d (byte cap), op cap is 128", i, len(batch), perBatch)
		}
		if i+1 < len(batches) && len(batch) != perBatch {
			t.Fatalf("batch %d size = %d, want a full %d-key batch before the last one", i, len(batch), perBatch)
		}
	}
	if total != 1024 {
		t.Fatalf("batches cover %d keys, want 1024", total)
	}
	if len(batches) <= 8 {
		t.Fatalf("batches = %d, want more than the 8 op-cap batches", len(batches))
	}
}

func TestPlanUpdateBatchesRejectsOversizedPair(t *testing.T) {
	kvs := map[string][]byte{
		"/small": []byte("x"),
		"/huge":  []byte(strings.Repeat("x", 2048)),
	}
	if _, err := planUpdateBatches(kvs, 128, 1024); err == nil {
		t.Fatal("an entry over the byte cap was accepted")
	} else if !strings.Contains(err.Error(), "/huge") {
		t.Fatalf("error %q does not name the oversized key", err)
	}
}

func TestPlanUpdateBatchesEmptyAndNil(t *testing.T) {
	if got, err := planUpdateBatches(nil, 128, defaultMaxTxnBytes); err != nil || len(got) != 0 {
		t.Fatalf("planUpdateBatches(nil) = %v, %v; want no batches", got, err)
	}
	if got, err := planUpdateBatches(map[string][]byte{}, 128, defaultMaxTxnBytes); err != nil || len(got) != 0 {
		t.Fatalf("planUpdateBatches(empty) = %v, %v; want no batches", got, err)
	}
}

func TestPutOpBytesCountsKeyValueAndFraming(t *testing.T) {
	if got := putOpBytes("abc", []byte("de")); got != 3+2+putOpFramingBytes {
		t.Fatalf("putOpBytes = %d, want %d", got, 3+2+putOpFramingBytes)
	}
}
