package reader

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// collectUntilAOF drains ch until the incremental SET of testAOF arrives, which
// is the first command of the AOF phase.
func collectUntilAOF(t *testing.T, ch <-chan *entry.Entry) []*entry.Entry {
	t.Helper()
	var got []*entry.Entry
	deadline := time.After(60 * time.Second)
	for {
		select {
		case e, ok := <-ch:
			if !ok {
				t.Fatal("reader stopped before the AOF phase")
			}
			got = append(got, e)
			if len(e.Argv) == 3 && strings.EqualFold(e.Argv[0], "set") && e.Argv[1] == "after:1" {
				return got
			}
		case <-deadline:
			t.Fatalf("timed out waiting for the AOF entry (got %d entries)", len(got))
		}
	}
}

// TestSyncReaderEmitsRDBToAOFBarrier pins the K5 phase marker: the sync reader
// must hand the writer an explicit barrier between the last snapshot command and
// the first incremental command.
func TestSyncReaderEmitsRDBToAOFBarrier(t *testing.T) {
	useShakeConfig(t, nil)
	t.Chdir(t.TempDir())

	data := buildTestRDB(t, 10, 64)
	src := startFakeSource(t, &fakeSource{rdb: data, aof: []byte(testAOF), offset: 1000})

	ctx, cancel := context.WithCancel(context.Background())
	r := NewSyncStandaloneReader(ctx, &SyncReaderOptions{
		Address: src.addr(),
		SyncRdb: true,
		SyncAof: true,
	}).(*syncStandaloneReader)
	ch := r.StartRead(ctx)[0]

	got := collectUntilAOF(t, ch)
	cancel()
	for range chanWithTimeout(t, ch, 30*time.Second) {
	}
	time.Sleep(250 * time.Millisecond)

	barrierIdx := -1
	for i, e := range got {
		if !e.Barrier {
			continue
		}
		if barrierIdx != -1 {
			t.Fatalf("more than one barrier entry: %d and %d", barrierIdx, i)
		}
		if len(e.Argv) == 0 || e.CmdName == "" {
			t.Fatalf("barrier entry has no parseable argv: %+v", e)
		}
		barrierIdx = i
	}
	if barrierIdx < 0 {
		t.Fatal("the reader did not emit an RDB -> AOF barrier entry")
	}
	if barrierIdx == 0 {
		t.Fatal("the barrier came before every snapshot entry")
	}
	next := got[barrierIdx+1]
	// The marker stays in the phase's active database, so a database-scoped
	// filter treats it exactly like the incremental command that follows it.
	if got[barrierIdx].DbId != next.DbId {
		t.Fatalf("barrier db = %d, want the AOF phase db %d",
			got[barrierIdx].DbId, next.DbId)
	}
	if len(next.Argv) != 3 || !strings.EqualFold(next.Argv[0], "set") || next.Argv[1] != "after:1" {
		t.Fatalf("the first AOF entry must directly follow the barrier, got %v", next.Argv)
	}
	for _, e := range got[:barrierIdx] {
		if e.Barrier {
			t.Fatal("unreachable: earlier barrier")
		}
		if len(e.Argv) == 3 && strings.EqualFold(e.Argv[0], "set") && e.Argv[1] == "after:1" {
			t.Fatal("the incremental command arrived before the barrier")
		}
	}
}

// TestSyncReaderNoBarrierWithoutRDBPhase verifies the marker is only emitted
// when there is a snapshot to order against.
func TestSyncReaderNoBarrierWithoutRDBPhase(t *testing.T) {
	useShakeConfig(t, nil)
	t.Chdir(t.TempDir())

	data := buildTestRDB(t, 2, 64)
	src := startFakeSource(t, &fakeSource{rdb: data, aof: []byte(testAOF), offset: 1000})

	ctx, cancel := context.WithCancel(context.Background())
	r := NewSyncStandaloneReader(ctx, &SyncReaderOptions{
		Address: src.addr(),
		SyncRdb: false,
		SyncAof: true,
	}).(*syncStandaloneReader)
	ch := r.StartRead(ctx)[0]

	got := collectUntilAOF(t, ch)
	cancel()
	for range chanWithTimeout(t, ch, 30*time.Second) {
	}
	time.Sleep(250 * time.Millisecond)

	for i, e := range got {
		if e.Barrier {
			t.Fatalf("entry %d is a barrier but sync_rdb is disabled", i)
		}
		if strings.EqualFold(e.CmdName, "RESTORE") {
			t.Fatalf("entry %d is a RESTORE but sync_rdb is disabled", i)
		}
	}
}
