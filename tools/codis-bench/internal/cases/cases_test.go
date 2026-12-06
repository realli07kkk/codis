package cases

import (
	"testing"
)

func TestResolveSelectionAndRWRatio(t *testing.T) {
	def, err := ResolveSelection(nil, nil, false)
	if err != nil || len(def) != len(DefaultCaseIDs) {
		t.Fatalf("default selection=%v err=%v", def, err)
	}
	all, err := ResolveSelection(nil, nil, true)
	if err != nil || len(all) != len(AllCaseIDs) {
		t.Fatalf("all selection=%v err=%v", all, err)
	}
	only, err := ResolveSelection([]string{"pprof", "direct-master"}, nil, false)
	if err != nil || len(only) != 2 || only[0] != "direct-master" || only[1] != "pprof" {
		t.Fatalf("canonical ordering broken: %v err=%v", only, err)
	}
	if _, err := ResolveSelection([]string{"nonexistent"}, nil, false); err == nil {
		t.Fatalf("expected error on unknown case")
	}

	r, w, err := ParseRWRatio("get:set=9:1")
	if err != nil || r != 9 || w != 1 {
		t.Fatalf("ParseRWRatio got (%d,%d,%v)", r, w, err)
	}
	if _, _, err := ParseRWRatio("0:0"); err == nil {
		t.Fatalf("expected error on 0:0 ratio")
	}
}

func TestResolveABSequence(t *testing.T) {
	seq, err := resolveABSequence("", 2)
	if err != nil || len(seq) != 4 || seq[0] != "A" || seq[1] != "B" || seq[2] != "A" || seq[3] != "B" {
		t.Fatalf("unexpected default ABAB sequence: %v %v", seq, err)
	}
	seq2, err := resolveABSequence("BABA", 0)
	if err != nil || len(seq2) != 4 || seq2[0] != "B" {
		t.Fatalf("unexpected BABA sequence: %v %v", seq2, err)
	}
	if _, err := resolveABSequence("AA", 0); err == nil {
		t.Fatalf("expected error when B is missing")
	}
}
