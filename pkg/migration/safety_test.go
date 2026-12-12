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
