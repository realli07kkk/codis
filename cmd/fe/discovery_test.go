// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
)

// feCountingProductClient is a models.Client + models.BatchReader that models
// the coordinator of the FE discovery and counts its round trips:
//
//   - List costs one round trip;
//   - ReadBatch is split by pkg/models/etcd into one Txn per maxTxnOps keys,
//     so it costs ceil(unique keys / maxTxnOps) round trips;
//   - every per-product Read costs one round trip.
//
// It also records every key it is asked for, so a test can prove that no slot
// value is ever transferred.
type feCountingProductClient struct {
	models.Client // the remaining methods are never used by discovery

	maxTxnOps int
	batchErr  error

	mu             sync.Mutex
	products       []string
	admins         map[string]string
	listCalls      int
	readCalls      int
	readBatchCalls int
	roundTrips     int
	readPaths      []string
}

func newFeCountingProductClient(maxTxnOps int, products ...string) *feCountingProductClient {
	admins := make(map[string]string, len(products))
	for _, product := range products {
		admins[product] = "127.0.0.1:" + fmt.Sprintf("%d", 18080+len(admins))
	}
	return &feCountingProductClient{maxTxnOps: maxTxnOps, products: products, admins: admins}
}

func (c *feCountingProductClient) List(string, bool) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listCalls++
	c.roundTrips++
	paths := make([]string, 0, len(c.products))
	for _, product := range c.products {
		paths = append(paths, models.CodisDir+"/"+product)
	}
	return paths, nil
}

func (c *feCountingProductClient) Read(path string, must bool) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readCalls++
	c.roundTrips++
	c.readPaths = append(c.readPaths, path)
	for _, product := range c.products {
		if path == models.LockPath(product) {
			return []byte(`{"admin_addr":"` + c.admins[product] + `"}`), nil
		}
	}
	return nil, nil
}

func (c *feCountingProductClient) ReadBatch(paths []string) (map[string][]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readBatchCalls++
	c.readPaths = append(c.readPaths, paths...)

	seen := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		seen[path] = struct{}{}
	}
	c.roundTrips += (len(seen) + c.maxTxnOps - 1) / c.maxTxnOps

	if c.batchErr != nil {
		return nil, c.batchErr
	}
	values := make(map[string][]byte, len(paths))
	for _, product := range c.products {
		key := models.LockPath(product)
		if _, ok := seen[key]; ok {
			values[key] = []byte(`{"admin_addr":"` + c.admins[product] + `"}`)
		}
	}
	return values, nil
}

func (c *feCountingProductClient) counts() (list, read, readBatch, roundTrips int, paths []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.listCalls, c.readCalls, c.readBatchCalls, c.roundTrips, append([]string(nil), c.readPaths...)
}

// TestFEDiscoveryRoundTrips pins the O1 discovery cost: 1 List + ceil(M /
// maxTxnOps) batched reads for M products, independent of the per-product
// serial read the old implementation performed.
func TestFEDiscoveryRoundTrips(t *testing.T) {
	tests := []struct {
		products int
		maxTxn   int
		want     int
	}{
		{products: 1, maxTxn: 128, want: 2},
		{products: 128, maxTxn: 128, want: 2},
		{products: 129, maxTxn: 128, want: 3},
		{products: 300, maxTxn: 128, want: 4},
		{products: 32, maxTxn: 8, want: 5},
	}
	for _, tt := range tests {
		names := make([]string, tt.products)
		for i := range names {
			names[i] = fmt.Sprintf("product-%03d", i)
		}
		client := newFeCountingProductClient(tt.maxTxn, names...)
		loader := &DynamicLoader{client: client}

		routes, err := loader.Reload()
		if err != nil {
			t.Fatalf("M=%d maxTxnOps=%d: Reload() failed: %v", tt.products, tt.maxTxn, err)
		}
		if len(routes) != tt.products {
			t.Fatalf("M=%d: routes = %d, want %d", tt.products, len(routes), tt.products)
		}
		list, read, readBatch, roundTrips, paths := client.counts()
		if list != 1 || readBatch != 1 || read != 0 {
			t.Fatalf("M=%d maxTxnOps=%d: List=%d ReadBatch=%d Read=%d, want 1/1/0",
				tt.products, tt.maxTxn, list, readBatch, read)
		}
		if roundTrips != tt.want {
			t.Fatalf("M=%d maxTxnOps=%d: round trips = %d, want 1+ceil(%d/%d)=%d",
				tt.products, tt.maxTxn, roundTrips, tt.products, tt.maxTxn, tt.want)
		}
		// Only the topom key of each product may travel: discovery must never
		// pull a slot value.
		for _, path := range paths {
			if !strings.HasPrefix(path, models.CodisDir+"/") || !strings.HasSuffix(path, "/topom") {
				t.Fatalf("M=%d: discovery read %q, want only <product>/topom", tt.products, path)
			}
			if strings.Contains(path, "/slots/") {
				t.Fatalf("M=%d: discovery transferred a slot value: %q", tt.products, path)
			}
		}
		if got := routes[names[len(names)-1]]; got != client.admins[names[len(names)-1]] {
			t.Fatalf("M=%d: route %q = %q, want %q", tt.products, names[len(names)-1], got,
				client.admins[names[len(names)-1]])
		}
	}
}

