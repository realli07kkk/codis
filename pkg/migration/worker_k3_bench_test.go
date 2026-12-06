package migration

import (
	"math/rand"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/filter"
	shakelog "github.com/CodisLabs/codis/pkg/shake/log"
	"github.com/CodisLabs/codis/pkg/shake/status"
	"github.com/CodisLabs/codis/pkg/shake/writer"
)

// frozenOldProcess is a verbatim copy of the pre-K3 per-command loop body that
// used to live inline in Run: it always calls Parse (which always computes the
// CRC16 slots), always calls luaRuntime.RunFunction even when no function is
// configured, and re-Parses every entry it returns. It is the "before" side of
// BenchmarkCommandPipeline and of the allocation tests; do not rework it.
func frozenOldProcess(e *entry.Entry, luaRuntime *filter.Runtime, w writer.Writer, statusPort int, logCount *status.EntryCount) {
	e.Parse()
	if statusPort != 0 {
		status.AddReadCount(e.CmdName)
	}
	atomic.AddUint64(&logCount.ReadCount, 1)

	if !filter.Filter(e) {
		shakelog.Debugf("skip command: %v", e)
		return
	}
	entries := luaRuntime.RunFunction(e)
	for _, theEntry := range entries {
		theEntry.Parse()
		w.Write(theEntry)
		if statusPort != 0 {
			status.AddWriteCount(theEntry.CmdName)
		}
		atomic.AddUint64(&logCount.WriteCount, 1)
	}
}

const benchRestorePayloadSize = 1024

// benchRestoreEntry is a representative RESTORE: one key, a 1KB RDB payload and
// the two trailing RESTORE options, which is what the RDB / scan readers hand
// to the worker for every key.
func benchRestoreEntry() *entry.Entry {
	payload := make([]byte, benchRestorePayloadSize)
	if _, err := rand.New(rand.NewSource(20261206)).Read(payload); err != nil {
		panic(err)
	}
	e := entry.NewEntry()
	e.Argv = []string{"RESTORE", "bench:key:0000001", "0", string(payload), "REPLACE", "ABSTTL"}
	return e
}

func withBenchConfig(b *testing.B) {
	saved := config.Opt
	config.Opt = config.Default()
	b.Cleanup(func() { config.Opt = saved })
}

// BenchmarkSkipCommandLog isolates the per-command "skip command" debug
// statement while debug logging is off (the default "info" level) on a
// representative 1KB RESTORE. The "before" side is the unguarded pre-K3
// statement that always ran.
func BenchmarkSkipCommandLog(b *testing.B) {
	withBenchConfig(b)
	prev := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.InfoLevel)
	b.Cleanup(func() { zerolog.SetGlobalLevel(prev) })

	e := benchRestoreEntry()

	b.Run("before_k3_unguarded", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			shakelog.Debugf("skip command: %v", e)
		}
	})

	b.Run("after_k3_guarded", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if shakelog.IsDebugEnabled() {
				shakelog.Debugf("skip command: %v", e)
			}
		}
	})
}

// BenchmarkCommandPipeline measures one command's worker path (parse, count,
// filter, write) for a 1KB RESTORE. The default configuration is a Codis /
// standalone target with no slot filter and no Lua function, i.e. the common
// codis-shake deployment and exactly the case K3 removes work from.
func BenchmarkCommandPipeline(b *testing.B) {
	withBenchConfig(b)
	standalone := &Spec{Mode: ModeSync, Target: Endpoint{Kind: EndpointStandalone}}
	cluster := &Spec{Mode: ModeSync, Target: Endpoint{Kind: EndpointCluster}}

	b.Run("before_k3_standalone", func(b *testing.B) {
		w := &countingWriter{}
		count := new(status.EntryCount)
		e := benchRestoreEntry()
		b.SetBytes(benchRestorePayloadSize)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			frozenOldProcess(e, nil, w, 0, count)
		}
	})

	b.Run("after_k3_standalone", func(b *testing.B) {
		w := &countingWriter{}
		p := newCommandPipeline(standalone, w, nil, 0, new(status.EntryCount))
		e := benchRestoreEntry()
		b.SetBytes(benchRestorePayloadSize)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			p.process(e)
		}
	})

	// A native Redis Cluster target still computes the slots, so this pair shows
	// how much of the win survives when routing needs them.
	b.Run("before_k3_cluster", func(b *testing.B) {
		w := &countingWriter{}
		count := new(status.EntryCount)
		e := benchRestoreEntry()
		b.SetBytes(benchRestorePayloadSize)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			frozenOldProcess(e, nil, w, 0, count)
		}
	})

	b.Run("after_k3_cluster", func(b *testing.B) {
		w := &countingWriter{}
		p := newCommandPipeline(cluster, w, nil, 0, new(status.EntryCount))
		e := benchRestoreEntry()
		b.SetBytes(benchRestorePayloadSize)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			p.process(e)
		}
	})
}
