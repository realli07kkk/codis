// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

func waitSlotDrained(t *testing.T, slot *Slot) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if slot.inflightTotal() == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("slot %04d still has %d requests on its stripes", slot.id, slot.inflightTotal())
}

func waitSlotLocked(t *testing.T, slot *Slot) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !slot.state.Load().locked {
		if time.Now().After(deadline) {
			t.Fatal("slot lock was never published")
		}
		time.Sleep(time.Millisecond)
	}
}

// newRoutingTestRouter builds a router whose key-slot points at addr.
func newRoutingTestRouter(t *testing.T, key, addr string, method int) (*Router, *Slot) {
	t.Helper()
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	t.Cleanup(func() { router.Close() })
	sid := int(Hash([]byte(key)) % MaxSlotNum)
	if err := router.FillSlot(&models.Slot{
		Id: sid, BackendAddr: addr, ForwardMethod: method,
	}); err != nil {
		t.Fatal(err)
	}
	return router, &router.slots[sid]
}

func routingTestRequest(key string) *Request {
	r := newRequest()
	r.Multi = redisMultiBulk("GET", key)
	r.UnixNano = time.Now().UnixNano()
	return r
}

// TestStripeFenceHoldsRoutingBeforePushBack is the central fence test: a
// request that already loaded the old routing snapshot but has not been pushed
// to its backend yet must keep blockAndWait from releasing that backend. The
// request is parked deterministically inside the migration wrapper, i.e. after
// the snapshot load and before PushBack.
func TestStripeFenceHoldsRoutingBeforePushBack(t *testing.T) {
	const oldValue = "from-old-target"
	const newValue = "from-new-target"

	release := make(chan struct{})
	entered := make(chan struct{}, 1)

	source := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if !strings.EqualFold(args[0], "SLOTSMGRT-EXEC-WRAPPER") {
			t.Errorf("unexpected source command: %v", args)
			return redistest.OK()
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return redistest.Array(redistest.Int("0"), redistest.Bulk("")) // key moved to the target
	})
	target := redistest.NewServer(t, func(args []string) *redistest.Resp {
		return redistest.Bulk(oldValue)
	})
	newTarget := redistest.NewServer(t, func(args []string) *redistest.Resp {
		return redistest.Bulk(newValue)
	})

	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	defer router.Close()

	const key = "rcu-fence-key"
	sid := int(Hash([]byte(key)) % MaxSlotNum)
	if err := router.FillSlot(&models.Slot{
		Id:            sid,
		BackendAddr:   target.Addr(),
		MigrateFrom:   source.Addr(),
		ForwardMethod: models.ForwardSemiAsync,
	}); err != nil {
		t.Fatal(err)
	}
	slot := &router.slots[sid]
	oldTarget := slot.state.Load().backendBC
	if oldTarget == nil || oldTarget.Addr() != target.Addr() {
		t.Fatalf("slot backend = %v, want %s", oldTarget.Addr(), target.Addr())
	}

	session := &Session{Id: 21, config: config}
	r := routingTestRequest(key)

	done := make(chan error, 1)
	go func() { done <- session.handleRequest(r, router) }()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("routing never reached the migration wrapper")
	}
	if got := slot.inflightTotal(); got != 1 {
		t.Fatalf("in-flight requests = %d, want 1 (the parked request)", got)
	}

	fillDone := make(chan error, 1)
	go func() {
		fillDone <- router.FillSlot(&models.Slot{
			Id: sid, BackendAddr: newTarget.Addr(), ForwardMethod: models.ForwardSync,
		})
	}()

	// The fence has published its locked snapshot and is draining stripes.
	waitSlotLocked(t, slot)
	select {
	case err := <-fillDone:
		t.Fatalf("FillSlot ran before the parked request was pushed: %v", err)
	default:
	}
	if got := slot.state.Load().backendBC; got != oldTarget {
		t.Fatal("old routing snapshot was replaced while a request had not been pushed to its backend")
	}
	if n := oldTarget.refcntLocked(); n <= 0 {
		t.Fatalf("old backend released early: refcnt = %d", n)
	}

	// Let the parked request finish routing. It is pushed to the OLD target,
	// which is still alive because the fence is still draining.
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("routing after release: %v", err)
	}
	resp, err := session.handleResponse(r)
	if err != nil {
		t.Fatalf("response after release: %v", err)
	}
	if !resp.IsBulkBytes() || string(resp.Value) != oldValue {
		t.Fatalf("response = %s %q, want %q from the old backend", resp.Type, resp.Value, oldValue)
	}

	if err := <-fillDone; err != nil {
		t.Fatalf("FillSlot after drain: %v", err)
	}
	if got := slot.state.Load().backendBC.Addr(); got != newTarget.Addr() {
		t.Fatalf("new routing = %s, want %s", got, newTarget.Addr())
	}
	waitSlotDrained(t, slot)
}