// TestFEDiscoveryFallsBackWithoutBatchReader pins that a coordinator client
// that does not implement models.BatchReader still discovers every dashboard
// through the old per-product read path.
func TestFEDiscoveryFallsBackWithoutBatchReader(t *testing.T) {
	client := &feReadOnlyProductClient{
		products: []string{"alpha", "beta", "gamma"},
		admins:   map[string]string{"alpha": "127.0.0.1:18080", "beta": "127.0.0.1:18081", "gamma": "127.0.0.1:18082"},
	}
	loader := &DynamicLoader{client: client}

	routes, err := loader.Reload()
	if err != nil {
		t.Fatalf("Reload() failed: %v", err)
	}
	if len(routes) != 3 || routes["beta"] != "127.0.0.1:18081" {
		t.Fatalf("routes = %v", routes)
	}
	if client.readCalls != 3 {
		t.Fatalf("per-product Read calls = %d, want 3", client.readCalls)
	}
}

// feReadOnlyProductClient implements models.Client but deliberately NOT
// models.BatchReader, which is the pre-S1b coordinator shape.
type feReadOnlyProductClient struct {
	models.Client

	products  []string
	admins    map[string]string
	listCalls int
	readCalls int
}

func (c *feReadOnlyProductClient) List(string, bool) ([]string, error) {
	c.listCalls++
	paths := make([]string, 0, len(c.products))
	for _, product := range c.products {
		paths = append(paths, models.CodisDir+"/"+product)
	}
	return paths, nil
}

func (c *feReadOnlyProductClient) Read(path string, must bool) ([]byte, error) {
	c.readCalls++
	for _, product := range c.products {
		if path == models.LockPath(product) {
			return []byte(`{"admin_addr":"` + c.admins[product] + `"}`), nil
		}
	}
	return nil, nil
}

// TestFEDiscoveryRetriesPerProductAfterBatchFailure pins the failure path: a
// failed batch read is retried once per product, so one unreadable topom keeps
// its last address instead of freezing the whole dashboard list.
func TestFEDiscoveryRetriesPerProductAfterBatchFailure(t *testing.T) {
	client := newFeCountingProductClient(128, "alpha", "beta")
	loader := &DynamicLoader{client: client}

	if _, err := loader.Reload(); err != nil {
		t.Fatalf("first Reload() failed: %v", err)
	}

	client.mu.Lock()
	client.batchErr = errors.New("product read failed")
	client.mu.Unlock()
	routes, err := loader.Reload()
	if err != nil {
		t.Fatalf("Reload() after a batch failure failed: %v", err)
	}
	if len(routes) != 2 || routes["alpha"] != client.admins["alpha"] {
		t.Fatalf("routes after a batch failure = %v, want the previous addresses", routes)
	}
	list, read, readBatch, roundTrips, _ := client.counts()
	if list != 2 || readBatch != 2 || read != 2 {
		t.Fatalf("List=%d ReadBatch=%d Read=%d, want 2/2/2", list, readBatch, read)
	}
	// 1 List + 1 batched read for the first round, 1 List + 1 failed batch + 2
	// per-product reads for the second.
	if roundTrips != 6 {
		t.Fatalf("round trips = %d, want 6", roundTrips)
	}
}

