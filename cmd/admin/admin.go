// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package main

import (
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	coordarg "github.com/CodisLabs/codis/cmd/internal/coordinator"
	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/utils/log"
)

type cmdAdmin struct {
	product     string
	coordinator coordarg.Args
	// newClient opens the coordinator client. Tests replace it with an
	// in-memory client so the dump/restore/list logic runs without etcd.
	newClient func() (models.Client, error)
}

func (t *cmdAdmin) Main(cfg *adminConfig) {
	t.product = cfg.Product.Value
	t.coordinator = cfg.CoordinatorArg

	switch cfg.Command {
	case "etcd-preflight":
		report, err := t.preflightEtcd(os.Getenv("CODIS_ETCDCTL_USER"))
		if err != nil {
			log.PanicErrorf(err, "etcd preflight failed")
		}
		if err := json.NewEncoder(os.Stdout).Encode(report); err != nil {
			log.PanicErrorf(err, "encode etcd preflight")
		}
	case "show-lock":
		t.handleShowLock(cfg)
	case "remove-lock":
		t.handleRemoveLock(cfg)
	case "config-dump":
		t.handleConfigDump()
	case "config-convert":
		t.handleConfigConvert(cfg)
	case "config-restore":
		t.handleConfigRestore(cfg)
	case "dashboard-list":
		t.handleDashboardList(cfg)
	}
}

func (t *cmdAdmin) newTopomClient() models.Client {
	newClient := t.newClient
	if newClient == nil {
		newClient = func() (models.Client, error) {
			return t.coordinator.NewClient("")
		}
	}
	c, err := newClient()
	if err != nil {
		log.PanicErrorf(err, "create etcd client failed")
	}
	return c
}

func (t *cmdAdmin) newTopomStore() *models.Store {
	if err := models.ValidateProduct(t.product); err != nil {
		log.PanicErrorf(err, "invalid product name")
	}
	client := t.newTopomClient()
	return models.NewStore(client, t.product)
}

// lockInfoJSON is the machine readable view of the product lock. The field
// order matches the operator contract.
type lockInfoJSON struct {
	Product        string `json:"product"`
	AdminAddr      string `json:"admin_addr"`
	OwnerID        string `json:"owner_id"`
	CreateRevision int64  `json:"create_revision"`
	ModRevision    int64  `json:"mod_revision"`
	Lease          int64  `json:"lease"`
}

// handleShowLock prints the current lock, or null when the product has none.
func (t *cmdAdmin) handleShowLock(cfg *adminConfig) {
	store := t.newTopomStore()
	defer store.Close()

	info, err := store.ShowLock()
	if err != nil {
		log.PanicErrorf(err, "show lock of product %s failed", t.product)
	}
	if info == nil {
		fmt.Println("null")
		return
	}
	out := lockInfoJSON{
		Product:        t.product,
		CreateRevision: info.CreateRevision,
		ModRevision:    info.ModRevision,
		Lease:          info.Lease,
	}
	if info.Topom != nil {
		out.AdminAddr = info.Topom.AdminAddr
		out.OwnerID = info.Topom.OwnerID
	}
	b, err := json.MarshalIndent(out, "", "    ")
	if err != nil {
		log.PanicErrorf(err, "json marshal failed")
	}
	fmt.Println(string(b))
}

