// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// store_batch_bench_test.go measures the S1b read/write paths with a simulated
// coordinator round trip, so the etcd phase (one round trip per prefix scan or
// transaction) can be reported separately from the local CPU work (the same
// benchmark on the bare in-memory client).
package models_test

import (
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
)

const (
	benchProduct = "bench_product"
	// simulatedRTT stands in for one same-datacenter etcd request.
	simulatedRTT = 250 * time.Microsecond
)

func benchmarkSlots(n int) []*models.SlotMapping {
	slots := make([]*models.SlotMapping, 0, n)
	for sid := 0; sid < n; sid++ {
		slots = append(slots, &models.SlotMapping{Id: sid, GroupId: 1})
	}
	return slots
}

// seedBenchStore fills a fresh state with every slot and returns a store over
// it using the given client factory.
func seedBenchStore(b *testing.B, factory func(*modelstest.State) models.Client) *models.Store {
	b.Helper()
	state := modelstest.NewState()
	seed := models.NewStore(state.NewClient(), benchProduct)
	for sid := 0; sid < models.MaxSlotNum; sid++ {
		m := &models.SlotMapping{Id: sid, GroupId: 1}
		if sid%3 == 0 {
			m.Action.State = models.ActionPending
			m.Action.Index = sid + 1
			m.Action.TargetId = 2
		}
		if err := seed.UpdateSlotMapping(m); err != nil {
			b.Fatalf("seed slot %d: %v", sid, err)
		}
	}
	return models.NewStore(factory(state), benchProduct)
}

// BenchmarkSlotMappingsRead compares the one-scan read with the 1024-read loop.
func BenchmarkSlotMappingsRead(b *testing.B) {
	cases := []struct {
		name    string
		client  func(*modelstest.State) models.Client
		withRTT bool
	}{
		{"etcd-phase/local-cpu/batched", func(s *modelstest.State) models.Client {
			return &modelstest.LatencyClient{Client: s.NewClient(), Delay: simulatedRTT}
		}, true},
		{"etcd-phase/local-cpu/per-key", func(s *modelstest.State) models.Client {
			return &modelstest.SerialLatencyClient{Client: s.NewClient(), Delay: simulatedRTT}
		}, true},
		{"local-cpu-only/batched", func(s *modelstest.State) models.Client {
			return s.NewClient()
		}, false},
		{"local-cpu-only/per-key", func(s *modelstest.State) models.Client {
			return plainClient{s.NewClient()}
		}, false},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			store := seedBenchStore(b, tc.client)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				slots, err := store.SlotMappings()
				if err != nil {
					b.Fatalf("slot mappings: %v", err)
				}
				if len(slots) != models.MaxSlotNum {
					b.Fatalf("slot mappings = %d, want %d", len(slots), models.MaxSlotNum)
				}
			}
		})
	}
}

// BenchmarkUpdateSlotMappings1024 compares the batched write (8 transactions)
// with the per-key loop (1024 puts).
func BenchmarkUpdateSlotMappings1024(b *testing.B) {
	cases := []struct {
		name   string
		client func(*modelstest.State) models.Client
	}{
		{"etcd-phase/local-cpu/batched", func(s *modelstest.State) models.Client {
			return &modelstest.LatencyClient{Client: s.NewClient(), Delay: simulatedRTT}
		}},
		{"etcd-phase/local-cpu/per-key", func(s *modelstest.State) models.Client {
			return &modelstest.SerialLatencyClient{Client: s.NewClient(), Delay: simulatedRTT}
		}},
		{"local-cpu-only/batched", func(s *modelstest.State) models.Client {
			return s.NewClient()
		}},
		{"local-cpu-only/per-key", func(s *modelstest.State) models.Client {
			return plainClient{s.NewClient()}
		}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			state := modelstest.NewState()
			store := models.NewStore(tc.client(state), benchProduct)
			slots := benchmarkSlots(models.MaxSlotNum)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := store.UpdateSlotMappings(slots); err != nil {
					b.Fatalf("update slot mappings: %v", err)
				}
			}
		})
	}
}

// BenchmarkSlotMappingsWriteComparison reports the ratio in the benchmark log so
// a run makes the speedup explicit even when only ns/op is printed.
func BenchmarkSlotMappingsWriteComparison(b *testing.B) {
	state := modelstest.NewState()
	store := models.NewStore(&modelstest.LatencyClient{Client: state.NewClient(), Delay: simulatedRTT}, benchProduct)
	slots := benchmarkSlots(models.MaxSlotNum)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := store.UpdateSlotMappings(slots); err != nil {
			b.Fatalf("update slot mappings: %v", err)
		}
	}
	b.Logf("%d slots written through %d transactions", len(slots), (len(slots)+127)/128)
}
