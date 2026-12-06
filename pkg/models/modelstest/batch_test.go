// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// batch_test.go covers the in-memory BatchReader/BatchWriter, including the
// mid-batch failure injection the Dashboard cache contract is tested against.
package modelstest

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestReadBatchReportsExistingKeysOnly(t *testing.T) {
	c := NewState().NewClient()
	if err := c.Update("/a", []byte("va")); err != nil {
		t.Fatal(err)
	}
	if err := c.Update("/empty", nil); err != nil {
		t.Fatal(err)
	}

	values, err := c.ReadBatch([]string{"/a", "/empty", "/missing", "/a"})
	if err != nil {
		t.Fatalf("ReadBatch: %v", err)
	}
	if len(values) != 2 {
		t.Fatalf("ReadBatch returned %v, want only the two existing keys", values)
	}
	if v, ok := values["/a"]; !ok || string(v) != "va" {
		t.Fatalf("ReadBatch[/a] = %q (present %v), want \"va\"", v, ok)
	}
	// An existing key with an empty stored value stays present, so a caller can
	// tell it apart from a missing one (the old Read(path, must) semantics).
	if v, ok := values["/empty"]; !ok || v != nil {
		t.Fatalf("ReadBatch[/empty] = %q (present %v), want a present nil value", v, ok)
	}
	if _, ok := values["/missing"]; ok {
		t.Fatal("ReadBatch reported a missing key")
	}
	// The returned values are copies.
	values["/a"][0] = 'x'
	if b, err := c.Read("/a", true); err != nil || string(b) != "va" {
		t.Fatalf("ReadBatch exposed the stored slice: %q, %v", b, err)
	}
	if c.ReadBatchCallCount() != 1 {
		t.Fatalf("ReadBatchCallCount = %d, want 1", c.ReadBatchCallCount())
	}
}

func TestReadBatchFault(t *testing.T) {
	c := NewState().NewClient()
	injected := errors.New("injected read-batch failure")
	c.SetReadBatchError(injected)
	if _, err := c.ReadBatch([]string{"/a"}); !errors.Is(err, injected) {
		t.Fatalf("ReadBatch error = %v, want the injected error", err)
	}
	c.SetReadBatchError(nil)
	if _, err := c.ReadBatch([]string{"/a"}); err != nil {
		t.Fatalf("ReadBatch after clearing the fault = %v, want nil", err)
	}
}

// TestUpdateBatchAppliesInSortedOrder proves the write order is deterministic:
// every write bumps the store revision, so the mod_revision sequence of the
// keys must follow the sorted key order, not map iteration order.
func TestUpdateBatchAppliesInSortedOrder(t *testing.T) {
	c := NewState().NewClient()
	kvs := make(map[string][]byte, 300)
	for i := 299; i >= 0; i-- {
		kvs[fmt.Sprintf("/k/%03d", i)] = []byte("v")
	}
	if err := c.UpdateBatch(kvs); err != nil {
		t.Fatalf("UpdateBatch: %v", err)
	}
	batches, keys := c.UpdateBatchStats()
	if batches != 3 || keys != 300 {
		t.Fatalf("applied %d batches / %d keys, want 3 / 300", batches, keys)
	}

	var prev int64
	for i := 0; i < 300; i++ {
		key := fmt.Sprintf("/k/%03d", i)
		_, _, modRevision, _, err := c.ReadWithRevision(key)
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		if modRevision <= prev {
			t.Fatalf("%s mod_revision = %d, want > %d (sorted write order)", key, modRevision, prev)
		}
		prev = modRevision
	}
}