// TestStripeCounterSymmetry checks that the in-flight counter returns to zero
// on every path a routed request can take: reply, backend error, cancelation,
// backend reset/close, routing abort and an inline migration reply.
func TestStripeCounterSymmetry(t *testing.T) {
	const key = "rcu-counter-key"

	t.Run("success", func(t *testing.T) {
		backend := redistest.NewServer(t, func(args []string) *redistest.Resp {
			return redistest.Bulk("v")
		})
		router, slot := newRoutingTestRouter(t, key, backend.Addr(), models.ForwardSync)
		session := &Session{Id: 1, config: router.config}
		r := routingTestRequest(key)
		if err := session.handleRequest(r, router); err != nil {
			t.Fatal(err)
		}
		if _, err := session.handleResponse(r); err != nil {
			t.Fatal(err)
		}
		waitSlotDrained(t, slot)
	})

	t.Run("backend error reply", func(t *testing.T) {
		backend := redistest.NewServer(t, func(args []string) *redistest.Resp {
			return redistest.Error("ERR boom")
		})
		router, slot := newRoutingTestRouter(t, key, backend.Addr(), models.ForwardSync)
		session := &Session{Id: 2, config: router.config}
		r := routingTestRequest(key)
		if err := session.handleRequest(r, router); err != nil {
			t.Fatal(err)
		}
		resp, err := session.handleResponse(r)
		if err != nil {
			t.Fatal(err)
		}
		if !resp.IsError() || !strings.Contains(string(resp.Value), "ERR boom") {
			t.Fatalf("resp = %s %q, want the backend error", resp.Type, resp.Value)
		}
		waitSlotDrained(t, slot)
	})

	t.Run("canceled request", func(t *testing.T) {
		backend := redistest.NewServer(t, func(args []string) *redistest.Resp {
			return redistest.Bulk("v")
		})
		router, slot := newRoutingTestRouter(t, key, backend.Addr(), models.ForwardSync)
		session := &Session{Id: 3, config: router.config}
		session.broken.Set(true)
		r := routingTestRequest(key)
		if err := session.handleRequest(r, router); err != nil {
			t.Fatal(err)
		}
		if _, err := session.handleResponse(r); err == nil {
			t.Fatal("canceled read-only request was not failed")
		}
		waitSlotDrained(t, slot)
	})

	t.Run("backend reset", func(t *testing.T) {
		router, slot := newRoutingTestRouter(t, key, refusedAddr(t), models.ForwardSync)
		session := &Session{Id: 4, config: router.config}
		r := routingTestRequest(key)
		if err := session.handleRequest(r, router); err != nil {
			t.Fatal(err)
		}
		if _, err := session.handleResponse(r); err == nil {
			t.Fatal("request to an unreachable backend was not failed")
		}
		waitSlotDrained(t, slot)
	})

	t.Run("backend close", func(t *testing.T) {
		config := newProxyConfig()
		config.BackendNumberDatabases = 1
		var slot Slot
		slot.id = 0

		bc := NewBackendConnWithAuth(refusedAddr(t), 0, config, config.BackendAuthIdentity())
		defer bc.Close()

		r := routingTestRequest(key)
		stripe := slot.stripeFor(r)
		stripe.inflight.Add(1)
		r.SlotStripe = stripe
		bc.PushBack(r)
		bc.Close()

		waitSlotDrained(t, &slot)
		if r.SlotStripe != nil {
			t.Fatal("SlotStripe was not disarmed by setResponse")
		}
	})

	t.Run("routing abort", func(t *testing.T) {
		router := testRouter(t)
		slot := &router.slots[9]
		if err := router.FillSlot(&models.Slot{Id: 9}); err != nil {
			t.Fatal(err)
		}
		r := routingTestRequest(key)
		if err := slot.forward(r, []byte(key)); err == nil {
			t.Fatal("routing on an offline slot succeeded")
		}
		if r.SlotStripe != nil {
			t.Fatal("SlotStripe was left armed after a routing abort")
		}
		waitSlotDrained(t, slot)
	})

	t.Run("inline migration reply", func(t *testing.T) {
		wrapper := redistest.NewServer(t, func(args []string) *redistest.Resp {
			return redistest.Array(redistest.Int("2"), redistest.Bulk("inline"))
		})
		target := redistest.NewServer(t, func(args []string) *redistest.Resp {
			t.Errorf("target received a request that the wrapper answered inline: %v", args)
			return redistest.Bulk("unexpected")
		})
		config := newProxyConfig()
		config.BackendNumberDatabases = 1
		router := NewRouter(config)
		defer router.Close()

		sid := int(Hash([]byte(key)) % MaxSlotNum)
		if err := router.FillSlot(&models.Slot{
			Id: sid, BackendAddr: target.Addr(), MigrateFrom: wrapper.Addr(),
			ForwardMethod: models.ForwardSemiAsync,
		}); err != nil {
			t.Fatal(err)
		}
		slot := &router.slots[sid]
		r := routingTestRequest(key)
		if err := slot.forward(r, []byte(key)); err != nil {
			t.Fatal(err)
		}
		if r.Resp == nil || !r.Resp.IsBulkBytes() || string(r.Resp.Value) != "inline" {
			t.Fatalf("resp = %v, want the inline wrapper reply", r.Resp)
		}
		if r.SlotStripe != nil {
			t.Fatal("SlotStripe was left armed for an inline reply")
		}
		waitSlotDrained(t, slot)
	})
}

