// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// The functions below are a frozen copy of the pre-P9a per-request formatting
// logic. They are kept verbatim so the tests can prove that the cached bulk
// response is byte-identical to what the old request path produced.
func legacyClusterNodesBytes(nodes []clusterNode) []byte {
	var b strings.Builder
	for _, node := range nodes {
		flags := "master"
		if node.IsSelf {
			flags = "myself,master"
		}
		fmt.Fprintf(&b, "%s %s@%d %s - 0 0 0 connected %s\n",
			node.ID, node.Addr, legacyClusterBusPort(node.Addr), flags, legacyClusterSlotRange(node.SlotStart, node.SlotEnd))
	}
	return []byte(b.String())
}

func legacyClusterSlotRange(start, end int) string {
	if start == end {
		return strconv.Itoa(start)
	}
	return fmt.Sprintf("%d-%d", start, end)
}

func legacyClusterBusPort(addr string) int {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		return 0
	}
	return n + 10000
}

// TestLegacyClusterNodesFormatterMatchesCurrent guards the frozen reference
// itself: if the production formatter drifts, this test fails and the frozen
// reference must be updated deliberately.
func TestLegacyClusterNodesFormatterMatchesCurrent(t *testing.T) {
	nodes := assignClusterSlots([]clusterNode{
		{ID: strings.Repeat("3", 40), Addr: "127.0.0.3:19000"},
		{ID: strings.Repeat("1", 40), Addr: "127.0.0.1:19000", IsSelf: true},
		{ID: strings.Repeat("2", 40), Addr: "127.0.0.2:19000"},
	})
	if got, want := formatClusterNodes(nodes), legacyClusterNodesBytes(nodes); !bytes.Equal(got, want) {
		t.Fatalf("frozen legacy formatter drifted:\n got = %q\nwant = %q", got, want)
	}
}

func newClusterNodesTestProvider(tb testing.TB, count int) (*clusterNodesProvider, *fakeOnlineLister) {
	tb.Helper()
	config := newProxyConfig()
	config.ProductName = "codis-test"
	config.ClusterNodesCompat = ClusterNodesCompatAll
	config.EtcdRegisterOnline = true
	self := &models.Proxy{Token: "self", ProxyAddr: "10.0.0.1:19000", ProductName: config.ProductName}
	records := make([]models.OnlineRecord, 0, count)
	records = append(records, models.OnlineRecord{Token: self.Token, Addr: self.ProxyAddr})
	for i := 1; i < count; i++ {
		records = append(records, models.OnlineRecord{
			Token: fmt.Sprintf("token-%02d", i),
			Addr:  fmt.Sprintf("10.0.%d.%d:19000", i/200, i%200+2),
		})
	}
	lister := newFakeOnlineLister(records...)
	p := newClusterNodesProvider(config, self, lister)
	return p, lister
}

func clusterNodesTestResponse(t *testing.T, p *clusterNodesProvider) *redis.Resp {
	t.Helper()
	r := &Request{OpStr: "CLUSTER", Multi: redisMultiBulk("CLUSTER", "NODES")}
	if err := p.handleRequestCluster(r); err != nil {
		t.Fatal(err)
	}
	if r.Resp == nil || !r.Resp.IsBulkBytes() {
		t.Fatalf("CLUSTER NODES resp = %v, want bulk bytes", r.Resp)
	}
	return r.Resp
}

func TestClusterNodesResponseSelfModeMatchesLegacy(t *testing.T) {
	config := newProxyConfig()
	config.ProductName = "codis-test"
	config.ClusterNodesCompat = ClusterNodesCompatSelf
	self := &models.Proxy{Token: "self", ProxyAddr: "127.0.0.1:19000", ProductName: config.ProductName}
	p := newClusterNodesProvider(config, self, nil)
	defer p.Close()

	resp := clusterNodesTestResponse(t, p)
	nodes := p.snapshot()
	if len(nodes) != 1 || !nodes[0].IsSelf {
		t.Fatalf("self mode nodes = %+v, want one self node", nodes)
	}
	if got, want := resp.Value, legacyClusterNodesBytes(nodes); !bytes.Equal(got, want) {
		t.Fatalf("self mode output = %q, want %q", got, want)
	}
	if resp != p.responseCLUSTERNODES() {
		t.Fatal("self mode response was rebuilt instead of reusing the published object")
	}
}

