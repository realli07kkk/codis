package proxy

import (
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

func TestACLPoolRetiresOfflineBackends(t *testing.T) {
	cfg := NewDefaultConfig()
	cfg.CodisACLEnabled = true
	r := NewRouter(cfg)
	defer r.Close()
	r.SetACL(&models.ACL{Enabled: true, Revision: 5})
	ident := &SessionACLIdentity{Username: "test", Password: []byte("x"), Revision: 5}
	var conns []*BackendConn
	for i := 0; i < 8; i++ {
		s := redistest.NewServer(t, func([]string) *redistest.Resp { return redistest.OK() })
		if e := r.FillSlot(&models.Slot{Id: 12, BackendAddr: s.Addr()}); e != nil {
			t.Fatal(e)
		}
		bc := r.userBackendConn(s.Addr(), 0, 0, false, ident, true)
		waitUntil(t, func() bool { return bc.IsConnected() })
		conns = append(conns, bc)
	}
	if e := r.FillSlot(&models.Slot{Id: 12}); e != nil {
		t.Fatal(e)
	}
	live := 0
	for _, bc := range conns {
		if bc.IsConnected() && !bc.isClosed() {
			live++
		}
	}
	t.Logf("slots offline: service pool=%d ACL pool=%d connected=%d", len(r.pool.primary.pool), len(r.userBackendPool(false, ident).pool), live)
	if live != 0 || len(r.userBackendPool(false, ident).pool) != 0 {
		t.Fatal("retired backend connections remain")
	}
}

func TestConfigRejectsStaleAndConflictingRevisions(t *testing.T) {
	r := NewRouter(NewDefaultConfig())
	defer r.Close()
	for i := 0; i < 2; i++ {
		if err := r.SetACL(&models.ACL{Enabled: true, Revision: 6}); err != nil {
			t.Fatal(err)
		}
		if err := r.qpsLimiter.SetLimit(6, 600, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	for _, v := range []int64{5, 6, 0} {
		if r.SetACL(&models.ACL{Revision: v}) == nil {
			t.Errorf("accepted invalid ACL revision %d", v)
		}
		if r.qpsLimiter.SetLimit(v, 500, time.Now()) == nil {
			t.Errorf("accepted invalid QPS revision %d", v)
		}
	}
	q := r.qpsLimiter.Stats()
	if q.Revision != 6 || q.Limit != 600 || r.ACLSnapshot().Revision != 6 || !r.ACLSnapshot().Enabled {
		t.Fatal("applied revision changed")
	}
}

func TestCommunicationSlotLockTimeout(t *testing.T) {
	r := NewRouter(NewDefaultConfig())
	defer r.Close()
	if err := r.FillSlot(&models.Slot{Id: 1, Locked: true}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- r.slots[1].forward(&Request{}, []byte("key")) }()
	select {
	case err := <-done:
		if err != errSlotLocked || time.Since(start) < 2*time.Second || r.slots[1].inflightTotal() != 0 {
			t.Fatalf("slot returned %v after %v", err, time.Since(start))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("request never timed out")
	}
}