// handleRemoveLock deletes the lock only if it still has the create_revision
// the operator named. Every outcome is reported, and a lock this request
// cannot prove it deleted is always left in place.
func (t *cmdAdmin) handleRemoveLock(cfg *adminConfig) {
	expected := cfg.ExpectedRevision.Value

	store := t.newTopomStore()
	defer store.Close()

	err := store.RemoveLock(expected)
	switch {
	case err == nil:
		fmt.Printf("removed lock of product %s (create_revision %d)\n", t.product, expected)
	case stderrors.Is(err, models.ErrLockGone):
		log.Panicf("lock of product %s no longer exists (expected create_revision %d); nothing can be confirmed as deleted by this request",
			t.product, expected)
	case stderrors.Is(err, models.ErrLockOwnershipChanged):
		info, showErr := store.ShowLock()
		switch {
		case showErr != nil:
			log.PanicErrorf(err, "lock of product %s is not the expected one and the current holder cannot be read; left intact", t.product)
		case info == nil || info.Topom == nil:
			log.PanicErrorf(err, "lock of product %s is not the expected one and has since disappeared; left intact", t.product)
		default:
			log.PanicErrorf(err, "lock is now held by another instance (create_revision %d, owner_id %s, admin_addr %s); left intact",
				info.CreateRevision, info.Topom.OwnerID, info.Topom.AdminAddr)
		}
	case stderrors.Is(err, models.ErrResultUnknown):
		log.Panicf("result unknown: %v; re-run --show-lock for product %s", err, t.product)
	case models.IsRejected(err):
		log.Panicf("rejected: %v", err)
	default:
		log.PanicErrorf(err, "remove lock of product %s failed", t.product)
	}
}

func (t *cmdAdmin) handleConfigDump() {
	t.dumpConfigV3()
}

// stepError keeps the CLI message of the step that failed attached to the
// error, so a handler body can be factored out without changing the printed
// text. A nil err marks a message that has never carried an underlying cause.
type stepError struct {
	format string
	args   []any
	err    error
}

func (e *stepError) Error() string { return fmt.Sprintf(e.format, e.args...) }

func (e *stepError) Unwrap() error { return e.err }

// panicStep raises the log.Panic* call the handler used to make inline, so a
// factored out step reports the same message and exit code as before.
func panicStep(err error) {
	var step *stepError
	if stderrors.As(err, &step) {
		if step.err != nil {
			log.PanicErrorf(step.err, step.format, step.args...)
		}
		log.Panicf(step.format, step.args...)
	}
	log.PanicErrorf(err, "config operation failed")
}

type ConfigV3 struct {
	Slots []*models.SlotMapping `json:"slots,omitempty"`
	Group []*models.Group       `json:"group,omitempty"`
	Proxy []*models.Proxy       `json:"proxy,omitempty"`
}

func (t *cmdAdmin) dumpConfigV3() {
	store := t.newTopomStore()
	defer store.Close()

	config, err := t.readConfigV3(store)
	if err != nil {
		panicStep(err)
	}

	b, err := json.MarshalIndent(config, "", "    ")
	if err != nil {
		log.PanicErrorf(err, "json marshal failed")
	}
	fmt.Println(string(b))
}

// 在 etcd 上，所有目录都来自同一只读事务。
func (t *cmdAdmin) readConfigV3(store *models.Store) (*ConfigV3, error) {
	if reader, ok := store.Client().(interface {
		TopologySnapshot(string) (models.Client, error)
	}); ok {
		snap, err := reader.TopologySnapshot(t.product)
		if err != nil {
			return nil, &stepError{format: "read topology snapshot failed", err: err}
		}
		store = models.NewStore(snap, t.product)
	}
	group, err := store.ListGroup()
	if err != nil {
		return nil, &stepError{format: "list group failed", err: err}
	}
	proxy, err := store.ListProxy()
	if err != nil {
		return nil, &stepError{format: "list proxy failed", err: err}
	}

	if len(group) == 0 && len(proxy) == 0 {
		return nil, &stepError{format: "cann't find product = %s [v3]", args: []any{t.product}}
	}

	slots, err := store.SlotMappings()
	if err != nil {
		return nil, &stepError{format: "list slots failed", err: err}
	}

	return &ConfigV3{
		Slots: slots,
		Group: models.SortGroup(group),
		Proxy: models.SortProxy(proxy),
	}, nil
}

func (t *cmdAdmin) loadJsonConfigV1(file string) map[string]any {
	b, err := os.ReadFile(file)
	if err != nil {
		log.PanicErrorf(err, "read file '%s' failed", file)
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		log.PanicErrorf(err, "json unmarshal failed")
	}
	return v.(map[string]any)
}

