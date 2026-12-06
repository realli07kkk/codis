// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (LICENSE.txt) license.

package proxy

import (
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// ---------------------------------------------------------------------------
// (f) blockAndWait / dispatch-version fence integration

// TestReactorBlockAndWaitFencesNativeRequest proves Slot.blockAndWait still waits
// for a request the reactor is driving on its own fast path: FillSlot must not
// release the old backend while the request holds the routing snapshot.
func TestReactorBlockAndWaitFencesNativeRequest(t *testing.T) {
	held := newReactorGateServer(t)
	fast := newReactorGateServer(t)

	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()

	held.set(
		func(args []string) *redis.Resp {
			if len(args) > 0 && args[0] == "MGET" {
				items := make([]*redis.Resp, 0, len(args)-1)
				for _, key := range args[1:] {
					items = append(items, redis.NewBulkBytes([]byte("v:"+key)))
				}
				return redis.NewArray(items)
			}
			return redis.NewBulkBytes([]byte("old"))
		},
		func(args []string) <-chan struct{} { return release },
	)
	fast.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("new")) },
		nil,
	)

	router := newReactorTestRouter(t, held.Addr(), nil)
	_, addr := startReactorEngine(t, router, reactorOptions{})

	c := dialReactorTest(t, addr)
	c.send("GET", "fence:k")
	waitFor(t, "old backend request", 5*time.Second, func() bool {
		return len(held.commands()) == 1
	})

	slot := int(Hash([]byte("fence:k")) % MaxSlotNum)
	fillDone := make(chan error, 1)
	go func() {
		fillDone <- router.FillSlot(&models.Slot{
			Id:            slot,
			BackendAddr:   fast.Addr(),
			ForwardMethod: models.ForwardSync,
		})
	}()

	select {
	case err := <-fillDone:
		t.Fatalf("FillSlot returned (%v) while a request held the old snapshot", err)
	case <-time.After(150 * time.Millisecond):
	}

	// No request may escape to the old backend while the fence is pending.
	if n := len(held.commands()); n != 1 {
		t.Fatalf("old backend saw %d requests during the fence, want 1", n)
	}
	// The pending request is really accounted on the slot stripe.
	if n := router.slots[slot].inflightTotal(); n != 1 {
		t.Fatalf("slot inflight = %d, want 1", n)
	}

	unlock()
	if got, want := c.replyValue(), "old"; got != want {
		t.Fatalf("reply = %q, want %q", got, want)
	}
	select {
	case err := <-fillDone:
		if err != nil {
			t.Fatalf("FillSlot after drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("FillSlot still blocked after the in-flight request completed")
	}
	if n := router.slots[slot].inflightTotal(); n != 0 {
		t.Fatalf("slot inflight = %d after the fence, want 0", n)
	}

	// Everything after the fence goes to the new backend.
	c.send("GET", "fence:k")
	if got, want := c.replyValue(), "new"; got != want {
		t.Fatalf("reply = %q, want %q", got, want)
	}
	if n := len(fast.commands()); n != 1 {
		t.Fatalf("new backend saw %d requests, want 1", n)
	}
}

// TestReactorBlockAndWaitFencesSlowPathRequest does the same for a request the
// reactor offloaded (MGET over several slots), whose snapshot account lives in
// the legacy forward path.
func TestReactorBlockAndWaitFencesSlowPathRequest(t *testing.T) {
	held := newReactorGateServer(t)
	fast := newReactorGateServer(t)

	release := make(chan struct{})
	var once sync.Once
	unlock := func() { once.Do(func() { close(release) }) }
	defer unlock()

	held.set(
		func(args []string) *redis.Resp {
			if len(args) > 0 && args[0] == "MGET" {
				items := make([]*redis.Resp, 0, len(args)-1)
				for _, key := range args[1:] {
					items = append(items, redis.NewBulkBytes([]byte("v:"+key)))
				}
				return redis.NewArray(items)
			}
			return redis.NewBulkBytes([]byte("old"))
		},
		func(args []string) <-chan struct{} { return release },
	)
	fast.set(
		func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("new")) },
		nil,
	)

	router := newReactorTestRouter(t, held.Addr(), nil)
	engine, addr := startReactorEngine(t, router, reactorOptions{})
	rt := reactorOf(t, engine)

	c := dialReactorTest(t, addr)
	c.send("MGET", "slow:k1", "slow:k2")
	waitFor(t, "slow path fan-out", 5*time.Second, func() bool {
		return len(held.commands()) >= 1
	})
	waitFor(t, "slow path paused", 5*time.Second, func() bool {
		return clientState(t, rt, c.remoteAddr()).slowInFlight
	})

	slot := int(Hash([]byte("slow:k1")) % MaxSlotNum)
	fillDone := make(chan error, 1)
	go func() {
		fillDone <- router.FillSlot(&models.Slot{
			Id:            slot,
			BackendAddr:   fast.Addr(),
			ForwardMethod: models.ForwardSync,
		})
	}()
	select {
	case err := <-fillDone:
		t.Fatalf("FillSlot returned (%v) with a slow-path request in flight", err)
	case <-time.After(150 * time.Millisecond):
	}

	unlock()
	resp := c.reply()
	if !resp.IsArray() || len(resp.Array) != 2 {
		t.Fatalf("MGET reply = %v", resp)
	}
	select {
	case err := <-fillDone:
		if err != nil {
			t.Fatalf("FillSlot after drain: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("FillSlot still blocked after the slow-path request completed")
	}
}

// TestReactorLockedSlotWaitsAndResumes checks the locked-slot half of the fence:
// while a slot is locked no request may reach a backend, and the pending request
// resumes on the new routing once the slot is unlocked.
func TestReactorLockedSlotWaitsAndResumes(t *testing.T) {
	old := newReactorGateServer(t)
	fresh := newReactorGateServer(t)
	old.set(func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("old")) }, nil)
	fresh.set(func(args []string) *redis.Resp { return redis.NewBulkBytes([]byte("new")) }, nil)

	key := "locked:k"
	slot := int(Hash([]byte(key)) % MaxSlotNum)
	router := newReactorTestRouter(t, old.Addr(), nil)
	if err := router.FillSlot(&models.Slot{
		Id:            slot,
		BackendAddr:   fresh.Addr(),
		Locked:        true,
		ForwardMethod: models.ForwardSync,
	}); err != nil {
		t.Fatal(err)
	}

	engine, addr := startReactorEngine(t, router, reactorOptions{})
	_ = engine
	c := dialReactorTest(t, addr)
	c.send("GET", key)
	c.assertNothingReceived(150*time.Millisecond, "locked slot answered")

	if err := router.FillSlot(&models.Slot{
		Id:            slot,
		BackendAddr:   fresh.Addr(),
		ForwardMethod: models.ForwardSync,
	}); err != nil {
		t.Fatal(err)
	}
	if got, want := c.replyValue(), "new"; got != want {
		t.Fatalf("reply = %q, want %q", got, want)
	}
	if n := len(old.commands()); n != 0 {
		t.Fatalf("old backend saw %d requests, want 0", n)
	}
	if n := len(fresh.commands()); n != 1 {
		t.Fatalf("new backend saw %d requests, want 1", n)
	}
}
