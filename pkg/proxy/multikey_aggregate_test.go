// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

// ---------------------------------------------------------------------------
// A deterministic in-memory backend.
// ---------------------------------------------------------------------------

// kvBackend is a tiny Redis stand-in that implements exactly the commands the
// multi-key aggregation tests compare. Keeping one authoritative store per
// process makes "same return values AND same actual writes" checkable.
type kvBackend struct {
	mu    sync.Mutex
	types map[string]byte // 's' string, 'h' hash
	value map[string]string
}

func newKVBackend() *kvBackend {
	return &kvBackend{types: make(map[string]byte), value: make(map[string]string)}
}

func (b *kvBackend) serve(t *testing.T) *redistest.Server {
	t.Helper()
	return redistest.NewServer(t, b.handle)
}

func (b *kvBackend) handle(args []string) *redis.Resp {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch strings.ToUpper(args[0]) {
	case "AUTH", "SELECT":
		return redistest.OK()
	case "SET":
		b.types[args[1]] = 's'
		b.value[args[1]] = args[2]
		return redistest.OK()
	case "GET":
		if b.types[args[1]] == 'h' {
			return redistest.Error("WRONGTYPE Operation against a key holding the wrong kind of value")
		}
		if v, ok := b.value[args[1]]; ok {
			return redistest.Bulk(v)
		}
		return redis.NewBulkBytes(nil)
	case "HSET":
		b.types[args[1]] = 'h'
		delete(b.value, args[1])
		return redistest.Int("1")
	case "MGET":
		items := make([]*redis.Resp, 0, len(args)-1)
		for _, k := range args[1:] {
			if b.types[k] == 'h' {
				items = append(items, redis.NewBulkBytes(nil))
				continue
			}
			if v, ok := b.value[k]; ok {
				items = append(items, redistest.Bulk(v))
			} else {
				items = append(items, redis.NewBulkBytes(nil))
			}
		}
		return redis.NewArray(items)
	case "MSET":
		for i := 1; i+1 < len(args); i += 2 {
			b.types[args[i]] = 's'
			b.value[args[i]] = args[i+1]
		}
		return redistest.OK()
	case "DEL":
		n := 0
		for _, k := range args[1:] {
			if _, ok := b.types[k]; ok {
				delete(b.types, k)
				delete(b.value, k)
				n++
			}
		}
		return redistest.Int(strconv.Itoa(n))
	case "EXISTS":
		n := 0
		for _, k := range args[1:] {
			if _, ok := b.types[k]; ok {
				n++
			}
		}
		return redistest.Int(strconv.Itoa(n))
	}
	return redistest.Error("ERR unsupported command " + args[0])
}

func (b *kvBackend) dump() map[string]string {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]string, len(b.types))
	for k, kind := range b.types {
		out[k] = string(kind) + ":" + b.value[k]
	}
	return out
}

func diffDumps(a, b map[string]string) string {
	for k, v := range a {
		if b[k] != v {
			return fmt.Sprintf("key %q: off=%q on=%q", k, v, b[k])
		}
	}
	for k, v := range b {
		if _, ok := a[k]; !ok {
			return fmt.Sprintf("key %q: off missing, on=%q", k, v)
		}
	}
	return ""
}

// ---------------------------------------------------------------------------
// One proxy + backend set ("world") driven through a real client connection.
// ---------------------------------------------------------------------------

type aggWorld struct {
	t       *testing.T
	router  *Router
	session *wireSession
	stores  []*kvBackend
}

func aggSlot(key string) int {
	return int(Hash([]byte(key)) % MaxSlotNum)
}

func newAggRouter(t *testing.T, cfg *Config, addrs []string) *Router {
	t.Helper()
	router := NewRouter(cfg)
	t.Cleanup(router.Close)
	for i := 0; i < MaxSlotNum; i++ {
		m := &models.Slot{
			Id:            i,
			BackendAddr:   addrs[i%len(addrs)],
			ForwardMethod: models.ForwardSync,
		}
		if err := router.FillSlot(m); err != nil {
			t.Fatal(err)
		}
	}
	router.Start()
	return router
}

func newAggWorld(t *testing.T, aggregate bool, nShards int) *aggWorld {
	t.Helper()
	stores := make([]*kvBackend, nShards)
	addrs := make([]string, nShards)
	for i := range stores {
		stores[i] = newKVBackend()
		addrs[i] = stores[i].serve(t).Addr()
	}
	cfg := newProxyConfig()
	cfg.ProxyMultiKeyAggregate = aggregate
	router := newAggRouter(t, cfg, addrs)
	return &aggWorld{
		t:       t,
		router:  router,
		session: newWireSession(t, router, nil),
		stores:  stores,
	}
}

func (w *aggWorld) command(args ...string) []byte {
	w.t.Helper()
	w.session.send(rawRespCommand(args...))
	return w.session.readN(1)
}

// aggKeys returns keys grouped by the backend shard they hash to, `perShard`
// per shard, using simple deterministic names.
func aggKeys(nShards, perShard int) [][]string {
	out := make([][]string, nShards)
	for n := 0; ; n++ {
		k := "agg:" + strconv.Itoa(n)
		s := aggSlot(k) % nShards
		if len(out[s]) < perShard {
			out[s] = append(out[s], k)
		}
		done := true
		for i := range out {
			if len(out[i]) < perShard {
				done = false
				break
			}
		}
		if done {
			return out
		}
	}
}

// ---------------------------------------------------------------------------
// (a) equivalence matrix: aggregated result and writes == split result/writes
// ---------------------------------------------------------------------------

