package migration

import (
	"testing"

	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/status"
)

func TestRejectAliasAndMixedScope(t *testing.T) {
	s := validSpec()
	s.Source = Endpoint{Kind: EndpointStandalone, Address: "localhost:6379"}
	s.Target = Endpoint{Kind: EndpointStandalone, Address: "127.0.0.1:6379"}
	if err := s.Validate(); err == nil {
		t.Fatal("loopback alias accepted")
	}
	withDefaultConfig(t)
	config.Opt.Filter.AllowKeyPrefix = []string{"app:"}
	w := &countingWriter{}
	p := newCommandPipeline(s, w, nil, 0, new(status.EntryCount))
	for _, args := range [][]string{{"RENAME", "app:a", "outside"}, {"UNKNOWN", "outside"}, {"MSETNX", "app:a", "a", "outside", "b"}} {
		if _, err := p.prepare(&entry.Entry{Argv: args}, false); err == nil {
			t.Fatalf("accepted unsafe command %v", args)
		}
	}
	txn := &entry.Entry{Transaction: []*entry.Entry{{Argv: []string{"SET", "app:one", "ok"}}, {Argv: []string{"SET", "other", "no"}}}}
	if err := p.transaction(txn); err == nil || w.writes != 0 {
		t.Fatal("split a partially filtered transaction")
	}
}

func TestValidateManualSourceRanges(t *testing.T) {
	s := validSpec()
	s.Source = Endpoint{Kind: EndpointStatic, Shards: []Shard{
		{Address: "a:6379", Slots: []SlotRange{{Start: 0, End: 500}}},
		{Address: "b:6379", Slots: []SlotRange{{Start: 501, End: 900}}},
	}}
	if err := s.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []SlotRange{{500, 900}, {1023, 1024}, {901, 899}} {
		s.Source.Shards[1].Slots[0] = bad
		if err := s.Validate(); err == nil {
			t.Fatalf("accepted invalid source range %v", bad)
		}
	}
}

func TestSnapshotCommandFilters(t *testing.T) {
	for _, mode := range []string{ModeScan, ModeRDB, ModeSync} {
		for _, empty := range []bool{false, true} {
			s := validSpec()
			s.Mode = mode
			s.Advanced.EmptyDBBeforeSync = empty
			for _, f := range []Filter{{AllowCommand: []string{"GET", "SET"}}, {BlockCommand: []string{" restore "}}} {
				s.Filter = f
				if err := s.Validate(); err == nil {
					t.Errorf("accepted incompatible filter mode=%s empty=%v", mode, empty)
				}
			}
			s.Filter = Filter{AllowCommand: []string{" restore ", "SET"}}
			if err := s.Validate(); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestMigrationDBScope(t *testing.T) {
	withDefaultConfig(t)
	for _, filter := range []Filter{{AllowDB: []int{0}}, {BlockDB: []int{1}}} {
		s := validSpec()
		s.Filter = filter
		config.Opt = s.ShakeOptions()
		p := newCommandPipeline(s, &countingWriter{}, nil, 0, new(status.EntryCount))
		for _, tx := range []bool{false, true} {
			for _, e := range []*entry.Entry{
				{Argv: []string{"MOVE", "a", "1"}}, {DbId: 1, Argv: []string{"move", "a", "0"}},
				{Argv: []string{"COPY", "a", "b", "replace", "db", "1"}}, {DbId: 1, Argv: []string{"COPY", "a", "b", "DB", "0"}},
			} {
				if _, err := p.prepare(e, tx); err == nil {
					t.Errorf("cross DB accepted: %+v", e)
				}
			}
		}
		for db := 0; db < 2; db++ {
			ok, err := p.prepare(&entry.Entry{DbId: db, Argv: []string{"COPY", "DB", "other", "REPLACE"}}, false)
			if err != nil || ok != (db == 0) {
				t.Fatalf("same db %d: %t %v", db, ok, err)
			}
		}
	}
}

func TestSnapshotFilterPreservesSplitObject(t *testing.T) {
	withDefaultConfig(t)
	s := validSpec()
	s.Filter = Filter{AllowCommand: []string{"RESTORE"}, BlockCommand: []string{"PEXPIREAT"}}
	config.Opt = s.ShakeOptions()
	p := newCommandPipeline(s, &countingWriter{}, nil, 0, new(status.EntryCount))
	for _, argv := range [][]string{{"HSET", "k", "field", "value"}, {"PEXPIREAT", "k", "2000000000000"}} {
		for _, snapshot := range []bool{true, false} {
			ok, err := p.prepare(&entry.Entry{Argv: argv, Snapshot: snapshot}, false)
			if err != nil || ok != snapshot {
				t.Fatalf("snapshot=%v %v: %v %v", snapshot, argv, ok, err)
			}
		}
	}
}