func (t *cmdAdmin) convertSlotsV1(slots map[int]*models.SlotMapping, v any) {
	m := v.(map[string]any)

	var sid = int(m["id"].(float64))
	var gid = int(m["group_id"].(float64))
	var status = m["state"].(map[string]any)["status"].(string)

	log.Debugf("found slot-%04d status = %s", sid, status)

	switch status {
	case "online":
	case "offline":
		return
	default:
		log.Panicf("invalid slot status")
	}

	if slots[sid] != nil {
		log.Panicf("slot-%04d already exists", sid)
	}
	slots[sid] = &models.SlotMapping{
		Id: sid, GroupId: gid,
	}
}

func (t *cmdAdmin) convertGroupV1(group map[int]*models.Group, v any) {
	m := v.(map[string]any)

	var addr = m["addr"].(string)
	var gid = int(m["group_id"].(float64))
	var master = m["type"].(string) == "master"

	log.Debugf("found group-%04d %s is master = %t", gid, addr, master)

	if gid <= 0 || gid > models.MaxGroupId {
		log.Panicf("invalid group = %d", gid)
	}

	if group[gid] == nil {
		group[gid] = &models.Group{Id: gid}
	}
	g := group[gid]

	servers := []*models.GroupServer{}
	if master {
		servers = append(servers, &models.GroupServer{Addr: addr})
		servers = append(servers, g.Servers...)
	} else {
		servers = append(servers, g.Servers...)
		servers = append(servers, &models.GroupServer{Addr: addr})
	}
	g.Servers = servers
}

func (t *cmdAdmin) handleConfigConvert(cfg *adminConfig) {
	defer func() {
		if x := recover(); x != nil {
			log.Panicf("convert config failed: %+v", x)
		}
	}()

	cfg1 := t.loadJsonConfigV1(argumentMust(cfg.ConfigConvert, "--config-convert"))
	cfg2 := &ConfigV3{}

	if slots := cfg1["slots"]; slots != nil {
		temp := make(map[int]*models.SlotMapping)
		for _, v := range slots.(map[string]any) {
			t.convertSlotsV1(temp, v)
		}
		for i := 0; i < models.MaxSlotNum; i++ {
			if temp[i] == nil {
				continue
			}
			cfg2.Slots = append(cfg2.Slots, temp[i])
		}
	}

	if servers := cfg1["servers"]; servers != nil {
		group := make(map[int]*models.Group)
		for _, g := range servers.(map[string]any) {
			for _, v := range g.(map[string]any) {
				t.convertGroupV1(group, v)
			}
		}
		cfg2.Group = models.SortGroup(group)
	}

	b, err := json.MarshalIndent(cfg2, "", "    ")
	if err != nil {
		log.PanicErrorf(err, "json marshal failed")
	}
	fmt.Println(string(b))
}

