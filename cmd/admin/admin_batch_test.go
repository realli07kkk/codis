// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// admin_batch_test.go covers O3: --config-dump / --config-restore /
// --dashboard-list go through the batch primitives, keep the CLI output format,
// and still round-trip byte for byte against the previous per-key read/write
// implementation.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CodisLabs/codis/cmd/internal/cli"
	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/models/modelstest"
)

const (
	dumpSourceProduct = "o3-source"
	// restoreTargetProduct is a different product name so the restore keeps its
	// historical "product is empty" check meaningful.
	restoreTargetProduct = "o3-target"
)

// plainClient embeds only models.Client, hiding PrefixReader/BatchReader/
// BatchWriter, so the store takes the historical per-key read and write paths.
type plainClient struct{ models.Client }

// testAdmin builds a cmdAdmin whose coordinator client is the given in-memory
// state, so the dump/restore/list handlers run without etcd.
func testAdmin(product string, state *modelstest.State) *cmdAdmin {
	return &cmdAdmin{
		product: product,
		newClient: func() (models.Client, error) {
			return state.NewClient(), nil
		},
	}
}

// indentedJSON renders v exactly like the CLI output layer does.
func indentedJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "    ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// captureStdout runs fn and returns everything it printed to os.Stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	func() {
		defer func() { os.Stdout = old }()
		fn()
	}()
	if err := w.Close(); err != nil {
		t.Fatalf("close pipe: %v", err)
	}
	return <-done
}

// seedDumpSource fills a product with groups, proxies and a sparse slot map.
func seedDumpSource(t *testing.T, store *models.Store) {
	t.Helper()
	if err := store.UpdateGroup(&models.Group{Id: 1, Servers: []*models.GroupServer{{Addr: "s1:6379"}}}); err != nil {
		t.Fatalf("seed group 1: %v", err)
	}
	if err := store.UpdateGroup(&models.Group{Id: 2, Servers: []*models.GroupServer{{Addr: "s2:6379"}}}); err != nil {
		t.Fatalf("seed group 2: %v", err)
	}
	if err := store.UpdateProxy(&models.Proxy{Token: "p1", AdminAddr: "a1:11080", ProxyAddr: "p1:11080"}); err != nil {
		t.Fatalf("seed proxy p1: %v", err)
	}
	slots := make([]*models.SlotMapping, 0, models.MaxSlotNum)
	for sid := 0; sid < models.MaxSlotNum; sid++ {
		// The dump always carries all MaxSlotNum slots, and --config-restore
		// rejects a slot whose group is missing, so every slot names a group.
		gid := 1
		if sid == 7 {
			gid = 2
		}
		slots = append(slots, &models.SlotMapping{Id: sid, GroupId: gid})
	}
	if err := store.UpdateSlotMappings(slots); err != nil {
		t.Fatalf("seed slots: %v", err)
	}
}

// TestConfigDumpRestoreRoundTrip drives the real handlers and checks that the
// restored product dumps exactly what the source dumped.
func TestConfigDumpRestoreRoundTrip(t *testing.T) {
	source := modelstest.NewState()
	seedDumpSource(t, models.NewStore(source.NewClient(), dumpSourceProduct))

	srcAdmin := testAdmin(dumpSourceProduct, source)
	srcStore := srcAdmin.newTopomStore()
	defer srcStore.Close()
	srcConfig, err := srcAdmin.readConfigV3(srcStore)
	if err != nil {
		t.Fatalf("read source config: %v", err)
	}

	dumped := captureStdout(t, srcAdmin.dumpConfigV3)
	if !strings.HasSuffix(dumped, "\n") {
		t.Fatalf("dump output does not end with a newline: %q", dumped)
	}
	// Human-readable indented JSON is the CLI contract.
	if !strings.Contains(dumped, "\n    ") {
		t.Fatal("dump output is not indented")
	}

	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(dumped), 0o600); err != nil {
		t.Fatalf("write dump: %v", err)
	}

	target := modelstest.NewState()
	dstAdmin := testAdmin(restoreTargetProduct, target)
	cfg := &adminConfig{}
	cfg.ConfigRestore = cli.String{Value: path, Provided: true}
	cfg.Confirm = cli.Bool{Value: true, Provided: true}
	dstAdmin.handleConfigRestore(cfg)

	restored := captureStdout(t, dstAdmin.dumpConfigV3)
	if restored != dumped {
		t.Fatalf("restored product dumps differently:\nrestored:\n%s\nsource:\n%s", restored, dumped)
	}

	// The restored configuration must also match the source in memory.
	dstStore := dstAdmin.newTopomStore()
	defer dstStore.Close()
	dstConfig, err := dstAdmin.readConfigV3(dstStore)
	if err != nil {
		t.Fatalf("read restored config: %v", err)
	}
	srcJSON, dstJSON := indentedJSON(t, srcConfig), indentedJSON(t, dstConfig)
	if string(srcJSON) != string(dstJSON) {
		t.Fatalf("restored config differs from the source:\n%s\nvs.\n%s", dstJSON, srcJSON)
	}
}

