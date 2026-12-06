// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package main

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"
)

// feWaitFor polls cond until it holds or the deadline expires. The routing
// table is published by the background discovery goroutine, so tests wait for
// a snapshot instead of assuming one was loaded by a request.
func feWaitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// feGateLoader hands out one route table and parks every Reload whose gate has
// been armed until the test releases it, which is how the tests model an etcd
// call that hangs (or is merely slow).
type feGateLoader struct {
	mu      sync.Mutex
	routes  map[string]string
	gated   bool
	entered chan struct{}
	release chan struct{}
}

func newFeGateLoader(routes map[string]string) *feGateLoader {
	return &feGateLoader{
		routes:  routes,
		entered: make(chan struct{}, 8),
		release: make(chan struct{}),
	}
}

func (l *feGateLoader) arm() {
	l.mu.Lock()
	l.gated = true
	l.mu.Unlock()
}

func (l *feGateLoader) Reload() (map[string]string, error) {
	l.mu.Lock()
	routes := l.routes
	gated := l.gated
	l.mu.Unlock()
	if gated {
		select {
		case l.entered <- struct{}{}:
		default:
		}
		<-l.release
	}
	return routes, nil
}

// TestFEReverseProxyRefreshesInTheBackground pins the O1 discovery cadence:
// the routes are refreshed by the 5s timer alone, with no request in sight.
// The interval is shrunk for the test.
func TestFEReverseProxyRefreshesInTheBackground(t *testing.T) {
	oldInterval := refreshInterval
	refreshInterval = 2 * time.Millisecond
	t.Cleanup(func() { refreshInterval = oldInterval })

	loader := &feCountingLoader{routes: map[string]string{"alpha": "127.0.0.1:18080"}}
	r := NewReverseProxy(loader)
	t.Cleanup(func() { _ = r.Close() })

	feWaitFor(t, "at least 5 background refreshes", func() bool { return loader.count() >= 5 })

	names := r.GetNames()
	if !slices.Equal(names, []string{"alpha"}) {
		t.Fatalf("names = %v, want [alpha]", names)
	}
	if p := r.GetProxy("alpha"); p == nil {
		t.Fatal("alpha route missing after the background refresh")
	}
}

// feCountingLoader counts Reload calls and always returns the same routes.
type feCountingLoader struct {
	mu     sync.Mutex
	calls  int
	routes map[string]string
}

func (l *feCountingLoader) Reload() (map[string]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	return l.routes, nil
}

func (l *feCountingLoader) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.calls
}

// TestFEReverseProxyReadersNeverBlockOnDiscovery pins the core of O1: while a
// discovery pass is parked inside the coordinator, GetProxy and GetNames keep
// answering from the last published snapshot and never wait for it.
func TestFEReverseProxyReadersNeverBlockOnDiscovery(t *testing.T) {
	loader := newFeGateLoader(map[string]string{"alpha": "127.0.0.1:18080"})
	r := NewReverseProxy(loader)
	t.Cleanup(func() { _ = r.Close() })

	feWaitFor(t, "the first published snapshot", func() bool { return r.GetProxy("alpha") != nil })

	// Park the next discovery pass and wait until it is really inside Reload.
	loader.arm()
	parked := make(chan struct{})
	go func() {
		r.refresh()
		close(parked)
	}()
	select {
	case <-loader.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the injected slow refresh never entered the coordinator")
	}

	// The parked pass must not be observable from the read path.
	readers := make(chan error, 1)
	go func() {
		for i := 0; i < 200000; i++ {
			if p := r.GetProxy("alpha"); p == nil {
				readers <- errors.New("GetProxy(alpha) returned nil during a slow refresh")
				return
			}
			if p := r.GetProxy("beta"); p != nil {
				readers <- errors.New("GetProxy(beta) returned a route that does not exist")
				return
			}
			if i%1000 == 0 {
				if names := r.GetNames(); !slices.Equal(names, []string{"alpha"}) {
					readers <- errors.New("GetNames changed during a slow refresh")
					return
				}
			}
		}
		readers <- nil
	}()

	select {
	case err := <-readers:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("request handling blocked while discovery was parked inside etcd")
	}

	close(loader.release)
	<-parked
}

// feFlipLoader alternates two route tables so concurrent readers observe
// snapshots move while they read.
type feFlipLoader struct {
	mu    sync.Mutex
	calls int
}

func (l *feFlipLoader) Reload() (map[string]string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls++
	if l.calls%2 == 0 {
		// The empty product name has no route and must never be published.
		return map[string]string{"alpha": "127.0.0.1:18080", "beta": "127.0.0.1:18081", "": "ignored"}, nil
	}
	// An empty dashboard address has no route either.
	return map[string]string{"alpha": "127.0.0.1:18080", "gamma": "127.0.0.1:18082", "beta": ""}, nil
}

// TestFEReverseProxyConcurrentReadersAndRefreshes is the -race stress test for
// the lock-free table: eight readers hammer GetProxy/GetNames while discovery
// publishes alternating snapshots. Every observation must be one coherent
// snapshot: sorted unique names whose routes all resolve, and no phantom name.
func TestFEReverseProxyConcurrentReadersAndRefreshes(t *testing.T) {
	loader := &feFlipLoader{}
	r := NewReverseProxy(loader)
	t.Cleanup(func() { _ = r.Close() })
	feWaitFor(t, "the first published snapshot", func() bool { return r.GetProxy("alpha") != nil })

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				names := r.GetNames()
				if !slices.IsSorted(names) {
					t.Errorf("GetNames = %v is not sorted", names)
					return
				}
				// Every published snapshot contains alpha; beta/gamma alternate.
				for _, name := range names {
					if name != "alpha" && name != "beta" && name != "gamma" {
						t.Errorf("GetNames returned an unknown product %q", name)
						return
					}
				}
				if r.GetProxy("alpha") == nil {
					t.Error("GetProxy(alpha) returned nil: alpha is in every snapshot")
					return
				}
				if p := r.GetProxy("ghost"); p != nil {
					t.Error("GetProxy(ghost) returned a route")
					return
				}
				// GetNames and GetProxy are two independent lock-free loads, so
				// they may observe two generations. The snapshot itself must
				// still be self-consistent.
				snap := r.table.Load()
				if len(snap.names) == 0 {
					t.Error("a published snapshot has no names")
					return
				}
				for _, name := range snap.names {
					if snap.routes[name] == nil {
						t.Errorf("snapshot name %q has no route", name)
						return
					}
				}
				// The caller owns the returned slice: mutating it must not be
				// able to corrupt the published snapshot.
				slices.Reverse(names)
			}
		}()
	}

	for i := 0; i < 100; i++ {
		r.refresh()
	}
	close(stop)
	wg.Wait()
}