func (t *cmdAdmin) loadJsonConfigV3(file string) *ConfigV3 {
	b, err := os.ReadFile(file)
	if err != nil {
		log.PanicErrorf(err, "read file '%s' failed", file)
	}

	config := &ConfigV3{}
	if err := json.Unmarshal(b, config); err != nil {
		log.PanicErrorf(err, "json unmarshal failed")
	}

	var proxy = make(map[string]*models.Proxy)
	for _, p := range config.Proxy {
		if p == nil || p.Token == "" || strings.Contains(p.Token, "/") {
			log.Panicf("invalid proxy token")
		}
		if proxy[p.Token] != nil {
			log.Panicf("proxy-%s already exists", p.Token)
		}
		proxy[p.Token] = p
	}

	var group = make(map[int]*models.Group)
	var maddr = make(map[string]bool)
	for _, g := range config.Group {
		if g == nil {
			log.Panicf("null group")
		}
		if g.Id <= 0 || g.Id > models.MaxGroupId {
			log.Panicf("invalid group id = %d", g.Id)
		}
		if group[g.Id] != nil {
			log.Panicf("group-%04d already exists", g.Id)
		}
		if g.Promoting.State != models.ActionNothing {
			log.Panicf("gorup-%04d is promoting", g.Id)
		}
		for _, x := range g.Servers {
			if x == nil || x.Addr == "" {
				log.Panicf("invalid server in group-%04d", g.Id)
			}
			addr := x.Addr
			if maddr[addr] {
				log.Panicf("server %s already exists", addr)
			}
			maddr[addr] = true
		}
		group[g.Id] = g
	}

	var slots = make(map[int]*models.SlotMapping)
	for _, s := range config.Slots {
		if s == nil {
			log.Panicf("null slot")
		}
		if s.Id < 0 || s.Id >= models.MaxSlotNum {
			log.Panicf("invalid slot id = %d", s.Id)
		}
		if slots[s.Id] != nil {
			log.Panicf("slot-%04d already exists", s.Id)
		}
		if s.Action.State != models.ActionNothing || (s.GroupId == 0 && (s.Action.Index != 0 || s.Action.TargetId != 0)) {
			log.Panicf("slot-%04d action is not empty", s.Id)
		}
		if g := group[s.GroupId]; s.GroupId != 0 && (g == nil || len(g.Servers) == 0) {
			log.Panicf("slot-%04d with group-%04d doesn't exist or empty", s.Id, s.GroupId)
		}
		slots[s.Id] = s
	}

	return config
}

func (t *cmdAdmin) handleConfigRestore(cfg *adminConfig) {
	store := t.newTopomStore()
	defer store.Close()

	config := t.loadJsonConfigV3(argumentMust(cfg.ConfigRestore, "--config-restore"))

	if !cfg.Confirm.Value {
		b, err := json.MarshalIndent(config, "", "    ")
		if err != nil {
			log.PanicErrorf(err, "json marshal failed")
		}
		fmt.Println(string(b))
		return
	}

	if err := t.restoreConfigV3(store, config); err != nil {
		panicStep(err)
	}
}

func (t *cmdAdmin) restoreConfigV3(store *models.Store, config *ConfigV3) (err error) {
	client := store.Client()
	if writer, ok := client.(interface {
		RestoreTopology(string, map[string][]byte) error
	}); ok {
		kvs := make(map[string][]byte, len(config.Group)+len(config.Proxy)+len(config.Slots))
		for _, g := range config.Group {
			kvs[store.GroupPath(g.Id)] = g.Encode()
		}
		for _, p := range config.Proxy {
			kvs[store.ProxyPath(p.Token)] = p.Encode()
		}
		for _, m := range config.Slots {
			kvs[store.SlotPath(m.Id)] = m.Encode()
		}
		return writer.RestoreTopology(t.product, kvs)
	}
	// 内存客户端和旧的逐键适配器仍沿用原有写入方式。
	_, lockable := client.(models.LockClient)
	if lockable {
		held, e := store.AcquireLock(&models.Topom{ProductName: t.product})
		if e != nil {
			return e
		}
		defer func() {
			if e := store.ReleaseLock(held); e != nil {
				err = stderrors.Join(err, e)
			}
		}()
	}
	keys, err := client.List(models.ProductDir(t.product), false)
	if err != nil {
		return &stepError{format: "list product failed", err: err}
	}
	for _, key := range keys {
		if !lockable || key != store.LockPath() {
			return &stepError{format: "product %s is not empty", args: []any{t.product}}
		}
	}
	return writeConfigV3(store, config)
}

// writeConfigV3 writes the dump in the historical order: slots, then groups,
// then proxies. Every kind goes through one batched client call (etcd
// Txn(OpPut...) chunks capped by the BatchWriter's transaction limits) instead
// of one put per key. A client without BatchWriter keeps the historical per-key
// loop and its error text.
func writeConfigV3(store *models.Store, config *ConfigV3) error {
	if err := store.UpdateSlotMappings(config.Slots); err != nil {
		return &stepError{format: "restore slots failed", err: err}
	}
	if err := writeGroups(store, config.Group); err != nil {
		return err
	}
	return writeProxies(store, config.Proxy)
}