// TestConfigDumpMatchesPerKeyReadPath checks the dump of the batched reader
// equals the dump the per-key reader produces over the same data.
func TestConfigDumpMatchesPerKeyReadPath(t *testing.T) {
	state := modelstest.NewState()
	seedDumpSource(t, models.NewStore(state.NewClient(), dumpSourceProduct))

	batched := testAdmin(dumpSourceProduct, state)
	batchStore := batched.newTopomStore()
	defer batchStore.Close()
	if _, ok := batchStore.Client().(models.PrefixReader); !ok {
		t.Fatal("the in-memory client no longer implements PrefixReader")
	}
	batchConfig, err := batched.readConfigV3(batchStore)
	if err != nil {
		t.Fatalf("read with the prefix reader: %v", err)
	}
	if n := batchStore.Client().(*modelstest.Client).ReadPrefixCallCount(); n != 3 {
		t.Fatalf("ReadPrefix calls = %d, want 3 (group, proxy, slots)", n)
	}

	legacyStore := models.NewStore(plainClient{state.NewClient()}, dumpSourceProduct)
	legacyConfig, err := batched.readConfigV3(legacyStore)
	if err != nil {
		t.Fatalf("read with the per-key path: %v", err)
	}

	batchJSON, legacyJSON := indentedJSON(t, batchConfig), indentedJSON(t, legacyConfig)
	if string(batchJSON) != string(legacyJSON) {
		t.Fatalf("prefix dump differs from the per-key dump:\n%s\nvs.\n%s", batchJSON, legacyJSON)
	}
}

// TestConfigRestoreUsesBatches pins the batched write: slots, groups and
// proxies each go through one UpdateBatch call, and the 1024 slots split into
// 8 transactions.
func TestConfigRestoreUsesBatches(t *testing.T) {
	state := modelstest.NewState()
	client := state.NewClient()
	admin := &cmdAdmin{
		product:   restoreTargetProduct,
		newClient: func() (models.Client, error) { return client, nil },
	}

	slots := make([]*models.SlotMapping, 0, models.MaxSlotNum)
	for sid := 0; sid < models.MaxSlotNum; sid++ {
		slots = append(slots, &models.SlotMapping{Id: sid, GroupId: 1})
	}
	config := &ConfigV3{
		Slots: slots,
		Group: []*models.Group{{Id: 1, Servers: []*models.GroupServer{{Addr: "s1:6379"}}}},
		Proxy: []*models.Proxy{{Token: "p1"}},
	}
	client.ResetUpdateBatchStats()
	if err := admin.restoreConfigV3(models.NewStore(client, restoreTargetProduct), config); err != nil {
		t.Fatalf("restore: %v", err)
	}
	// One call for the slots, one for the single group, one for the single
	// proxy. No per-key write runs when BatchWriter is available.
	if got := client.UpdateBatchCallCount(); got != 3 {
		t.Fatalf("UpdateBatch calls = %d, want 3 (slots, groups, proxies)", got)
	}
	if batches, keys := client.UpdateBatchStats(); batches != 10 || keys != models.MaxSlotNum+2 {
		t.Fatalf("applied %d batches / %d keys, want 10 / %d", batches, keys, models.MaxSlotNum+2)
	}

	// The same config through the per-key fallback must store identical bytes.
	legacyState := modelstest.NewState()
	legacyClient := plainClient{legacyState.NewClient()}
	if err := admin.restoreConfigV3(models.NewStore(legacyClient, restoreTargetProduct), config); err != nil {
		t.Fatalf("restore through the per-key path: %v", err)
	}
	batchedStore := models.NewStore(client, restoreTargetProduct)
	legacyStore := models.NewStore(legacyClient, restoreTargetProduct)
	for _, sid := range []int{0, 1, 511, 512, models.MaxSlotNum - 1} {
		got, err := batchedStore.Client().Read(batchedStore.SlotPath(sid), true)
		if err != nil {
			t.Fatalf("read batched slot %d: %v", sid, err)
		}
		want, err := legacyStore.Client().Read(legacyStore.SlotPath(sid), true)
		if err != nil {
			t.Fatalf("read per-key slot %d: %v", sid, err)
		}
		if string(got) != string(want) {
			t.Fatalf("slot %d stored %q, want %q", sid, got, want)
		}
	}
}

