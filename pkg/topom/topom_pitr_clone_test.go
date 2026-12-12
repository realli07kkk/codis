// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"bytes"
	stdcontext "context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// withForcedCloneFailure swaps the platform clone for a failing stub so the
// copy fallback is exercised on filesystems that do support reflink.
func withForcedCloneFailure(t *testing.T) {
	t.Helper()
	old := cloneFileFunc
	cloneFileFunc = func(src, dst string) error {
		return os.ErrInvalid
	}
	t.Cleanup(func() { cloneFileFunc = old })
}

func writePatternFile(t *testing.T, path string, size int) []byte {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*31 + i/251)
	}
	if err := os.WriteFile(path, data, 0644); err != nil {
		t.Fatal(err)
	}
	return data
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestCloneOrCopyFileFallbackIsByteIdentical forces the clone to fail and
// asserts the transparent copy fallback produces a byte-identical file.
func TestCloneOrCopyFileFallbackIsByteIdentical(t *testing.T) {
	withForcedCloneFailure(t)

	dir := t.TempDir()
	src := filepath.Join(dir, "src.aof")
	dst := filepath.Join(dir, "dst.aof")
	want := writePatternFile(t, src, 6<<20+123)

	if err := cloneOrCopyFile(src, dst); err != nil {
		t.Fatalf("fallback copy failed: %v", err)
	}
	if got := readFile(t, dst); !bytes.Equal(got, want) {
		t.Fatalf("fallback copy differs (len %d vs %d)", len(got), len(want))
	}
}

// TestCloneOrCopyFileRealPath exercises the real platform clone when the
// filesystem supports it. It always asserts byte identity; whether the local
// filesystem clones or falls back is reported, not assumed.
func TestCloneOrCopyFileRealPath(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.aof")
	dst := filepath.Join(dir, "dst.aof")
	want := writePatternFile(t, src, 6<<20+7)

	// Detect reflink support independently of cloneOrCopyFile.
	probe := filepath.Join(dir, "probe.aof")
	reflink := cloneFile(src, probe) == nil
	if reflink {
		_ = os.Remove(probe)
	}
	t.Logf("local filesystem reflink/clone support: %v", reflink)

	if err := cloneOrCopyFile(src, dst); err != nil {
		t.Fatalf("cloneOrCopyFile failed: %v", err)
	}
	if got := readFile(t, dst); !bytes.Equal(got, want) {
		t.Fatalf("snapshot differs (len %d vs %d)", len(got), len(want))
	}
	// Cold-clone or copy, the destination must be a real, fully sized file.
	st, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() != int64(len(want)) {
		t.Fatalf("snapshot size %d, want %d", st.Size(), len(want))
	}
}

// TestPitrStepSnapshotLargeSegmentByteIdentical runs the real stepSnapshot on a
// multi-megabyte last segment and verifies the snapshot is byte-identical.
func TestPitrStepSnapshotLargeSegmentByteIdentical(t *testing.T) {
	aofDir, manifestPath, lastSeg := setupAofDir(t, 1000)
	srcPath := filepath.Join(aofDir, lastSeg)
	want := writePatternFile(t, srcPath, 8<<20)

	job := &PitrJob{
		ID:              "test-snap-large",
		AofDir:          aofDir,
		AofManifest:     manifestPath,
		LastSegmentFile: lastSeg,
		mu:              &sync.Mutex{},
	}
	pm := &PitrManager{}
	if err := pm.stepSnapshot(stdcontext.Background(), job, nil); err != nil {
		t.Fatalf("stepSnapshot failed: %v", err)
	}
	got := readFile(t, filepath.Join(job.SnapshotDir, lastSeg))
	if !bytes.Equal(got, want) {
		t.Fatalf("snapshot differs from source (len %d vs %d)", len(got), len(want))
	}
	pre, ok := job.PreStatSnapshot[lastSeg]
	if !ok || pre.Size != int64(len(want)) {
		t.Fatalf("pre-stat for last segment = %+v, want size %d", pre, len(want))
	}
}

