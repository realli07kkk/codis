package status

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/CodisLabs/codis/pkg/shake/config"
)

type fakeReader struct{}

type fakeReaderStat struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

func (fakeReader) Status() interface{}    { return fakeReaderStat{Name: "src-1", Status: "syncing aof"} }
func (fakeReader) StatusString() string   { return "src-1" }
func (fakeReader) StatusConsistent() bool { return true }

type fakeWriter struct{}

type fakeWriterStat struct {
	Name              string `json:"name"`
	UnansweredEntries int64  `json:"unanswered_entries"`
}

func (fakeWriter) Status() interface{}    { return fakeWriterStat{Name: "dst-1"} }
func (fakeWriter) StatusString() string   { return "dst-1" }
func (fakeWriter) StatusConsistent() bool { return true }

// resetStatusState drops every counter and cached aggregate so a test starts
// from the state right after Init.
func resetStatusState() {
	for i := 0; i < fixedCmdCount; i++ {
		fixedReadCount[i].Store(0)
		fixedWriteCount[i].Store(0)
	}
	otherCmdCounters.Range(func(k, _ interface{}) bool {
		otherCmdCounters.Delete(k)
		return true
	})
	stateMu.Lock()
	theReader = nil
	theWriter = nil
	startTime = ""
	oneShot, extraKeys = false, 0
	totalOps = EntryCount{}
	stateMu.Unlock()
}

func TestFixedCmdTableIsComplete(t *testing.T) {
	if len(fixedCmdIndex) != fixedCmdCount {
		t.Fatalf("fixed command index has %d entries, want %d", len(fixedCmdIndex), fixedCmdCount)
	}
	for i, name := range fixedCmdNames {
		if name == "" {
			t.Fatalf("fixed command table slot %d is empty", i)
		}
		if idx, ok := fixedCmdIndex[name]; !ok || idx != i {
			t.Fatalf("command %q maps to %d (ok=%v), want %d", name, idx, ok, i)
		}
	}
}

// frozenLegacyStatus replays the pre-K1 counting path: one struct mutated in
// place, with a map entry created on first touch.
type frozenLegacyStatus struct {
	stat Stat
}

func newFrozenLegacyStatus(startTime string, consistent bool, reader, writer interface{}) *frozenLegacyStatus {
	l := &frozenLegacyStatus{}
	l.stat.Time = startTime
	l.stat.Consistent = consistent
	l.stat.PerCmdEntriesCount = make(map[string]EntryCount)
	l.stat.Reader = reader
	l.stat.Writer = writer
	return l
}

func (l *frozenLegacyStatus) addRead(cmd string) {
	cmdEntryCount, ok := l.stat.PerCmdEntriesCount[cmd]
	if !ok {
		cmdEntryCount = EntryCount{}
		l.stat.PerCmdEntriesCount[cmd] = cmdEntryCount
	}
	l.stat.TotalEntriesCount.ReadCount += 1
	cmdEntryCount.ReadCount += 1
	l.stat.PerCmdEntriesCount[cmd] = cmdEntryCount
}

func (l *frozenLegacyStatus) addWrite(cmd string) {
	cmdEntryCount, ok := l.stat.PerCmdEntriesCount[cmd]
	if !ok {
		cmdEntryCount = EntryCount{}
		l.stat.PerCmdEntriesCount[cmd] = cmdEntryCount
	}
	l.stat.TotalEntriesCount.WriteCount += 1
	cmdEntryCount.WriteCount += 1
	l.stat.PerCmdEntriesCount[cmd] = cmdEntryCount
}

