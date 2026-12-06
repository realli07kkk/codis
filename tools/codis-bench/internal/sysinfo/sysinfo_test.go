package sysinfo

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestParseAndFormatCPUList(t *testing.T) {
	cpus, err := ParseCPUList("24-27,0,2,25")
	if err != nil {
		t.Fatal(err)
	}
	want := []int{0, 2, 24, 25, 26, 27}
	if len(cpus) != len(want) {
		t.Fatalf("got %v want %v", cpus, want)
	}
	for i := range want {
		if cpus[i] != want[i] {
			t.Fatalf("got %v want %v", cpus, want)
		}
	}
	if got := FormatCPUList(cpus); got != "0,2,24-27" {
		t.Fatalf("FormatCPUList=%q want %q", got, "0,2,24-27")
	}
	for _, bad := range []string{"abc", "5-2", "-1", "2000"} {
		if _, err := ParseCPUList(bad); err == nil {
			t.Fatalf("ParseCPUList(%q) should fail", bad)
		}
	}
}

func TestCPUUsageComputation(t *testing.T) {
	now := time.Now()
	before := CPUSnapshot{Wall: now, UserSec: 1.0, SysSec: 0.5}
	after := CPUSnapshot{Wall: now.Add(2 * time.Second), UserSec: 4.0, SysSec: 1.5}
	// 4.0 CPU seconds over 2.0 wall seconds = 2.0 cores used out of 4 = 50%.
	usage := ComputeCPUUsage(before, after, 4)
	if usage.UtilizationRatio != 0.5 || usage.UtilizationPct != 50.0 {
		t.Fatalf("unexpected CPU usage: %+v", usage)
	}
}

func TestFingerprintFile(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "sample.bin")
	if err := os.WriteFile(f, []byte("codis-bench-test"), 0o644); err != nil {
		t.Fatal(err)
	}
	d := FingerprintFile(f)
	if !d.Exists || d.Size != 16 || len(d.SHA256) != 64 {
		t.Fatalf("unexpected digest: %+v", d)
	}
	missing := FingerprintFile(filepath.Join(dir, "missing"))
	if missing.Exists {
		t.Fatalf("missing file should report Exists=false")
	}
}
