// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"io"
	"strconv"
	"sync"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
)

// newSlotMappingTestRouter builds a router with all 1024 slots filled with a
// mix of backends and one replica group each, mirroring a full topology.
func newSlotMappingTestRouter(tb testing.TB) *Router {
	tb.Helper()
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	tb.Cleanup(router.Close)
	for i := 0; i < MaxSlotNum; i++ {
		addr := "127.0.0.1:" + strconv.Itoa(30000+i%16)
		replica := "127.0.0.1:" + strconv.Itoa(31000+i%4)
		if err := router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   addr,
			ForwardMethod: models.ForwardSync,
			ReplicaGroups: [][]string{{replica}},
		}); err != nil {
			tb.Fatal(err)
		}
	}
	return router
}

// legacyMarshalSlotToResp is a frozen copy of the response construction that
// existed in Session.handleRequestSlotsMapping before P9b. It is the reference
// for the byte-identical assertion and for the "before" benchmark.
func legacyMarshalSlotToResp(m *models.Slot) *redis.Resp {
	if m == nil {
		return redis.NewArray(nil)
	}
	var replicaGroups []*redis.Resp
	for i := range m.ReplicaGroups {
		var group []*redis.Resp
		for _, addr := range m.ReplicaGroups[i] {
			group = append(group, redis.NewString([]byte(addr)))
		}
		replicaGroups = append(replicaGroups, redis.NewArray(group))
	}
	return redis.NewArray([]*redis.Resp{
		redis.NewString([]byte(strconv.Itoa(m.Id))),
		redis.NewString([]byte(m.BackendAddr)),
		redis.NewString([]byte(m.MigrateFrom)),
		redis.NewArray(replicaGroups),
	})
}

// legacySlotsMappingResp reproduces the pre-P9b no-argument SLOTSMAPPING
// response: copy every slot and build the full *redis.Resp tree.
func legacySlotsMappingResp(router *Router) *redis.Resp {
	array := make([]*redis.Resp, MaxSlotNum)
	for i, m := range router.GetSlots() {
		array[i] = legacyMarshalSlotToResp(m)
	}
	return redis.NewArray(array)
}

// BenchmarkSlotMappingFullLegacy measures the pre-P9b serving cost: copy all
// 1024 slots, build thousands of *redis.Resp nodes and encode them.
func BenchmarkSlotMappingFullLegacy(b *testing.B) {
	router := newSlotMappingTestRouter(b)
	enc := redis.NewEncoder(io.Discard)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		resp := legacySlotsMappingResp(router)
		if err := enc.Encode(resp, true); err != nil {
			b.Fatal(err)
		}
	}
}

// benchBytesSink keeps the copied reply bytes alive so the benchmarks measure a
// real write-size copy instead of being optimized away.
var benchBytesSink []byte

// BenchmarkSlotMappingFullCached measures the P9b serving cost with a warm
// cache: one atomic load plus copying the pre-encoded bytes, no tree walk.
func BenchmarkSlotMappingFullCached(b *testing.B) {
	router := newSlotMappingTestRouter(b)
	entry := router.slotsMappingResponse()
	if len(entry.rawBytes) == 0 {
		b.Fatal("cache built without pre-encoded bytes")
	}
	buf := make([]byte, len(entry.rawBytes))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e := router.slotsMappingResponse()
		benchBytesSink = buf[:copy(buf, e.rawBytes)]
	}
}

// BenchmarkSlotMappingHandlerCached includes the local-command handler
// (authorization, QPS check, cache load) and the raw write decision made by
// loopWriter, so it reflects a real request on the cached path.
func BenchmarkSlotMappingHandlerCached(b *testing.B) {
	router := newSlotMappingTestRouter(b)
	session := &Session{config: router.config}
	multi := redisMultiBulk("SLOTSMAPPING")
	if r := (&Request{Multi: multi, Batch: &sync.WaitGroup{}}); session.handleRequest(r, router) != nil {
		b.Fatal("warm-up failed")
	}
	raw := router.slotsMappingCachedRaw(router.slotsMappingResponse().resp)
	if len(raw) == 0 {
		b.Fatal("cache built without pre-encoded bytes")
	}
	buf := make([]byte, len(raw))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := &Request{Multi: multi, Batch: &sync.WaitGroup{}}
		if err := session.handleRequest(r, router); err != nil {
			b.Fatal(err)
		}
		raw := router.slotsMappingCachedRaw(r.Resp)
		if raw == nil {
			b.Fatal("cached reply lost its pre-encoded bytes")
		}
		benchBytesSink = buf[:copy(buf, raw)]
	}
}
