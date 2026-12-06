package stats

import (
	"math"
	"sort"
)

// Dispersion summarizes spread and noise across repeated valid samples (§4).
type Dispersion struct {
	Count          int     `json:"count"`
	Median         float64 `json:"median"`
	Mean           float64 `json:"mean"`
	Min            float64 `json:"min"`
	Max            float64 `json:"max"`
	StdDev         float64 `json:"stddev"`
	RelativeSpread float64 `json:"relative_spread"`
	CV             float64 `json:"cv"`
	Noisy          bool    `json:"noisy"`
	MaxCV          float64 `json:"max_cv"`
}

// ComputeDispersion calculates median, mean, min, max, sample stddev, relative
// spread ((max-min)/median), and CV (stddev/mean), flagging Noisy if CV > maxCV.
func ComputeDispersion(values []float64, maxCV float64) Dispersion {
	if maxCV <= 0 {
		maxCV = 0.05
	}
	n := len(values)
	if n == 0 {
		return Dispersion{MaxCV: maxCV}
	}
	sorted := append([]float64(nil), values...)
	sort.Float64s(sorted)

	var sum float64
	for _, v := range sorted {
		sum += v
	}
	mean := sum / float64(n)
	median := medianSorted(sorted)
	minV := sorted[0]
	maxV := sorted[n-1]

	var variance float64
	if n > 1 {
		for _, v := range sorted {
			d := v - mean
			variance += d * d
		}
		variance /= float64(n - 1)
	}
	stddev := math.Sqrt(variance)

	var cv float64
	if mean > 0 {
		cv = stddev / mean
	}
	var relSpread float64
	if median > 0 {
		relSpread = (maxV - minV) / median
	}

	return Dispersion{
		Count:          n,
		Median:         round3(median),
		Mean:           round3(mean),
		Min:            round3(minV),
		Max:            round3(maxV),
		StdDev:         round3(stddev),
		RelativeSpread: round4(relSpread),
		CV:             round4(cv),
		Noisy:          n >= 2 && cv > maxCV,
		MaxCV:          maxCV,
	}
}

func medianSorted(sorted []float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	mid := n / 2
	if n%2 == 1 {
		return sorted[mid]
	}
	return (sorted[mid-1] + sorted[mid]) / 2.0
}

// ABComparison holds a statistical comparison between base (A) and head (B) (§9).
type ABComparison struct {
	Metric           string     `json:"metric"`
	HigherIsBetter   bool       `json:"higher_is_better"`
	Base             Dispersion `json:"base"`
	Head             Dispersion `json:"head"`
	HeadOverBase     float64    `json:"head_over_base"`
	IntervalsOverlap bool       `json:"intervals_overlap"`
	Verdict          string     `json:"verdict"`
	Reason           string     `json:"reason,omitempty"`
}

// CompareAB computes head/base ratio and judges statistical significance using
// both sides' sample dispersion, noise flags, and generator_limited flags (§9.3).
func CompareAB(
	metric string,
	baseValues, headValues []float64,
	maxCV float64,
	baseGenLimited, headGenLimited bool,
	higherIsBetter bool,
) ABComparison {
	baseD := ComputeDispersion(baseValues, maxCV)
	headD := ComputeDispersion(headValues, maxCV)
	cmp := ABComparison{
		Metric:         metric,
		HigherIsBetter: higherIsBetter,
		Base:           baseD,
		Head:           headD,
	}
	if baseD.Count == 0 || headD.Count == 0 {
		cmp.Verdict = "invalid"
		cmp.Reason = "missing valid samples on one or both sides"
		return cmp
	}
	if baseD.Median > 0 {
		cmp.HeadOverBase = round4(headD.Median / baseD.Median)
	}
	overlap := baseD.Max >= headD.Min && headD.Max >= baseD.Min
	cmp.IntervalsOverlap = overlap

	switch {
	case baseGenLimited || headGenLimited:
		cmp.Verdict = "inconclusive"
		cmp.Reason = "generator_limited"
	case baseD.Noisy || headD.Noisy:
		cmp.Verdict = "inconclusive"
		cmp.Reason = "noisy"
	case overlap:
		cmp.Verdict = "inconclusive"
		cmp.Reason = "intervals_overlap"
	default:
		improved := (higherIsBetter && headD.Median > baseD.Median) ||
			(!higherIsBetter && headD.Median < baseD.Median)
		if improved {
			cmp.Verdict = "significant_improvement"
		} else {
			cmp.Verdict = "significant_regression"
		}
	}
	return cmp
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}
