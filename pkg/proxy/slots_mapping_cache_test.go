// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"io"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

func mustEncodeResp(t *testing.T, resp *redis.Resp) []byte {
	t.Helper()
	b, err := redis.EncodeToBytes(resp)
	if err != nil {
		t.Fatalf("encode resp: %v", err)
	}
	return b
}

// TestSlotsMappingCachedBytesMatchLegacy proves the cached pre-encoded bytes are
// byte-identical to the frozen pre-P9b construction and to encoding the cached
// *redis.Resp tree through the existing encoder.
func TestSlotsMappingCachedBytesMatchLegacy(t *testing.T) {
	router := newSlotMappingTestRouter(t)
	entry := router.slotsMappingResponse()
	if entry == nil || entry.resp == nil || len(entry.rawBytes) == 0 {
		t.Fatal("cache entry is incomplete")
	}

	want := mustEncodeResp(t, legacySlotsMappingResp(router))
	if !bytes.Equal(entry.rawBytes, want) {
		t.Fatalf("cached bytes differ from legacy encoding (len cached=%d legacy=%d)", len(entry.rawBytes), len(want))
	}
	if tree := mustEncodeResp(t, entry.resp); !bytes.Equal(tree, want) {
		t.Fatalf("cached tree encoding differs from legacy encoding (len tree=%d legacy=%d)", len(tree), len(want))
	}

	// The request handler must serve exactly this cached tree and pair it with
	// the pre-encoded bytes so loopWriter can take the raw path.
	session := &Session{config: router.config}
	r := &Request{Multi: redisMultiBulk("SLOTSMAPPING"), Batch: &sync.WaitGroup{}}
	if err := session.handleRequest(r, router); err != nil {
		t.Fatal(err)
	}
	if r.Resp != entry.resp {
		t.Fatal("no-argument SLOTSMAPPING did not reuse the cached response object")
	}
	if raw := r.slotsMappingCachedRaw(r.Resp); !bytes.Equal(raw, want) {
		t.Fatalf("raw path bytes differ from legacy encoding (len raw=%d legacy=%d)", len(raw), len(want))
	}
}

func TestSlotsMappingConcurrentMiss(t *testing.T) {
	d := newSlotMappingTestRouter(t)
	d.slotsMappingResponse()
	const n = 16
	entries := make(chan *slotsMappingCacheEntry, n)
	var ready sync.WaitGroup
	ready.Add(n)
	// 模拟拓扑写锁尚未释放时多个读请求同时发现缓存失效。
	d.mu.Lock()
	d.bumpTopoVersion()
	for range n {
		go func() {
			ready.Done()
			entries <- d.slotsMappingResponse()
		}()
	}
	ready.Wait()
	d.mu.Unlock()
	first := <-entries
	for range n - 1 {
		if got := <-entries; got != first {
			t.Errorf("同一拓扑版本重复构建: %p != %p", got, first)
		}
	}
}

func TestSlotsMappingPinnedUntilWrite(t *testing.T) {
	d := newSlotMappingTestRouter(t)
	s := &Session{config: d.config}
	r := &Request{Multi: redisMultiBulk("SLOTSMAPPING"), Batch: new(sync.WaitGroup)}
	if err := s.handleRequest(r, d); err != nil {
		t.Fatal(err)
	}
	old := d.slotsMappingResponse()
	if err := d.FillSlot(&models.Slot{Id: 0, BackendAddr: "127.0.0.1:49000"}); err != nil {
		t.Fatal(err)
	}
	next := d.slotsMappingResponse()
	job := &slowJob{rt: &reactor{router: d}, req: r}
	if raw := job.encode(r.Resp); len(raw) == 0 || &raw[0] != &old.rawBytes[0] {
		t.Fatal("拓扑更新后，已受理请求丢失了原快照的预编码字节")
	}
	if raw := job.encode(next.resp); !bytes.Equal(raw, next.rawBytes) {
		t.Fatal("误用了其他响应的预编码字节")
	}
}

