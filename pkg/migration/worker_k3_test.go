package migration

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/rs/zerolog"

	"github.com/CodisLabs/codis/pkg/shake/commands"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/filter"
	shakelog "github.com/CodisLabs/codis/pkg/shake/log"
	"github.com/CodisLabs/codis/pkg/shake/status"
	"github.com/CodisLabs/codis/pkg/shake/writer"
)

// countingWriter records the last entry it was handed without allocating, so
// the allocation measurements below see only the pipeline's own work.
type countingWriter struct {
	writes int64
	last   *entry.Entry
}

func (w *countingWriter) Write(e *entry.Entry) {
	w.last = e
	atomic.AddInt64(&w.writes, 1)
}

func (w *countingWriter) StartWrite(ctx context.Context) chan *entry.Entry { return nil }
func (w *countingWriter) Close()                                           {}
func (w *countingWriter) Status() interface{}                              { return nil }
func (w *countingWriter) StatusString() string                             { return "" }
func (w *countingWriter) StatusConsistent() bool                           { return true }

// withDefaultConfig installs the RedisShake defaults for one test and restores
// whatever the surrounding tests had (Run replaces config.Opt from the spec).
func withDefaultConfig(t *testing.T) {
	t.Helper()
	saved := config.Opt
	config.Opt = config.Default()
	t.Cleanup(func() { config.Opt = saved })
}

// frozenUnguardedSkip is the pre-K3 skip statement: Debugf without the
// IsDebugEnabled guard. Frozen here as the "before" baseline of the allocation
// test; do not rework it.
func frozenUnguardedSkip(e *entry.Entry, w writer.Writer) {
	if !filter.Filter(e) {
		shakelog.Debugf("skip command: %v", e)
		return
	}
	w.Write(e)
}

type slotTargetCase struct {
	name   string
	target string
	config func(f *config.FilterOptions)
}

func slotTargetCases() []slotTargetCase {
	return []slotTargetCase{
		{
			name:   "native cluster",
			target: EndpointCluster,
		},
		{
			name:   "block_slot on a standalone target",
			target: EndpointStandalone,
			config: func(f *config.FilterOptions) { f.BlockSlot = []string{"0-99"} },
		},
		{
			name:   "allow_slot on a codis static target",
			target: EndpointStatic,
			config: func(f *config.FilterOptions) { f.AllowSlot = []string{"0-99"} },
		},
		{
			name:   "lua function on a standalone target",
			target: EndpointStandalone,
			config: func(f *config.FilterOptions) { f.Function = "shake.call(DB, ARGV)" },
		},
	}
}

// TestNeedsSlots pins the approved K3 rule: slots are computed for a native
// cluster target, for configured slot filters and for a configured Lua
// function; every other combination (Codis static / standalone, no filters, no
// function) may skip them.
//
// The design doc's literal wording ("only when the target is a native Redis
// Cluster") is a defect: filter_slot.go would fail open and a Lua function would
// see an empty SLOTS table, so both conditions are part of the rule.
func TestNeedsSlots(t *testing.T) {
	for _, tc := range slotTargetCases() {
		t.Run(tc.name, func(t *testing.T) {
			withDefaultConfig(t)
			if tc.config != nil {
				tc.config(&config.Opt.Filter)
			}
			if got := needsSlots(&Spec{Target: Endpoint{Kind: tc.target}}); !got {
				t.Fatalf("needsSlots(%s) = false, want true", tc.target)
			}
		})
	}

	for _, tc := range []struct {
		name   string
		target string
	}{
		{"standalone plain", EndpointStandalone},
		{"codis static plain", EndpointStatic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withDefaultConfig(t)
			if got := needsSlots(&Spec{Target: Endpoint{Kind: tc.target}}); got {
				t.Fatalf("needsSlots(%s) = true, want false", tc.target)
			}
		})
	}
}

