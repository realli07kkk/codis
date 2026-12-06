// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"testing"

	"github.com/CodisLabs/codis/pkg/migration"
)

// TestDataMigrationAdvancedFieldsRoundTrip pins DEFECT 7: the console create
// request surfaces the migration Advanced tuning fields and plumbs them into
// the spec written to spec.json. An absent field keeps the reader/writer
// default (zero), so the request stays backward compatible.
func TestDataMigrationAdvancedFieldsRoundTrip(t *testing.T) {
	_, m := newTestDataMigrationManager(t)

	stream := true
	req := &DataMigrationCreateRequest{
		Name:             "tuned scan",
		Mode:             migration.ModeScan,
		Source:           DataMigrationEndpointRequest{Kind: migration.EndpointCluster, Address: "127.0.0.1:7000"},
		Target:           DataMigrationEndpointRequest{Kind: migration.EndpointStandalone, Address: "127.0.0.1:6380"},
		ScanCount:        5000,
		ScanDumpParallel: 8,
		ScanQueueSize:    1 << 16,
		WriterParallel:   6,
		StreamRDB:        &stream,
	}
	spec, err := m.buildSpec(req)
	if err != nil {
		t.Fatalf("buildSpec: %v", err)
	}
	adv := spec.Advanced
	if adv.ScanCount != 5000 || adv.ScanDumpParallel != 8 || adv.ScanQueueSize != 1<<16 || adv.WriterParallel != 6 {
		t.Fatalf("advanced tuning did not round-trip: %+v", adv)
	}
	if adv.StreamRDB == nil || !*adv.StreamRDB {
		t.Fatalf("stream_rdb did not round-trip: %+v", adv.StreamRDB)
	}

	// An absent field keeps the default: zero for the numeric knobs and nil
	// (mode-derived) for stream_rdb.
	plain, err := m.buildSpec(&DataMigrationCreateRequest{
		Name:   "plain scan",
		Mode:   migration.ModeScan,
		Source: DataMigrationEndpointRequest{Kind: migration.EndpointCluster, Address: "127.0.0.1:7000"},
		Target: DataMigrationEndpointRequest{Kind: migration.EndpointStandalone, Address: "127.0.0.1:6380"},
	})
	if err != nil {
		t.Fatalf("buildSpec defaults: %v", err)
	}
	def := plain.Advanced
	if def.ScanCount != 0 || def.ScanDumpParallel != 0 || def.ScanQueueSize != 0 || def.WriterParallel != 0 {
		t.Fatalf("absent tuning did not keep the defaults: %+v", def)
	}
	if def.StreamRDB != nil {
		t.Fatalf("absent stream_rdb = %v, want nil (auto)", *def.StreamRDB)
	}
}