// TestSlotsMappingCacheVersionTracksTopology checks that every FillSlot bumps
// the version, invalidates the cache and that the rebuilt entry is tagged with
// the new version and reflects the new topology.
func TestSlotsMappingCacheVersionTracksTopology(t *testing.T) {
	router := newSlotMappingTestRouter(t)
	old := router.slotsMappingResponse()
	if old.version != router.topoVersion.Load() {
		t.Fatalf("entry version %d != topo version %d", old.version, router.topoVersion.Load())
	}

	const slot = 7
	if err := router.FillSlot(&models.Slot{
		Id:            slot,
		BackendAddr:   "127.0.0.1:49999",
		ForwardMethod: models.ForwardSync,
	}); err != nil {
		t.Fatal(err)
	}
	if router.slotsMappingCache.Load() != nil {
		t.Fatal("cache was not invalidated by FillSlot")
	}
	if got, base := router.topoVersion.Load(), old.version; got <= base {
		t.Fatalf("topo version did not increase: before=%d after=%d", base, got)
	}

	rebuilt := router.slotsMappingResponse()
	if rebuilt == old {
		t.Fatal("rebuild reused the stale cache entry")
	}
	if rebuilt.version != router.topoVersion.Load() {
		t.Fatalf("rebuilt entry version %d != topo version %d", rebuilt.version, router.topoVersion.Load())
	}
	if !bytes.Contains(rebuilt.rawBytes, []byte("127.0.0.1:49999")) {
		t.Fatal("rebuilt reply does not reflect the new backend")
	}
}

// TestSlotsMappingCacheSurvivesPartialFillBatch covers a FillSlots-style batch
// that fails midway: the slots already applied must still bump the version and
// must be visible after the rebuild, while the rejected slot keeps its old
// backend.
func TestSlotsMappingCacheSurvivesPartialFillBatch(t *testing.T) {
	router := newSlotMappingTestRouter(t)
	router.slotsMappingResponse()
	base := router.topoVersion.Load()

	batch := []*models.Slot{
		{Id: 10, BackendAddr: "127.0.0.1:41001", ForwardMethod: models.ForwardSync},
		{Id: 11, BackendAddr: "127.0.0.1:41002", ForwardMethod: models.ForwardSync},
		{Id: 12, BackendAddr: "127.0.0.1:41003", ForwardMethod: 99}, // invalid, rejected
	}
	applied := 0
	for _, m := range batch {
		if err := router.FillSlot(m); err != nil {
			break
		}
		applied++
	}
	if applied != 2 {
		t.Fatalf("applied %d slots before the failure, want 2", applied)
	}
	if got := router.topoVersion.Load(); got < base+uint64(applied) {
		t.Fatalf("version did not bump for every applied slot: base=%d now=%d", base, got)
	}
	if router.slotsMappingCache.Load() != nil {
		t.Fatal("cache was not invalidated by the partial batch")
	}

	entry := router.slotsMappingResponse()
	for _, addr := range []string{"127.0.0.1:41001", "127.0.0.1:41002"} {
		if !bytes.Contains(entry.rawBytes, []byte(addr)) {
			t.Fatalf("rebuilt reply is missing applied backend %s", addr)
		}
	}
	if bytes.Contains(entry.rawBytes, []byte("127.0.0.1:41003")) {
		t.Fatal("rebuilt reply contains the rejected backend")
	}
}

// TestSlotsMappingSwitchMastersInvalidates checks that SwitchMasters always
// bumps the version and drops the cache, even when no slot actually moves.
func TestSlotsMappingSwitchMastersInvalidates(t *testing.T) {
	router := newSlotMappingTestRouter(t)
	old := router.slotsMappingResponse()

	if err := router.SwitchMasters(map[int]string{}); err != nil {
		t.Fatal(err)
	}
	if router.slotsMappingCache.Load() != nil {
		t.Fatal("cache was not invalidated by SwitchMasters")
	}
	if got, base := router.topoVersion.Load(), old.version; got != base+1 {
		t.Fatalf("SwitchMasters version bump = %d, want %d", got, base+1)
	}

	rebuilt := router.slotsMappingResponse()
	if rebuilt == old || rebuilt.resp == old.resp {
		t.Fatal("rebuild reused the entry invalidated by SwitchMasters")
	}
}