func TestUpdateBatchFailureAbortsLaterBatches(t *testing.T) {
	c := NewState().NewClient()
	kvs := make(map[string][]byte, 1024)
	for i := 0; i < 1024; i++ {
		kvs[fmt.Sprintf("/k/%04d", i)] = []byte("v")
	}

	c.SetUpdateBatchFault(&UpdateBatchFault{Batch: 3})
	err := c.UpdateBatch(kvs)
	if err == nil {
		t.Fatal("UpdateBatch succeeded although batch 3 was injected to fail")
	}
	if !errors.Is(err, ErrUpdateBatchUnknown) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("UpdateBatch error = %v, want the injected unknown result", err)
	}

	// Batches 1 and 2 were committed; batch 3 and every later batch were not.
	batches, keys := c.UpdateBatchStats()
	if batches != 2 || keys != 256 {
		t.Fatalf("applied %d batches / %d keys, want 2 / 256", batches, keys)
	}
	for i := 0; i < 1024; i++ {
		key := fmt.Sprintf("/k/%04d", i)
		b, readErr := c.Read(key, false)
		want := i < 256
		if readErr != nil {
			t.Fatalf("read %s: %v", key, readErr)
		}
		if got := b != nil; got != want {
			t.Fatalf("%s present = %v, want %v (later batches must not be attempted)", key, got, want)
		}
	}
}

// TestUpdateBatchCommittedButUnknownResult covers the "response lost" case: the
// failing batch is applied, and a caller that re-reads converges on it.
func TestUpdateBatchCommittedButUnknownResult(t *testing.T) {
	c := NewState().NewClient()
	kvs := make(map[string][]byte, 512)
	for i := 0; i < 512; i++ {
		kvs[fmt.Sprintf("/k/%04d", i)] = []byte("v")
	}

	c.SetUpdateBatchFault(&UpdateBatchFault{Batch: 2, Apply: true})
	if err := c.UpdateBatch(kvs); err == nil {
		t.Fatal("UpdateBatch succeeded although batch 2 was reported as unknown")
	}
	batches, keys := c.UpdateBatchStats()
	if batches != 2 || keys != 256 {
		t.Fatalf("committed %d batches / %d keys, want the failing batch to be counted", batches, keys)
	}
	for i := 0; i < 512; i++ {
		key := fmt.Sprintf("/k/%04d", i)
		b, err := c.Read(key, false)
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		if got := b != nil; got != (i < 256) {
			t.Fatalf("%s present = %v, want %v", key, got, i < 256)
		}
	}
}

func TestUpdateBatchFaultIsClearedAndBatchSizeConfigurable(t *testing.T) {
	c := NewState().NewClient()
	c.SetBatchSize(2)
	kvs := map[string][]byte{"/a": []byte("1"), "/b": []byte("2"), "/c": []byte("3")}
	c.SetUpdateBatchFault(&UpdateBatchFault{Batch: 2})
	if err := c.UpdateBatch(kvs); err == nil {
		t.Fatal("UpdateBatch succeeded although batch 2 was injected to fail")
	}
	if batches, keys := c.UpdateBatchStats(); batches != 1 || keys != 2 {
		t.Fatalf("applied %d batches / %d keys, want 1 / 2", batches, keys)
	}

	c.SetUpdateBatchFault(nil)
	c.ResetUpdateBatchStats()
	if err := c.UpdateBatch(kvs); err != nil {
		t.Fatalf("UpdateBatch after clearing the fault: %v", err)
	}
	if batches, keys := c.UpdateBatchStats(); batches != 2 || keys != 3 {
		t.Fatalf("applied %d batches / %d keys, want 2 / 3", batches, keys)
	}
}

// TestUpdateBatchNormalizesDuplicatePaths pins that two raw keys that normalize
// to one path still apply deterministically instead of depending on map order.
func TestUpdateBatchNormalizesDuplicatePaths(t *testing.T) {
	c := NewState().NewClient()
	if err := c.UpdateBatch(map[string][]byte{
		"/a":      []byte("first"),
		"/a/../a": []byte("second"),
	}); err != nil {
		t.Fatalf("UpdateBatch: %v", err)
	}
	b, err := c.Read("/a", true)
	if err != nil || string(b) != "second" {
		t.Fatalf("Read(/a) = %q, %v; want \"second\" (sorted by key then value)", b, err)
	}
}
