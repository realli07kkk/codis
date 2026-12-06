package writer

import (
	"fmt"
	"strings"
	"testing"

	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// ---------------------------------------------------------------------------
// P0: the serialized size must never be written back on the shared Entry
// ---------------------------------------------------------------------------

// TestWriterLargePayloadMidFlush drives a payload larger than the 256KiB
// connection buffer through the zero-copy WriteTo path. The bufio.Writer cannot
// hold it, so it flushes in the middle of WriteTo, i.e. the target can observe
// the entry while the lane is still writing it. Pre-fix, WriteTo then
// re-assigned e.SerializedSize after the entry had already been published to
// the reply goroutine (and, for a key-less broadcast, to every other shard
// lane), which is the data race this test pins: run it with -race and check
// that the writer leaves the field alone.
func TestWriterLargePayloadMidFlush(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	// 300KiB > DefaultRedisBufferSize (256KiB), so the write cannot be buffered
	// whole and a mid-way flush is guaranteed.
	payload := strings.Repeat("p", 300*1024)
	w := newK5Writer(t, target.addr(), 1, nil)
	e := k5Cmd(0, "RESTORE", "big:key", "0", payload, "REPLACE")
	w.Write(e)
	w.close()

	got, ok := target.value(0, "big:key")
	if !ok {
		t.Fatal("the large RESTORE never reached the target")
	}
	if got != payload {
		t.Fatalf("target value is %d bytes, want %d (wire bytes were corrupted)", len(got), len(payload))
	}
	// The size must never be written back onto the entry: a key-less entry is
	// the same pointer in every target shard, so the pre-fix write-back raced
	// with the reply goroutines (and with the other shards' lanes).
	if e.SerializedSize != 0 {
		t.Fatalf("the writer wrote SerializedSize = %d on the entry; the size must travel in the reply slot only", e.SerializedSize)
	}
	if !w.StatusConsistent() {
		t.Fatalf("replies were not consumed: %+v", w.Status())
	}
}

// ---------------------------------------------------------------------------
// P1: the keep-alive PING must reach every lane
// ---------------------------------------------------------------------------

// TestKeepAliveRoundRobinReachesEveryLane drives several keep-alive ticks
// through a four-lane writer, interleaved with real data, and checks that every
// lane connection received at least one keep-alive PING. Routing the keep-alive
// to lanes[0] only left three of the four connections idle, so a target
// timeout / idle proxy closed them and the next write on such a lane failed
// with EOF (log.Panicf -> worker exit).
func TestKeepAliveRoundRobinReachesEveryLane(t *testing.T) {
	initLogForTest(t, "warn")
	target := newK5Target(t)

	const (
		parallel = 4
		ticks    = 8 // two complete rounds over the four lanes
	)
	w := newK5Writer(t, target.addr(), parallel, nil)

	// One key per lane, so the ordering check below covers every lane.
	keys := make([]string, parallel)
	for lane := range keys {
		keys[lane] = k5KeyForLane(lane, parallel, "ka")
	}

	for tick := 0; tick < ticks; tick++ {
		for lane, key := range keys {
			w.Write(k5Cmd(0, "SET", key, fmt.Sprintf("v%02d-%d", tick, lane)))
		}
		w.Write(entry.NewKeepAliveEntry())
	}
	w.close()

	events, _ := target.snapshot()

	// Every connection sends exactly one handshake PING, so a connection with
	// more than one PING received at least one keep-alive.
	pings := map[int]int{}
	for _, e := range events {
		if len(e.argv) > 0 && strings.EqualFold(e.argv[0], "PING") {
			pings[e.conn]++
		}
	}
	if len(pings) != parallel {
		t.Fatalf("%d connections sent a PING, want %d lanes", len(pings), parallel)
	}
	total := 0
	for conn, n := range pings {
		total += n
		if n < 2 {
			t.Fatalf("connection %d received %d PING(s), want the handshake plus at least one keep-alive: lanes[1..] starve when the keep-alive is not round-robined (per conn: %v)",
				conn, n, pings)
		}
	}
	// Round robin over four lanes: each keep-alive goes to exactly one lane.
	if want := parallel + ticks; total != want {
		t.Fatalf("%d PINGs reached the target, want %d (%d handshake + %d keep-alive): the keep-alive must not be duplicated or dropped",
			total, want, parallel, ticks)
	}

	// Ordering is untouched: every key's values are applied in tick order, i.e.
	// the keep-alives did not reorder the lane's data.
	got := map[string][]string{}
	for _, e := range events {
		if strings.EqualFold(e.argv[0], "SET") && len(e.argv) > 2 {
			got[e.argv[1]] = append(got[e.argv[1]], e.argv[2])
		}
	}
	for lane, key := range keys {
		want := make([]string, ticks)
		for tick := 0; tick < ticks; tick++ {
			want[tick] = fmt.Sprintf("v%02d-%d", tick, lane)
		}
		if fmt.Sprint(got[key]) != fmt.Sprint(want) {
			t.Fatalf("key %q (lane %d) applied %v, want %v: the keep-alive reordered data",
				key, lane, got[key], want)
		}
	}
	t.Logf("keep-alive PINGs per lane connection: %v", pings)
}
