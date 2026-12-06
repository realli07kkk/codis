// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package migration

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestScanReaderOptionsDefaults(t *testing.T) {
	spec := validSpec()
	spec.Mode = ModeScan
	spec.Source = Endpoint{Kind: EndpointStandalone, Address: "10.0.0.1:6379", Username: "u", Password: "p", TLS: true, PreferReplica: true}

	opts := scanReaderOptions(spec)
	if opts.Count != 2000 {
		t.Fatalf("Count = %d, want 2000", opts.Count)
	}
	if opts.DumpParallel != 4 {
		t.Fatalf("DumpParallel = %d, want 4", opts.DumpParallel)
	}
	if opts.QueueSize != 65536 {
		t.Fatalf("QueueSize = %d, want 65536", opts.QueueSize)
	}
	if opts.Cluster || opts.Address != "10.0.0.1:6379" || opts.Username != "u" || opts.Password != "p" || !opts.Tls || !opts.PreferReplica {
		t.Fatalf("endpoint options not carried over: %+v", opts)
	}
}

func TestScanReaderOptionsFromAdvanced(t *testing.T) {
	spec := validSpec()
	spec.Mode = ModeScan
	spec.Source = Endpoint{Kind: EndpointCluster, Address: "10.0.0.1:7000"}
	spec.Advanced.ScanCount = 500
	spec.Advanced.ScanDumpParallel = 8
	spec.Advanced.ScanQueueSize = 2048

	opts := scanReaderOptions(spec)
	if opts.Count != 500 {
		t.Fatalf("Count = %d, want 500", opts.Count)
	}
	if opts.DumpParallel != 8 {
		t.Fatalf("DumpParallel = %d, want 8", opts.DumpParallel)
	}
	if opts.QueueSize != 2048 {
		t.Fatalf("QueueSize = %d, want 2048", opts.QueueSize)
	}
	if !opts.Cluster {
		t.Fatalf("cluster source must set Cluster")
	}
}

func TestSpecRejectsNegativeScanLimits(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Spec)
	}{
		{"scan_count", func(s *Spec) { s.Advanced.ScanCount = -1 }},
		{"scan_dump_parallel", func(s *Spec) { s.Advanced.ScanDumpParallel = -1 }},
		{"scan_queue_size", func(s *Spec) { s.Advanced.ScanQueueSize = -1 }},
	}
	for _, tt := range cases {
		spec := validSpec()
		tt.mutate(spec)
		err := spec.Validate()
		if err == nil || !strings.Contains(err.Error(), "scan") {
			t.Fatalf("%s: err = %v, want a scan limit error", tt.name, err)
		}
	}

	// Zero means "use the reader default" and stays valid.
	spec := validSpec()
	if err := spec.Validate(); err != nil {
		t.Fatalf("zero scan limits rejected: %v", err)
	}
}

// TestRunScanHonoursScanCount drives the real scan reader through Run and checks
// the COUNT every SCAN cursor round trip carries.
func TestRunScanHonoursScanCount(t *testing.T) {
	keys := []string{"k1", "k2", "k3", "k4", "k5"}
	source := startFakeRedis(t, func(cmd []string) []byte {
		switch strings.ToUpper(cmd[0]) {
		case "PING":
			return respSimple("PONG")
		case "INFO":
			if len(cmd) > 1 && strings.EqualFold(cmd[1], "keyspace") {
				return respBulk("# Keyspace\ndb0:keys=5,expires=0,avg_ttl=0\n")
			}
			return respBulk("# Server\nredis_version:7.2.4\n")
		case "SCAN":
			if cmd[1] == "0" {
				return respScan("1", keys[:2]...)
			}
			return respScan("0")
		case "DUMP":
			return respBulk("payload:" + cmd[1])
		case "PTTL":
			return respInt(-1)
		}
		return respSimple("OK")
	})
	target := startFakeRedis(t, func(cmd []string) []byte {
		if strings.EqualFold(cmd[0], "PING") {
			return respSimple("PONG")
		}
		return respSimple("OK")
	})

	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	spec := &Spec{
		ID:       "job-scan-k2",
		Name:     "scan k2",
		Mode:     ModeScan,
		Source:   Endpoint{Kind: EndpointStandalone, Address: source.addr},
		Target:   Endpoint{Kind: EndpointStandalone, Address: target.addr},
		Advanced: Advanced{Dir: dir, LogLevel: "warn", RestoreBehavior: RestoreRewrite, ScanCount: 7, ScanDumpParallel: 2, ScanQueueSize: 32},
	}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), spec) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("Run did not finish")
	}

	scans := 0
	for _, cmd := range source.commands() {
		if !strings.EqualFold(cmd[0], "SCAN") {
			continue
		}
		scans++
		if len(cmd) != 4 || !strings.EqualFold(cmd[2], "COUNT") || cmd[3] != "7" {
			t.Fatalf("SCAN arguments = %v, want COUNT 7", cmd)
		}
	}
	if scans < 2 {
		t.Fatalf("expected two SCAN round trips, got %d", scans)
	}
	for _, key := range keys[:2] {
		if !target.hasCommand("RESTORE", key, "0", "payload:"+key) {
			t.Fatalf("target did not receive RESTORE for %s: %v", key, target.commands())
		}
	}
}