func TestMultiKeyAggregateEquivalence(t *testing.T) {
	const nShards = 3
	keys := aggKeys(nShards, 14)
	big := strings.Repeat("v", 5000)

	type aggCase struct {
		name  string
		setup [][]string
		cmds  [][]string
	}
	var cases []aggCase

	add := func(name string, cmds ...[]string) {
		setup := [][]string{
			{"SET", keys[0][0], "v0"},
			{"SET", keys[1][0], "v1"},
			{"SET", keys[2][0], "v2"},
			{"SET", keys[0][1], "x0"},
			{"HSET", keys[1][1], "f", "h"},
			{"HSET", keys[0][10], "f", "h"},
		}
		cases = append(cases, aggCase{name: name, setup: setup, cmds: cmds})
	}

	sameShard := func(cmd string, cols ...int) []string {
		out := []string{cmd}
		for _, c := range cols {
			out = append(out, keys[0][c])
		}
		return out
	}
	crossShard := func(cmd string) []string {
		return []string{cmd, keys[0][0], keys[1][0], keys[2][0], keys[0][2]}
	}
	pairs := func(kv ...string) []string { return append([]string{"MSET"}, kv...) }

	add("mget same shard", sameShard("MGET", 0, 1, 2, 3))
	add("mget cross shard", crossShard("MGET"))
	add("mget duplicate", []string{"MGET", keys[0][0], keys[0][0], keys[0][0]})
	add("mget missing", []string{"MGET", keys[0][0], keys[0][9], keys[1][9]})
	add("mget wrong type", []string{"MGET", keys[1][1], keys[0][0]})
	add("mget wrong type same shard", []string{"MGET", keys[0][0], keys[0][10]})
	add("mget missing same shard", []string{"MGET", keys[0][0], keys[0][13]})
	add("mget twelve same shard", sameShard("MGET", 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11))
	add("mget large value", []string{"MGET", keys[0][3]})
	add("mset same shard", pairs(
		keys[0][4], "a", keys[0][5], "b", keys[0][6], "c"),
		sameShard("MGET", 4, 5, 6))
	add("mset cross shard", pairs(
		keys[0][7], "a", keys[1][7], "b", keys[2][7], "c"),
		[]string{"MGET", keys[0][7], keys[1][7], keys[2][7]})
	add("mset duplicate key", pairs(keys[0][8], "first", keys[0][8], "second"),
		[]string{"GET", keys[0][8]})
	add("mset large value", pairs(keys[0][9], big),
		[]string{"GET", keys[0][9]})
	add("del duplicates", []string{"DEL", keys[0][0], keys[0][0], keys[0][0]},
		[]string{"EXISTS", keys[0][0]})
	add("del cross shard", []string{"DEL", keys[0][0], keys[1][0], keys[2][0]},
		crossShard("EXISTS"))
	add("del many in one shard", func() []string {
		out := []string{"DEL"}
		out = append(out, keys[0][2:]...)
		return out
	}(), sameShard("EXISTS", 2, 3))
	add("exists cross shard", crossShard("EXISTS"))
	add("exists duplicate", []string{"EXISTS", keys[0][0], keys[0][0], keys[0][0]})

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			off := newAggWorld(t, false, nShards)
			on := newAggWorld(t, true, nShards)
			for _, cmd := range tc.setup {
				off.command(cmd...)
				on.command(cmd...)
			}
			// Seed the same large value on both worlds before reading it.
			off.command("SET", keys[0][3], big)
			on.command("SET", keys[0][3], big)
			for _, cmd := range tc.cmds {
				want := off.command(cmd...)
				got := on.command(cmd...)
				if !bytes.Equal(got, want) {
					t.Fatalf("%v: aggregated %q != split %q", cmd, got, want)
				}
			}
			if d := diffDumps(off.stores[0].dump(), on.stores[0].dump()); d != "" {
				t.Fatalf("shard 0 writes differ: %s", d)
			}
			for i := 1; i < nShards; i++ {
				if d := diffDumps(off.stores[i].dump(), on.stores[i].dump()); d != "" {
					t.Fatalf("shard %d writes differ: %s", i, d)
				}
			}
		})
	}
}

// TestMultiKeyAggregateMultiDB repeats the comparison with SELECT 1 in front of
// every multi-key command, so a per-database connection target stays identical.
func TestMultiKeyAggregateMultiDB(t *testing.T) {
	const nShards = 2
	keys := aggKeys(nShards, 4)
	off := newAggWorld(t, false, nShards)
	on := newAggWorld(t, true, nShards)

	script := [][]string{
		{"SET", keys[0][0], "db0"},
		{"MSET", keys[0][0], "a", keys[1][0], "b"},
		{"MGET", keys[0][0], keys[1][0]},
		{"SELECT", "1"},
		{"SET", keys[0][1], "db1"},
		{"MSET", keys[0][1], "c", keys[1][1], "d"},
		{"MGET", keys[0][1], keys[1][1], keys[0][0]},
		{"EXISTS", keys[0][1], keys[1][1]},
		{"DEL", keys[0][1], keys[1][1]},
		{"MGET", keys[0][1], keys[1][1]},
		{"SELECT", "0"},
		{"MGET", keys[0][0], keys[1][0]},
	}
	for _, cmd := range script {
		want := off.command(cmd...)
		got := on.command(cmd...)
		if !bytes.Equal(got, want) {
			t.Fatalf("%v: aggregated %q != split %q", cmd, got, want)
		}
	}
	for i := 0; i < nShards; i++ {
		if d := diffDumps(off.stores[i].dump(), on.stores[i].dump()); d != "" {
			t.Fatalf("shard %d writes differ: %s", i, d)
		}
	}
}

