// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// store_prefix_test.go checks that the optional PrefixReader fast path returns
// exactly what the old per-key read path returns, including every error and
// fallback case from the M1-2 (S1a) design.
package models_test

import (
	stderrors "errors"
	"reflect"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
)

const prefixProduct = "s1a_test"

// plainClient hides every optional capability, so a store built on it always
// takes the old List + Read / per-key LoadSlotMapping path.
type plainClient struct{ models.Client }

func newPrefixStore(t *testing.T, state *modelstest.State, product string) (*models.Store, *modelstest.Client) {
	t.Helper()
	client := state.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	return models.NewStore(client, product), client
}

func newPlainStore(t *testing.T, state *modelstest.State, product string) *models.Store {
	t.Helper()
	client := state.NewClient()
	t.Cleanup(func() { _ = client.Close() })
	return models.NewStore(plainClient{client}, product)
}

func TestSlotMappingsPrefixReaderMatchesSerialReads(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	fallback := newPlainStore(t, state, prefixProduct)

	for sid, gid := range map[int]int{0: 1, 7: 2, maxSlotProbe: 3} {
		if err := store.UpdateSlotMapping(&models.SlotMapping{Id: sid, GroupId: gid}); err != nil {
			t.Fatalf("update slot %d: %v", sid, err)
		}
	}
	// A nested key under a slot path whose own key is missing must stay a zero
	// mapping, exactly as Read(slot, false) reports a missing key.
	if err := client.Update(store.SlotPath(maxSlotProbe-1)+"/legacy", []byte("nested")); err != nil {
		t.Fatalf("write nested slot key: %v", err)
	}

	client.ResetReadPrefixCallCount()
	got, err := store.SlotMappings()
	if err != nil {
		t.Fatalf("slot mappings through PrefixReader: %v", err)
	}
	if n := client.ReadPrefixCallCount(); n != 1 {
		t.Fatalf("ReadPrefix calls = %d, want 1 for the whole slot directory", n)
	}
	want, err := fallback.SlotMappings()
	if err != nil {
		t.Fatalf("slot mappings through the serial path: %v", err)
	}
	if _, ok := fallback.Client().(models.PrefixReader); ok {
		t.Fatal("the fallback store unexpectedly implements PrefixReader")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("prefix slot mappings differ from the serial path")
	}
	if len(got) != models.MaxSlotNum {
		t.Fatalf("slot mappings length = %d, want %d", len(got), models.MaxSlotNum)
	}
	for i, mapping := range got {
		if mapping == nil || mapping.Id != i {
			t.Fatalf("slot %d = %+v, want a mapping with its own id", i, mapping)
		}
	}
	if got[maxSlotProbe].GroupId != 3 {
		t.Fatalf("slot %d group = %d, want 3", maxSlotProbe, got[maxSlotProbe].GroupId)
	}
}

const maxSlotProbe = models.MaxSlotNum - 1

