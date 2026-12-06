//go:build unix

package writer

import (
	"syscall"
	"testing"
)

// cpuSeconds returns the CPU time (user+system) the whole process has consumed
// so far.
//
// runtime/metrics "/cpu/classes/total:cpu-seconds" is the portable way to ask
// this, but on darwin it is reported as a float64 that never moves, so a
// busy-spin regression could not be detected there (it read 0.000s even for a
// deliberately spinning goroutine). rusage is exact on every unix.
func cpuSeconds(t *testing.T) float64 {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Skipf("Getrusage unavailable: %v", err)
	}
	return float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6 +
		float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6
}
