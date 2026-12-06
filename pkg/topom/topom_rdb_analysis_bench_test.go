// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"bytes"
	stdcontext "context"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	rdbmodel "github.com/hdt3213/rdb/model"
	"github.com/hdt3213/rdb/parser"
)

// writeRDBAnalysisBenchRDB writes a minimal RDB stream holding keyCount small
// string keys shaped like "svc:<bucket>:tenant:<n>:payload". The tail is unique
// per key, so both the prefix summary and the flame graph stay high-cardinality
// (the design document's reference point for D1a). The value length varies so
// the size ranking has to actually move entries.
func writeRDBAnalysisBenchRDB(tb testing.TB, path string, keyCount int) {
	tb.Helper()
	var buf bytes.Buffer
	buf.WriteString("REDIS0003")
	buf.WriteByte(0xFE) // SELECTDB
	buf.WriteByte(0x00) // db 0
	key := make([]byte, 0, 64)
	value := bytes.Repeat([]byte("v"), 128)
	for i := 0; i < keyCount; i++ {
		key = append(key[:0], "svc:"...)
		key = strconv.AppendInt(key, int64(i%128), 10)
		key = append(key, ":tenant:"...)
		key = strconv.AppendInt(key, int64(i), 10)
		key = append(key, ":payload"...)
		if len(key) >= 64 {
			tb.Fatalf("bench key too long for one-byte length encoding: %d", len(key))
		}
		n := 32 + i%32      // stay inside the 6-bit length encoding (values < 64)
		buf.WriteByte(0x00) // string type
		buf.WriteByte(byte(len(key)))
		buf.Write(key)
		buf.WriteByte(byte(n))
		buf.Write(value[:n])
	}
	buf.WriteByte(0xFF) // EOF (no checksum, same as the unit-test fixture)
	if err := os.WriteFile(path, buf.Bytes(), 0644); err != nil {
		tb.Fatal(err)
	}
}

// BenchmarkRDBAnalysisParse16KKeys exercises the full analysis ingest loop on
// the design document's 16,384-key reference sample. It drives parseJob so the
// in-run progress/snapshot strategy is included in the measurement.
func BenchmarkRDBAnalysisParse16KKeys(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "bench.rdb")
	const keyCount = 16384
	writeRDBAnalysisBenchRDB(b, path, keyCount)
	options := RDBAnalysisOptions{
		TopN:             rdbAnalysisDefaultTopN,
		PrefixSeparators: []string{":"},
		MaxDepth:         rdbAnalysisDefaultMaxDepth,
	}
	manager := &RDBAnalysisManager{}
	ctx := stdcontext.Background()

	b.SetBytes(fileSizeOfBenchRDB(b, path))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		job := &RDBAnalysisJob{Options: options, mu: &sync.Mutex{}, path: path}
		if err := manager.parseJob(ctx, job); err != nil {
			b.Fatal(err)
		}
		if job.ObjectsRead != keyCount {
			b.Fatalf("objects read = %d, want %d", job.ObjectsRead, keyCount)
		}
	}
}

// BenchmarkRDBAnalysisParse16KKeysNoBuffer freezes the pre-D1c read path: the
// decoder reads the file through its own 4 KiB bufio.Reader, with no extra
// 4 MiB reader. Comparing it with BenchmarkRDBAnalysisParse16KKeys isolates the
// D1c buffer effect.
func BenchmarkRDBAnalysisParse16KKeysNoBuffer(b *testing.B) {
	dir := b.TempDir()
	path := filepath.Join(dir, "bench.rdb")
	const keyCount = 16384
	writeRDBAnalysisBenchRDB(b, path, keyCount)
	options := RDBAnalysisOptions{
		TopN:             rdbAnalysisDefaultTopN,
		PrefixSeparators: []string{":"},
		MaxDepth:         rdbAnalysisDefaultMaxDepth,
	}
	manager := &RDBAnalysisManager{}
	ctx := stdcontext.Background()

	b.SetBytes(fileSizeOfBenchRDB(b, path))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		job := &RDBAnalysisJob{Options: options, mu: &sync.Mutex{}, path: path}
		if err := benchmarkParseJobNoReadBuffer(manager, ctx, job); err != nil {
			b.Fatal(err)
		}
		if job.ObjectsRead != keyCount {
			b.Fatalf("objects read = %d, want %d", job.ObjectsRead, keyCount)
		}
	}
}

// benchmarkParseJobNoReadBuffer is the pre-D1c parseJob body, kept verbatim
// except for the missing bufio.NewReaderSize.
func benchmarkParseJobNoReadBuffer(m *RDBAnalysisManager, ctx stdcontext.Context, job *RDBAnalysisJob) error {
	file, err := os.Open(job.path)
	if err != nil {
		return err
	}
	defer file.Close()

	decoder := parser.NewDecoder(file)
	snapshot, err := newRDBAnalysisSnapshot(job.Options)
	if err != nil {
		return err
	}
	now := time.Now()
	err = decoder.Parse(func(object rdbmodel.RedisObject) bool {
		if ctx.Err() != nil {
			return false
		}
		if snapshot.accept(object, now) {
			snapshot.add(object, int64(decoder.GetReadCount()))
			if snapshot.objectsRead%rdbAnalysisProgressInterval == 0 {
				job.updateProgress(snapshot)
			}
		} else {
			snapshot.bytesRead = int64(decoder.GetReadCount())
		}
		return true
	})
	snapshot.bytesRead = int64(decoder.GetReadCount())
	job.updateSnapshot(snapshot)
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func fileSizeOfBenchRDB(tb testing.TB, path string) int64 {
	tb.Helper()
	st, err := os.Stat(path)
	if err != nil {
		tb.Fatal(err)
	}
	return st.Size()
}
