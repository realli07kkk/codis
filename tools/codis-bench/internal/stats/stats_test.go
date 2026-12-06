package stats

import (
	"math"
	"testing"
	"time"
)

func TestHistogramPercentilesAndMerge(t *testing.T) {
	h1 := NewHistogram()
	h2 := NewHistogram()
	// Record 1..1000 microseconds split across two histograms.
	for us := uint64(1); us <= 500; us++ {
		h1.RecordMicros(us)
	}
	for us := uint64(501); us <= 1000; us++ {
		h2.RecordMicros(us)
	}
	h1.Merge(h2)
	s := h1.Summary()
	if s.Count != 1000 {
		t.Fatalf("count=%d want 1000", s.Count)
	}
	if math.Abs(s.P50Ms-0.500) > 0.005 {
		t.Fatalf("p50=%.3fms want ~0.500ms", s.P50Ms)
	}
	if math.Abs(s.P99Ms-0.990) > 0.005 {
		t.Fatalf("p99=%.3fms want ~0.990ms", s.P99Ms)
	}
	if math.Abs(s.MaxMs-1.000) > 0.005 {
		t.Fatalf("max=%.3fms want 1.000ms", s.MaxMs)
	}
	// Also test millisecond / multi-second buckets.
	h3 := NewHistogram()
	h3.Record(250 * time.Millisecond)
	h3.Record(2500 * time.Millisecond)
	if h3.Summary().MaxMs < 2490 {
		t.Fatalf("expected max ~2500ms, got %.3f", h3.Summary().MaxMs)
	}
}

func TestComputeDispersionAndNoisyDetection(t *testing.T) {
	stable := ComputeDispersion([]float64{100000, 101000, 99500, 100500, 100200}, 0.05)
	if stable.Noisy {
		t.Fatalf("stable samples unexpectedly marked noisy: %+v", stable)
	}
	if stable.Median != 100200 {
		t.Fatalf("median=%.3f want 100200", stable.Median)
	}
	if stable.CV <= 0 || stable.CV >= 0.05 {
		t.Fatalf("unexpected CV=%.4f", stable.CV)
	}

	// Simulate P-03 high dispersion (~25% spread).
	noisy := ComputeDispersion([]float64{70000, 100000, 130000, 80000, 120000}, 0.05)
	if !noisy.Noisy {
		t.Fatalf("high-variance samples must be marked noisy: %+v", noisy)
	}
	if noisy.CV <= 0.05 {
		t.Fatalf("expected CV > 0.05, got %.4f", noisy.CV)
	}
}

func TestCompareABSignificance(t *testing.T) {
	// Clear non-overlapping improvement.
	imp := CompareAB("proxy.rps",
		[]float64{100000, 101000, 99000},
		[]float64{150000, 152000, 148000},
		0.05, false, false, true,
	)
	if imp.Verdict != "significant_improvement" || imp.IntervalsOverlap {
		t.Fatalf("expected significant_improvement, got %+v", imp)
	}
	if math.Abs(imp.HeadOverBase-1.5) > 0.01 {
		t.Fatalf("ratio=%.4f want 1.5", imp.HeadOverBase)
	}

	// Overlapping intervals -> inconclusive.
	overlap := CompareAB("proxy.rps",
		[]float64{98000, 100000, 104000},
		[]float64{102000, 105000, 107000},
		0.05, false, false, true,
	)
	if overlap.Verdict != "inconclusive" || overlap.Reason != "intervals_overlap" {
		t.Fatalf("expected inconclusive/intervals_overlap, got %+v", overlap)
	}

	// Noisy side -> inconclusive even if disjoint.
	noisy := CompareAB("proxy.rps",
		[]float64{50000, 100000, 120000},
		[]float64{200000, 202000, 198000},
		0.05, false, false, true,
	)
	if noisy.Verdict != "inconclusive" || noisy.Reason != "noisy" {
		t.Fatalf("expected inconclusive/noisy, got %+v", noisy)
	}

	// Generator-limited side -> inconclusive.
	genLim := CompareAB("proxy.rps",
		[]float64{100000, 101000, 99000},
		[]float64{150000, 151000, 149000},
		0.05, false, true, true,
	)
	if genLim.Verdict != "inconclusive" || genLim.Reason != "generator_limited" {
		t.Fatalf("expected inconclusive/generator_limited, got %+v", genLim)
	}

	// Lower is better (p99 latency): lower head = significant_improvement.
	lat := CompareAB("proxy.p99_ms",
		[]float64{2.0, 2.05, 1.95},
		[]float64{0.8, 0.82, 0.78},
		0.05, false, false, false,
	)
	if lat.Verdict != "significant_improvement" {
		t.Fatalf("expected significant_improvement for lower p99, got %+v", lat)
	}
}