// updateCountingClient counts the per-key Update calls and, by embedding only
// the Client interface, hides BatchWriter so the store takes the historical
// per-key path.
type updateCountingClient struct {
	models.Client
	updates int
}

func (c *updateCountingClient) Update(path string, data []byte) error {
	c.updates++
	return c.Client.Update(path, data)
}

// failingUpdateClient fails the per-key Update of one exact path, pinning the
// per-key error text that the batch path replaced with a generic message.
type failingUpdateClient struct {
	models.Client
	failPath string
}

func (c *failingUpdateClient) Update(path string, data []byte) error {
	if path == c.failPath {
		return errors.New("injected per-key write failure")
	}
	return c.Client.Update(path, data)
}

// restoreBatchingConfig builds a config large enough to split the group and
// proxy writes into two transactions each.
func restoreBatchingConfig(t *testing.T) *ConfigV3 {
	t.Helper()
	config := &ConfigV3{
		Slots: []*models.SlotMapping{
			{Id: 0, GroupId: 1}, {Id: 1, GroupId: 1}, {Id: 2, GroupId: 2},
		},
	}
	for gid := 1; gid <= 140; gid++ {
		g := &models.Group{Id: gid}
		if gid == 1 {
			g.Servers = []*models.GroupServer{{Addr: "s1:6379", DataCenter: "dc1"}}
			g.Promoting.State = models.ActionPreparing
			g.OutOfSync = true
		}
		config.Group = append(config.Group, g)
	}
	for i := 0; i < 130; i++ {
		config.Proxy = append(config.Proxy, &models.Proxy{
			Id: i, Token: fmt.Sprintf("p%03d", i), AdminAddr: fmt.Sprintf("a%d:11080", i),
			ProxyAddr: fmt.Sprintf("p%d:11080", i), Pwd: "secret",
		})
	}
	return config
}

// TestConfigRestoreBatchesGroupsAndProxies pins item 1: group and proxy writes
// are batched too, and the resulting etcd content equals the per-key path.
func TestConfigRestoreBatchesGroupsAndProxies(t *testing.T) {
	config := restoreBatchingConfig(t)
	const totalKeys = 3 + 140 + 130

	state := modelstest.NewState()
	batchClient := state.NewClient()
	admin := &cmdAdmin{
		product:   restoreTargetProduct,
		newClient: func() (models.Client, error) { return batchClient, nil },
	}
	batchClient.ResetUpdateBatchStats()
	if err := admin.restoreConfigV3(models.NewStore(batchClient, restoreTargetProduct), config); err != nil {
		t.Fatalf("batched restore: %v", err)
	}
	// slots 1 transaction (3 keys), groups 2 (128 + 12), proxies 2 (128 + 2).
	if got := batchClient.UpdateBatchCallCount(); got != 3 {
		t.Fatalf("UpdateBatch calls = %d, want 3 (slots, groups, proxies)", got)
	}
	if batches, keys := batchClient.UpdateBatchStats(); batches != 5 || keys != totalKeys {
		t.Fatalf("applied %d batches / %d keys, want 5 / %d", batches, keys, totalKeys)
	}
	t.Logf("batched: %d UpdateBatch calls / %d etcd transactions for %d keys",
		batchClient.UpdateBatchCallCount(), 5, totalKeys)

	legacyState := modelstest.NewState()
	legacyClient := &updateCountingClient{Client: legacyState.NewClient()}
	legacyAdmin := &cmdAdmin{
		product:   restoreTargetProduct,
		newClient: func() (models.Client, error) { return legacyClient, nil },
	}
	if err := legacyAdmin.restoreConfigV3(models.NewStore(legacyClient, restoreTargetProduct), config); err != nil {
		t.Fatalf("per-key restore: %v", err)
	}
	// The fallback still writes one key per call and never takes a batch.
	if legacyClient.updates != totalKeys {
		t.Fatalf("per-key Update calls = %d, want %d", legacyClient.updates, totalKeys)
	}
	t.Logf("per-key: %d Update calls for the same %d keys", legacyClient.updates, totalKeys)
	if got := legacyState.NewClient().UpdateBatchCallCount(); got != 0 {
		t.Fatalf("fallback client saw %d UpdateBatch calls, want 0", got)
	}

	batchedStore := models.NewStore(batchClient, restoreTargetProduct)
	legacyStore := models.NewStore(legacyClient, restoreTargetProduct)
	for sid := 0; sid < 3; sid++ {
		assertSameStoredKey(t, batchedStore, legacyStore, batchedStore.SlotPath(sid))
	}
	for _, g := range config.Group {
		assertSameStoredKey(t, batchedStore, legacyStore, batchedStore.GroupPath(g.Id))
	}
	for _, p := range config.Proxy {
		assertSameStoredKey(t, batchedStore, legacyStore, batchedStore.ProxyPath(p.Token))
	}
}

