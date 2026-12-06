// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// admin_batch_bench_test.go measures --config-dump / --config-restore with a
// simulated coordinator round trip, so the etcd phase (one round trip per
// prefix scan or transaction) is reported separately from the local CPU work.
package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
)

const (
	benchAdminProduct = "o3-bench"
	// simulatedRTT stands in for one same-datacenter etcd request.
	simulatedRTT = 250 * time.Microsecond
)

// benchConfig fills a product with the full 1024-slot topology.
func benchConfigState(b *testing.B) *modelstest.State {
	b.Helper()
	state := modelstest.NewState()
	store := models.NewStore(state.NewClient(), benchAdminProduct)
	for gid := 1; gid <= 3; gid++ {
		g := &models.Group{Id: gid, Servers: []*models.GroupServer{{Addr: fmt.Sprintf("s%d:6379", gid)}}}
		if err := store.UpdateGroup(g); err != nil {
			b.Fatalf("seed group %d: %v", gid, err)
		}
	}
	for sid := 0; sid < models.MaxSlotNum; sid++ {
		if err := store.UpdateSlotMapping(&models.SlotMapping{Id: sid, GroupId: sid%3 + 1}); err != nil {
			b.Fatalf("seed slot %d: %v", sid, err)
		}
	}
	for _, token := range []string{"p1", "p2"} {
		if err := store.UpdateProxy(&models.Proxy{Token: token}); err != nil {
			b.Fatalf("seed proxy %s: %v", token, err)
		}
	}
	return state
}

func benchAdminConfig() *ConfigV3 {
	config := &ConfigV3{}
	for gid := 1; gid <= 3; gid++ {
		config.Group = append(config.Group, &models.Group{
			Id:      gid,
			Servers: []*models.GroupServer{{Addr: fmt.Sprintf("s%d:6379", gid)}},
		})
	}
	for sid := 0; sid < models.MaxSlotNum; sid++ {
		config.Slots = append(config.Slots, &models.SlotMapping{Id: sid, GroupId: sid%3 + 1})
	}
	config.Proxy = []*models.Proxy{{Token: "p1"}, {Token: "p2"}}
	return config
}

// BenchmarkConfigDump compares the three prefix scans with the per-key reads.
func BenchmarkConfigDump(b *testing.B) {
	cases := []struct {
		name   string
		client func(*modelstest.State) models.Client
	}{
		{"etcd-phase/local-cpu/prefix-read", func(s *modelstest.State) models.Client {
			return &modelstest.LatencyClient{Client: s.NewClient(), Delay: simulatedRTT}
		}},
		{"etcd-phase/local-cpu/per-key", func(s *modelstest.State) models.Client {
			return &modelstest.SerialLatencyClient{Client: s.NewClient(), Delay: simulatedRTT}
		}},
		{"local-cpu-only/prefix-read", func(s *modelstest.State) models.Client {
			return s.NewClient()
		}},
		{"local-cpu-only/per-key", func(s *modelstest.State) models.Client {
			return plainClient{s.NewClient()}
		}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			state := benchConfigState(b)
			admin := &cmdAdmin{product: benchAdminProduct}
			store := models.NewStore(tc.client(state), benchAdminProduct)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				config, err := admin.readConfigV3(store)
				if err != nil {
					b.Fatalf("read config: %v", err)
				}
				if len(config.Slots) != models.MaxSlotNum {
					b.Fatalf("slots = %d, want %d", len(config.Slots), models.MaxSlotNum)
				}
			}
		})
	}
}

// BenchmarkConfigRestore compares the batched slot write with the per-key loop.
func BenchmarkConfigRestore(b *testing.B) {
	cases := []struct {
		name   string
		client func(*modelstest.State) models.Client
		legacy bool
	}{
		{"etcd-phase/local-cpu/batched", func(s *modelstest.State) models.Client {
			return &modelstest.LatencyClient{Client: s.NewClient(), Delay: simulatedRTT}
		}, false},
		{"etcd-phase/local-cpu/per-key", func(s *modelstest.State) models.Client {
			return &modelstest.SerialLatencyClient{Client: s.NewClient(), Delay: simulatedRTT}
		}, true},
		{"local-cpu-only/batched", func(s *modelstest.State) models.Client {
			return s.NewClient()
		}, false},
		{"local-cpu-only/per-key", func(s *modelstest.State) models.Client {
			return plainClient{s.NewClient()}
		}, true},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			state := modelstest.NewState()
			store := models.NewStore(tc.client(state), benchAdminProduct)
			config := benchAdminConfig()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				var err error
				if tc.legacy {
					err = writeConfigPerKey(store, config)
				} else {
					err = writeConfigV3(store, config)
				}
				if err != nil {
					b.Fatalf("restore: %v", err)
				}
			}
		})
	}
}

// writeConfigPerKey is the pre-S1b restore: one put per slot, group and proxy.
func writeConfigPerKey(store *models.Store, config *ConfigV3) error {
	for _, s := range config.Slots {
		if err := store.UpdateSlotMapping(s); err != nil {
			return err
		}
	}
	for _, g := range config.Group {
		if err := store.UpdateGroup(g); err != nil {
			return err
		}
	}
	for _, p := range config.Proxy {
		if err := store.UpdateProxy(p); err != nil {
			return err
		}
	}
	return nil
}
