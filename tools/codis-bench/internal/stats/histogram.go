package stats

import (
	"math"
	"time"
)

// Fixed-bucket log-linear latency histogram (§6.2).
// Records latencies in microseconds with zero allocations on the hot path:
//   - [0, 1ms):      1us resolution    -> 1000 buckets (indices 0..999)
//   - [1ms, 10ms):   10us resolution   ->  900 buckets (indices 1000..1899)
//   - [10ms, 100ms): 100us resolution  ->  900 buckets (indices 1900..2799)
//   - [100ms, 1s):   1ms resolution    ->  900 buckets (indices 2800..3699)
//   - [1s, 60s):     10ms resolution   -> 5900 buckets (indices 3700..9599)
//   - >= 60s:        overflow bucket   ->    1 bucket  (index 9600)
const (
	numBuckets = 9601
)

type Histogram struct {
	buckets [numBuckets]uint64
	count   uint64
	sumUs   uint64
	minUs   uint64
	maxUs   uint64
}

// NewHistogram creates an empty latency histogram.
func NewHistogram() *Histogram {
	return &Histogram{minUs: math.MaxUint64}
}

// Record records a single duration in O(1) without heap allocations.
func (h *Histogram) Record(d time.Duration) {
	us := d.Microseconds()
	if us < 0 {
		us = 0
	}
	h.RecordMicros(uint64(us))
}

// RecordMicros records a latency in microseconds.
func (h *Histogram) RecordMicros(us uint64) {
	idx := bucketIndex(us)
	h.buckets[idx]++
	h.count++
	h.sumUs += us
	if us < h.minUs {
		h.minUs = us
	}
	if us > h.maxUs {
		h.maxUs = us
	}
}

// Merge folds another histogram into h.
func (h *Histogram) Merge(other *Histogram) {
	if other == nil || other.count == 0 {
		return
	}
	for i := 0; i < numBuckets; i++ {
		h.buckets[i] += other.buckets[i]
	}
	h.count += other.count
	h.sumUs += other.sumUs
	if other.minUs < h.minUs {
		h.minUs = other.minUs
	}
	if other.maxUs > h.maxUs {
		h.maxUs = other.maxUs
	}
}

// Count returns the total number of recorded observations.
func (h *Histogram) Count() uint64 {
	return h.count
}

// PercentileMs returns the p-th percentile (0 <= p <= 100) in milliseconds.
func (h *Histogram) PercentileMs(p float64) float64 {
	if h.count == 0 {
		return 0
	}
	if p <= 0 {
		return round3(float64(h.minUs) / 1000.0)
	}
	if p >= 100 {
		return round3(float64(h.maxUs) / 1000.0)
	}
	target := uint64(math.Ceil((p / 100.0) * float64(h.count)))
	if target == 0 {
		target = 1
	}
	var cum uint64
	for i := 0; i < numBuckets; i++ {
		cum += h.buckets[i]
		if cum >= target {
			us := bucketUpperUs(i)
			if us > h.maxUs {
				us = h.maxUs
			}
			return round3(float64(us) / 1000.0)
		}
	}
	return round3(float64(h.maxUs) / 1000.0)
}

// LatencySummary captures standard latency percentiles in milliseconds.
type LatencySummary struct {
	Count  uint64  `json:"samples"`
	AvgMs  float64 `json:"avg_ms"`
	MinMs  float64 `json:"min_ms"`
	P50Ms  float64 `json:"p50_ms"`
	P90Ms  float64 `json:"p90_ms"`
	P99Ms  float64 `json:"p99_ms"`
	P999Ms float64 `json:"p999_ms"`
	MaxMs  float64 `json:"max_ms"`
}

// Summary computes standard latency percentiles from the histogram.
func (h *Histogram) Summary() LatencySummary {
	if h.count == 0 {
		return LatencySummary{}
	}
	return LatencySummary{
		Count:  h.count,
		AvgMs:  round3(float64(h.sumUs) / float64(h.count) / 1000.0),
		MinMs:  round3(float64(h.minUs) / 1000.0),
		P50Ms:  h.PercentileMs(50),
		P90Ms:  h.PercentileMs(90),
		P99Ms:  h.PercentileMs(99),
		P999Ms: h.PercentileMs(99.9),
		MaxMs:  round3(float64(h.maxUs) / 1000.0),
	}
}

func bucketIndex(us uint64) int {
	switch {
	case us < 1_000:
		return int(us)
	case us < 10_000:
		return 1000 + int((us-1_000)/10)
	case us < 100_000:
		return 1900 + int((us-10_000)/100)
	case us < 1_000_000:
		return 2800 + int((us-100_000)/1_000)
	case us < 60_000_000:
		return 3700 + int((us-1_000_000)/10_000)
	default:
		return numBuckets - 1
	}
}

func bucketUpperUs(idx int) uint64 {
	switch {
	case idx < 1000:
		return uint64(idx)
	case idx < 1900:
		return 1_000 + uint64(idx-1000+1)*10
	case idx < 2800:
		return 10_000 + uint64(idx-1900+1)*100
	case idx < 3700:
		return 100_000 + uint64(idx-2800+1)*1_000
	case idx < 9600:
		return 1_000_000 + uint64(idx-3700+1)*10_000
	default:
		return 60_000_000
	}
}

func round3(v float64) float64 {
	return math.Round(v*1000) / 1000
}
