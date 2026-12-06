package filter

import (
	"fmt"
	"os"
	"testing"

	"github.com/CodisLabs/codis/pkg/shake/commands"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
)

// TestMain fixes the process-wide slot filter configuration before the first
// filter.Filter call: loadSlotFilters builds the slot bitmaps once per process
// (sync.Once), so every test in this package must agree on one configuration.
// Tests that need a different slot set swap the package-level bitmaps and
// restore them instead of reloading.
func TestMain(m *testing.M) {
	saved := config.Opt
	config.Opt = config.Default()
	config.Opt.Filter.BlockSlot = []string{"2000-2999"}
	loadSlotFilters()
	code := m.Run()
	config.Opt = saved
	os.Exit(code)
}

// keyInSlotRange returns a key whose CRC16 slot satisfies match. Slots are a
// deterministic function of the key, so the search is reproducible.
func keyInSlotRange(t *testing.T, match func(slot int) bool) string {
	t.Helper()
	for i := 0; i < 200000; i++ {
		key := fmt.Sprintf("slot:key:%d", i)
		if match(commands.CalcSlots([]string{key})[0]) {
			return key
		}
	}
	t.Fatal("no key found for the requested slot range")
	return ""
}

// parsedEntry builds an entry the way the migration worker does since K3:
// metadata always, slots only when a slot consumer is configured.
func parsedEntry(argv []string, withSlots bool) *entry.Entry {
	e := entry.NewEntry()
	e.Argv = argv
	e.ParseWithoutSlots()
	if withSlots {
		e.ComputeSlots()
	}
	return e
}

// TestSlotFilterBlocksConfiguredSlots is the safety boundary behind K3's
// approved rule: as soon as filter.block_slot is configured the worker computes
// slots, and the filter must then drop those keys. This runs with a standalone
// (non-cluster) filter configuration, i.e. exactly the Codis/standalone case
// where slots used to be computed for nothing.
func TestSlotFilterBlocksConfiguredSlots(t *testing.T) {
	if blockSlots == nil {
		t.Fatal("block slot bitmap not loaded: the test configuration was not applied")
	}
	blocked := keyInSlotRange(t, func(slot int) bool { return slot >= 2000 && slot <= 2999 })
	allowed := keyInSlotRange(t, func(slot int) bool { return slot < 2000 })

	if !Filter(parsedEntry([]string{"SET", allowed, "v"}, true)) {
		t.Fatalf("key %q (slot %d) was filtered, want it kept", allowed, commands.CalcSlots([]string{allowed})[0])
	}
	if Filter(parsedEntry([]string{"SET", blocked, "v"}, true)) {
		t.Fatalf("key %q (slot %d) was kept, want it blocked by filter.block_slot", blocked, commands.CalcSlots([]string{blocked})[0])
	}
	// Multi-key commands are checked slot by slot; all of them blocked means the
	// whole entry is dropped (a mixed entry logs and is dropped as well).
	if Filter(parsedEntry([]string{"DEL", blocked, blocked + ":2"}, true)) {
		t.Fatalf("multi-key entry on blocked slots was kept, want it dropped")
	}
}

// TestSlotFilterAllowsOnlyConfiguredSlots covers filter.allow_slot: keys whose
// slot is outside the allow list are dropped, keys inside it are kept.
func TestSlotFilterAllowsOnlyConfiguredSlots(t *testing.T) {
	prevAllow, prevBlock := allowSlots, blockSlots
	t.Cleanup(func() { allowSlots, blockSlots = prevAllow, prevBlock })

	allow, err := parseSlotRanges([]string{"0-999"})
	if err != nil {
		t.Fatal(err)
	}
	allowSlots, blockSlots = allow, nil

	inside := keyInSlotRange(t, func(slot int) bool { return slot <= 999 })
	outside := keyInSlotRange(t, func(slot int) bool { return slot >= 1000 })

	if !Filter(parsedEntry([]string{"SET", inside, "v"}, true)) {
		t.Fatalf("key %q (slot %d) was filtered, want it kept by filter.allow_slot", inside, commands.CalcSlots([]string{inside})[0])
	}
	if Filter(parsedEntry([]string{"SET", outside, "v"}, true)) {
		t.Fatalf("key %q (slot %d) was kept, want it dropped by filter.allow_slot", outside, commands.CalcSlots([]string{outside})[0])
	}
}

// TestSlotFilterFailsOpenWithoutSlots pins the defect the K3 rule avoids: with
// an empty Slots slice slotFilter sees zero keys and returns true, so a
// configured block_slot silently stops filtering. This is why the worker must
// compute slots whenever len(allow_slot)+len(block_slot) > 0, even for a
// Codis/standalone target.
func TestSlotFilterFailsOpenWithoutSlots(t *testing.T) {
	blocked := keyInSlotRange(t, func(slot int) bool { return slot >= 2000 && slot <= 2999 })

	skipped := parsedEntry([]string{"SET", blocked, "v"}, false)
	if len(skipped.Slots) != 0 {
		t.Fatalf("Slots = %v, want it skipped", skipped.Slots)
	}
	if !Filter(skipped) {
		t.Fatal("entry without slots was filtered; the fail-open hazard no longer exists and the worker rule must be re-reviewed")
	}
	withSlots := parsedEntry([]string{"SET", blocked, "v"}, true)
	if Filter(withSlots) {
		t.Fatal("entry with slots was kept, want it blocked")
	}
}

// TestSlotFilterSeesSameSlotsFromBothParsePaths asserts that the K3 split does
// not change what the slot consumers observe: Parse and
// ParseWithoutSlots+ComputeSlots produce identical Slots and filter decisions.
func TestSlotFilterSeesSameSlotsFromBothParsePaths(t *testing.T) {
	for _, argv := range [][]string{
		{"SET", "user:1", "v"},
		{"MSET", "{tag}.a", "1", "{tag}.b", "2"},
		{"RESTORE", "k\x00\xff", "0", "payload", "REPLACE", "ABSTTL"},
	} {
		full := entry.NewEntry()
		full.Argv = argv
		full.Parse()

		split := parsedEntry(argv, true)

		if len(full.Slots) != len(split.Slots) {
			t.Fatalf("%v: slots %v vs %v", argv, full.Slots, split.Slots)
		}
		for i := range full.Slots {
			if full.Slots[i] != split.Slots[i] {
				t.Fatalf("%v: slots %v vs %v", argv, full.Slots, split.Slots)
			}
		}
		if got, want := Filter(split), Filter(full); got != want {
			t.Fatalf("%v: filter decision %v from the split path, %v from Parse", argv, got, want)
		}
	}
}