// legacyStatusDocument is the JSON the pre-K1 implementation served for this
// command mix. The new implementation must reproduce it byte for byte.
const legacyStatusDocument = `{"start_time":"2024-05-06 07:08:09","consistent":true,"total_entries_count":{"read_count":8,"read_ops":0,"write_count":5,"write_ops":0},"per_cmd_entries_count":{"CUSTOM-CMD":{"read_count":1,"read_ops":0,"write_count":0,"write_ops":0},"DEL":{"read_count":1,"read_ops":0,"write_count":0,"write_ops":0},"GET":{"read_count":1,"read_ops":0,"write_count":0,"write_ops":0},"HGET":{"read_count":1,"read_ops":0,"write_count":0,"write_ops":0},"HSET":{"read_count":1,"read_ops":0,"write_count":1,"write_ops":0},"PING":{"read_count":0,"read_ops":0,"write_count":1,"write_ops":0},"RESTORE":{"read_count":1,"read_ops":0,"write_count":2,"write_ops":0},"SET":{"read_count":1,"read_ops":0,"write_count":1,"write_ops":0},"UNKNOWN-CMD":{"read_count":1,"read_ops":0,"write_count":0,"write_ops":0}},"reader":{"name":"src-1","status":"syncing aof"},"writer":{"name":"dst-1","unanswered_entries":0}}`

