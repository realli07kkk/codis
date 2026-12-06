//go:build linux

package sysinfo

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const cpuSetWords = 16 // supports up to 1024 CPUs

// ApplyAffinity pins all current threads of this process (so subsequent
// goroutines/OS threads inherit the mask) to the specified Linux CPU list.
func ApplyAffinity(spec string) (AffinityResult, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return CurrentAffinity(), nil
	}
	cpus, err := ParseCPUList(spec)
	if err != nil {
		return AffinityResult{Requested: spec, Supported: true}, err
	}
	var mask [cpuSetWords]uint64
	for _, cpu := range cpus {
		mask[cpu/64] |= 1 << (uint(cpu) % 64)
	}
	// Pin current thread and every existing thread under /proc/self/task.
	if err := setAffinityTID(0, &mask); err != nil {
		return AffinityResult{Requested: spec, Supported: true}, fmt.Errorf("sched_setaffinity(self) failed: %w", err)
	}
	if entries, err := os.ReadDir("/proc/self/task"); err == nil {
		for _, e := range entries {
			if tid, err := strconv.Atoi(e.Name()); err == nil && tid > 0 {
				_ = setAffinityTID(tid, &mask)
			}
		}
	}
	res := CurrentAffinity()
	res.Requested = spec
	res.Applied = true
	return res, nil
}

// CurrentAffinity queries sched_getaffinity(0) to report effective pinned CPUs.
func CurrentAffinity() AffinityResult {
	var mask [cpuSetWords]uint64
	_, _, errno := syscall.RawSyscall(
		syscall.SYS_SCHED_GETAFFINITY,
		0,
		uintptr(len(mask)*8),
		uintptr(unsafe.Pointer(&mask[0])),
	)
	if errno != 0 {
		return AffinityResult{
			Supported:      true,
			EffectiveCount: runtime.NumCPU(),
			Note:           fmt.Sprintf("sched_getaffinity error: %v", errno),
		}
	}
	var cpus []int
	for wordIdx, w := range mask {
		if w == 0 {
			continue
		}
		for bit := 0; bit < 64; bit++ {
			if w&(1<<uint(bit)) != 0 {
				cpus = append(cpus, wordIdx*64+bit)
			}
		}
	}
	return AffinityResult{
		Supported:      true,
		EffectiveList:  FormatCPUList(cpus),
		EffectiveCount: len(cpus),
	}
}

func setAffinityTID(tid int, mask *[cpuSetWords]uint64) error {
	_, _, errno := syscall.RawSyscall(
		syscall.SYS_SCHED_SETAFFINITY,
		uintptr(tid),
		uintptr(len(mask)*8),
		uintptr(unsafe.Pointer(&mask[0])),
	)
	if errno != 0 {
		return errno
	}
	return nil
}
