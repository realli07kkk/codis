package sysinfo

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// AffinityResult records requested and effective CPU affinity (§6.5, §8.2).
type AffinityResult struct {
	Requested      string `json:"requested,omitempty"`
	Supported      bool   `json:"supported"`
	Applied        bool   `json:"applied"`
	EffectiveList  string `json:"effective_list,omitempty"`
	EffectiveCount int    `json:"effective_count"`
	Note           string `json:"note,omitempty"`
}

// HostFingerprint captures the machine fingerprint required by §8.2.
type HostFingerprint struct {
	Hostname      string         `json:"hostname"`
	OS            string         `json:"os"`
	Arch          string         `json:"arch"`
	Platform      string         `json:"platform"`
	Kernel        string         `json:"kernel"`
	GoVersion     string         `json:"go_version"`
	CPUModel      string         `json:"cpu_model"`
	LogicalCPUs   int            `json:"logical_cpus"`
	PhysicalCores int            `json:"physical_cores"`
	GOMAXPROCS    int            `json:"gomaxprocs"`
	Affinity      AffinityResult `json:"affinity"`
}

// BinaryDigest pins an executable's size and sha256 for A/B auditability (§8.2, §9.4).
type BinaryDigest struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Size   int64  `json:"size,omitempty"`
	SHA256 string `json:"sha256,omitempty"`
}

// GitInfo records git HEAD commit, branch, and dirty state (§8.2).
type GitInfo struct {
	Commit     string   `json:"commit,omitempty"`
	Branch     string   `json:"branch,omitempty"`
	Dirty      *bool    `json:"dirty,omitempty"`
	DirtyFiles []string `json:"dirty_files,omitempty"`
	Error      string   `json:"error,omitempty"`
}

// CPUSnapshot captures process user+sys CPU time at a point in time.
type CPUSnapshot struct {
	Wall    time.Time
	UserSec float64
	SysSec  float64
}

// CPUUsage summarizes generator CPU consumption over a measurement window (§4).
type CPUUsage struct {
	WallSec          float64 `json:"wall_sec"`
	UserSec          float64 `json:"user_sec"`
	SysSec           float64 `json:"sys_sec"`
	TotalCPUSec      float64 `json:"total_cpu_sec"`
	EffectiveCores   int     `json:"effective_cores"`
	UtilizationRatio float64 `json:"utilization_ratio"`
	UtilizationPct   float64 `json:"utilization_pct"`
	CoresUsed        float64 `json:"cores_used"`
}

// ProcessStats records RSS and FD metrics for a local PID (soak / interference).
type ProcessStats struct {
	PID     int   `json:"pid"`
	Alive   bool  `json:"alive"`
	RSSKB   int64 `json:"rss_kb,omitempty"`
	FDs     int   `json:"fds,omitempty"`
	Threads int   `json:"threads,omitempty"`
}

// ParseCPUList parses Linux-style CPU lists such as "0-3", "24-29", "0,2,4-7".
func ParseCPUList(spec string) ([]int, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, nil
	}
	seen := make(map[int]struct{})
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if loStr, hiStr, hasDash := strings.Cut(part, "-"); hasDash {
			lo, err1 := strconv.Atoi(strings.TrimSpace(loStr))
			hi, err2 := strconv.Atoi(strings.TrimSpace(hiStr))
			if err1 != nil || err2 != nil || lo < 0 || hi < lo || hi >= 1024 {
				return nil, fmt.Errorf("invalid CPU range %q", part)
			}
			for cpu := lo; cpu <= hi; cpu++ {
				seen[cpu] = struct{}{}
			}
		} else {
			cpu, err := strconv.Atoi(part)
			if err != nil || cpu < 0 || cpu >= 1024 {
				return nil, fmt.Errorf("invalid CPU id %q", part)
			}
			seen[cpu] = struct{}{}
		}
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("empty CPU list %q", spec)
	}
	out := make([]int, 0, len(seen))
	for cpu := range seen {
		out = append(out, cpu)
	}
	sort.Ints(out)
	return out, nil
}

