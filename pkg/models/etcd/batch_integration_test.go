// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package etcd

import (
	"fmt"
	"testing"
	"time"
)

// TestIntegrationReadBatch exercises one real Txn(OpGet...) over existing,
// empty and missing keys: an existing key is present (a nil value when its stored
// value is empty) and a missing key is absent, which is how must-read callers
// reproduce the old Read semantics.
func TestIntegrationReadBatch(t *testing.T) {
	s := startEtcd(t, "http")
	s.waitReady(t, nil)

	c := newTestClient(t, &Config{
		Endpoints:      []string{s.endpoint},
		DialTimeout:    time.Second,
		RequestTimeout: 2 * time.Second,
	})

	for k, v := range map[string]string{
		"/codis3/foo/topom":     `{"admin_addr":"a:18080"}`,
		"/codis3/bar/topom":     "",
		"/codis3/baz/group/g-1": "unrelated",
	} {
		if err := c.Update(k, []byte(v)); err != nil {
			t.Fatalf("update %s: %v", k, err)
		}
	}

	values, err := c.ReadBatch([]string{
		"/codis3/foo/topom",
		"/codis3/bar/topom",
		"/codis3/missing/topom",
		"/codis3/baz/group/g-1",
	})
	if err != nil {
		t.Fatalf("read batch: %v", err)
	}
	if len(values) != 3 {
		t.Fatalf("read batch returned %v, want the three existing keys", values)
	}
	if got := string(values["/codis3/foo/topom"]); got != `{"admin_addr":"a:18080"}` {
		t.Fatalf("foo topom = %q", got)
	}
	if v, ok := values["/codis3/bar/topom"]; !ok || v != nil {
		t.Fatalf("bar topom = %q (present %v), want a present nil value", v, ok)
	}
	if _, ok := values["/codis3/missing/topom"]; ok {
		t.Fatal("read batch reported a missing key")
	}
}

// TestIntegrationUpdateBatch exercises the dual-limit split on a real server:
// 1024 slot keys take eight transactions, and every one of them is readable
// afterwards.
func TestIntegrationUpdateBatch(t *testing.T) {
	s := startEtcd(t, "http")
	s.waitReady(t, nil)

	c := newTestClient(t, &Config{
		Endpoints:      []string{s.endpoint},
		DialTimeout:    time.Second,
		RequestTimeout: 5 * time.Second,
	})

	kvs := make(map[string][]byte, 1024)
	paths := make([]string, 0, 1024)
	for i := 0; i < 1024; i++ {
		path := fmt.Sprintf("/codis3/foo/slots/slot-%04d", i)
		kvs[path] = []byte(fmt.Sprintf(`{"id":%d,"group_id":1}`, i))
		paths = append(paths, path)
	}
	if err := c.UpdateBatch(kvs); err != nil {
		t.Fatalf("update batch: %v", err)
	}

	values, err := c.ReadBatch(paths)
	if err != nil {
		t.Fatalf("read batch: %v", err)
	}
	if len(values) != len(paths) {
		t.Fatalf("read back %d keys, want %d", len(values), len(paths))
	}
	for i, path := range paths {
		want := fmt.Sprintf(`{"id":%d,"group_id":1}`, i)
		if got := string(values[path]); got != want {
			t.Fatalf("slot %d = %q, want %q", i, got, want)
		}
	}
}
