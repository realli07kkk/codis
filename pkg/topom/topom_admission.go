// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"sync"
	"time"
)

// serverAdmissionTTL is how long a successful D12 admission verdict stays usable
// for the slot-migration loop, which asks for it once per migration batch. A
// verdict is also tied to the server run_id, so a restart is detected long
// before the TTL whenever the identity signal is available.
const serverAdmissionTTL = 60 * time.Second

// serverAdmissionEntry is one cached admission verdict: when it was verified and
// the run_id the server reported in the same INFO reply. The run_id is what
// makes a restart detectable without any extra round trip.
type serverAdmissionEntry struct {
	verifiedAt time.Time
	runID      string
}

// serverAdmissionCache remembers positive D12 admission verdicts so the slot
// migration loop does not pay the admission RPCs again for every batch.
//
// It has its own mutex, which is an independent leaf lock: callers acquire it
// only while the admission check runs, and never while Topom.mu or topoWriteMu
// is held. The reverse is equally true - Topom.mu is never taken while this
// mutex is held - so it can never participate in a deadlock with the topology
// locks.
type serverAdmissionCache struct {
	mu      sync.Mutex
	entries map[string]serverAdmissionEntry
}

// serverAdmission is the process-wide admission cache. Admission is a property
// of the backend address rather than of a product, and verdicts are produced
// only for addresses this process talked to, so a restarted dashboard starts
// empty and re-checks every node once.
var serverAdmission = &serverAdmissionCache{entries: make(map[string]serverAdmissionEntry)}

// hit reports whether addr may be trusted without an RPC. A verdict is only
// reused when it is younger than serverAdmissionTTL, carries a run_id, and that
// run_id equals the one the caller just observed. An empty run_id means the
// node does not expose an identity signal, so the verdict is never reused.
func (c *serverAdmissionCache) hit(addr string, now time.Time, runID string) bool {
	if runID == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[addr]
	if !ok || e.runID == "" || e.runID != runID {
		return false
	}
	if now.Sub(e.verifiedAt) >= serverAdmissionTTL {
		delete(c.entries, addr)
		return false
	}
	return true
}

// store records (or refreshes) the verdict for addr. Expired entries are pruned
// on the way so the map stays bounded by the number of live backend addresses.
func (c *serverAdmissionCache) store(addr string, now time.Time, runID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for a, e := range c.entries {
		if now.Sub(e.verifiedAt) >= 2*serverAdmissionTTL {
			delete(c.entries, a)
		}
	}
	c.entries[addr] = serverAdmissionEntry{verifiedAt: now, runID: runID}
}

// invalidate drops the verdict for addr so the next entry re-checks it. It is
// called whenever the node is observed to be disconnected or to have restarted,
// and on any failed admission attempt.
func (c *serverAdmissionCache) invalidate(addr string) {
	c.mu.Lock()
	delete(c.entries, addr)
	c.mu.Unlock()
}

// reset forgets every verdict; tests use it to isolate their fake backends.
func (c *serverAdmissionCache) reset() {
	c.mu.Lock()
	c.entries = make(map[string]serverAdmissionEntry)
	c.mu.Unlock()
}

// observedServerRunID returns the run_id the last stats collection observed for
// addr, and whether that collection still considers the node reachable. It reads
// the published stats view, so it takes no lock and issues no RPC: the periodic
// stats refresh already collects INFO (including run_id) from every group
// server, and it is the identity/health signal the design reuses here. A node
// that has not been collected yet, or whose last collection failed, reports
// unknown, which makes the admission cache miss and forces a real check.
func (s *Topom) observedServerRunID(addr string) (string, bool) {
	view := s.readStatsView()
	if view == nil {
		return "", false
	}
	st := view.servers[addr]
	if st == nil || st.Error != nil || st.Timeout || st.Stats == nil {
		return "", false
	}
	return st.Stats["run_id"], true
}