// TestSlotsMappingFormsUnchanged locks the argument-taking forms, parse errors
// and the authentication gate.
func TestSlotsMappingFormsUnchanged(t *testing.T) {
	router := newSlotMappingTestRouter(t)
	session := &Session{config: router.config}
	call := func(args ...string) *redis.Resp {
		t.Helper()
		r := &Request{Multi: redisMultiBulk(args...), Batch: &sync.WaitGroup{}}
		if err := session.handleRequest(r, router); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return r.Resp
	}

	got := call("SLOTSMAPPING", "7")
	want := mustEncodeResp(t, legacyMarshalSlotToResp(router.GetSlot(7)))
	if b := mustEncodeResp(t, got); !bytes.Equal(b, want) {
		t.Fatalf("single-slot form changed: got %q want %q", b, want)
	}

	checkError := func(resp *redis.Resp, substr string) {
		t.Helper()
		if !resp.IsError() || !bytes.Contains(resp.Value, []byte(substr)) {
			t.Fatalf("error resp = %s %q, want contains %q", resp.Type, resp.Value, substr)
		}
	}
	checkError(call("SLOTSMAPPING", "1", "2"), "ERR wrong number of arguments for 'SLOTSMAPPING' command")
	checkError(call("SLOTSMAPPING", "abc"), "ERR parse slotnum 'abc' failed")
	checkError(call("SLOTSMAPPING", "1024"), "ERR parse slotnum '1024' failed, out of range")
}

func TestSlotsMappingRequiresAuth(t *testing.T) {
	router := newSlotMappingTestRouter(t)
	router.config.SessionAuth = "secret"
	session := &Session{config: router.config}
	r := &Request{Multi: redisMultiBulk("SLOTSMAPPING"), Batch: &sync.WaitGroup{}}
	if err := session.handleRequest(r, router); err != nil {
		t.Fatal(err)
	}
	if !r.Resp.IsError() || string(r.Resp.Value) != "NOAUTH Authentication required" {
		t.Fatalf("unauthenticated SLOTSMAPPING resp = %s %q", r.Resp.Type, r.Resp.Value)
	}
}

// TestSlotsMappingLoopWriterWritesCachedBytes drives a real Session over a pipe
// and checks the bytes on the wire equal the frozen legacy encoding.
func TestSlotsMappingLoopWriterWritesCachedBytes(t *testing.T) {
	router := newSlotMappingTestRouter(t)
	router.Start()
	entry := router.slotsMappingResponse()
	want := mustEncodeResp(t, legacySlotsMappingResp(router))

	client, server := net.Pipe()
	defer client.Close()
	if err := client.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	session := NewSession(server, router.config)
	session.Start(router)
	defer session.CloseWithError(nil)

	cmd := []byte("*1\r\n$12\r\nSLOTSMAPPING\r\n")
	if _, err := client.Write(cmd); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, len(want))
	if _, err := io.ReadFull(client, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("wire bytes differ from legacy encoding (len got=%d want=%d)", len(got), len(want))
	}
	if !bytes.Equal(got, entry.rawBytes) {
		t.Fatal("wire bytes differ from the cached raw bytes")
	}
}

// TestSlotsMappingCacheConcurrentStress exercises readers and topology
// mutations together and asserts the no-stale-backfill invariant: under the
// router lock a non-nil cache entry always carries the current topology version.
func TestSlotsMappingCacheConcurrentStress(t *testing.T) {
	router := newSlotMappingTestRouter(t)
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
				}
				entry := router.slotsMappingResponse()
				if entry == nil || entry.resp == nil || len(entry.rawBytes) == 0 {
					t.Errorf("incomplete cache entry")
					return
				}
				if b, err := redis.EncodeToBytes(entry.resp); err != nil || !bytes.Equal(b, entry.rawBytes) {
					t.Errorf("entry tree/bytes mismatch: err=%v", err)
					return
				}
				router.mu.RLock()
				cached := router.slotsMappingCache.Load()
				version := router.topoVersion.Load()
				router.mu.RUnlock()
				if cached != nil && cached.version != version {
					t.Errorf("stale cache entry: entry version %d != topo version %d", cached.version, version)
					return
				}
			}
		}()
	}

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			addr := "127.0.0.1:" + strconv.Itoa(20000+i%8)
			if err := router.FillSlot(&models.Slot{
				Id:            i % MaxSlotNum,
				BackendAddr:   addr,
				ForwardMethod: models.ForwardSync,
			}); err != nil {
				t.Errorf("FillSlot: %v", err)
				return
			}
			if i%8 == 0 {
				if err := router.SwitchMasters(map[int]string{}); err != nil {
					t.Errorf("SwitchMasters: %v", err)
					return
				}
			}
		}
	}()

	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
}