// TestPipelineComputesSlotsForEachCondition checks that the entries handed to
// the writer carry exactly the slots the pre-change code computed (Parse) for
// every one of the three approved-rule conditions, whatever the target kind.
func TestPipelineComputesSlotsForEachCondition(t *testing.T) {
	argv := []string{"RESTORE", "slot:key:1", "0", "payload", "REPLACE", "ABSTTL"}

	reference := entry.NewEntry()
	reference.Argv = argv
	reference.Parse() // pre-change: slots were always computed

	for _, tc := range slotTargetCases() {
		t.Run(tc.name, func(t *testing.T) {
			withDefaultConfig(t)
			if tc.config != nil {
				tc.config(&config.Opt.Filter)
			}
			w := &countingWriter{}
			p := newCommandPipeline(&Spec{Target: Endpoint{Kind: tc.target}}, w, nil, 0, new(status.EntryCount))
			e := entry.NewEntry()
			e.Argv = argv
			p.process(e)

			if w.writes != 1 || w.last != e {
				t.Fatalf("writes = %d (same entry: %v), want the original entry written once", w.writes, w.last == e)
			}
			if len(e.Slots) == 0 {
				t.Fatal("Slots are empty, want them computed for this configuration")
			}
			if !slices.Equal(e.Slots, reference.Slots) {
				t.Fatalf("Slots = %v, want the pre-change values %v", e.Slots, reference.Slots)
			}
			if !slices.Equal(e.Slots, commands.CalcSlots(e.Keys)) {
				t.Fatalf("Slots = %v, want commands.CalcSlots(%v)", e.Slots, e.Keys)
			}
			// The native cluster writer routes on exactly these two invariants.
			if len(e.Slots) != len(e.Keys) || e.Slots[0] < 0 || e.Slots[0] >= writer.KeySlots {
				t.Fatalf("Slots = %v for keys %v, want one in-range slot per key", e.Slots, e.Keys)
			}
		})
	}
}

// TestPipelineSkipsSlotsForCodisTarget is the "none of the three conditions"
// case: a Codis/standalone target without slot filters and without a Lua
// function keeps Slots empty, and no consumer behaves differently.
func TestPipelineSkipsSlotsForCodisTarget(t *testing.T) {
	withDefaultConfig(t)

	argv := []string{"MSET", "{tag}.a", "1", "{tag}.b", "2"}
	w := &countingWriter{}
	p := newCommandPipeline(&Spec{Target: Endpoint{Kind: EndpointStatic}}, w, nil, 0, new(status.EntryCount))
	e := entry.NewEntry()
	e.Argv = argv
	p.process(e)
	if w.writes != 1 || w.last != e {
		t.Fatalf("writes = %d (same entry: %v), want the original entry written once", w.writes, w.last == e)
	}
	if len(e.Slots) != 0 {
		t.Fatalf("Slots = %v, want them skipped", e.Slots)
	}

	// Everything except Slots must match the pre-change Parse exactly.
	reference := entry.NewEntry()
	reference.Argv = argv
	reference.Parse()
	if e.CmdName != reference.CmdName || e.Group != reference.Group {
		t.Fatalf("cmd/group = %q/%q, want %q/%q", e.CmdName, e.Group, reference.CmdName, reference.Group)
	}
	if !slices.Equal(e.Keys, reference.Keys) || !slices.Equal(e.KeyIndexes, reference.KeyIndexes) {
		t.Fatalf("keys/indexes = %v/%v, want %v/%v", e.Keys, e.KeyIndexes, reference.Keys, reference.KeyIndexes)
	}

	// No slot filter is configured, so the filter never reads Slots: same verdict.
	if got, want := filter.Filter(e), filter.Filter(reference); got != want {
		t.Fatalf("filter decision %v without slots, %v with slots", got, want)
	}

	// The Codis static writer routes on CodisSlot(key), not on Slots: both
	// entries must land in the same single shard.
	shards := twoShards()
	var recorders []*recorderWriter
	sw, err := newStaticClusterWriter(nil, shards, func(opts *writer.RedisWriterOptions) writer.Writer {
		r := &recorderWriter{addr: opts.Address}
		recorders = append(recorders, r)
		return r
	})
	if err != nil {
		t.Fatal(err)
	}
	sw.Write(e)
	sw.Write(reference)
	want := sw.Shard("{tag}.a")
	for i, r := range recorders {
		if got := r.count(); (i == want) != (got == 2) {
			t.Fatalf("shard %d received %d entries, want both entries on shard %d", i, got, want)
		}
	}
}