func TestStatusJSONMatchesLegacy(t *testing.T) {
	const startedAt = "2024-05-06 07:08:09"

	resetStatusState()
	stateMu.Lock()
	startTime = startedAt
	theReader = fakeReader{}
	theWriter = fakeWriter{}
	stateMu.Unlock()

	legacy := newFrozenLegacyStatus(startedAt, true, fakeReader{}.Status(), fakeWriter{}.Status())

	// A representative mix: common commands, a read-only command, a write-only
	// command, and two names outside the fixed table.
	steps := []struct {
		read  []string
		write []string
	}{
		{read: []string{"SET", "GET"}, write: []string{"SET", "RESTORE"}},
		{read: []string{"HSET", "HGET", "RESTORE"}, write: []string{"HSET", "PING"}},
		{read: []string{"DEL", "UNKNOWN-CMD", "CUSTOM-CMD"}, write: []string{"RESTORE"}},
	}
	for _, step := range steps {
		for _, cmd := range step.read {
			AddReadCount(cmd)
			legacy.addRead(cmd)
		}
		for _, cmd := range step.write {
			AddWriteCount(cmd)
			legacy.addWrite(cmd)
		}
	}

	got, err := json.Marshal(buildStat())
	if err != nil {
		t.Fatalf("marshal new status: %v", err)
	}
	want, err := json.Marshal(&legacy.stat)
	if err != nil {
		t.Fatalf("marshal legacy status: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("status document changed\n got: %s\nwant: %s", got, want)
	}
	if string(got) != legacyStatusDocument {
		t.Fatalf("status document drifted from the recorded golden\n got: %s\nwant: %s", got, legacyStatusDocument)
	}
}

func TestCountersExactUnderConcurrency(t *testing.T) {
	resetStatusState()

	const (
		goroutines = 32
		iterations = 500
	)
	expected := make(map[string]EntryCount)
	inc := func(cmd string, read bool) {
		c := expected[cmd]
		if read {
			c.ReadCount++
		} else {
			c.WriteCount++
		}
		expected[cmd] = c
	}

	var wg sync.WaitGroup
	wg.Add(goroutines)
	for g := 0; g < goroutines; g++ {
		go func(g int) {
			defer wg.Done()
			perGoroutine := fmt.Sprintf("UNKNOWN-%d", g)
			for i := 0; i < iterations; i++ {
				AddReadCount("SET")
				AddWriteCount("SET")
				AddReadCount("HSET")
				AddWriteCount("RESTORE")
				AddReadCount("UNKNOWN-A")
				AddWriteCount("UNKNOWN-B")
				AddReadCount(perGoroutine)
			}
		}(g)
	}
	wg.Wait()

	// Build the expected per-command map from the same mix.
	for g := 0; g < goroutines; g++ {
		perGoroutine := fmt.Sprintf("UNKNOWN-%d", g)
		for i := 0; i < iterations; i++ {
			inc("SET", true)
			inc("SET", false)
			inc("HSET", true)
			inc("RESTORE", false)
			inc("UNKNOWN-A", true)
			inc("UNKNOWN-B", false)
			inc(perGoroutine, true)
		}
	}

	stat := buildStat()
	if got := stat.TotalEntriesCount.ReadCount; got != uint64(goroutines*iterations*4) {
		t.Fatalf("total read count = %d, want %d", got, goroutines*iterations*4)
	}
	if got := stat.TotalEntriesCount.WriteCount; got != uint64(goroutines*iterations*3) {
		t.Fatalf("total write count = %d, want %d", got, goroutines*iterations*3)
	}
	if !reflect.DeepEqual(stat.PerCmdEntriesCount, expected) {
		t.Fatalf("per command counts mismatch\n got: %+v\nwant: %+v", stat.PerCmdEntriesCount, expected)
	}
}

func TestOPSAggregationSemantics(t *testing.T) {
	resetStatusState()

	for i := 0; i < 100; i++ {
		AddReadCount("SET")
		AddWriteCount("SET")
	}

	// The live counts are visible before the ticker runs, like the legacy stat.
	if stat := buildStat(); stat.TotalEntriesCount.ReadCount != 100 || stat.TotalEntriesCount.WriteCount != 100 {
		t.Fatalf("counts before tick = %+v, want both 100", stat.TotalEntriesCount)
	}

	// First tick only establishes the interval baseline: EntryCount.UpdateOPS
	// keeps last{Read,Write}Count at zero until the second call, so ops stay 0.
	tick()
	if stat := buildStat(); stat.TotalEntriesCount.ReadOps != 0 || stat.TotalEntriesCount.WriteOps != 0 {
		t.Fatalf("first tick produced ops %+v, want 0", stat.TotalEntriesCount)
	}

	for i := 0; i < 50; i++ {
		AddReadCount("SET")
	}
	// Second tick divides the counts accumulated so far by the elapsed interval
	// (the exact value depends on wall-clock time, only the sign is asserted).
	tick()
	if stat := buildStat(); stat.TotalEntriesCount.ReadOps <= 0 || stat.TotalEntriesCount.WriteOps <= 0 {
		t.Fatalf("second tick produced ops %+v, want both positive", stat.TotalEntriesCount)
	}
	if stat := buildStat(); stat.TotalEntriesCount.ReadCount != 150 || stat.TotalEntriesCount.WriteCount != 100 {
		t.Fatalf("counts after tick = %+v, want 150/100", stat.TotalEntriesCount)
	}

	// No new counts since the last tick: the delta must be exactly zero.
	tick()
	if stat := buildStat(); stat.TotalEntriesCount.ReadOps != 0 || stat.TotalEntriesCount.WriteOps != 0 {
		t.Fatalf("idle tick produced ops %+v, want 0", stat.TotalEntriesCount)
	}
}

func TestHotPathHasNoAllocations(t *testing.T) {
	resetStatusState()
	AddReadCount("UNKNOWN-CMD") // seed the sync.Map so the measured path only loads

	cases := []struct {
		name string
		fn   func()
	}{
		{"AddReadCount/fixed", func() { AddReadCount("SET") }},
		{"AddWriteCount/fixed", func() { AddWriteCount("RESTORE") }},
		{"AddReadCount/unknown", func() { AddReadCount("UNKNOWN-CMD") }},
		{"AddWriteCount/unknown", func() { AddWriteCount("UNKNOWN-CMD") }},
	}
	for _, c := range cases {
		if allocs := testing.AllocsPerRun(1000, c.fn); allocs != 0 {
			t.Errorf("%s allocates %v per call, want 0", c.name, allocs)
		}
	}
}

func TestHandlerServesStatusDocument(t *testing.T) {
	resetStatusState()
	stateMu.Lock()
	startTime = "2024-05-06 07:08:09"
	theReader = fakeReader{}
	theWriter = fakeWriter{}
	stateMu.Unlock()

	AddReadCount("SET")
	AddReadCount("UNKNOWN-CMD")
	AddWriteCount("SET")

	want, err := json.Marshal(buildStat())
	if err != nil {
		t.Fatalf("marshal expected status: %v", err)
	}

	recorder := httptest.NewRecorder()
	Handler(recorder, httptest.NewRequest(http.MethodGet, "/", nil))

	if got := recorder.Header().Get("Content-Type"); got != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", got)
	}
	if recorder.Code != http.StatusOK {
		t.Fatalf("status code = %d, want 200", recorder.Code)
	}
	if got := recorder.Body.String(); got != string(want) {
		t.Fatalf("served document mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestConcurrentHandlerTickerAndCounters(t *testing.T) {
	resetStatusState()
	stateMu.Lock()
	theReader = fakeReader{}
	theWriter = fakeWriter{}
	stateMu.Unlock()

	const writers, iterations = 4, 2000
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		var inner sync.WaitGroup
		inner.Add(writers)
		for w := 0; w < writers; w++ {
			go func() {
				defer inner.Done()
				for i := 0; i < iterations; i++ {
					AddReadCount("SET")
					AddWriteCount("RESTORE")
					AddReadCount("UNKNOWN-CMD")
				}
			}()
		}
		inner.Wait()
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			tick()
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = buildStat()
			recorder := httptest.NewRecorder()
			Handler(recorder, httptest.NewRequest(http.MethodGet, "/", nil))
			if !json.Valid(recorder.Body.Bytes()) {
				t.Errorf("handler served invalid JSON: %s", recorder.Body.String())
				return
			}
		}
	}()
	wg.Wait()

	stat := buildStat()
	if stat.TotalEntriesCount.ReadCount != 2*writers*iterations {
		t.Fatalf("read count = %d, want %d", stat.TotalEntriesCount.ReadCount, 2*writers*iterations)
	}
	if stat.TotalEntriesCount.WriteCount != uint64(writers*iterations) {
		t.Fatalf("write count = %d, want %d", stat.TotalEntriesCount.WriteCount, writers*iterations)
	}
}

