package entry

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestBarrierEntryJSONUnchanged keeps the file writer's JSON output identical:
// the Barrier marker is writer-only state and must not appear on the wire.
func TestBarrierEntryJSONUnchanged(t *testing.T) {
	e := NewBarrierEntry(2)
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "Barrier") {
		t.Fatalf("barrier marker leaked into the exported JSON: %s", b)
	}

	plain := NewEntry()
	plain.DbId = 2
	plain.Argv = []string{BarrierCmdName}
	plain.Parse()
	pb, err := json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	// The barrier's argv is a real, parseable command; only the writer-only
	// field differs, and that field is not serialized.
	if strings.Contains(string(b), `"Argv"`) != strings.Contains(string(pb), `"Argv"`) {
		t.Fatalf("barrier JSON shape differs from a normal entry: %s vs %s", b, pb)
	}
}

// TestBarrierEntryParsesLikeACommand proves the worker pipeline can parse and
// filter the marker: it must not panic and must stay key-less.
func TestBarrierEntryParsesLikeACommand(t *testing.T) {
	e := NewBarrierEntry(5)
	e.Parse()
	if !e.Barrier {
		t.Fatal("Barrier flag lost")
	}
	if e.DbId != 5 {
		t.Fatalf("DbId = %d, want 5", e.DbId)
	}
	if e.CmdName == "" {
		t.Fatal("CmdName must be set by Parse")
	}
	if len(e.Keys) != 0 || len(e.Slots) != 0 {
		t.Fatalf("barrier entry must stay key-less: keys=%v slots=%v", e.Keys, e.Slots)
	}
	if e.Serialize() == nil || e.SerializedSize == 0 {
		t.Fatal("barrier entry must serialize like any other entry")
	}
}