func TestClusterNodesResponseAllModeMatchesLegacy(t *testing.T) {
	p, _ := newClusterNodesTestProvider(t, 32)
	defer p.Close()
	if err := p.refresh(); err != nil {
		t.Fatal(err)
	}

	resp := clusterNodesTestResponse(t, p)
	nodes := p.snapshot()
	if len(nodes) != 32 {
		t.Fatalf("all mode nodes len = %d, want 32", len(nodes))
	}
	if got, want := resp.Value, legacyClusterNodesBytes(nodes); !bytes.Equal(got, want) {
		t.Fatalf("all mode output = %q, want %q", got, want)
	}
	if resp != p.responseCLUSTERNODES() {
		t.Fatal("all mode response was rebuilt instead of reusing the published object")
	}
}

func TestClusterNodesResponseRefreshFailureKeepsPrevious(t *testing.T) {
	p, lister := newClusterNodesTestProvider(t, 32)
	defer p.Close()
	if err := p.refresh(); err != nil {
		t.Fatal(err)
	}
	previous := p.responseCLUSTERNODES()
	previousBytes := append([]byte(nil), previous.Value...)

	lister.setListError(fmt.Errorf("list failed"))
	if err := p.refresh(); err == nil {
		t.Fatal("expected refresh error")
	}

	resp := clusterNodesTestResponse(t, p)
	if resp != previous {
		t.Fatal("refresh failure replaced the published response")
	}
	if !bytes.Equal(resp.Value, previousBytes) {
		t.Fatalf("refresh failure changed output: got %q, want %q", resp.Value, previousBytes)
	}
	if got := len(p.snapshot()); got != 32 {
		t.Fatalf("refresh failure changed node count: got %d, want 32", got)
	}
}

func TestClusterNodesResponseEmptyRefreshFallsBackToSelf(t *testing.T) {
	config := newProxyConfig()
	config.ProductName = "codis-test"
	config.ClusterNodesCompat = ClusterNodesCompatAll
	config.EtcdRegisterOnline = true
	self := &models.Proxy{Token: "self", ProxyAddr: "10.0.0.1:19000", ProductName: config.ProductName}
	lister := newFakeOnlineLister()
	p := newClusterNodesProvider(config, self, lister)
	defer p.Close()

	if err := p.refresh(); err != nil {
		t.Fatal(err)
	}
	nodes := p.snapshot()
	if len(nodes) != 1 || !nodes[0].IsSelf {
		t.Fatalf("empty refresh nodes = %+v, want one self node", nodes)
	}
	resp := clusterNodesTestResponse(t, p)
	if got, want := resp.Value, legacyClusterNodesBytes(nodes); !bytes.Equal(got, want) {
		t.Fatalf("empty refresh output = %q, want %q", got, want)
	}
	if !strings.Contains(string(resp.Value), "myself,master") {
		t.Fatalf("empty refresh output is not the self node: %q", resp.Value)
	}
}

// TestClusterNodesResponseConcurrentRefresh exercises the published response
// from several readers while refreshes swap it, so -race proves the cached
// object is never mutated on the request path.
func TestClusterNodesResponseConcurrentRefresh(t *testing.T) {
	p, _ := newClusterNodesTestProvider(t, 32)
	defer p.Close()
	if err := p.refresh(); err != nil {
		t.Fatal(err)
	}

	const writers, readers, iterations = 1, 4, 200
	errCh := make(chan error, writers+readers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				if err := p.refresh(); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				r := &Request{OpStr: "CLUSTER", Multi: redisMultiBulk("CLUSTER", "NODES")}
				if err := p.handleRequestCluster(r); err != nil {
					errCh <- err
					return
				}
				if r.Resp == nil || !r.Resp.IsBulkBytes() || len(r.Resp.Value) == 0 {
					errCh <- fmt.Errorf("invalid cached response")
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

// BenchmarkClusterNodesResponse32 compares the old per-request path (copy the
// node slice, format every line, allocate a new bulk reply) with the cached
// response published at refresh time.
func BenchmarkClusterNodesResponse32(b *testing.B) {
	p, _ := newClusterNodesTestProvider(b, 32)
	defer p.Close()
	if err := p.refresh(); err != nil {
		b.Fatal(err)
	}
	req := &Request{OpStr: "CLUSTER", Multi: redisMultiBulk("CLUSTER", "NODES")}

	b.Run("legacy-copy-format", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			nodes := append([]clusterNode(nil), p.snapshot()...)
			req.Resp = redis.NewBulkBytes(legacyClusterNodesBytes(nodes))
		}
	})
	b.Run("cached-response", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			if err := p.handleRequestCluster(req); err != nil {
				b.Fatal(err)
			}
		}
	})
}
