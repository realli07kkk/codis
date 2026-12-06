// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// dashboard_topology_test.go pins O3 item 2: --list-group / --list-proxy read
// the lightweight topology endpoint instead of Stats(), and still render
// byte-identical JSON.
package main

import (
	"encoding/json"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/topom"
)

// legacyListObject is the pre-change --list-group / --list-proxy selector: it
// printed Stats().Group.Models / Stats().Proxy.Models.
func legacyListObject(cmd string, stats *topom.Stats) any {
	var obj any
	if stats != nil {
		if cmd == "list-group" {
			obj = stats.Group.Models
		} else {
			obj = stats.Proxy.Models
		}
	}
	return obj
}

func mustIndent(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "    ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// wireTopology mimics the dashboard -> codis-admin JSON round trip.
func wireTopology(t *testing.T, topology *topom.Topology) *topom.Topology {
	t.Helper()
	b, err := json.Marshal(topology)
	if err != nil {
		t.Fatalf("marshal topology: %v", err)
	}
	var decoded topom.Topology
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatalf("decode topology: %v", err)
	}
	return &decoded
}

func sampleTopology() *topom.Topology {
	return &topom.Topology{
		Group: []*models.Group{
			{Id: 2, Servers: []*models.GroupServer{{Addr: "s2:6379", DataCenter: "dc2"}}},
			{Id: 1, Servers: []*models.GroupServer{{Addr: "s1:6379", DataCenter: "dc1"}}, OutOfSync: true},
		},
		Proxy: []*models.Proxy{
			{Id: 2, Token: "p2", AdminAddr: "a2:11080", ProxyAddr: "p2:11080", Pwd: "secret"},
			{Id: 1, Token: "p1", AdminAddr: "a1:11080", ProxyAddr: "p1:11080"},
		},
	}
}

// TestListTopologyOutputMatchesStats renders both selectors and requires the
// bytes to be identical, for both commands and for the empty state.
func TestListTopologyOutputMatchesStats(t *testing.T) {
	topology := wireTopology(t, sampleTopology())
	stats := &topom.Stats{}
	stats.Group.Models = topology.Group
	stats.Proxy.Models = topology.Proxy

	for _, cmd := range []string{"list-group", "list-proxy"} {
		want := mustIndent(t, legacyListObject(cmd, stats))
		got := mustIndent(t, listTopologyObject(cmd, topology))
		if string(got) != string(want) {
			t.Fatalf("%s output changed:\ngot:\n%s\nwant:\n%s", cmd, got, want)
		}
	}
}

// TestListTopologyEmptyStateMatchesStats pins the empty-product output: the
// server always renders models.SortGroup / SortProxy, so both are "[]".
func TestListTopologyEmptyStateMatchesStats(t *testing.T) {
	topology := &topom.Topology{Group: models.SortGroup(nil), Proxy: models.SortProxy(nil)}
	stats := &topom.Stats{}
	stats.Group.Models = models.SortGroup(nil)
	stats.Proxy.Models = models.SortProxy(nil)

	for _, cmd := range []string{"list-group", "list-proxy"} {
		want := mustIndent(t, legacyListObject(cmd, stats))
		got := mustIndent(t, listTopologyObject(cmd, topology))
		if string(got) != string(want) {
			t.Fatalf("%s empty output changed:\ngot:\n%s\nwant:\n%s", cmd, got, want)
		}
		if string(got) != "[]" {
			t.Fatalf("%s empty output = %q, want []", cmd, got)
		}
	}
}

// TestListTopologyNilMatchesLegacy pins the defensive nil path: a nil topology
// (never returned on success) renders "null" like a nil stats did.
func TestListTopologyNilMatchesLegacy(t *testing.T) {
	want := mustIndent(t, legacyListObject("list-group", nil))
	got := mustIndent(t, listTopologyObject("list-group", nil))
	if string(got) != string(want) {
		t.Fatalf("nil output = %q, want %q", got, want)
	}
}
