// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// TestHealthMarksMissingServerSample pins DEFECT 2: a server whose stats were
// never collected must be marked Missing, not returned as an all-zero (and
// therefore "healthy") ServerHealth.
func TestHealthMarksMissingServerSample(t *testing.T) {
	server := redistest.NewServer(t, statsTestHandler)
	s, h, xauth := newTopomContractServer(t)

	contextCreateGroup(t, s, statsTestGroup(1, server.Addr()))
	refreshRedisStats(t, s, server.Addr())

	// Group 2 is created after the collection: its server never gets a sample.
	const never = "127.0.0.1:16399"
	contextCreateGroup(t, s, statsTestGroup(2, never))

	rec := serveTopomAPIRequest(t, h, topomAPIRequest{method: "GET", path: "/api/topom/health/" + xauth})
	requireTopomAPIStatus(t, rec, http.StatusOK)
	var health Health
	decodeTopomAPIResponse(t, rec, &health)

	if got := health.Servers[server.Addr()]; got == nil || got.Missing {
		t.Fatalf("collected server health = %+v, want Missing=false", got)
	}
	missing := health.Servers[never]
	if missing == nil || !missing.Missing {
		t.Fatalf("never-collected server health = %+v, want Missing=true", missing)
	}
}

// TestHealthProbeFalseIsLockFree pins DEFECT 4: the steady-state health poll
// must complete while another goroutine holds Topom.mu (a slow topology write).
func TestHealthProbeFalseIsLockFree(t *testing.T) {
	s := openTopom(t)
	defer s.Close()

	seedSnapshotGroup(t, s, 1, "10.0.0.1:6379")
	if _, err := s.Stats(); err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if s.topo.Load() == nil {
		t.Fatal("no topology snapshot was published")
	}

	runUnderHeldMu(t, s, "Health", func() error {
		_, err := s.Health(nil, false)
		return err
	})
}

// TestLockFreeReadEntryPointsDoNotBlock pins DEFECT 6: GetProxyQPSLimit,
// verifyRDBAnalysisRemoteFetchServer and the PITR topology lookups must not
// queue behind a held Topom.mu.
func TestLockFreeReadEntryPointsDoNotBlock(t *testing.T) {
	s := openTopom(t)
	defer s.Close()

	const addr = "10.0.0.9:6379"
	seedSnapshotGroup(t, s, 1, addr)
	contextCreateProxy(t, s, &models.Proxy{Token: "p1", Id: 1, AdminAddr: "10.0.0.10:11080"})
	if _, err := s.Stats(); err != nil {
		t.Fatalf("Stats: %v", err)
	}
	if s.topo.Load() == nil {
		t.Fatal("no topology snapshot was published")
	}
	deps := s.newPitrDeps().(*topomPitrDeps)

	for name, fn := range map[string]func() error{
		"GetProxyQPSLimit": func() error {
			_, err := s.GetProxyQPSLimit()
			return err
		},
		"verifyRDBAnalysisRemoteFetchServer": func() error {
			_, err := s.verifyRDBAnalysisRemoteFetchServer(addr)
			return err
		},
		"topomPitrDeps.GroupServers": func() error {
			_, err := deps.GroupServers(1)
			return err
		},
		"topomPitrDeps.GroupOfServer": func() error {
			_, _, err := deps.GroupOfServer(addr)
			return err
		},
	} {
		fn := fn
		t.Run(name, func(t *testing.T) {
			runUnderHeldMu(t, s, name, fn)
		})
	}
}

// runUnderHeldMu holds Topom.mu on the test goroutine and requires fn to
// finish on another goroutine within the deadline. Holding mu mirrors a slow
// topology write (store call kept inside the critical section).
func runUnderHeldMu(t *testing.T, s *Topom, name string, fn func() error) {
	t.Helper()
	s.mu.Lock()
	var once sync.Once
	unlock := func() { once.Do(s.mu.Unlock) }
	defer unlock()

	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("%s blocked behind a held Topom.mu", name)
	}
}