// TestPipelineSkipsLuaWhenFunctionEmpty is K3 requirement 1: with no Lua
// function configured the transform stage is nil, so RunFunction is never
// called and the entry is not parsed a second time.
func TestPipelineSkipsLuaWhenFunctionEmpty(t *testing.T) {
	withDefaultConfig(t)
	if config.Opt.Filter.Function != "" {
		t.Fatal("test setup: filter.function must be empty")
	}

	w := &countingWriter{}
	p := newCommandPipeline(&Spec{Target: Endpoint{Kind: EndpointStandalone}}, w, nil, 0, new(status.EntryCount))
	if p.transform != nil {
		t.Fatalf("transform = %T, want nil when no function is configured", p.transform)
	}

	e := entry.NewEntry()
	e.Argv = []string{"SET", "k", "v"}
	p.process(e)
	if w.writes != 1 || w.last != e {
		t.Fatalf("writes = %d (same entry: %v), want the original entry written once", w.writes, w.last == e)
	}
	if e.CmdName != "SET" || !slices.Equal(e.Keys, []string{"k"}) {
		t.Fatalf("entry metadata = %q/%v, want SET/[k]", e.CmdName, e.Keys)
	}
}

// TestPipelineParsesOncePerCommand proves the removed duplicate Parse by
// allocation: the pipeline must cost exactly what one metadata parse + filter +
// write costs, and strictly less than the frozen pre-K3 body that parsed twice.
func TestPipelineParsesOncePerCommand(t *testing.T) {
	withDefaultConfig(t)
	spec := &Spec{Target: Endpoint{Kind: EndpointStandalone}}
	w := &countingWriter{}
	p := newCommandPipeline(spec, w, nil, 0, new(status.EntryCount))
	newEntry := func() *entry.Entry {
		e := entry.NewEntry()
		e.Argv = []string{"SET", "bench:key", "value"}
		return e
	}

	singleParse := testing.AllocsPerRun(1000, func() {
		e := newEntry()
		e.ParseWithoutSlots()
		filter.Filter(e)
		w.Write(e)
	})
	got := testing.AllocsPerRun(1000, func() {
		p.process(newEntry())
	})
	if got != singleParse {
		t.Fatalf("process allocates %.1f times per command, one metadata parse + filter + write allocates %.1f: the entry must be parsed exactly once", got, singleParse)
	}

	count := new(status.EntryCount)
	frozen := testing.AllocsPerRun(1000, func() {
		frozenOldProcess(newEntry(), nil, w, 0, count)
	})
	if frozen <= got {
		t.Fatalf("frozen pre-K3 path allocates %.1f times per command, want more than the %.1f of the new path", frozen, got)
	}
	t.Logf("allocs per command: before=%.1f after=%.1f", frozen, got)
}

// TestLuaFunctionSeesSlots checks the third condition end to end: a configured
// Lua function reads a non-empty SLOTS global. With slots skipped the same
// script would see an empty table, which is why the worker computes them.
func TestLuaFunctionSeesSlots(t *testing.T) {
	withDefaultConfig(t)
	const script = `if #SLOTS > 0 then shake.call(DB, ARGV) else shake.call(DB, {"NO_SLOTS"}) end`
	config.Opt.Filter.Function = script
	rt := filter.NewFunctionFilter(script)

	w := &countingWriter{}
	p := newCommandPipeline(&Spec{Target: Endpoint{Kind: EndpointStandalone}}, w, rt, 0, new(status.EntryCount))
	if p.transform == nil {
		t.Fatal("transform = nil, want the configured Lua function")
	}

	argv := []string{"SET", "slot:key:1", "v"}
	e := entry.NewEntry()
	e.Argv = argv
	p.process(e)
	if w.last == nil {
		t.Fatal("nothing written")
	}
	if w.last == e {
		t.Fatal("Lua output entry was written as-is, want the entry built by shake.call")
	}
	if !slices.Equal(w.last.Argv, argv) {
		t.Fatalf("Lua function wrote %v, want the ARGV branch %v (it saw an empty SLOTS table)", w.last.Argv, argv)
	}
	if w.last.CmdName != "SET" || !slices.Equal(w.last.Keys, []string{"slot:key:1"}) {
		t.Fatalf("Lua output was not parsed: cmd=%q keys=%v", w.last.CmdName, w.last.Keys)
	}

	// Control: the same script with slots skipped takes the other branch, which
	// proves the assertion above really observes the SLOTS global.
	control := &countingWriter{}
	skipped := &commandPipeline{w: control, transform: rt, logCount: new(status.EntryCount)}
	e2 := entry.NewEntry()
	e2.Argv = argv
	skipped.process(e2)
	if !slices.Equal(control.last.Argv, []string{"NO_SLOTS"}) {
		t.Fatalf("script without slots wrote %v, want [NO_SLOTS]", control.last.Argv)
	}
}

