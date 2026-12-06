// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package etcd

import (
	"reflect"
	"testing"
)

func TestDirectChild(t *testing.T) {
	cases := []struct {
		dir  string
		key  string
		want string
	}{
		{"/codis3/foo/group", "/codis3/foo/group/group-0001", "/codis3/foo/group/group-0001"},
		{"/codis3/foo/group", "/codis3/foo/group/group-0001/legacy", "/codis3/foo/group/group-0001"},
		{"/codis3/foo/group", "/codis3/foo/group", ""},
		{"/codis3/foo/group", "/codis3/foo/group/", ""},
		{"/codis3/foo/group", "/codis3/foo/group-bar/x", ""},
		{"", "/codis3/foo", "/codis3"},
	}
	for _, tc := range cases {
		if got := directChild(tc.dir, tc.key); got != tc.want {
			t.Fatalf("directChild(%q, %q) = %q, want %q", tc.dir, tc.key, got, tc.want)
		}
	}
}

func TestDirectChildrenDedupesAndSorts(t *testing.T) {
	keys := []string{
		"/root/group/group-0002",
		"/root/group/group-0001/legacy",
		"/root/group/group-0001",
		"/root/group-other",
	}
	want := []string{"/root/group/group-0001", "/root/group/group-0002"}
	if got := directChildren("/root/group", keys); !reflect.DeepEqual(got, want) {
		t.Fatalf("directChildren = %v, want %v", got, want)
	}
}