// TestStripeCounterSymmetrySessionClose closes a real client connection while
// its request is still in flight and checks the stripe is released.
func TestStripeCounterSymmetrySessionClose(t *testing.T) {
	const key = "rcu-session-close-key"
	backend := redistest.NewServer(t, func(args []string) *redistest.Resp {
		time.Sleep(50 * time.Millisecond)
		return redistest.Bulk("slow")
	})

	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	s, addr := openStartedProxy(t, config)
	defer s.Close()

	sid := int(Hash([]byte(key)) % MaxSlotNum)
	if err := s.FillSlot(&models.Slot{Id: sid, BackendAddr: backend.Addr()}); err != nil {
		t.Fatal(err)
	}
	slot := &s.router.slots[sid]

	c := dialProxy(t, addr)
	if err := c.EncodeMultiBulk(redisMultiBulk("GET", key), true); err != nil {
		t.Fatal(err)
	}
	// Close the client while the backend is still working on the reply: the
	// session teardown must not strand the stripe counter.
	c.Close()

	waitSlotDrained(t, slot)
}

// TestStripeSnapshotConcurrentMigration hammers one slot with many sessions
// while the slot is repeatedly filled, locked and switched between two
// backends. Every reply must come from one of them; a use-after-release would
// surface as a backend reset error or a data race.
func TestStripeSnapshotConcurrentMigration(t *testing.T) {
	const key = "rcu-stress-key"
	const gid = 4242

	handler := func(name string) redistest.Handler {
		return func(args []string) *redistest.Resp {
			switch strings.ToUpper(args[0]) {
			case "SLOTSMGRT-EXEC-WRAPPER":
				return redistest.Array(redistest.Int("0"), redistest.Bulk(""))
			case "GET":
				return redistest.Bulk(name)
			}
			return redistest.OK()
		}
	}
	backendA := redistest.NewServer(t, handler("A"))
	backendB := redistest.NewServer(t, handler("B"))

	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	defer router.Close()

	sid := int(Hash([]byte(key)) % MaxSlotNum)
	if err := router.FillSlot(&models.Slot{
		Id: sid, BackendAddr: backendA.Addr(), BackendAddrGroupId: gid,
	}); err != nil {
		t.Fatal(err)
	}
	slot := &router.slots[sid]

	stopFilling := make(chan struct{})
	fillDone := make(chan struct{})
	fillErr := make(chan error, 1)
	var fillCount atomic.Int64
	unlock := func() {
		if err := router.FillSlot(&models.Slot{
			Id: sid, BackendAddr: backendA.Addr(), BackendAddrGroupId: gid,
		}); err != nil {
			fillErr <- err
		}
	}
	go func() {
		defer close(fillDone)
		for i := 0; ; i++ {
			select {
			case <-stopFilling:
				unlock()
				return
			default:
			}
			m := &models.Slot{Id: sid, BackendAddrGroupId: gid}
			switch i % 4 {
			case 0:
				m.BackendAddr, m.ForwardMethod = backendA.Addr(), models.ForwardSync
			case 1:
				// Migrating from A to B: the wrapper runs on A, the command
				// goes to B.
				m.BackendAddr, m.MigrateFrom, m.ForwardMethod = backendB.Addr(), backendA.Addr(), models.ForwardSemiAsync
			case 2:
				m.BackendAddr, m.ForwardMethod = backendB.Addr(), models.ForwardSync
			case 3:
				m.BackendAddr, m.ForwardMethod, m.Locked = backendA.Addr(), models.ForwardSync, true
			}
			var err error
			if i%2 == 0 {
				err = router.FillSlot(m)
			} else {
				err = router.FillSlots([]*models.Slot{m})
			}
			if err != nil {
				// Never leave the slot locked or a session blocks forever.
				unlock()
				fillErr <- err
				return
			}
			fillCount.Add(1)
			if i == 6 {
				// Exercise the sentinel-driven switch path for this group.
				if err := router.SwitchMasters(map[int]string{gid: backendB.Addr()}); err != nil {
					unlock()
					fillErr <- err
					return
				}
			}
			time.Sleep(100 * time.Microsecond)
		}
	}()

	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 8; g++ {
		session := &Session{Id: int64(1000 + g), config: config}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				r := routingTestRequest(key)
				if err := session.handleRequest(r, router); err != nil {
					errCh <- fmt.Errorf("session %d request %d: %w", session.Id, i, err)
					return
				}
				resp, err := session.handleResponse(r)
				if err != nil {
					errCh <- fmt.Errorf("session %d request %d: %w", session.Id, i, err)
					return
				}
				if !resp.IsBulkBytes() || (string(resp.Value) != "A" && string(resp.Value) != "B") {
					errCh <- fmt.Errorf("session %d request %d got %s %q, want A or B",
						session.Id, i, resp.Type, resp.Value)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(stopFilling)
	<-fillDone
	if got := fillCount.Load(); got < 10 {
		t.Fatalf("only %d concurrent routing changes ran, the stress is not meaningful", got)
	}
	select {
	case err := <-fillErr:
		if err != nil {
			t.Fatalf("fill loop: %v", err)
		}
	default:
	}
	select {
	case err := <-errCh:
		t.Fatal(err)
	default:
	}
	waitSlotDrained(t, slot)
}

// TestRoutingHotPathDoesNotTakeRouterMu proves the routing critical section no
// longer runs under Router.mu: routing completes while a writer holds it.
func TestRoutingHotPathDoesNotTakeRouterMu(t *testing.T) {
	const key = "rcu-lockfree-key"
	backend := redistest.NewServer(t, func(args []string) *redistest.Resp {
		return redistest.Bulk("v")
	})
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	defer router.Close()
	sid := int(Hash([]byte(key)) % MaxSlotNum)
	if err := router.FillSlot(&models.Slot{Id: sid, BackendAddr: backend.Addr()}); err != nil {
		t.Fatal(err)
	}

	router.mu.Lock()
	held := true
	defer func() {
		if held {
			router.mu.Unlock()
		}
	}()

	done := make(chan error, 1)
	go func() {
		session := &Session{Id: 7, config: config}
		r := routingTestRequest(key)
		if err := session.handleRequest(r, router); err != nil {
			done <- err
			return
		}
		_, err := session.handleResponse(r)
		done <- err
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("routing under a held Router.mu: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("routing blocked while Router.mu was held for writing")
	}
	router.mu.Unlock()
	held = false
}

// TestSlotStripeCacheLineIsolated asserts the stripes are one cache line each
// and that consecutive stripes never share a line.
func TestSlotStripeCacheLineIsolated(t *testing.T) {
	if slotStripeCount&(slotStripeCount-1) != 0 {
		t.Fatalf("slotStripeCount = %d, want a power of two", slotStripeCount)
	}
	if got := unsafe.Sizeof(slotStripe{}); got != 64 {
		t.Fatalf("sizeof(slotStripe) = %d, want 64 (one cache line)", got)
	}
	var s Slot
	t.Logf("sizeof(slotStripe)=%d sizeof(Slot)=%d sizeof(Router)=%d", unsafe.Sizeof(slotStripe{}), unsafe.Sizeof(s), unsafe.Sizeof(Router{}))
	if got := unsafe.Sizeof(s.stripes); got != slotStripeCount*64 {
		t.Fatalf("sizeof(stripes) = %d, want %d", got, slotStripeCount*64)
	}
	base := uintptr(unsafe.Pointer(&s.stripes[0]))
	for i := 1; i < slotStripeCount; i++ {
		if got := uintptr(unsafe.Pointer(&s.stripes[i])) - base; got != uintptr(i)*64 {
			t.Fatalf("stripe %d is %d bytes from stripe 0, want %d", i, got, i*64)
		}
	}
}

// TestSlotSnapshotMatchesFilledRouting keeps the observable routing model
// identical: backend/migrate/replica/method/locked are reported exactly as
// filled, and a sentinel switch keeps the configured forward method.
func TestSlotSnapshotMatchesFilledRouting(t *testing.T) {
	r := testRouter(t)
	const sid = 3
	m := &models.Slot{
		Id:                 sid,
		BackendAddr:        "127.0.0.1:7000",
		BackendAddrGroupId: 11,
		MigrateFrom:        "127.0.0.1:7001",
		MigrateFromGroupId: 12,
		ForwardMethod:      models.ForwardSemiAsync,
		ReplicaGroups:      [][]string{{"127.0.0.1:7002"}, {"127.0.0.1:7003", "127.0.0.1:7004"}},
		Locked:             true,
	}
	mustNoError(t, r.FillSlot(m))

	got := r.GetSlot(sid)
	if !got.Locked {
		t.Fatal("locked slot was reported unlocked")
	}
	if got.BackendAddr != m.BackendAddr || got.BackendAddrGroupId != m.BackendAddrGroupId {
		t.Fatalf("backend = (%s,%d), want (%s,%d)",
			got.BackendAddr, got.BackendAddrGroupId, m.BackendAddr, m.BackendAddrGroupId)
	}
	if got.MigrateFrom != m.MigrateFrom || got.MigrateFromGroupId != m.MigrateFromGroupId {
		t.Fatalf("migrate = (%s,%d), want (%s,%d)",
			got.MigrateFrom, got.MigrateFromGroupId, m.MigrateFrom, m.MigrateFromGroupId)
	}
	if got.ForwardMethod != models.ForwardSemiAsync {
		t.Fatalf("forward method = %d, want semi-async", got.ForwardMethod)
	}
	if fmt.Sprint(got.ReplicaGroups) != fmt.Sprint(m.ReplicaGroups) {
		t.Fatalf("replica groups = %v, want %v", got.ReplicaGroups, m.ReplicaGroups)
	}

	// A sentinel-style fill passes a nil method and must keep the configured
	// one, while unlocking the slot.
	r.fillSlot(&models.Slot{Id: sid, BackendAddr: m.BackendAddr}, true, nil)
	got = r.GetSlot(sid)
	if got.Locked {
		t.Fatal("slot stayed locked after an unlocked fill")
	}
	if got.ForwardMethod != models.ForwardSemiAsync {
		t.Fatalf("sentinel fill changed the forward method to %d", got.ForwardMethod)
	}
	if !r.HasSwitched() {
		t.Fatal("sentinel-style fill did not mark the slot as switched")
	}

	// Locked slots must block routing until they are unlocked.
	if err := r.FillSlot(&models.Slot{Id: 4, BackendAddr: m.BackendAddr, Locked: true}); err != nil {
		t.Fatal(err)
	}
	if err := r.FillSlot(&models.Slot{Id: 4, BackendAddr: m.BackendAddr}); err != nil {
		t.Fatal(err)
	}
	if r.GetSlot(4).Locked {
		t.Fatal("slot 4 stayed locked")
	}
}
