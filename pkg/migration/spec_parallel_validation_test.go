// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package migration

import (
	"strings"
	"testing"

	"github.com/CodisLabs/codis/pkg/shake/reader"
	"github.com/CodisLabs/codis/pkg/shake/writer"
)

// TestParallelLimitsShareOnePolicy pins the unified validation policy of the two
// bounded parallelism knobs. They used to disagree: writer_parallel > 16 was
// rejected while scan_dump_parallel > 16 was silently truncated to 16 by the
// scan reader, so a typo looked accepted while the task ran with a different
// parallelism than the operator asked for. Both now follow 0 = default,
// 1..cap accepted, anything else rejected.
func TestParallelLimitsShareOnePolicy(t *testing.T) {
	if reader.MaxScanDumpParallel != writer.MaxWriterParallel {
		t.Fatalf("the two caps drifted apart: scan_dump_parallel max = %d, writer_parallel max = %d",
			reader.MaxScanDumpParallel, writer.MaxWriterParallel)
	}
	const cap16 = 16
	if reader.MaxScanDumpParallel != cap16 || writer.MaxWriterParallel != cap16 {
		t.Fatalf("caps = %d/%d, want 16/16", reader.MaxScanDumpParallel, writer.MaxWriterParallel)
	}

	cases := []struct {
		name string
		set  func(*Spec, int)
	}{
		{"scan_dump_parallel", func(s *Spec, n int) { s.Advanced.ScanDumpParallel = n }},
		{"writer_parallel", func(s *Spec, n int) { s.Advanced.WriterParallel = n }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Boundary values inside the accepted range, including both ends.
			for _, n := range []int{0, 1, 2, 15, 16} {
				spec := validSpec()
				tc.set(spec, n)
				if err := spec.Validate(); err != nil {
					t.Fatalf("%s = %d rejected: %v", tc.name, n, err)
				}
			}
			// Just above the cap and below zero must fail loudly, not clamp.
			for _, n := range []int{-1, 17, 1000} {
				spec := validSpec()
				tc.set(spec, n)
				err := spec.Validate()
				if err == nil {
					t.Fatalf("%s = %d accepted; values outside 1..16 must be rejected, never clamped", tc.name, n)
				}
				if !strings.Contains(err.Error(), tc.name) {
					t.Fatalf("%s = %d: error %q does not name the field", tc.name, n, err)
				}
			}
		})
	}
}

// TestScanDumpParallelTooLargeIsRejectedNotClamped is the regression guard for
// the silent truncation: a scan-mode spec that asks for 64 dump connections must
// fail validation instead of quietly running with 16.
func TestScanDumpParallelTooLargeIsRejectedNotClamped(t *testing.T) {
	spec := validSpec()
	spec.Mode = ModeScan
	spec.Advanced.ScanDumpParallel = 64
	if err := spec.Validate(); err == nil {
		t.Fatal("scan_dump_parallel=64 accepted: the value would be silently clamped to 16")
	}

	// The reader keeps its own clamp as a library-level safety net for callers
	// that build ScanReaderOptions directly, so the effective value is bounded
	// either way.
	opts := scanReaderOptions(spec)
	if opts.DumpParallel != 64 {
		t.Fatalf("ScanReaderOptions.DumpParallel = %d, want the spec value 64 (the reader clamps at use time)", opts.DumpParallel)
	}
}