// TestLuaFunctionBehaviourUnchanged compares the whole Lua stage against the
// frozen pre-K3 body for the scripts codis-shake ships with: identical entries
// (argv, command name, keys, slots and order) must be written either way.
func TestLuaFunctionBehaviourUnchanged(t *testing.T) {
	for _, script := range []string{
		`shake.call(DB, ARGV)`,
		`for i = 1, #ARGV do if ARGV[i] == "drop" then return end end shake.call(DB, ARGV)`,
		`if #SLOTS > 0 then shake.call(DB, ARGV) else shake.call(DB, {"NO_SLOTS"}) end shake.call(DB, {"TRAILER"})`,
	} {
		t.Run(script, func(t *testing.T) {
			withDefaultConfig(t)
			config.Opt.Filter.Function = script
			rt := filter.NewFunctionFilter(script)

			for _, argv := range [][]string{
				{"SET", "user:1", "v"},
				{"MSET", "{tag}.a", "1", "{tag}.b", "2"},
				{"RESTORE", "k\x00\xff", "0", "payload", "REPLACE"},
				{"PING"},
			} {
				before := &recorderWriter{}
				old := entryFactory(argv)
				frozenOldProcess(old, rt, before, 0, new(status.EntryCount))

				after := &recorderWriter{}
				p := newCommandPipeline(&Spec{Target: Endpoint{Kind: EndpointStatic}}, after, rt, 0, new(status.EntryCount))
				p.process(entryFactory(argv))

				oldEntries, newEntries := snapshot(before), snapshot(after)
				if len(oldEntries) != len(newEntries) {
					t.Fatalf("%v: wrote %d entries, want %d", argv, len(newEntries), len(oldEntries))
				}
				for i := range oldEntries {
					if !sameEntry(oldEntries[i], newEntries[i]) {
						t.Fatalf("%v: entry %d = %+v, want %+v", argv, i, describe(newEntries[i]), describe(oldEntries[i]))
					}
					if old, new := oldEntries[i].Serialize(), newEntries[i].Serialize(); !bytes.Equal(old, new) {
						t.Fatalf("%v: entry %d serializes to %q, want %q", argv, i, new, old)
					}
				}
			}
		})
	}
}

func entryFactory(argv []string) *entry.Entry {
	e := entry.NewEntry()
	e.Argv = argv
	return e
}

func snapshot(r *recorderWriter) []*entry.Entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*entry.Entry(nil), r.wrote...)
}

func sameEntry(a, b *entry.Entry) bool {
	return a.DbId == b.DbId && a.CmdName == b.CmdName && a.Group == b.Group &&
		slices.Equal(a.Argv, b.Argv) && slices.Equal(a.Keys, b.Keys) &&
		slices.Equal(a.KeyIndexes, b.KeyIndexes) && slices.Equal(a.Slots, b.Slots)
}

func describe(e *entry.Entry) string {
	return fmt.Sprintf("{db=%d cmd=%s group=%s argv=%q keys=%q slots=%v}",
		e.DbId, e.CmdName, e.Group, e.Argv, e.Keys, e.Slots)
}