// TestPitrSnapshotIndependentOfSourceMutation proves a reflink/COW snapshot is
// independent: truncating the live AOF after the snapshot (what
// valkey-check-aof does) must not change the snapshot, i.e. restore stays valid
// and the drift model is untouched.
func TestPitrSnapshotIndependentOfSourceMutation(t *testing.T) {
	aofDir, manifestPath, lastSeg := setupAofDir(t, 1000)
	srcPath := filepath.Join(aofDir, lastSeg)
	want := writePatternFile(t, srcPath, 512<<10)

	job := &PitrJob{
		ID:              "test-snap-independent",
		AofDir:          aofDir,
		AofManifest:     manifestPath,
		LastSegmentFile: lastSeg,
		mu:              &sync.Mutex{},
	}
	pm := &PitrManager{}
	if err := pm.stepSnapshot(stdcontext.Background(), job, nil); err != nil {
		t.Fatalf("stepSnapshot failed: %v", err)
	}
	snapshotPath := filepath.Join(job.SnapshotDir, lastSeg)

	// Simulate the in-place ftruncate valkey-check-aof performs.
	if err := os.Truncate(srcPath, 64); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, snapshotPath)
	if !bytes.Equal(got, want) {
		t.Fatalf("snapshot changed after source truncate: len %d vs %d", len(got), len(want))
	}
}

// --- benchmarks used for the V6 measurements -------------------------------

func setupPitrBenchSource(b *testing.B, size int) (aofDir, manifest, lastSeg string) {
	b.Helper()
	dir := b.TempDir()
	aofDir = filepath.Join(dir, "appendonlydir")
	if err := os.MkdirAll(aofDir, 0755); err != nil {
		b.Fatal(err)
	}
	manifest = filepath.Join(aofDir, "appendonly.aof.manifest")
	content := "file appendonly.aof.1.base.rdb seq 1 type b\n" +
		"file appendonly.aof.1.incr.aof seq 1 type i\n"
	if err := os.WriteFile(manifest, []byte(content), 0644); err != nil {
		b.Fatal(err)
	}
	lastSeg = "appendonly.aof.1.incr.aof"
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i)
	}
	if err := os.WriteFile(filepath.Join(aofDir, lastSeg), data, 0644); err != nil {
		b.Fatal(err)
	}
	return aofDir, manifest, lastSeg
}

// BenchmarkPitrStepSnapshot measures the D7 snapshot step (clone/COW, with the
// transparent copy fallback if the filesystem cannot clone).
func BenchmarkPitrStepSnapshot(b *testing.B) {
	size := 128 << 20
	b.SetBytes(int64(size))
	aofDir, manifest, lastSeg := setupPitrBenchSource(b, size)
	pm := &PitrManager{}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		job := &PitrJob{
			ID:              fmt.Sprintf("bench-%d", i),
			AofDir:          aofDir,
			AofManifest:     manifest,
			LastSegmentFile: lastSeg,
			mu:              &sync.Mutex{},
		}
		if err := pm.stepSnapshot(stdcontext.Background(), job, nil); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPitrSnapshotCopyBaseline measures the pre-D7 full-stream copy of the
// last segment for a like-for-like comparison.
func BenchmarkPitrSnapshotCopyBaseline(b *testing.B) {
	size := 128 << 20
	b.SetBytes(int64(size))
	aofDir, _, lastSeg := setupPitrBenchSource(b, size)
	dst := filepath.Join(b.TempDir(), "copy.aof")
	src := filepath.Join(aofDir, lastSeg)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := copyFile(src, dst); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPitrSnapshotFallbackCopy measures the 4MB-buffered fallback copy that
// runs when the filesystem cannot clone.
func BenchmarkPitrSnapshotFallbackCopy(b *testing.B) {
	size := 128 << 20
	b.SetBytes(int64(size))
	aofDir, _, lastSeg := setupPitrBenchSource(b, size)
	dst := filepath.Join(b.TempDir(), "fallback.aof")
	src := filepath.Join(aofDir, lastSeg)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := copyFileBuffer(src, dst, pitrCopyBufferSize); err != nil {
			b.Fatal(err)
		}
	}
}
