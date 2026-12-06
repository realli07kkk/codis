//go:build !linux

package sysinfo

import (
	"fmt"
	"runtime"
	"strings"
)

// ApplyAffinity validates the CPU list syntax and reports that sched_setaffinity
// is unsupported on non-Linux platforms (e.g. macOS).
func ApplyAffinity(spec string) (AffinityResult, error) {
	spec = strings.TrimSpace(spec)
	if spec != "" {
		if _, err := ParseCPUList(spec); err != nil {
			return AffinityResult{Requested: spec, Supported: false}, err
		}
	}
	res := CurrentAffinity()
	res.Requested = spec
	if spec != "" {
		res.Note = fmt.Sprintf("CPU affinity (%s) is not enforced on %s; run on Linux or use taskset on Linux", spec, runtime.GOOS)
	}
	return res, nil
}

// CurrentAffinity returns the logical CPU count on non-Linux hosts.
func CurrentAffinity() AffinityResult {
	n := runtime.NumCPU()
	return AffinityResult{
		Supported:      false,
		EffectiveList:  fmt.Sprintf("0-%d", max(0, n-1)),
		EffectiveCount: n,
		Note:           fmt.Sprintf("sched_setaffinity unavailable on %s", runtime.GOOS),
	}
}