// FormatCPUList formats sorted CPU IDs into compact ranges (e.g. "0-3,8-11").
func FormatCPUList(cpus []int) string {
	if len(cpus) == 0 {
		return ""
	}
	sorted := append([]int(nil), cpus...)
	sort.Ints(sorted)
	var parts []string
	start, prev := sorted[0], sorted[0]
	for _, c := range sorted[1:] {
		if c == prev+1 {
			prev = c
			continue
		}
		if start == prev {
			parts = append(parts, strconv.Itoa(start))
		} else {
			parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
		}
		start, prev = c, c
	}
	if start == prev {
		parts = append(parts, strconv.Itoa(start))
	} else {
		parts = append(parts, fmt.Sprintf("%d-%d", start, prev))
	}
	return strings.Join(parts, ",")
}

// CollectHost collects the machine fingerprint and effective CPU affinity.
func CollectHost(affinity AffinityResult) HostFingerprint {
	hostname, _ := os.Hostname()
	kernel := runOneLine("uname", "-r")
	if kernel == "" {
		kernel = runtime.GOOS
	}
	cpuModel, physCores := detectCPUInfo()
	if affinity.EffectiveCount <= 0 {
		affinity = CurrentAffinity()
	}
	return HostFingerprint{
		Hostname:      hostname,
		OS:            runtime.GOOS,
		Arch:          runtime.GOARCH,
		Platform:      fmt.Sprintf("%s-%s-%s", runtime.GOOS, kernel, runtime.GOARCH),
		Kernel:        kernel,
		GoVersion:     runtime.Version(),
		CPUModel:      cpuModel,
		LogicalCPUs:   runtime.NumCPU(),
		PhysicalCores: physCores,
		GOMAXPROCS:    runtime.GOMAXPROCS(0),
		Affinity:      affinity,
	}
}

func detectCPUInfo() (model string, physical int) {
	if runtime.GOOS == "linux" {
		f, err := os.Open("/proc/cpuinfo")
		if err == nil {
			defer f.Close()
			scanner := bufio.NewScanner(f)
			cores := make(map[string]struct{})
			var physID, coreID string
			for scanner.Scan() {
				line := scanner.Text()
				if strings.TrimSpace(line) == "" {
					if physID != "" && coreID != "" {
						cores[physID+":"+coreID] = struct{}{}
					}
					physID, coreID = "", ""
					continue
				}
				k, v, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				k = strings.TrimSpace(k)
				v = strings.TrimSpace(v)
				switch k {
				case "model name", "Model", "Hardware":
					if model == "" {
						model = v
					}
				case "physical id":
					physID = v
				case "core id":
					coreID = v
				}
			}
			if physID != "" && coreID != "" {
				cores[physID+":"+coreID] = struct{}{}
			}
			physical = len(cores)
		}
	} else if runtime.GOOS == "darwin" {
		model = runOneLine("sysctl", "-n", "machdep.cpu.brand_string")
		if v, err := strconv.Atoi(runOneLine("sysctl", "-n", "hw.physicalcpu")); err == nil && v > 0 {
			physical = v
		}
	}
	if model == "" {
		model = runtime.GOARCH
	}
	if physical <= 0 {
		physical = runtime.NumCPU()
	}
	return model, physical
}