// TestFEDiscoveryWithModelstest pins the same discovery against the shared
// in-memory coordinator double: one List-driven batch read, no prefix scan and
// correct routes.
func TestFEDiscoveryWithModelstest(t *testing.T) {
	state := modelstest.NewState()
	client := state.NewClient()

	products := map[string]string{
		"alpha": "127.0.0.1:18080",
		"beta":  "127.0.0.1:18081",
	}
	for product, admin := range products {
		if err := client.Update(models.LockPath(product), []byte(`{"admin_addr":"`+admin+`"}`)); err != nil {
			t.Fatal(err)
		}
		// A slot value must never be part of discovery; store one so a leak
		// would show up as an unexpected request.
		if err := client.Update(models.SlotPath(product, 1), []byte(`{"id":1}`)); err != nil {
			t.Fatal(err)
		}
	}

	loader := &DynamicLoader{client: client}
	routes, err := loader.Reload()
	if err != nil {
		t.Fatalf("Reload() failed: %v", err)
	}
	if len(routes) != 2 || routes["alpha"] != products["alpha"] || routes["beta"] != products["beta"] {
		t.Fatalf("routes = %v, want %v", routes, products)
	}
	if n := client.ReadBatchCallCount(); n != 1 {
		t.Fatalf("ReadBatch calls = %d, want 1", n)
	}
	if n := client.ReadPrefixCallCount(); n != 0 {
		t.Fatalf("ReadPrefix calls = %d, want 0 (no prefix scan in discovery)", n)
	}

	// A product that disappears from the listing must drop out. A topom key
	// that is gone (deleted, not unreadable) must drop out as well, exactly
	// like the previous Read(path, false) == nil path.
	if err := client.Delete(models.LockPath("beta")); err != nil {
		t.Fatal(err)
	}
	routes, err = loader.Reload()
	if err != nil {
		t.Fatalf("Reload() after a deleted topom failed: %v", err)
	}
	if _, ok := routes["beta"]; ok {
		t.Fatalf("beta = %q after its topom was deleted, want the product to drop out", routes["beta"])
	}
	if routes["alpha"] != products["alpha"] {
		t.Fatalf("alpha = %q after beta was deleted, want %q", routes["alpha"], products["alpha"])
	}
}

func TestFEDiscoveryRequiresCompleteStartup(t *testing.T) {
	c := newFeCountingProductClient(128, "alpha")
	c.batchErr = errors.New("batch refused")
	l := &DynamicLoader{client: c}
	if _, e := l.Reload(); e == nil || l.last != nil {
		t.Fatal("accepted a failed first read")
	}
	c.batchErr = nil
	if e := refreshDashboards(l); e != nil {
		t.Fatal(e)
	}
	proxy := NewReverseProxy(l)
	defer proxy.Close()
	if proxy.GetProxy("alpha") == nil {
		t.Fatal("initial dashboard is missing")
	}
	single := &DynamicLoader{client: &feEtcdStub{products: []string{"a"}, failing: map[string]bool{"a": true}}}
	if e := refreshDashboards(single); e == nil {
		t.Fatal("accepted a rejected individual read")
	}
}

func TestFEConnectionAndFirstReadShareRetryBudget(t *testing.T) {
	saved := firstRefreshInterval
	firstRefreshInterval = 0
	defer func() { firstRefreshInterval = saved }()
	calls := 0
	l := &DynamicLoader{connect: func() (models.Client, error) {
		calls++
		if calls == 1 {
			return nil, errors.New("temporary outage")
		}
		return newFeCountingProductClient(128, "test"), nil
	}}
	if err := refreshDashboards(l); err != nil || calls != 2 || l.last["test"] == "" {
		t.Fatalf("first read failed: attempts=%d err=%v", calls, err)
	}
}

func TestDiscoveryOutageKeepsCursorAndBacksOff(t *testing.T) {
	c := newFeCountingProductClient(128, "alpha", "beta")
	l := &DynamicLoader{client: c}
	if _, err := l.Reload(); err != nil {
		t.Fatal(err)
	}
	before := l.refreshed
	c.batchErr = context.DeadlineExceeded
	if _, err := l.Reload(); err == nil {
		t.Fatal("outage not reported")
	}
	m, err := l.Reload()
	if err != nil || len(m) != 2 || !before.Equal(l.refreshed) {
		t.Fatalf("lost snapshot %v %v", m, err)
	}
	list, read, batch, _, _ := c.counts()
	if list != 2 || read != 0 || batch != 2 {
		t.Fatalf("unexpected calls %d/%d/%d", list, read, batch)
	}
}