// TestMultiKeyAggregateSwitchOffKeepsSplit pins that the switch defaults to off
// and the off path is the historical one sub-request per key.
func TestMultiKeyAggregateSwitchOffKeepsSplit(t *testing.T) {
	if NewDefaultConfig().ProxyMultiKeyAggregate {
		t.Fatal("proxy_multikey_aggregate must default to false")
	}
	const nShards = 2
	keys := aggKeys(nShards, 3)
	stores := make([]*kvBackend, nShards)
	srvs := make([]*redistest.Server, nShards)
	addrs := make([]string, nShards)
	for i := range stores {
		stores[i] = newKVBackend()
		srvs[i] = stores[i].serve(t)
		addrs[i] = srvs[i].Addr()
	}
	cfg := newProxyConfig()
	cfg.ProxyMultiKeyAggregate = false
	router := newAggRouter(t, cfg, addrs)
	sess := newWireSession(t, router, nil)

	args := []string{"MGET", keys[0][0], keys[0][1], keys[1][0], keys[0][2]}
	sess.send(rawRespCommand(args...))
	sess.readN(1)

	total := 0
	for _, srv := range srvs {
		total += srv.CountCommand("MGET")
	}
	if total != len(args)-1 {
		t.Fatalf("switch off: backend MGET count = %d, want %d (one sub-request per key)", total, len(args)-1)
	}
}

// ---------------------------------------------------------------------------
// (b) duplicate-key semantics
// ---------------------------------------------------------------------------

