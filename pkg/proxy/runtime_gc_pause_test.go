// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"math"
	"runtime/metrics"
	"testing"
)

// TestGCPauseSecondsInfiniteFirstBucket pins the S5 fix: the underflow bucket
// has lo == -Inf, so the old code multiplied its count by -Inf and poisoned
// GC.TotalPauseMs. An unbounded bucket must contribute from its finite bound
// instead, so the derived total stays finite and correct.
func TestGCPauseSecondsInfiniteFirstBucket(t *testing.T) {
	h := &metrics.Float64Histogram{
		// The real histogram has an underflow bucket (-Inf, 1ms], a bounded
		// middle bucket and an overflow bucket (2ms, +Inf).
		Counts:  []uint64{10, 2, 4},
		Buckets: []float64{math.Inf(-1), 0.001, 0.002, math.Inf(1)},
	}

	total := gcPauseSeconds(h)
	if math.IsInf(total, 0) || math.IsNaN(total) {
		t.Fatalf("gcPauseSeconds = %v, want a finite value", total)
	}
	// Underflow: 10 * 0.001  (finite upper bound, never * -Inf).
	// Middle:    2 * 0.0015 (midpoint of 0.001..0.002).
	// Overflow:  4 * 0.002  (finite lower bound).
	want := 10*0.001 + 2*0.0015 + 4*0.002
	if diff := math.Abs(total - want); diff > 1e-12 {
		t.Fatalf("gcPauseSeconds = %v, want %v", total, want)
	}

	if ms := uint64(total * 1000); ms != uint64(want*1000) {
		t.Fatalf("TotalPauseMs = %d, want %d", ms, uint64(want*1000))
	}
}

// TestGCPauseSecondsAllZeroCounts makes sure an empty histogram stays 0 (not
// NaN) and a single completely unbounded bucket does not produce -Inf.
func TestGCPauseSecondsAllZeroCounts(t *testing.T) {
	if got := gcPauseSeconds(&metrics.Float64Histogram{Counts: []uint64{0}}); got != 0 {
		t.Fatalf("empty histogram = %v, want 0", got)
	}
	h := &metrics.Float64Histogram{
		Counts:  []uint64{3},
		Buckets: []float64{math.Inf(-1), math.Inf(1)},
	}
	got := gcPauseSeconds(h)
	if math.IsInf(got, 0) || math.IsNaN(got) {
		t.Fatalf("fully unbounded bucket = %v, want 0", got)
	}
	if got != 0 {
		t.Fatalf("fully unbounded bucket = %v, want 0", got)
	}
}