func assertSameStoredKey(t *testing.T, batched, legacy *models.Store, path string) {
	t.Helper()
	got, err := batched.Client().Read(path, true)
	if err != nil {
		t.Fatalf("read batched %s: %v", path, err)
	}
	want, err := legacy.Client().Read(path, true)
	if err != nil {
		t.Fatalf("read per-key %s: %v", path, err)
	}
	if string(got) != string(want) {
		t.Fatalf("%s stored %q, want %q", path, got, want)
	}
}

// TestConfigRestoreGroupProxyBatchErrors pins the batch-path error text and
// that a failed group / proxy batch aborts the remaining writes.
func TestConfigRestoreGroupProxyBatchErrors(t *testing.T) {
	t.Run("group batch failure aborts proxies", func(t *testing.T) {
		state := modelstest.NewState()
		client := state.NewClient()
		client.SetUpdateBatchFault(&modelstest.UpdateBatchFault{Batch: 1})
		defer client.SetUpdateBatchFault(nil)

		admin := &cmdAdmin{product: restoreTargetProduct, newClient: func() (models.Client, error) { return client, nil }}
		config := &ConfigV3{
			Group: []*models.Group{{Id: 1}, {Id: 2}},
			Proxy: []*models.Proxy{{Token: "p1"}},
		}
		err := admin.restoreConfigV3(models.NewStore(client, restoreTargetProduct), config)
		if err == nil || err.Error() != "restore group failed" {
			t.Fatalf("error = %v, want %q", err, "restore group failed")
		}
		if b, err := state.NewClient().Read(models.ProxyPath(restoreTargetProduct, "p1"), false); err != nil {
			t.Fatalf("read proxy: %v", err)
		} else if b != nil {
			t.Fatal("proxy was written although the group batch failed")
		}
	})

	t.Run("proxy batch failure", func(t *testing.T) {
		state := modelstest.NewState()
		client := state.NewClient()
		// The group call has one batch, so the fault (per UpdateBatch call,
		// 1-based) only bites the proxy call, whose 130 keys split into two.
		client.SetUpdateBatchFault(&modelstest.UpdateBatchFault{Batch: 2})
		defer client.SetUpdateBatchFault(nil)

		admin := &cmdAdmin{product: restoreTargetProduct, newClient: func() (models.Client, error) { return client, nil }}
		config := &ConfigV3{Group: []*models.Group{{Id: 1}}}
		for i := 0; i < 130; i++ {
			config.Proxy = append(config.Proxy, &models.Proxy{Token: fmt.Sprintf("p%03d", i)})
		}
		err := admin.restoreConfigV3(models.NewStore(client, restoreTargetProduct), config)
		if err == nil || err.Error() != "restore proxy failed" {
			t.Fatalf("error = %v, want %q", err, "restore proxy failed")
		}
		if b, _ := state.NewClient().Read(models.GroupPath(restoreTargetProduct, 1), false); b == nil {
			t.Fatal("group batch did not commit before the proxy batch failed")
		}
		if b, _ := state.NewClient().Read(models.ProxyPath(restoreTargetProduct, "p000"), false); b == nil {
			t.Fatal("the first proxy batch did not commit before the second failed")
		}
		if b, _ := state.NewClient().Read(models.ProxyPath(restoreTargetProduct, "p129"), false); b != nil {
			t.Fatal("the failing proxy batch was applied despite the injected fault")
		}
	})

	t.Run("per-key error text is unchanged", func(t *testing.T) {
		state := modelstest.NewState()
		client := &failingUpdateClient{
			Client:   state.NewClient(),
			failPath: models.GroupPath(restoreTargetProduct, 7),
		}
		admin := &cmdAdmin{product: restoreTargetProduct, newClient: func() (models.Client, error) { return client, nil }}
		err := admin.restoreConfigV3(models.NewStore(client, restoreTargetProduct), &ConfigV3{
			Group: []*models.Group{{Id: 6}, {Id: 7}, {Id: 8}},
		})
		if err == nil || err.Error() != "restore group-0007 failed" {
			t.Fatalf("error = %v, want %q", err, "restore group-0007 failed")
		}

		proxyState := modelstest.NewState()
		proxyClient := &failingUpdateClient{
			Client:   proxyState.NewClient(),
			failPath: models.ProxyPath(restoreTargetProduct, "p2"),
		}
		admin = &cmdAdmin{product: restoreTargetProduct, newClient: func() (models.Client, error) { return proxyClient, nil }}
		err = admin.restoreConfigV3(models.NewStore(proxyClient, restoreTargetProduct), &ConfigV3{
			Proxy: []*models.Proxy{{Token: "p1"}, {Token: "p2"}},
		})
		if err == nil || err.Error() != "restore proxy-p2 failed" {
			t.Fatalf("error = %v, want %q", err, "restore proxy-p2 failed")
		}
	})
}