func TestMultiKeyAggregateDuplicateKeys(t *testing.T) {
	const nShards = 2
	keys := aggKeys(nShards, 2)
	w := newAggWorld(t, true, nShards)
	k := keys[0][0]

	w.command("SET", k, "v")

	if got, want := w.command("MGET", k, k), "*2\r\n$1\r\nv\r\n$1\r\nv\r\n"; string(got) != want {
		t.Fatalf("MGET k k = %q, want %q", got, want)
	}
	if got, want := w.command("EXISTS", k, k), ":2\r\n"; string(got) != want {
		t.Fatalf("EXISTS k k = %q, want %q", got, want)
	}
	if got, want := w.command("DEL", k, k), ":1\r\n"; string(got) != want {
		t.Fatalf("DEL k k = %q, want %q", got, want)
	}
	if got, want := w.command("EXISTS", k, k), ":0\r\n"; string(got) != want {
		t.Fatalf("EXISTS k k after delete = %q, want %q", got, want)
	}
	w.command("MSET", k, "first", k, "second")
	if got, want := w.command("GET", k), "$6\r\nsecond\r\n"; string(got) != want {
		t.Fatalf("MSET k first k second -> GET = %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// (c) migration fence
// ---------------------------------------------------------------------------

// migrWrapBackend answers SLOTSMGRT-EXEC-WRAPPER with "moved" (0) so the proxy
// then forwards the single-key command to the slot's backend.
func migrWrapBackend(t *testing.T) *redistest.Server {
	t.Helper()
	return redistest.NewServer(t, func(args []string) *redis.Resp {
		switch strings.ToUpper(args[0]) {
		case "SLOTSMGRT-EXEC-WRAPPER":
			return redistest.Array(redistest.Int("0"), redistest.OK())
		}
		return redistest.OK()
	})
}

func fillRouterSlots(t *testing.T, router *Router, addrs []string) {
	t.Helper()
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   addrs[i%len(addrs)],
			ForwardMethod: models.ForwardSync,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMultiKeyAggregateNeverMergesMigratingKey(t *testing.T) {
	const nShards = 2
	keys := aggKeys(nShards, 3)
	stable := newKVBackend().serve(t)
	source := migrWrapBackend(t)

	cfg := newProxyConfig()
	cfg.ProxyMultiKeyAggregate = true
	router := newAggRouter(t, cfg, []string{stable.Addr()})
	slot := aggSlot(keys[0][0])
	if err := router.FillSlot(&models.Slot{
		Id:            slot,
		BackendAddr:   stable.Addr(),
		MigrateFrom:   source.Addr(),
		ForwardMethod: models.ForwardSemiAsync,
	}); err != nil {
		t.Fatal(err)
	}
	sess := newWireSession(t, router, nil)

	args := []string{"MGET", keys[0][0], keys[1][0], keys[0][1]}
	sess.send(rawRespCommand(args...))
	sess.readN(1)

	// The migrating key must have gone through the wrapper on the source.
	if !commandExists(source.Commands(), []string{"SLOTSMGRT-EXEC-WRAPPER", keys[0][0], "MGET", keys[0][0]}) {
		t.Fatalf("migrating key did not use slotsmgrt wrapper, source commands = %v", source.Commands())
	}
	// ... and no merged MGET may contain it while the slot is migrating.
	for _, cmd := range stable.Commands() {
		if !strings.EqualFold(cmd[0], "MGET") {
			continue
		}
		for _, k := range cmd[1:] {
			if k == keys[0][0] && len(cmd) > 2 {
				t.Fatalf("migrating key was aggregated: %v", cmd)
			}
		}
	}
	if got := len(stable.Commands()); got == 0 {
		t.Fatal("stable backend received no command")
	}
	// The fallback path must not leave a single routing account behind.
	for i := range router.slots {
		if n := router.slots[i].inflightTotal(); n != 0 {
			t.Fatalf("slot %d still has %d in-flight routing accounts", i, n)
		}
	}
}

// TestMultiKeyAggregateConcurrentFillSlot races a FillSlot of other slots
// against a stream of aggregated multi-key commands: nothing may deadlock, the
// reply shape must stay stable, the migrating key must never be merged, and
// every routing account must be released at the end.
func TestMultiKeyAggregateConcurrentFillSlot(t *testing.T) {
	const nShards = 2
	keys := aggKeys(nShards, 3)
	stable := newKVBackend().serve(t)
	other := newKVBackend().serve(t)
	source := migrWrapBackend(t)

	cfg := newProxyConfig()
	cfg.ProxyMultiKeyAggregate = true
	router := newAggRouter(t, cfg, []string{stable.Addr()})
	migSlot := aggSlot(keys[0][0])
	if err := router.FillSlot(&models.Slot{
		Id:            migSlot,
		BackendAddr:   stable.Addr(),
		MigrateFrom:   source.Addr(),
		ForwardMethod: models.ForwardSemiAsync,
	}); err != nil {
		t.Fatal(err)
	}
	// A movable slot that is never the migrating one.
	moveSlot := aggSlot(keys[1][0])
	if moveSlot == migSlot {
		t.Fatal("test keys collide on one slot")
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			addr := stable.Addr()
			if i%2 == 1 {
				addr = other.Addr()
			}
			if err := router.FillSlot(&models.Slot{
				Id:            moveSlot,
				BackendAddr:   addr,
				ForwardMethod: models.ForwardSync,
			}); err != nil {
				t.Errorf("concurrent FillSlot: %v", err)
				return
			}
		}
	}()

	sess := newWireSession(t, router, nil)
	args := []string{"MGET", keys[0][0], keys[1][0], keys[0][1], keys[0][2]}
	for i := 0; i < 200; i++ {
		sess.send(rawRespCommand(args...))
		reply := sess.readN(1)
		if !bytes.HasPrefix(reply, []byte("*4\r\n")) {
			close(stop)
			wg.Wait()
			t.Fatalf("iteration %d: reply = %q, want a 4-element array", i, reply)
		}
	}
	close(stop)
	wg.Wait()

	for i := range router.slots {
		if n := router.slots[i].inflightTotal(); n != 0 {
			t.Fatalf("slot %d still has %d in-flight routing accounts", i, n)
		}
	}
	for _, cmd := range stable.Commands() {
		if !strings.EqualFold(cmd[0], "MGET") {
			continue
		}
		for _, k := range cmd[1:] {
			if k == keys[0][0] && len(cmd) > 2 {
				t.Fatalf("migrating key was aggregated: %v", cmd)
			}
		}
	}
}

// TestMultiKeyPlanDispatchKeepsFailedKey exercises the plan's safety net
// directly: a key that cannot be aggregated (its slot is migrating) still gets
// queued through the ordinary path while the remaining keys are merged.
func TestMultiKeyPlanDispatchKeepsFailedKey(t *testing.T) {
	keys := aggKeys(1, 3)
	migKey, stable1, stable2 := keys[0][0], keys[0][1], keys[0][2]
	stable := newKVBackend().serve(t)
	source := migrWrapBackend(t)

	cfg := newProxyConfig()
	cfg.ProxyMultiKeyAggregate = true
	router := newAggRouter(t, cfg, []string{stable.Addr()})
	if err := router.FillSlot(&models.Slot{
		Id:            aggSlot(migKey),
		BackendAddr:   stable.Addr(),
		MigrateFrom:   source.Addr(),
		ForwardMethod: models.ForwardSemiAsync,
	}); err != nil {
		t.Fatal(err)
	}

	parent := newRequest()
	parent.Multi = redisMultiBulk("MGET", migKey, stable1, stable2)
	parent.OpStr, parent.OpFlag = "MGET", opTable["MGET"].Flag
	parent.SessionID = 1
	sub := parent.MakeSubRequest(3)

	plan := newMultiKeyPlan(router, parent.Seed16())
	plan.add(0, parent, []byte(migKey))
	plan.add(1, parent, []byte(stable1))
	plan.add(2, parent, []byte(stable2))
	if len(plan.failed) != 1 || len(plan.groups) != 1 || len(plan.groups[0].idx) != 2 {
		t.Fatalf("plan = failed %v, groups %d", plan.failed, len(plan.groups))
	}
	if err := plan.dispatch(sub, func(dst *Request, idx []int) {
		dst.Multi = make([]*redis.Resp, 0, 1+len(idx))
		dst.Multi = append(dst.Multi, parent.Multi[0])
		for _, i := range idx {
			dst.Multi = append(dst.Multi, parent.Multi[i+1])
		}
	}); err != nil {
		t.Fatal(err)
	}
	parent.Batch.Wait()

	if !commandExists(source.Commands(), []string{"SLOTSMGRT-EXEC-WRAPPER", migKey, "MGET", migKey}) {
		t.Fatalf("failed key did not use the wrapper, source commands = %v", source.Commands())
	}
	merged := 0
	for _, cmd := range stable.Commands() {
		if strings.EqualFold(cmd[0], "MGET") && len(cmd) == 3 {
			merged++
		}
	}
	if merged != 1 {
		t.Fatalf("merged MGET count = %d, want 1; commands = %v", merged, stable.Commands())
	}
	for i := range router.slots {
		if n := router.slots[i].inflightTotal(); n != 0 {
			t.Fatalf("slot %d still has %d in-flight routing accounts", i, n)
		}
	}
}

// ---------------------------------------------------------------------------
// (d) ACL atomicity of a merged MSET
// ---------------------------------------------------------------------------

// aclMSetBackend models an ACL-enforcing backend: an MSET that names a denied
// key is rejected as a whole with the native NOPERM error and writes nothing.
func aclMSetBackend(t *testing.T, denied string, applied *int) *redistest.Server {
	t.Helper()
	store := newKVBackend()
	return redistest.NewServer(t, func(args []string) *redis.Resp {
		op := strings.ToUpper(args[0])
		switch op {
		case "AUTH", "SELECT":
			return redistest.OK()
		case "MSET":
			for i := 1; i+1 < len(args); i += 2 {
				if args[i] == denied {
					return redistest.Error("NOPERM this user has no permissions to access one of the keys used as arguments")
				}
			}
			*applied++
			return store.handle(args)
		}
		return store.handle(args)
	})
}

func TestMultiKeyAggregateACLRejectsMergedMSetAtomically(t *testing.T) {
	const nShards = 1
	keys := aggKeys(nShards, 4)
	denied := keys[0][3]
	applied := 0
	backend := aclMSetBackend(t, denied, &applied)

	cfg := newProxyConfig()
	cfg.CodisACLEnabled = true
	cfg.ProxyMultiKeyAggregate = true
	router := newAggRouter(t, cfg, []string{backend.Addr()})
	if err := router.SetACL(&models.ACL{
		Revision: 1,
		Enabled:  true,
		Users: []*models.ACLUser{{
			Name:           "app1",
			Enabled:        true,
			PasswordHashes: []string{models.ACLPasswordHash([]byte("secret"))},
			Rules:          []string{"+@all", "~*"},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	sess := newWireSession(t, router, nil)
	sess.send(rawRespCommand("AUTH", "app1", "secret"))
	if got := sess.readN(1); !bytes.Equal(got, []byte("+OK\r\n")) {
		t.Fatalf("AUTH = %q", got)
	}

	// Three allowed keys and one denied key on the same backend: the merged
	// MSET must be rejected as a whole with the backend's native error text.
	sess.send(rawRespCommand("MSET", keys[0][0], "a", keys[0][1], "b", denied, "c"))
	reply := sess.readN(1)
	want := "-NOPERM this user has no permissions to access one of the keys used as arguments\r\n"
	if string(reply) != want {
		t.Fatalf("merged MSET reply = %q, want %q", reply, want)
	}
	if n := backend.CountCommand("MSET"); n != 1 {
		t.Fatalf("backend MSET count = %d, want exactly 1 merged MSET", n)
	}
	if applied != 0 {
		t.Fatalf("denied merged MSET changed the backend %d times, want 0 (no partial write)", applied)
	}
	// The allowed keys must still be absent.
	sess.send(rawRespCommand("EXISTS", keys[0][0], keys[0][1]))
	if got, want := sess.readN(1), ":0\r\n"; string(got) != want {
		t.Fatalf("EXISTS after rejected MSET = %q, want %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// (e) zero-split fast path
// ---------------------------------------------------------------------------

func TestMultiKeyAggregateZeroSplitFastPath(t *testing.T) {
	const nShards = 1
	keys := aggKeys(nShards, 8)
	store := newKVBackend()
	backend := store.serve(t)

	cfg := newProxyConfig()
	cfg.ProxyMultiKeyAggregate = true
	router := newAggRouter(t, cfg, []string{backend.Addr()})
	sess := newWireSession(t, router, nil)

	args := []string{"MGET"}
	for _, k := range keys[0] {
		args = append(args, k)
	}
	sess.send(rawRespCommand(args...))
	reply := sess.readN(1)
	if !bytes.HasPrefix(reply, []byte("*8\r\n")) {
		t.Fatalf("MGET reply = %q, want an 8-element array", reply)
	}
	if n := backend.CountCommand("MGET"); n != 1 {
		t.Fatalf("backend MGET count = %d, want 1 (parent forwarded as-is)", n)
	}
	for i := range router.slots {
		if n := router.slots[i].inflightTotal(); n != 0 {
			t.Fatalf("slot %d still has %d in-flight routing accounts", i, n)
		}
	}
}

// TestMultiKeyAggregateFastPathNoSubRequest calls the handler directly to pin
// the requirement literally: zero sub-requests and no Coalesce.
func TestMultiKeyAggregateFastPathNoSubRequest(t *testing.T) {
	const nShards = 1
	keys := aggKeys(nShards, 6)
	store := newKVBackend()
	backend := store.serve(t)

	cfg := newProxyConfig()
	cfg.ProxyMultiKeyAggregate = true
	router := newAggRouter(t, cfg, []string{backend.Addr()})
	sess := newWireSession(t, router, nil)

	r := newRequest()
	r.Multi = redisMultiBulk(append([]string{"MGET"}, keys[0]...)...)
	r.OpStr, r.OpFlag = "MGET", opTable["MGET"].Flag
	r.SessionID = sess.session.Id
	r.seed = 12345
	r.Broken = &sess.session.broken

	if err := sess.session.handleRequestMGet(r, router); err != nil {
		t.Fatalf("handleRequestMGet: %v", err)
	}
	if r.Coalesce != nil {
		t.Fatal("zero-split fast path installed a Coalesce (sub-requests were made)")
	}
	r.Batch.Wait()
	if !r.IsDone() {
		t.Fatal("fast-path request never completed")
	}
	if !r.Resp.IsArray() || len(r.Resp.Array) != len(keys[0]) {
		t.Fatalf("reply = %v, want %d-element array", r.Resp, len(keys[0]))
	}
	if n := backend.CountCommand("MGET"); n != 1 {
		t.Fatalf("backend MGET count = %d, want 1", n)
	}
	for i := range router.slots {
		if n := router.slots[i].inflightTotal(); n != 0 {
			t.Fatalf("slot %d still has %d in-flight routing accounts", i, n)
		}
	}
}

// TestMultiKeyAggregateMergesPerShard pins the multi-shard merge itself: with
// three backends, one MGET of keys spread over all three produces exactly one
// MGET per backend that has at least two keys and single-key MGETs otherwise.
func TestMultiKeyAggregateMergesPerShard(t *testing.T) {
	const nShards = 3
	keys := aggKeys(nShards, 4)
	stores := make([]*kvBackend, nShards)
	srvs := make([]*redistest.Server, nShards)
	addrs := make([]string, nShards)
	for i := range stores {
		stores[i] = newKVBackend()
		srvs[i] = stores[i].serve(t)
		addrs[i] = srvs[i].Addr()
	}
	cfg := newProxyConfig()
	cfg.ProxyMultiKeyAggregate = true
	router := newAggRouter(t, cfg, addrs)
	sess := newWireSession(t, router, nil)

	args := []string{"MGET"}
	for i := range keys {
		args = append(args, keys[i][0], keys[i][1], keys[i][2])
	}
	sess.send(rawRespCommand(args...))
	if reply := sess.readN(1); !bytes.HasPrefix(reply, []byte("*9\r\n")) {
		t.Fatalf("MGET reply = %q, want a 9-element array", reply)
	}
	for i := 0; i < nShards; i++ {
		if n := srvs[i].CountCommand("MGET"); n != 1 {
			t.Fatalf("shard %d MGET count = %d, want 1 merged command", i, n)
		}
	}
}

// ---------------------------------------------------------------------------
// (f) mirror: the original argv is mirrored exactly once
// ---------------------------------------------------------------------------

func TestMultiKeyAggregateMirrorOriginalArgvOnce(t *testing.T) {
	const nShards = 2
	keys := aggKeys(nShards, 3)
	stores := make([]*kvBackend, nShards)
	addrs := make([]string, nShards)
	for i := range stores {
		stores[i] = newKVBackend()
		addrs[i] = stores[i].serve(t).Addr()
	}
	mirror := redistest.NewServer(t, func(args []string) *redis.Resp {
		return redistest.OK()
	})

	cfg := newProxyConfig()
	cfg.ProxyMultiKeyAggregate = true
	cfg.MirrorEnabled = true
	cfg.MirrorAddr = mirror.Addr()
	cfg.MirrorMode = MirrorModeAll
	cfg.MirrorTrigger = MirrorTriggerSuccess
	cfg.MirrorPingPeriod.Set(0)
	router := newAggRouter(t, cfg, addrs)
	sess := newWireSession(t, router, nil)

	// Aggregated (two shards) and fast path (one shard) in the same session.
	sess.send(rawRespCommand("MGET", keys[0][0], keys[1][0], keys[0][1]))
	sess.readN(1)
	sess.send(rawRespCommand("MGET", keys[0][0], keys[0][1], keys[0][2]))
	sess.readN(1)

	want := [][]string{
		{"MGET", keys[0][0], keys[1][0], keys[0][1]},
		{"MGET", keys[0][0], keys[0][1], keys[0][2]},
	}
	waitMirror(t, "mirrored MGETs", func() bool { return mirror.CountCommand("MGET") >= len(want) })
	cmds := mirror.Commands()
	var got [][]string
	for _, cmd := range cmds {
		if strings.EqualFold(cmd[0], "MGET") {
			got = append(got, cmd)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("mirror received %d MGETs, want %d: %v", len(got), len(want), got)
	}
	for i := range want {
		if !equalArgs(got[i], want[i]) {
			t.Fatalf("mirrored argv[%d] = %v, want %v", i, got[i], want[i])
		}
	}
}

func equalArgs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// (g) FIFO with aggregated and non-aggregated commands in one pipeline
// ---------------------------------------------------------------------------

func TestMultiKeyAggregatePipelineFIFO(t *testing.T) {
	const nShards = 3
	keys := aggKeys(nShards, 3)
	off := newAggWorld(t, false, nShards)
	on := newAggWorld(t, true, nShards)

	script := [][]string{
		{"SET", keys[0][0], "v0"},
		{"GET", keys[0][0]},
		{"MGET", keys[0][0], keys[1][0], keys[2][0]},
		{"MSET", keys[0][1], "a", keys[1][1], "b"},
		{"DEL", keys[0][1], keys[1][1], keys[2][1]},
		{"EXISTS", keys[0][0], keys[0][1], keys[2][0]},
		{"MGET", keys[0][0], keys[0][0]},
		{"GET", keys[1][0]},
		{"MGET", keys[0][0], keys[0][1], keys[0][2]},
	}
	var frame bytes.Buffer
	for _, cmd := range script {
		frame.Write(rawRespCommand(cmd...))
	}
	off.session.send(frame.Bytes())
	on.session.send(frame.Bytes())
	want := off.session.readN(len(script))
	got := on.session.readN(len(script))
	if !bytes.Equal(got, want) {
		t.Fatalf("pipelined replies differ:\n aggregated %q\n split      %q", got, want)
	}
}

// ---------------------------------------------------------------------------
// Hot key cache interaction: hits are served locally, misses aggregate, and
// the backfill still happens (so the merge never disables the cache).
// ---------------------------------------------------------------------------

func TestMultiKeyAggregateWithHotKeyCache(t *testing.T) {
	const nShards = 2
	keys := aggKeys(nShards, 2)
	k0, k1 := keys[0][0], keys[0][1]

	type hkWorld struct {
		world  *aggWorld
		srvs   []*redistest.Server
		router *Router
	}
	newWorld := func(aggregate bool) hkWorld {
		stores := make([]*kvBackend, nShards)
		srvs := make([]*redistest.Server, nShards)
		addrs := make([]string, nShards)
		for i := range stores {
			stores[i] = newKVBackend()
			srvs[i] = stores[i].serve(t)
			addrs[i] = srvs[i].Addr()
		}
		cfg := newProxyConfig()
		cfg.ProxyMultiKeyAggregate = aggregate
		cfg.HotKeyCacheEnabled = true
		cfg.HotKeyCacheKeys = []string{k0, k1}
		router := newAggRouter(t, cfg, addrs)
		return hkWorld{
			world:  &aggWorld{t: t, router: router, session: newWireSession(t, router, nil), stores: stores},
			srvs:   srvs,
			router: router,
		}
	}

	off := newWorld(false)
	on := newWorld(true)

	run := func(w hkWorld, args ...string) []byte {
		return w.world.command(args...)
	}
	for _, w := range []hkWorld{off, on} {
		run(w, "SET", k0, "v0")
		run(w, "SET", k1, "v1")
		run(w, "GET", k0) // prime the cache for k0
	}

	wantReply := run(off, "MGET", k0, k1)
	gotReply := run(on, "MGET", k0, k1)
	if !bytes.Equal(gotReply, wantReply) {
		t.Fatalf("MGET with a cache hit: aggregated %q != split %q", gotReply, wantReply)
	}
	if string(gotReply) != "*2\r\n$2\r\nv0\r\n$2\r\nv1\r\n" {
		t.Fatalf("MGET k0 k1 = %q", gotReply)
	}

	// Both keys are now cached, so the next MGET must reach no backend at all.
	beforeOff := totalCommands(off.srvs)
	beforeOn := totalCommands(on.srvs)
	if got := run(on, "MGET", k0, k1); !bytes.Equal(got, wantReply) {
		t.Fatalf("second MGET = %q, want %q", got, wantReply)
	}
	run(off, "MGET", k0, k1)
	if d := totalCommands(on.srvs) - beforeOn; d != 0 {
		t.Fatalf("aggregated MGET with two cache hits issued %d backend commands, want 0", d)
	}
	if d := totalCommands(off.srvs) - beforeOff; d != 0 {
		t.Fatalf("split MGET with two cache hits issued %d backend commands, want 0", d)
	}
}

func totalCommands(srvs []*redistest.Server) int {
	n := 0
	for _, srv := range srvs {
		n += len(srv.Commands())
	}
	return n
}

// ---------------------------------------------------------------------------
// SO_REUSEPORT listener
// ---------------------------------------------------------------------------

func TestListenProxyReusePort(t *testing.T) {
	proto := "tcp4"
	first, err := listenProxy(proto, "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listenProxy: %v", err)
	}
	defer first.Close()
	addr := first.Addr().String()

	second, err := listenProxy(proto, addr)
	if runtime.GOOS == "linux" {
		if err != nil {
			t.Fatalf("SO_REUSEPORT listener on %s failed to bind the same address: %v", addr, err)
		}
		defer second.Close()
		if runtime.GOOS == "linux" && second.Addr().String() != addr {
			t.Fatalf("second listener bound %s, want %s", second.Addr(), addr)
		}
	} else {
		// Everywhere else listenProxy is net.Listen verbatim: the duplicate
		// bind must fail exactly like net.Listen does.
		if err == nil {
			second.Close()
			t.Fatalf("duplicate bind of %s succeeded; the non-Linux fallback must be plain net.Listen", addr)
		}
		_, plainErr := net.Listen(proto, addr)
		if plainErr == nil {
			t.Fatalf("plain net.Listen unexpectedly bound %s", addr)
		}
		if err.Error() != plainErr.Error() {
			t.Fatalf("fallback error %q != net.Listen error %q", err, plainErr)
		}
		t.Logf("non-Linux (%s): listenProxy falls back to plain net.Listen, duplicate bind rejected as expected", runtime.GOOS)
	}
}

func TestListenProxyUnixSocketUnchanged(t *testing.T) {
	// A short path: unix socket paths are limited to ~104 bytes on darwin.
	addr := fmt.Sprintf("/tmp/codis-proxy-listen-%d.sock", os.Getpid())
	_ = os.Remove(addr)
	defer os.Remove(addr)
	l, err := listenProxy("unix", addr)
	if err != nil {
		t.Fatalf("listenProxy(unix): %v", err)
	}
	defer l.Close()
	c, err := net.Dial("unix", addr)
	if err != nil {
		t.Fatalf("dial unix listener: %v", err)
	}
	c.Close()
}

// ---------------------------------------------------------------------------
// benchmarks: 100-key MGET/MSET, switch off vs on
// ---------------------------------------------------------------------------

func benchMultiKeyArgs(cmd string, keys []string, values bool) []string {
	args := make([]string, 0, 1+2*len(keys))
	args = append(args, cmd)
	for i, k := range keys {
		args = append(args, k)
		if values {
			args = append(args, "v"+strconv.Itoa(i))
		}
	}
	return args
}

func benchMultiKeyRouter(tb testing.TB, aggregate bool, nShards int) (*Router, *Session, []*redistest.Server) {
	tb.Helper()
	addrs := make([]string, nShards)
	srvs := make([]*redistest.Server, nShards)
	for i := range srvs {
		srvs[i] = redistest.NewServer(tb, func(args []string) *redis.Resp {
			switch strings.ToUpper(args[0]) {
			case "MGET":
				items := make([]*redis.Resp, 0, len(args)-1)
				for range args[1:] {
					items = append(items, redistest.Bulk("v"))
				}
				return redis.NewArray(items)
			case "MSET":
				return redistest.OK()
			case "DEL":
				return redistest.Int("1")
			case "EXISTS":
				return redistest.Int("1")
			}
			return redistest.OK()
		})
		addrs[i] = srvs[i].Addr()
	}
	cfg := newProxyConfig()
	cfg.BackendNumberDatabases = 1
	cfg.ProxyMultiKeyAggregate = aggregate
	router := NewRouter(cfg)
	tb.Cleanup(router.Close)
	for i := 0; i < MaxSlotNum; i++ {
		if err := router.FillSlot(&models.Slot{
			Id:            i,
			BackendAddr:   addrs[i%nShards],
			ForwardMethod: models.ForwardSync,
		}); err != nil {
			tb.Fatal(err)
		}
	}
	router.Start()
	client, server := net.Pipe()
	tb.Cleanup(func() {
		client.Close()
		server.Close()
	})
	sess := NewSession(server, cfg)
	return router, sess, srvs
}

func benchMultiKey(b *testing.B, aggregate bool, nShards int, cmd string) {
	b.Helper()
	router, sess, _ := benchMultiKeyRouter(b, aggregate, nShards)
	keys := aggKeys(nShards, 100/nShards+1)
	var flat []string
	for i := range keys {
		flat = append(flat, keys[i]...)
	}
	flat = flat[:100]
	args := benchMultiKeyArgs(cmd, flat, cmd == "MSET")
	multi := redisMultiBulk(args...)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		r := newRequest()
		r.Multi = multi
		r.OpStr, r.OpFlag = cmd, opTable[cmd].Flag
		r.SessionID = 1
		r.seed = uint32(i)
		var err error
		switch cmd {
		case "MGET":
			err = sess.handleRequestMGet(r, router)
		case "MSET":
			err = sess.handleRequestMSet(r, router)
		}
		if err != nil {
			b.Fatal(err)
		}
		r.Batch.Wait()
		if r.Coalesce != nil {
			if err := r.Coalesce(); err != nil {
				b.Fatal(err)
			}
		}
		releaseRequest(r)
	}
}

func BenchmarkMultiKeyMGet100SingleShard(b *testing.B) {
	for _, aggregate := range []bool{false, true} {
		b.Run(map[bool]string{false: "off", true: "on"}[aggregate], func(b *testing.B) {
			benchMultiKey(b, aggregate, 1, "MGET")
		})
	}
}

func BenchmarkMultiKeyMGet100FourShards(b *testing.B) {
	for _, aggregate := range []bool{false, true} {
		b.Run(map[bool]string{false: "off", true: "on"}[aggregate], func(b *testing.B) {
			benchMultiKey(b, aggregate, 4, "MGET")
		})
	}
}

func BenchmarkMultiKeyMSet100SingleShard(b *testing.B) {
	for _, aggregate := range []bool{false, true} {
		b.Run(map[bool]string{false: "off", true: "on"}[aggregate], func(b *testing.B) {
			benchMultiKey(b, aggregate, 1, "MSET")
		})
	}
}

func BenchmarkMultiKeyMSet100FourShards(b *testing.B) {
	for _, aggregate := range []bool{false, true} {
		b.Run(map[bool]string{false: "off", true: "on"}[aggregate], func(b *testing.B) {
			benchMultiKey(b, aggregate, 4, "MSET")
		})
	}
}

// TestMultiKeyAggregateCommandCounts reports the exact backend command count of
// a 100-key MGET/MSET with the switch off and on (the sub-request count equals
// the backend command count except on the zero-split fast path, which sends the
// single parent command).
func TestMultiKeyAggregateCommandCounts(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping command-count measurement in -short mode")
	}
	for _, shards := range []int{1, 4} {
		for _, cmd := range []string{"MGET", "MSET"} {
			for _, aggregate := range []bool{false, true} {
				router, sess, srvs := benchMultiKeyRouter(t, aggregate, shards)
				keys := aggKeys(shards, 100/shards+1)
				var flat []string
				for i := range keys {
					flat = append(flat, keys[i]...)
				}
				flat = flat[:100]
				args := benchMultiKeyArgs(cmd, flat, cmd == "MSET")
				r := newRequest()
				r.Multi = redisMultiBulk(args...)
				r.OpStr, r.OpFlag = cmd, opTable[cmd].Flag
				r.SessionID = 1
				r.seed = 1
				var err error
				if cmd == "MGET" {
					err = sess.handleRequestMGet(r, router)
				} else {
					err = sess.handleRequestMSet(r, router)
				}
				if err != nil {
					t.Fatal(err)
				}
				r.Batch.Wait()
				if r.Coalesce != nil {
					if err := r.Coalesce(); err != nil {
						t.Fatal(err)
					}
				}
				total := 0
				for _, srv := range srvs {
					total += srv.CountCommand(cmd)
				}
				t.Logf("%s shards=%d aggregate=%v: backend %s commands = %d",
					cmd, shards, aggregate, cmd, total)
				releaseRequest(r)
			}
		}
	}
}