// skipLogLine runs fn with the shake logger pointed at a temp file and returns
// the message of the first "skip command" line written, or "" if none was.
func skipLogLine(t *testing.T, level string, fn func()) string {
	t.Helper()
	dir := t.TempDir()
	shakelog.Init(level, LogFileName, dir, false, 0, 0, 0, false)
	t.Cleanup(func() { zerolog.SetGlobalLevel(zerolog.InfoLevel) })

	fn()

	body, err := os.ReadFile(filepath.Join(dir, LogFileName))
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	for _, line := range strings.Split(string(body), "\n") {
		if !strings.Contains(line, "skip command") {
			continue
		}
		var doc map[string]interface{}
		if err := json.Unmarshal([]byte(line), &doc); err != nil {
			t.Fatalf("decode log line %q: %v", line, err)
		}
		msg, _ := doc["message"].(string)
		return msg
	}
	return ""
}

// TestSkipCommandDebugLog covers K3 requirement 3: the per-command "skip
// command" debug line must cost nothing when debug is off and must be identical
// to the pre-change line when debug is on.
func TestSkipCommandDebugLog(t *testing.T) {
	withDefaultConfig(t)
	config.Opt.Filter.BlockCommand = []string{"FLUSHALL"}

	newEntry := func() *entry.Entry {
		e := entry.NewEntry()
		e.Argv = []string{"FLUSHALL"}
		return e
	}

	prevLevel := zerolog.GlobalLevel()
	t.Cleanup(func() { zerolog.SetGlobalLevel(prevLevel) })

	// Allocation side. With debug off the guarded statement must cost nothing:
	// the pipeline has to allocate exactly as much as a variant without any log
	// statement at all.
	//
	// The unguarded pre-K3 statement happens to be allocation-free as well at
	// this level, because zerolog drops the event before it formats the "skip
	// command: %v" arguments (only the e.String() style call sites allocate,
	// since there the argument is built by the caller). The guard therefore buys
	// CPU here, not allocations; BenchmarkSkipCommandLog measures that
	// difference, this test pins the no-allocation contract.
	zerolog.SetGlobalLevel(zerolog.InfoLevel)
	if shakelog.IsDebugEnabled() {
		t.Fatal("test setup: debug must be disabled at info level")
	}
	w := &countingWriter{}
	p := newCommandPipeline(&Spec{Target: Endpoint{Kind: EndpointStandalone}}, w, nil, 0, new(status.EntryCount))

	guarded := testing.AllocsPerRun(1000, func() { p.process(newEntry()) })
	noLog := testing.AllocsPerRun(1000, func() {
		e := newEntry()
		e.ParseWithoutSlots()
		if filter.Filter(e) {
			w.Write(e)
		}
	})
	if guarded != noLog {
		t.Fatalf("skipped command with debug off allocates %.1f times, a variant without any log statement allocates %.1f", guarded, noLog)
	}
	unguarded := testing.AllocsPerRun(1000, func() {
		e := newEntry()
		e.ParseWithoutSlots()
		frozenUnguardedSkip(e, w)
	})
	if unguarded < guarded {
		t.Fatalf("unguarded pre-K3 skip log allocates %.1f times, guarded %.1f: the guard must not add allocations", unguarded, guarded)
	}
	t.Logf("skip log allocs per command: unguarded=%.1f guarded=%.1f no-log=%.1f", unguarded, guarded, noLog)

	// Text side: with debug on both versions write the same line, and with debug
	// off nothing is written.
	guardedLine := skipLogLine(t, "debug", func() { p.process(newEntry()) })
	unguardedLine := skipLogLine(t, "debug", func() {
		e := newEntry()
		e.ParseWithoutSlots()
		frozenUnguardedSkip(e, w)
	})
	if want := "skip command: FLUSHALL"; guardedLine != want {
		t.Fatalf("guarded line = %q, want %q", guardedLine, want)
	}
	if guardedLine != unguardedLine {
		t.Fatalf("guarded line %q differs from the pre-change line %q", guardedLine, unguardedLine)
	}
	if line := skipLogLine(t, "info", func() { p.process(newEntry()) }); line != "" {
		t.Fatalf("skip line %q written at info level, want none", line)
	}
}