// TestConfigRestoreErrorsKeepTheirText pins the error messages of the restore
// steps and the mid-batch abort behaviour.
func TestConfigRestoreErrorsKeepTheirText(t *testing.T) {
	t.Run("product not empty", func(t *testing.T) {
		state := modelstest.NewState()
		store := models.NewStore(state.NewClient(), restoreTargetProduct)
		if err := store.UpdateGroup(&models.Group{Id: 1}); err != nil {
			t.Fatalf("seed group: %v", err)
		}
		admin := testAdmin(restoreTargetProduct, state)
		err := admin.restoreConfigV3(store, &ConfigV3{})
		if err == nil {
			t.Fatal("restore into a non-empty product succeeded")
		}
		if want := "product " + restoreTargetProduct + " is not empty"; err.Error() != want {
			t.Fatalf("error = %q, want %q", err, want)
		}
	})

	t.Run("batch failure aborts", func(t *testing.T) {
		state := modelstest.NewState()
		client := state.NewClient()
		client.SetBatchSize(128)
		client.SetUpdateBatchFault(&modelstest.UpdateBatchFault{Batch: 3})
		defer client.SetUpdateBatchFault(nil)

		admin := testAdmin(restoreTargetProduct, state)
		slots := make([]*models.SlotMapping, 0, models.MaxSlotNum)
		for sid := 0; sid < models.MaxSlotNum; sid++ {
			slots = append(slots, &models.SlotMapping{Id: sid, GroupId: 1})
		}
		err := admin.restoreConfigV3(models.NewStore(client, restoreTargetProduct), &ConfigV3{
			Slots: slots,
			Group: []*models.Group{{Id: 1}},
		})
		if err == nil {
			t.Fatal("restore succeeded although batch 3 failed")
		}
		if want := "restore slots failed"; err.Error() != want {
			t.Fatalf("error = %q, want %q", err, want)
		}
		if batches, keys := client.UpdateBatchStats(); batches != 2 || keys != 256 {
			t.Fatalf("applied %d batches / %d keys, want 2 / 256", batches, keys)
		}
	})
}

