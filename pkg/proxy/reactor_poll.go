// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"sync"
	"time"

	"github.com/CodisLabs/codis/pkg/utils/errors"
)

// reactorEvent is one readiness notification. fd identifies the reactorConn the
// reactor registered; the reactor looks it up in its own client/backend maps.
type reactorEvent struct {
	fd    int
	read  bool
	write bool
}

// reactorPoller is the readiness source of a reactor. The abstracting exists
// for two reasons: epoll is Linux only, and a deterministic in-process
// implementation is what makes the engine testable on darwin.
//
// Contract: Add/Mod/Del/Wait run on the reactor goroutine only; Notify and
// Close may run on any goroutine.
type reactorPoller interface {
	Add(conn *reactorConn, read, write bool) error
	Mod(conn *reactorConn, read, write bool) error
	Del(conn *reactorConn) error
	// Wait blocks until at least one registered connection is ready (or the
	// timeout expires) and writes at most len(evs) events into evs.
	Wait(timeout time.Duration, evs []reactorEvent) (int, error)
	// Notify wakes a blocked Wait from another goroutine.
	Notify() error
	// Blocking reports whether Wait actually waits for readiness (epoll) or
	// samples the registered connections (the portable poller). It documents
	// which readiness model the engine is running on and is asserted by tests.
	Blocking() bool
	Close() error
}

var errPollerClosed = errors.New("reactor: poller closed")

// probePollInterval is the readiness sampling period of the portable poller.
const probePollInterval = 200 * time.Microsecond

// probeInterest is the interest mask the reactor installed for one connection.
type probeInterest struct {
	read, write bool
}

// probePoller is the portable readiness source. It has no descriptor-based
// multiplexing: every registered connection is reported as ready for exactly
// the operations the reactor asked to be notified about, and the reactor's
// non-blocking Read/Write calls turn "really ready" into progress. Sampling is
// paced by probePollInterval, so the loop never spins.
//
// It is the default poller on platforms without epoll and the poller the
// darwin tests drive, which is what lets the whole engine (routing,
// pendingRing reordering, backpressure, slow-path offload, shutdown) be tested
// without a Linux host. Only the readiness source differs from production;
// every byte of the engine below the poller is identical.
type probePoller struct {
	mu     sync.Mutex
	conns  map[*reactorConn]probeInterest
	timer  *time.Timer
	wake   chan struct{}
	closed bool
}

func newProbePoller() *probePoller {
	return &probePoller{
		conns: make(map[*reactorConn]probeInterest),
		wake:  make(chan struct{}, 1),
		timer: time.NewTimer(time.Hour),
	}
}

func (p *probePoller) Add(conn *reactorConn, read, write bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errPollerClosed
	}
	p.conns[conn] = probeInterest{read: read, write: write}
	return nil
}

func (p *probePoller) Mod(conn *reactorConn, read, write bool) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return errPollerClosed
	}
	if read || write {
		p.conns[conn] = probeInterest{read: read, write: write}
	} else {
		delete(p.conns, conn)
	}
	return nil
}

func (p *probePoller) Del(conn *reactorConn) error {
	p.mu.Lock()
	delete(p.conns, conn)
	p.mu.Unlock()
	return nil
}

func (p *probePoller) Wait(timeout time.Duration, evs []reactorEvent) (int, error) {
	if timeout <= 0 || timeout > probePollInterval {
		timeout = probePollInterval
	}
	p.timer.Reset(timeout)
	select {
	case <-p.timer.C:
	case <-p.wake:
	}
	if !p.timer.Stop() {
		select {
		case <-p.timer.C:
		default:
		}
	}

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return 0, errPollerClosed
	}
	n := 0
	for conn, interest := range p.conns {
		if n >= len(evs) {
			break
		}
		evs[n] = reactorEvent{fd: conn.fd, read: interest.read, write: interest.write}
		n++
	}
	p.mu.Unlock()
	return n, nil
}

func (p *probePoller) Notify() error {
	select {
	case p.wake <- struct{}{}:
	default:
	}
	return nil
}

func (p *probePoller) Blocking() bool { return false }

func (p *probePoller) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.Notify()
	return nil
}
