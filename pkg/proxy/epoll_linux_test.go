// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

//go:build linux

package proxy

import (
	"net"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestEpollPollerReadiness covers the production readiness source. The engine
// itself is exercised portably through probePoller on every platform; this test
// is the Linux-only check of the epoll/eventfd implementation underneath it.
func TestEpollPollerReadiness(t *testing.T) {
	p, err := newEpollPoller()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	if !p.Blocking() {
		t.Fatal("epoll poller must report blocking Wait")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	srv, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := newReactorConn(srv)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	evs := make([]reactorEvent, 8)
	if err := p.Add(rc, true, false); err != nil {
		t.Fatal(err)
	}
	if n, err := p.Wait(0, evs); err != nil || n != 0 {
		t.Fatalf("idle Wait = %d, %v; want 0, nil", n, err)
	}

	if _, err := cli.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, p, evs, func(ev reactorEvent) bool { return ev.fd == rc.fd && ev.read })

	buf := make([]byte, 16)
	n, err := rc.Read(buf)
	if err != nil || n != 5 || string(buf[:n]) != "hello" {
		t.Fatalf("read = %q, %v", buf[:n], err)
	}
	if _, err := rc.Read(buf); err != errWouldBlock {
		t.Fatalf("read with empty socket = %v, want errWouldBlock", err)
	}

	// Write interest is what the backpressure path toggles.
	if err := p.Mod(rc, false, true); err != nil {
		t.Fatal(err)
	}
	waitEvent(t, p, evs, func(ev reactorEvent) bool { return ev.fd == rc.fd && ev.write })

	// Notify must wake a blocked Wait from another goroutine.
	done := make(chan struct{})
	go func() {
		p.Wait(5*time.Second, evs)
		close(done)
	}()
	time.Sleep(20 * time.Millisecond)
	if err := p.Notify(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Notify did not wake Wait")
	}

	// Del forgets the descriptor; Err/HUP is reported as readable so the reactor
	// always notices a peer close.
	if err := p.Del(rc); err != nil {
		t.Fatal(err)
	}
	if n, err := p.Wait(0, evs); err != nil || n != 0 {
		t.Fatalf("Wait after Del = %d, %v; want 0, nil", n, err)
	}
	if err := p.Del(rc); err != nil {
		t.Fatalf("Del of an unknown descriptor = %v, want nil", err)
	}
}

// TestReactorEngineSupportedOnLinux pins the platform gate the engine switch
// depends on.
func TestReactorEngineSupportedOnLinux(t *testing.T) {
	if !reactorEngineSupported() {
		t.Fatal("the reactor engine must be supported on linux")
	}
	if _, err := newPlatformPoller(); err != nil {
		t.Fatalf("platform poller: %v", err)
	}
}

// TestEpollPollerDelToleratesENOENT pins the idempotent delete contract: when
// the kernel already dropped the registration, Del must not surface ENOENT.
func TestEpollPollerDelToleratesENOENT(t *testing.T) {
	p, err := newEpollPoller()
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	cli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer cli.Close()
	srv, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := newReactorConn(srv)
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()

	if err := p.Add(rc, true, false); err != nil {
		t.Fatal(err)
	}
	// Remove the registration behind the poller's back, so the next Del hits
	// the kernel's ENOENT instead of the bookkeeping shortcut.
	if err := unix.EpollCtl(int(p.epfd.Load()), unix.EPOLL_CTL_DEL, rc.fd, nil); err != nil {
		t.Fatal(err)
	}
	if err := p.Del(rc); err != nil {
		t.Fatalf("Del after a kernel-side removal = %v, want nil", err)
	}
}

// TestEpollPollerNotifyCloseRace exercises the atomic epfd/wake fields: Notify
// runs on other goroutines and may race Close. Run under -race to catch the old
// plain-int fields.
func TestEpollPollerNotifyCloseRace(t *testing.T) {
	p, err := newEpollPoller()
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = p.Notify()
				}
			}
		}()
	}
	time.Sleep(10 * time.Millisecond)
	p.Close()
	close(stop)
	wg.Wait()
}

func waitEvent(t *testing.T, p reactorPoller, evs []reactorEvent, match func(reactorEvent) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		n, err := p.Wait(100*time.Millisecond, evs)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < n; i++ {
			if match(evs[i]) {
				return
			}
		}
	}
	t.Fatal("expected readiness event did not arrive")
}