func TestInitReadsLiveReaderWriterStatus(t *testing.T) {
	if port := config.Opt.Advanced.StatusPort; port != 0 {
		t.Skipf("status port %d configured, refusing to bind it in a unit test", port)
	}

	resetStatusState()
	prevInterval := tickInterval
	tickInterval = time.Hour // keep the background ticker out of the assertions
	t.Cleanup(func() { tickInterval = prevInterval })

	Init(fakeReader{}, fakeWriter{})

	stat := buildStat()
	if stat.Time == "" {
		t.Fatal("Init did not set start_time")
	}
	if !reflect.DeepEqual(stat.Reader, fakeReader{}.Status()) || !reflect.DeepEqual(stat.Writer, fakeWriter{}.Status()) {
		t.Fatalf("missing live reader/writer before first tick: %+v / %+v", stat.Reader, stat.Writer)
	}
	if !stat.Consistent {
		t.Fatal("consistent is evaluated live from the Statusable objects")
	}

	tick()

	stat = buildStat()
	if !reflect.DeepEqual(stat.Reader, fakeReader{}.Status()) {
		t.Fatalf("live reader = %+v, want %+v", stat.Reader, fakeReader{}.Status())
	}
	if !reflect.DeepEqual(stat.Writer, fakeWriter{}.Status()) {
		t.Fatalf("live writer = %+v, want %+v", stat.Writer, fakeWriter{}.Status())
	}

	stateMu.Lock()
	oneShot = true
	stateMu.Unlock()
	if stat := Snapshot(); stat.Consistent || stat.Completed {
		t.Fatal("live one-shot status cannot prove staging and replay are complete")
	}
}
