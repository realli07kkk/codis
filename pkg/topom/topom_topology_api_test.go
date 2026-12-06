// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// topom_topology_api_test.go covers the lightweight /api/topom/topology
// endpoint that codis-admin's --list-group / --list-proxy use instead of
// Stats(): same group / proxy models, far smaller payload.
package topom

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
)

func seedTopologyTestProduct(t *testing.T, s *Topom) {
	t.Helper()
	contextCreateGroup(t, s, statsTestGroup(2, "127.0.0.1:6393"))
	contextCreateGroup(t, s, statsTestGroup(1, "127.0.0.1:6391", "127.0.0.1:6392"))
	contextCreateProxy(t, s, &models.Proxy{
		Id: 2, Token: "p2", AdminAddr: "127.0.0.1:2", ProxyAddr: "127.0.0.1:3", Pwd: "secret2",
	})
	contextCreateProxy(t, s, &models.Proxy{
		Id: 1, Token: "p1", AdminAddr: "127.0.0.1:1", ProxyAddr: "127.0.0.1:1", Pwd: "secret1",
	})
}

// TestTopologyEndpointMatchesStatsAndIsLightweight compares the compact view
// with Stats() and measures both payloads.
func TestTopologyEndpointMatchesStatsAndIsLightweight(t *testing.T) {
	s, h, xauth := newTopomContractServer(t)
	seedTopologyTestProduct(t, s)

	recStats := serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/stats/" + xauth})
	requireTopomAPIStatus(t, recStats, http.StatusOK)
	recTopology := serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/topology/" + xauth})
	requireTopomAPIStatus(t, recTopology, http.StatusOK)

	var stats Stats
	decodeTopomAPIResponse(t, recStats, &stats)
	var topology Topology
	decodeTopomAPIResponse(t, recTopology, &topology)

	if !reflect.DeepEqual(topology.Group, stats.Group.Models) {
		t.Fatalf("topology groups differ from Stats().Group.Models:\n%+v\nvs.\n%+v",
			topology.Group, stats.Group.Models)
	}
	if !reflect.DeepEqual(topology.Proxy, stats.Proxy.Models) {
		t.Fatalf("topology proxies differ from Stats().Proxy.Models:\n%+v\nvs.\n%+v",
			topology.Proxy, stats.Proxy.Models)
	}
	if len(stats.Slots) != models.MaxSlotNum {
		t.Fatalf("stats slots = %d, want %d", len(stats.Slots), models.MaxSlotNum)
	}

	statsBytes, topologyBytes := recStats.Body.Len(), recTopology.Body.Len()
	t.Logf("dashboard payload: /api/topom/stats = %d bytes, /api/topom/topology = %d bytes (%.1fx smaller)",
		statsBytes, topologyBytes, float64(statsBytes)/float64(topologyBytes))
	if topologyBytes >= statsBytes {
		t.Fatalf("topology payload %d is not smaller than stats %d", topologyBytes, statsBytes)
	}
}

// TestApiClientTopologyRoundTrip exercises the codis-admin client method.
func TestApiClientTopologyRoundTrip(t *testing.T) {
	s, h, _ := newTopomContractServer(t)
	seedTopologyTestProduct(t, s)

	srv := httptest.NewServer(h)
	defer srv.Close()

	c := NewApiClient(srv.Listener.Addr().String())
	c.SetXAuth(s.Model().ProductName)
	topology, err := c.Topology()
	if err != nil {
		t.Fatalf("Topology: %v", err)
	}
	stats, err := s.Stats()
	if err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if !reflect.DeepEqual(topology.Group, stats.Group.Models) {
		t.Fatalf("client groups differ: %+v vs. %+v", topology.Group, stats.Group.Models)
	}
	if !reflect.DeepEqual(topology.Proxy, stats.Proxy.Models) {
		t.Fatalf("client proxies differ: %+v vs. %+v", topology.Proxy, stats.Proxy.Models)
	}
}

// TestTopologyEndpointEmptyState pins the empty-product body; --list-group and
// --list-proxy print "[]" in that case.
func TestTopologyEndpointEmptyState(t *testing.T) {
	_, h, xauth := newTopomContractServer(t)

	rec := serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/topology/" + xauth})
	requireTopomAPIStatus(t, rec, http.StatusOK)
	if got, want := rec.Body.String(), `{"group":[],"proxy":[]}`; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}

// TestTopologyEndpointXAuth pins the same access convention as Stats().
func TestTopologyEndpointXAuth(t *testing.T) {
	_, h, _ := newTopomContractServer(t)

	rec := serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/topology/not-the-xauth"})
	requireTopomAPIStatus(t, rec, 800)

	rec = serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/topology/"})
	requireTopomAPIStatus(t, rec, http.StatusNotFound)
}