func TestListGroupPrefixReaderMatchesListThenRead(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	fallback := newPlainStore(t, state, prefixProduct)

	for _, gid := range []int{1, 2, 42} {
		if err := store.UpdateGroup(&models.Group{Id: gid}); err != nil {
			t.Fatalf("update group %d: %v", gid, err)
		}
	}

	client.ResetReadPrefixCallCount()
	got, err := store.ListGroup()
	if err != nil {
		t.Fatalf("list groups through PrefixReader: %v", err)
	}
	if n := client.ReadPrefixCallCount(); n != 1 {
		t.Fatalf("ReadPrefix calls = %d, want 1 for the whole group directory", n)
	}
	want, err := fallback.ListGroup()
	if err != nil {
		t.Fatalf("list groups through List + Read: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("prefix groups differ from List + Read")
	}
	if len(got) != 3 {
		t.Fatalf("groups = %v, want 3", got)
	}
}

func TestListProxyPrefixReaderMatchesListThenRead(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	fallback := newPlainStore(t, state, prefixProduct)

	for _, token := range []string{"p1", "p2"} {
		if err := store.UpdateProxy(&models.Proxy{Token: token}); err != nil {
			t.Fatalf("update proxy %s: %v", token, err)
		}
	}

	client.ResetReadPrefixCallCount()
	got, err := store.ListProxy()
	if err != nil {
		t.Fatalf("list proxies through PrefixReader: %v", err)
	}
	if n := client.ReadPrefixCallCount(); n != 1 {
		t.Fatalf("ReadPrefix calls = %d, want 1 for the whole proxy directory", n)
	}
	want, err := fallback.ListProxy()
	if err != nil {
		t.Fatalf("list proxies through List + Read: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("prefix proxies differ from List + Read")
	}
	if len(got) != 2 {
		t.Fatalf("proxies = %v, want 2", got)
	}
}

func TestListGroupNestedOnlyChildFallsBackToMustRead(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	fallback := newPlainStore(t, state, prefixProduct)

	// Only group/group-0001/legacy exists; group/group-0001 itself does not.
	if err := client.Update(store.GroupPath(1)+"/legacy", []byte("x")); err != nil {
		t.Fatalf("write nested group key: %v", err)
	}

	client.ResetReadPrefixCallCount()
	_, gotErr := store.ListGroup()
	_, wantErr := fallback.ListGroup()
	if wantErr == nil {
		t.Fatal("old List + Read path accepted a nested-only group")
	}
	if gotErr == nil {
		t.Fatal("PrefixReader path accepted a nested-only group instead of falling back")
	}
	if gotErr.Error() != wantErr.Error() {
		t.Fatalf("nested-only error = %q, want the old must-read error %q", gotErr, wantErr)
	}
	if !stderrors.Is(gotErr, modelstest.ErrNotExist) {
		t.Fatalf("nested-only error = %v, want the must-read ErrNotExist", gotErr)
	}
	if n := client.ReadPrefixCallCount(); n != 1 {
		t.Fatalf("ReadPrefix calls = %d, want 1 before the fallback", n)
	}
}

func TestListProxyNestedOnlyChildFallsBackToMustRead(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	fallback := newPlainStore(t, state, prefixProduct)

	if err := client.Update(store.ProxyPath("p1")+"/legacy", []byte("x")); err != nil {
		t.Fatalf("write nested proxy key: %v", err)
	}

	_, gotErr := store.ListProxy()
	_, wantErr := fallback.ListProxy()
	if wantErr == nil {
		t.Fatal("old List + Read path accepted a nested-only proxy")
	}
	if gotErr == nil || gotErr.Error() != wantErr.Error() {
		t.Fatalf("nested-only proxy error = %v, want %v", gotErr, wantErr)
	}
	if !stderrors.Is(gotErr, modelstest.ErrNotExist) {
		t.Fatalf("nested-only proxy error = %v, want the must-read ErrNotExist", gotErr)
	}
}

func TestBadJSONErrorsMatchSerialPath(t *testing.T) {
	cases := []struct {
		name string
		path func(*models.Store) string
		list func(*models.Store) error
	}{
		{"slot", func(s *models.Store) string { return s.SlotPath(3) }, func(s *models.Store) error {
			_, err := s.SlotMappings()
			return err
		}},
		{"group", func(s *models.Store) string { return s.GroupPath(3) }, func(s *models.Store) error {
			_, err := s.ListGroup()
			return err
		}},
		{"proxy", func(s *models.Store) string { return s.ProxyPath("p1") }, func(s *models.Store) error {
			_, err := s.ListProxy()
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state := modelstest.NewState()
			store, client := newPrefixStore(t, state, prefixProduct)
			fallback := newPlainStore(t, state, prefixProduct)

			if err := client.Update(tc.path(store), []byte("{not-json")); err != nil {
				t.Fatalf("write corrupt record: %v", err)
			}

			gotErr := tc.list(store)
			wantErr := tc.list(fallback)
			if wantErr == nil {
				t.Fatal("old read path accepted corrupt JSON")
			}
			if gotErr == nil {
				t.Fatal("PrefixReader path accepted corrupt JSON")
			}
			if gotErr.Error() != wantErr.Error() {
				t.Fatalf("corrupt JSON error = %q, want %q", gotErr, wantErr)
			}
		})
	}
}

func TestEmptyValueChildFallsBackToMustRead(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	fallback := newPlainStore(t, state, prefixProduct)

	// An existing group key with an empty value also surfaces as a nil entry.
	if err := client.Update(store.GroupPath(1), nil); err != nil {
		t.Fatalf("write an empty group value: %v", err)
	}

	_, gotErr := store.ListGroup()
	_, wantErr := fallback.ListGroup()
	if wantErr == nil {
		t.Fatal("old List + Read path accepted an empty group value")
	}
	if gotErr == nil || gotErr.Error() != wantErr.Error() {
		t.Fatalf("empty-value error = %v, want %v", gotErr, wantErr)
	}
}

func TestPrefixReaderErrorsPropagateUnchanged(t *testing.T) {
	state := modelstest.NewState()
	store, client := newPrefixStore(t, state, prefixProduct)
	injected := stderrors.New("injected coordinator failure")
	client.SetReadPrefixError(injected)

	if _, err := store.SlotMappings(); !stderrors.Is(err, injected) {
		t.Fatalf("SlotMappings error = %v, want the injected error", err)
	}
	if _, err := store.ListGroup(); !stderrors.Is(err, injected) {
		t.Fatalf("ListGroup error = %v, want the injected error", err)
	}
	if _, err := store.ListProxy(); !stderrors.Is(err, injected) {
		t.Fatalf("ListProxy error = %v, want the injected error", err)
	}
}

func TestEmptyDirectoriesYieldEmptyMaps(t *testing.T) {
	state := modelstest.NewState()
	store, _ := newPrefixStore(t, state, prefixProduct)
	fallback := newPlainStore(t, state, prefixProduct)

	if got, err := store.ListGroup(); err != nil || len(got) != 0 {
		t.Fatalf("prefix ListGroup on an empty directory = %v, %v; want an empty map", got, err)
	}
	if want, err := fallback.ListGroup(); err != nil || len(want) != 0 {
		t.Fatalf("fallback ListGroup on an empty directory = %v, %v; want an empty map", want, err)
	}
	if got, err := store.ListProxy(); err != nil || len(got) != 0 {
		t.Fatalf("prefix ListProxy on an empty directory = %v, %v; want an empty map", got, err)
	}
	if want, err := fallback.ListProxy(); err != nil || len(want) != 0 {
		t.Fatalf("fallback ListProxy on an empty directory = %v, %v; want an empty map", want, err)
	}
}
