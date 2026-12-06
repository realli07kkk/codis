//go:build !unix

package writer

import (
	"runtime/metrics"
	"testing"
)

// cpuSeconds falls back to runtime/metrics on platforms without rusage.
func cpuSeconds(t *testing.T) float64 {
	t.Helper()
	sample := []metrics.Sample{{Name: "/cpu/classes/total:cpu-seconds"}}
	metrics.Read(sample)
	if sample[0].Value.Kind() != metrics.KindFloat64 {
		t.Skipf("metric %s unavailable", sample[0].Name)
	}
	return sample[0].Value.Float64()
}