func runOneLine(name string, args ...string) string {
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// TakeCPUSnapshot records the current process user/sys CPU time and wall clock.
func TakeCPUSnapshot() CPUSnapshot {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return CPUSnapshot{
		Wall:    time.Now(),
		UserSec: float64(ru.Utime.Sec) + float64(ru.Utime.Usec)/1e6,
		SysSec:  float64(ru.Stime.Sec) + float64(ru.Stime.Usec)/1e6,
	}
}

// ComputeCPUUsage computes generator CPU utilization between before and after.
func ComputeCPUUsage(before, after CPUSnapshot, effectiveCores int) CPUUsage {
	wall := after.Wall.Sub(before.Wall).Seconds()
	if wall <= 0 {
		wall = 1e-9
	}
	user := after.UserSec - before.UserSec
	sys := after.SysSec - before.SysSec
	if user < 0 {
		user = 0
	}
	if sys < 0 {
		sys = 0
	}
	total := user + sys
	if effectiveCores <= 0 {
		effectiveCores = runtime.GOMAXPROCS(0)
	}
	if effectiveCores <= 0 {
		effectiveCores = 1
	}
	coresUsed := total / wall
	ratio := coresUsed / float64(effectiveCores)
	return CPUUsage{
		WallSec:          round4(wall),
		UserSec:          round4(user),
		SysSec:           round4(sys),
		TotalCPUSec:      round4(total),
		EffectiveCores:   effectiveCores,
		UtilizationRatio: round4(ratio),
		UtilizationPct:   round2(ratio * 100.0),
		CoresUsed:        round3(coresUsed),
	}
}

// FingerprintFile computes existence, size, and sha256 digest of a binary.
func FingerprintFile(path string) BinaryDigest {
	d := BinaryDigest{Path: path}
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() {
		return d
	}
	f, err := os.Open(path)
	if err != nil {
		return d
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return d
	}
	d.Exists = true
	d.Size = fi.Size()
	d.SHA256 = hex.EncodeToString(h.Sum(nil))
	return d
}

// FingerprintBinDir digests key Codis binaries in binDir plus the current
// codis-bench executable.
func FingerprintBinDir(binDir string) map[string]BinaryDigest {
	out := make(map[string]BinaryDigest, 4)
	if binDir != "" {
		for _, name := range []string{"codis-proxy", "codis-server", "codis-dashboard"} {
			out[name] = FingerprintFile(filepath.Join(binDir, name))
		}
	}
	if exe, err := os.Executable(); err == nil {
		out["codis-bench"] = FingerprintFile(exe)
	}
	return out
}

// CollectGitInfo inspects git HEAD, branch, and working-tree cleanliness in dir.
func CollectGitInfo(dir string) GitInfo {
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return GitInfo{Error: err.Error()}
		}
	}
	runGit := func(args ...string) (string, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(out)), nil
	}
	commit, err := runGit("rev-parse", "HEAD")
	if err != nil {
		return GitInfo{Error: fmt.Sprintf("git rev-parse HEAD failed: %v", err)}
	}
	branch, _ := runGit("rev-parse", "--abbrev-ref", "HEAD")
	porcelain, err := runGit("status", "--porcelain")
	if err != nil {
		return GitInfo{Commit: commit, Branch: branch, Error: err.Error()}
	}
	var dirtyFiles []string
	for _, line := range strings.Split(porcelain, "\n") {
		if strings.TrimSpace(line) != "" {
			dirtyFiles = append(dirtyFiles, line)
		}
	}
	dirty := len(dirtyFiles) > 0
	if len(dirtyFiles) > 20 {
		dirtyFiles = dirtyFiles[:20]
	}
	return GitInfo{
		Commit:     commit,
		Branch:     branch,
		Dirty:      &dirty,
		DirtyFiles: dirtyFiles,
	}
}

// ReadProcessStats inspects RSS, open FD count, and thread count for a local PID.
func ReadProcessStats(pid int) *ProcessStats {
	if pid <= 0 {
		return nil
	}
	ps := &ProcessStats{PID: pid}
	if runtime.GOOS == "linux" {
		data, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
		if err != nil {
			return ps
		}
		ps.Alive = true
		for _, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(line, "VmRSS:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					ps.RSSKB, _ = strconv.ParseInt(fields[1], 10, 64)
				}
			} else if strings.HasPrefix(line, "Threads:") {
				fields := strings.Fields(line)
				if len(fields) >= 2 {
					ps.Threads, _ = strconv.Atoi(fields[1])
				}
			}
		}
		if entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", pid)); err == nil {
			ps.FDs = len(entries)
		}
		return ps
	}
	// macOS / POSIX fallback via ps.
	out := runOneLine("ps", "-o", "rss=", "-p", strconv.Itoa(pid))
	if out == "" {
		return ps
	}
	ps.Alive = true
	ps.RSSKB, _ = strconv.ParseInt(strings.TrimSpace(out), 10, 64)
	return ps
}

func round2(v float64) float64 { return float64(int64(v*100+0.5)) / 100 }
func round3(v float64) float64 { return float64(int64(v*1000+0.5)) / 1000 }
func round4(v float64) float64 { return float64(int64(v*10000+0.5)) / 10000 }
