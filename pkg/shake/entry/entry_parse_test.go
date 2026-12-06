package entry_test

import (
	"slices"
	"testing"

	"github.com/CodisLabs/codis/pkg/shake/commands"
	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// parseCorpus covers the command shapes the worker sees: single key, multi
// key, multi key collapsed by a hash tag, a keyless command and a RESTORE with
// a binary payload (the RDB / scan hot path).
func parseCorpus() [][]string {
	return [][]string{
		{"SET", "user:1", "hello"},
		{"MSET", "a", "1", "b", "2"},
		{"MSET", "{tag}.a", "1", "{tag}.b", "2"},
		{"RESTORE", "k\x00\xff", "0", "payload", "REPLACE", "ABSTTL"},
		{"DEL", "x", "y", "z"},
		{"EXPIRE", "k", "10"},
		{"PING"},
		{"SELECT", "3"},
	}
}

// TestParseIsParseWithoutSlotsPlusComputeSlots pins that the split introduced by
// K3 is behaviourally identical to the single Parse: Parse may be decomposed,
// it may not drift.
func TestParseIsParseWithoutSlotsPlusComputeSlots(t *testing.T) {
	for _, argv := range parseCorpus() {
		full := entry.NewEntry()
		full.Argv = argv
		full.Parse()

		meta := entry.NewEntry()
		meta.Argv = argv
		meta.ParseWithoutSlots()
		if meta.Slots != nil {
			t.Fatalf("ParseWithoutSlots(%v) set Slots = %v, want it untouched", argv, meta.Slots)
		}
		meta.ComputeSlots()

		if full.CmdName != meta.CmdName || full.Group != meta.Group {
			t.Fatalf("%v: cmd/group = %q/%q, want %q/%q", argv, meta.CmdName, meta.Group, full.CmdName, full.Group)
		}
		if !slices.Equal(full.Keys, meta.Keys) || !slices.Equal(full.KeyIndexes, meta.KeyIndexes) {
			t.Fatalf("%v: keys/indexes = %v/%v, want %v/%v", argv, meta.Keys, meta.KeyIndexes, full.Keys, full.KeyIndexes)
		}
		if !slices.Equal(full.Slots, meta.Slots) {
			t.Fatalf("%v: slots = %v, want %v", argv, meta.Slots, full.Slots)
		}
		if !slices.Equal(meta.Slots, commands.CalcSlots(full.Keys)) {
			t.Fatalf("%v: slots = %v, want commands.CalcSlots(%v) = %v", argv, meta.Slots, full.Keys, commands.CalcSlots(full.Keys))
		}
	}
}

// TestParseWithoutSlotsSkipsSlotHash pins the cost side of the split: the
// metadata-only parse allocates for Keys and KeyIndexes but never for Slots.
func TestParseWithoutSlotsSkipsSlotHash(t *testing.T) {
	newEntry := func() *entry.Entry {
		e := entry.NewEntry()
		e.Argv = []string{"MSET", "a", "1", "b", "2", "c", "3"}
		return e
	}

	withSlots := testing.AllocsPerRun(1000, func() {
		newEntry().Parse()
	})
	withoutSlots := testing.AllocsPerRun(1000, func() {
		newEntry().ParseWithoutSlots()
	})
	if withoutSlots >= withSlots {
		t.Fatalf("ParseWithoutSlots allocates %.1f times, want fewer than the %.1f of Parse", withoutSlots, withSlots)
	}

	e := newEntry()
	if got, want := testing.AllocsPerRun(1000, e.ComputeSlots), float64(len(e.Keys)); got != want {
		t.Fatalf("ComputeSlots allocates %.1f times for %d keys, want %.1f", got, len(e.Keys), want)
	}
}
