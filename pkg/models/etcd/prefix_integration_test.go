// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package etcd

import (
	"testing"
	"time"
)

// TestIntegrationReadPrefix exercises one real prefix scan: direct children
// carry their values, a nested-only child is flagged with a nil value, and a
// sibling directory with the same name prefix stays isolated.
func TestIntegrationReadPrefix(t *testing.T) {
	s := startEtcd(t, "http")
	s.waitReady(t, nil)

	c := newTestClient(t, &Config{
		Endpoints:      []string{s.endpoint},
		DialTimeout:    time.Second,
		RequestTimeout: 2 * time.Second,
	})

	for k, v := range map[string]string{
		"/codis3/foo/group/group-0001":        "v1",
		"/codis3/foo/group/group-0001/child":  "nested",
		"/codis3/foo/group/group-0002/legacy": "nested-only",
		"/codis3/foo/group-other":             "sibling",
	} {
		if err := c.Update(k, []byte(v)); err != nil {
			t.Fatalf("update %s: %v", k, err)
		}
	}

	values, err := c.ReadPrefix("/codis3/foo/group")
	if err != nil {
		t.Fatalf("read prefix: %v", err)
	}
	if len(values) != 2 {
		t.Fatalf("prefix values = %v, want two direct children", values)
	}
	if got := string(values["/codis3/foo/group/group-0001"]); got != "v1" {
		t.Fatalf("group-0001 value = %q, want v1", got)
	}
	if v, ok := values["/codis3/foo/group/group-0002"]; !ok || v != nil {
		t.Fatalf("group-0002 = %v (present %t), want a present nil marker", v, ok)
	}
	if _, ok := values["/codis3/foo/group-other"]; ok {
		t.Fatal("prefix scan leaked the sibling /codis3/foo/group-other")
	}
}