// writeGroups writes every group with one BatchWriter call when the client
// supports it, and with the historical per-key loop otherwise.
func writeGroups(store *models.Store, groups []*models.Group) error {
	if len(groups) == 0 {
		return nil
	}
	if w, ok := store.Client().(models.BatchWriter); ok {
		kvs := make(map[string][]byte, len(groups))
		for _, g := range groups {
			kvs[store.GroupPath(g.Id)] = g.Encode()
		}
		if err := w.UpdateBatch(kvs); err != nil {
			return &stepError{format: "restore group failed", err: err}
		}
		return nil
	}
	for _, g := range groups {
		if err := store.UpdateGroup(g); err != nil {
			return &stepError{format: "restore group-%04d failed", args: []any{g.Id}, err: err}
		}
	}
	return nil
}

// writeProxies writes every proxy with one BatchWriter call when the client
// supports it, and with the historical per-key loop otherwise.
func writeProxies(store *models.Store, proxies []*models.Proxy) error {
	if len(proxies) == 0 {
		return nil
	}
	if w, ok := store.Client().(models.BatchWriter); ok {
		kvs := make(map[string][]byte, len(proxies))
		for _, p := range proxies {
			kvs[store.ProxyPath(p.Token)] = p.Encode()
		}
		if err := w.UpdateBatch(kvs); err != nil {
			return &stepError{format: "restore proxy failed", err: err}
		}
		return nil
	}
	for _, p := range proxies {
		if err := store.UpdateProxy(p); err != nil {
			return &stepError{format: "restore proxy-%s failed", args: []any{p.Token}, err: err}
		}
	}
	return nil
}

// dashboardListEntry is one product of --dashboard-list. The field order is
// part of the operator-facing output.
type dashboardListEntry struct {
	Name      string `json:"name"`
	Dashboard string `json:"dashboard"`
}

func (t *cmdAdmin) handleDashboardList(cfg *adminConfig) {
	client := t.newTopomClient()
	defer client.Close()

	nodes, err := listDashboards(client)
	if err != nil {
		panicStep(err)
	}

	if b, err := json.MarshalIndent(nodes, "", "    "); err != nil {
		log.PanicErrorf(err, "json encode failed")
	} else {
		fmt.Println(string(b))
	}
}

// listDashboards resolves the dashboard address of every product. The product
// list is one List round trip; the lock records then come from one ReadBatch
// per maxTxnOps products instead of one read per product. When the client has
// no BatchReader, or the batch read fails (the failure cannot be attributed to
// a single product), the historical per-product read runs instead, so the
// reported error text stays exactly the same.
func listDashboards(client models.Client) ([]*dashboardListEntry, error) {
	list, err := client.List(models.CodisDir, false)
	if err != nil {
		return nil, &stepError{format: "list products failed", err: err}
	}

	entries := make([]*dashboardListEntry, 0, len(list))
	paths := make([]string, 0, len(list))
	for _, path := range list {
		name := filepath.Base(path)
		entries = append(entries, &dashboardListEntry{Name: name})
		paths = append(paths, models.LockPath(name))
	}

	var values map[string][]byte
	batched := false
	if r, ok := client.(models.BatchReader); ok {
		values, err = r.ReadBatch(paths)
		if err != nil {
			log.Debugf("batch read topom of products failed (%v), falling back to per-product reads", err)
		} else {
			batched = true
		}
	}

	for i, path := range paths {
		var b []byte
		if batched {
			b = values[path]
		} else {
			b, err = client.Read(path, false)
			if err != nil {
				return nil, &stepError{format: "read topom of product %s failed", args: []any{entries[i].Name}, err: err}
			}
		}
		if b == nil {
			continue
		}
		var t = &models.Topom{}
		if err := json.Unmarshal(b, t); err != nil {
			return nil, &stepError{format: "decode json failed", err: err}
		}
		entries[i].Dashboard = t.AdminAddr
	}
	return entries, nil
}