// TestConfigDumpErrorsKeepTheirText pins the dump error messages.
func TestConfigDumpErrorsKeepTheirText(t *testing.T) {
	empty := modelstest.NewState()
	admin := testAdmin(dumpSourceProduct, empty)
	_, err := admin.readConfigV3(models.NewStore(empty.NewClient(), dumpSourceProduct))
	if err == nil {
		t.Fatal("dump of a missing product succeeded")
	}
	if want := "cann't find product = " + dumpSourceProduct + " [v3]"; err.Error() != want {
		t.Fatalf("error = %q, want the historical %q", err, want)
	}

	state := modelstest.NewState()
	store := models.NewStore(state.NewClient(), dumpSourceProduct)
	if err := store.UpdateGroup(&models.Group{Id: 1}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	if err := state.NewClient().Update(store.SlotPath(3), []byte("{not-json")); err != nil {
		t.Fatalf("seed corrupt slot: %v", err)
	}
	admin = testAdmin(dumpSourceProduct, state)
	_, err = admin.readConfigV3(models.NewStore(state.NewClient(), dumpSourceProduct))
	if err == nil {
		t.Fatal("dump of a product with a corrupt slot record succeeded")
	}
	if want := "list slots failed"; err.Error() != want {
		t.Fatalf("error = %q, want %q", err, want)
	}
}

// TestDashboardListUsesBatchRead pins one ReadBatch for all products and the
// unchanged output shape.
func TestDashboardListUsesBatchRead(t *testing.T) {
	state := modelstest.NewState()
	seed := func(product, addr string) {
		t.Helper()
		store := models.NewStore(state.NewClient(), product)
		if err := store.UpdateGroup(&models.Group{Id: 1}); err != nil {
			t.Fatalf("seed group: %v", err)
		}
		if addr == "" {
			return
		}
		tp := &models.Topom{AdminAddr: addr, ProductName: product}
		if err := state.NewClient().Update(models.LockPath(product), tp.Encode()); err != nil {
			t.Fatalf("seed topom: %v", err)
		}
	}
	seed("zeta", "z:18080")
	seed("alpha", "a:18080")
	seed("beta", "")

	client := state.NewClient()
	entries, err := listDashboards(client)
	if err != nil {
		t.Fatalf("listDashboards: %v", err)
	}
	if n := client.ReadBatchCallCount(); n != 1 {
		t.Fatalf("ReadBatch calls = %d, want 1", n)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3", len(entries))
	}
	want := []struct{ name, dashboard string }{
		{"alpha", "a:18080"},
		{"beta", ""},
		{"zeta", "z:18080"},
	}
	for i, w := range want {
		if entries[i].Name != w.name || entries[i].Dashboard != w.dashboard {
			t.Fatalf("entry %d = %+v, want %+v", i, entries[i], w)
		}
	}

	// The output is the historical indented JSON array with name before
	// dashboard.
	out := captureStdout(t, func() {
		fmt.Println(string(indentedJSON(t, entries)))
	})
	if !strings.Contains(out, "\"name\": \"alpha\"") || !strings.Contains(out, "\"dashboard\": \"a:18080\"") {
		t.Fatalf("unexpected output:\n%s", out)
	}
	if strings.Index(out, "\"name\": \"alpha\"") > strings.Index(out, "\"dashboard\": \"a:18080\"") {
		t.Fatalf("field order changed:\n%s", out)
	}

	// The per-product fallback (no BatchReader) yields the same entries.
	legacyEntries, err := listDashboards(plainClient{state.NewClient()})
	if err != nil {
		t.Fatalf("fallback listDashboards: %v", err)
	}
	if len(legacyEntries) != len(entries) {
		t.Fatalf("fallback entries = %d, want %d", len(legacyEntries), len(entries))
	}
	for i := range entries {
		if *entries[i] != *legacyEntries[i] {
			t.Fatalf("entry %d differs: batched %+v, per-product %+v", i, entries[i], legacyEntries[i])
		}
	}
}

// TestDashboardListFallsBackOnBatchError keeps the historical per-product error
// text when the batch read fails.
func TestDashboardListFallsBackOnBatchError(t *testing.T) {
	state := modelstest.NewState()
	store := models.NewStore(state.NewClient(), "alpha")
	if err := store.UpdateGroup(&models.Group{Id: 1}); err != nil {
		t.Fatalf("seed group: %v", err)
	}
	client := state.NewClient()
	client.SetReadBatchError(errors.New("injected batch read failure"))

	entries, err := listDashboards(client)
	if err != nil {
		t.Fatalf("listDashboards with a failing batch read: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "alpha" || entries[0].Dashboard != "" {
		t.Fatalf("entries = %+v, want the single alpha product without a dashboard", entries)
	}
}
