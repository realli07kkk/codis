package writer

import (
	"testing"

	"github.com/rs/zerolog"

	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/log"
)

// Frozen copies of the pre-K3 hot-path logging statements. They are kept here
// (not in the production file) so the benchmark can measure "before" against
// the exact code that was removed. Do not change them: they are the baseline.
func debugSendCmdUnchecked(name string, e *entry.Entry) {
	log.Debugf("[%s] send cmd. cmd=[%s]", name, e.String())
}

func debugReceiveReplyUnchecked(name string, reply interface{}, e *entry.Entry) {
	log.Debugf("[%s] receive reply. reply=[%v], cmd=[%s]", name, reply, e.String())
}

// frozenDebugLines runs the two per-command debug statements as they were
// before K3: both format e.String() unconditionally.
func frozenDebugLines(name string, e *entry.Entry) {
	debugSendCmdUnchecked(name, e)
	debugReceiveReplyUnchecked(name, "OK", e)
}

// guardedDebugLines runs the same two statements through the K3 guard.
func guardedDebugLines(name string, e *entry.Entry) {
	debugSendCmd(name, e)
	debugReceiveReply(name, "OK", e)
}

func setBenchLevel(b *testing.B, level zerolog.Level) {
	prev := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(level)
	b.Cleanup(func() { zerolog.SetGlobalLevel(prev) })
}

const (
	benchWriterName          = "writer_127.0.0.1_6379"
	benchRestorePayloadBytes = 1024
)

// BenchmarkRestoreDebugLog measures the two per-command debug statements for a
// representative RESTORE command with debug logging disabled (the default
// "info" configuration).
func BenchmarkRestoreDebugLog(b *testing.B) {
	setBenchLevel(b, zerolog.InfoLevel)
	e := restoreEntry(benchRestorePayloadBytes)

	b.Run("before_unconditional_string", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			frozenDebugLines(benchWriterName, e)
		}
	})
	b.Run("after_guarded", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			guardedDebugLines(benchWriterName, e)
		}
	})
}

// BenchmarkRestoreWritePath measures one command's write-path work: serialize
// the RESTORE and emit the debug lines. The serialization cost is identical on
// both sides (zero-copy serialization is K4, out of scope); the difference is
// the removed e.String() work.
func BenchmarkRestoreWritePath(b *testing.B) {
	setBenchLevel(b, zerolog.InfoLevel)
	e := restoreEntry(benchRestorePayloadBytes)

	b.Run("before_unconditional_string", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = e.Serialize()
			frozenDebugLines(benchWriterName, e)
		}
	})
	b.Run("after_guarded", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = e.Serialize()
			guardedDebugLines(benchWriterName, e)
		}
	})
}
