// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"strings"
	"sync"
	"testing"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/proxy/redis"
	"github.com/CodisLabs/codis/pkg/proxy/redis/redistest"
)

type valkeyCommandCase struct {
	name string
	flag OpFlag
	args []string // argv[2:], argv[1] is always the key
}

var valkeyCommandCases = []valkeyCommandCase{
	{"INCREX", FlagWrite, []string{"BYINT", "5"}},
	{"DELIFEQ", FlagWrite, []string{"v"}},
	{"PHSET", FlagWrite, []string{"/a", "FIELDS", "1", "f", "v"}},
	{"PHMSET", FlagWrite, []string{"/a", "FIELDS", "1", "f", "v"}},
	{"PHDEL", FlagWrite, []string{"/a"}},
	{"PHPATHDEL", FlagWrite, []string{"/a", "WITHSUBPATHS"}},
	{"PHGET", 0, []string{"/a", "f"}},
	{"PHMGET", 0, []string{"/a", "FIELDS", "1", "f"}},
	{"PHGETALL", 0, []string{"/a"}},
	{"PHPATHCOUNT", 0, nil},
	{"PHPATHEXISTS", 0, []string{"/a"}},
	{"PHPATHSCAN", FlagMasterOnly, []string{"0"}},
	{"PHPREFIXES", 0, []string{"query"}},
	{"PHSCAN", FlagMasterOnly, []string{"/a", "0"}},
}

func valkeyCommandMulti(name string, args []string) []*redis.Resp {
	return redisMultiBulk(append([]string{name}, args...)...)
}

func TestValkeyCommandOpInfo(t *testing.T) {
	if len(valkeyCommandCases) != 14 {
		t.Fatalf("valkey command cases = %d, want 14", len(valkeyCommandCases))
	}
	seen := make(map[string]bool)
	for _, tt := range valkeyCommandCases {
		seen[tt.name] = true
		for _, name := range []string{tt.name, strings.ToLower(tt.name)} {
			opstr, flag, err := getOpInfo(valkeyCommandMulti(name, tt.args))
			if err != nil {
				t.Fatal(err)
			}
			if opstr != tt.name || flag != tt.flag {
				t.Fatalf("%s => opstr=%s flag=%d, want %s/%d", name, opstr, flag, tt.name, tt.flag)
			}
		}
	}
	if len(seen) != 14 {
		t.Fatalf("duplicated valkey command names, unique = %d, want 14", len(seen))
	}
	if len(valkeyCommandSpecs) != 14 {
		t.Fatalf("valkeyCommandSpecs = %d entries, want 14", len(valkeyCommandSpecs))
	}
}

func TestValkeyCommandHashKeyIsFirstArgument(t *testing.T) {
	key := "key-{tag}"
	for _, tt := range valkeyCommandCases {
		multi := redisMultiBulk(append([]string{tt.name, key}, tt.args...)...)
		opstr, _, err := getOpInfo(multi)
		if err != nil {
			t.Fatal(err)
		}
		if hkey := getHashKey(multi, opstr); string(hkey) != key {
			t.Fatalf("%s hash key = %q, want %q", tt.name, hkey, key)
		}
	}
}

func TestSessionValkeyPathHashRoutesByKeyNotPath(t *testing.T) {
	key, path := "phkey", "/path/one"
	for Hash([]byte(key))%MaxSlotNum == Hash([]byte(path))%MaxSlotNum {
		key += "x"
	}

	expected := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if args[1] != key {
			t.Fatalf("unexpected backend key: %v", args)
		}
		switch strings.ToUpper(args[0]) {
		case "PHGETALL":
			return redistest.Bulk("v")
		case "PHMGET":
			return redistest.Array(redistest.Bulk("v"))
		case "PHSCAN":
			return redistest.Array(redistest.Bulk("0"), redistest.Array(redistest.Bulk(path)))
		default:
			return redistest.OK()
		}
	})
	wrong := redistest.NewServer(t, func(args []string) *redistest.Resp {
		t.Fatalf("Path Hash command routed by path instead of key: %v", args)
		return nil
	})

	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	defer router.Close()
	fillStreamSlot(t, router, key, &models.Slot{BackendAddr: expected.Addr()})
	fillStreamSlot(t, router, path, &models.Slot{BackendAddr: wrong.Addr()})
	waitBackendConn(t, router, expected.Addr(), false)
	waitBackendConn(t, router, wrong.Addr(), false)

	session := &Session{config: config}
	if resp := streamCall(t, session, router, "PHGETALL", key, path); !resp.IsBulkBytes() || string(resp.Value) != "v" {
		t.Fatalf("PHGETALL resp = %s %q", resp.Type, resp.Value)
	}
	if resp := streamCall(t, session, router, "PHMGET", key, path, "FIELDS", "1", "f"); !resp.IsArray() {
		t.Fatalf("PHMGET resp = %s %q", resp.Type, resp.Value)
	}
	if resp := streamCall(t, session, router, "PHSCAN", key, path, "0"); !resp.IsArray() {
		t.Fatalf("PHSCAN resp = %s %q", resp.Type, resp.Value)
	}
	for _, name := range []string{"PHGETALL", "PHMGET", "PHSCAN"} {
		if expected.CountCommand(name) != 1 || wrong.CountCommand(name) != 0 {
			t.Fatalf("%s counts: expected=%d wrong=%d", name, expected.CountCommand(name), wrong.CountCommand(name))
		}
	}
}

func TestSessionValkeyReadWriteReplicaMasterRouting(t *testing.T) {
	for _, name := range []string{"PHSCAN", "PHPATHSCAN"} {
		if !valkeyCommandSpecs[name].IsMasterOnly() {
			t.Fatalf("%s flag = %d, want master-only", name, valkeyCommandSpecs[name])
		}
	}

	key := "phkey"
	var primaryCommands, replicaCommands int
	primary := redistest.NewServer(t, func(args []string) *redistest.Resp {
		primaryCommands++
		if args[1] != key {
			t.Fatalf("unexpected primary key: %v", args)
		}
		switch strings.ToUpper(args[0]) {
		case "DELIFEQ":
			return redistest.Int("1")
		case "PHSCAN", "PHPATHSCAN":
			return redistest.Array(redistest.Bulk("0"), redistest.Array())
		}
		t.Fatalf("unexpected primary command: %v", args)
		return nil
	})
	replica := redistest.NewServer(t, func(args []string) *redistest.Resp {
		replicaCommands++
		if strings.ToUpper(args[0]) != "PHPATHCOUNT" || args[1] != key {
			t.Fatalf("unexpected replica command: %v", args)
		}
		return redistest.Int("3")
	})

	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	defer router.Close()
	fillStreamSlot(t, router, key, &models.Slot{
		BackendAddr:        primary.Addr(),
		ReplicaGroups:      [][]string{{replica.Addr()}},
		ForwardMethod:      models.ForwardSync,
		BackendAddrGroupId: 1,
	})
	waitBackendConn(t, router, primary.Addr(), false)
	waitBackendConn(t, router, replica.Addr(), true)

	session := &Session{config: config}
	if resp := streamCall(t, session, router, "PHPATHCOUNT", key); !resp.IsInt() {
		t.Fatalf("PHPATHCOUNT resp = %s %q", resp.Type, resp.Value)
	}
	if resp := streamCall(t, session, router, "DELIFEQ", key, "v"); !resp.IsInt() {
		t.Fatalf("DELIFEQ resp = %s %q", resp.Type, resp.Value)
	}
	// The SCAN family is cursor-based, so the cursor requests must stay on the
	// primary even though the slot has a healthy replica.
	for _, call := range []struct {
		name string
		args []string
	}{
		{"PHSCAN", []string{"/a", "0"}},
		{"PHPATHSCAN", []string{"0"}},
	} {
		argv := append([]string{call.name, key}, call.args...)
		if resp := streamCall(t, session, router, argv...); !resp.IsArray() {
			t.Fatalf("%s resp = %s %q", call.name, resp.Type, resp.Value)
		}
	}
	if primaryCommands != 3 || replicaCommands != 1 {
		t.Fatalf("primaryCommands=%d replicaCommands=%d, want 3/1", primaryCommands, replicaCommands)
	}
}

func TestMsetexRejected(t *testing.T) {
	opstr, flag, err := getOpInfo(redisMultiBulk("msetex", "2", "a", "1", "b", "2"))
	if err != nil {
		t.Fatal(err)
	}
	if opstr != "MSETEX" || !flag.IsNotAllowed() {
		t.Fatalf("MSETEX => opstr=%s flag=%d, want MSETEX/FlagNotAllow", opstr, flag)
	}

	s := redistest.NewServer(t, func(args []string) *redistest.Resp {
		t.Fatalf("MSETEX reached backend: %v", args)
		return nil
	})
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	defer router.Close()
	fillStreamSlot(t, router, "2", &models.Slot{BackendAddr: s.Addr()})
	waitBackendConn(t, router, s.Addr(), false)

	session := &Session{config: config}
	r := &Request{
		Multi:    redisMultiBulk("MSETEX", "2", "a", "1", "b", "2"),
		Batch:    &sync.WaitGroup{},
		Database: session.getDatabase(),
	}
	err = session.handleRequest(r, router)
	if err == nil || !strings.Contains(err.Error(), "command 'MSETEX' is not allowed") {
		t.Fatalf("MSETEX error = %v, want not-allowed", err)
	}
	if s.CountCommand("MSETEX") != 0 {
		t.Fatalf("MSETEX reached backend %d times", s.CountCommand("MSETEX"))
	}
}

func TestHelloRejected(t *testing.T) {
	opstr, flag, err := getOpInfo(redisMultiBulk("hello", "3"))
	if err != nil {
		t.Fatal(err)
	}
	if opstr != "HELLO" || !flag.IsNotAllowed() {
		t.Fatalf("HELLO => opstr=%s flag=%d, want HELLO/FlagNotAllow", opstr, flag)
	}

	s := redistest.NewServer(t, func(args []string) *redistest.Resp {
		t.Fatalf("HELLO reached backend: %v", args)
		return nil
	})
	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	defer router.Close()
	fillStreamSlot(t, router, "3", &models.Slot{BackendAddr: s.Addr()})
	waitBackendConn(t, router, s.Addr(), false)

	session := &Session{config: config}
	r := &Request{
		Multi:    redisMultiBulk("HELLO", "3"),
		Batch:    &sync.WaitGroup{},
		Database: session.getDatabase(),
	}
	err = session.handleRequest(r, router)
	if err == nil || !strings.Contains(err.Error(), "command 'HELLO' is not allowed") {
		t.Fatalf("HELLO error = %v, want not-allowed", err)
	}
	if s.CountCommand("HELLO") != 0 {
		t.Fatalf("HELLO reached backend %d times", s.CountCommand("HELLO"))
	}
}

func TestValkeyUnknownCommandLegacyPath(t *testing.T) {
	opstr, flag, err := getOpInfo(redisMultiBulk("phunknown", "key", "arg"))
	if err != nil {
		t.Fatal(err)
	}
	if opstr != "PHUNKNOWN" || flag != FlagMayWrite {
		t.Fatalf("unknown command => opstr=%s flag=%d, want PHUNKNOWN/%d", opstr, flag, FlagMayWrite)
	}

	key := "legacy-key"
	expected := redistest.NewServer(t, func(args []string) *redistest.Resp {
		if strings.ToUpper(args[0]) != "PHUNKNOWN" || args[1] != key {
			t.Fatalf("unexpected legacy backend command: %v", args)
		}
		return redistest.OK()
	})
	wrong := redistest.NewServer(t, func(args []string) *redistest.Resp {
		t.Fatalf("legacy command routed by non-key argument: %v", args)
		return nil
	})

	config := newProxyConfig()
	config.BackendNumberDatabases = 1
	router := NewRouter(config)
	defer router.Close()
	fillStreamSlot(t, router, key, &models.Slot{BackendAddr: expected.Addr()})
	fillStreamSlot(t, router, "arg", &models.Slot{BackendAddr: wrong.Addr()})
	waitBackendConn(t, router, expected.Addr(), false)
	waitBackendConn(t, router, wrong.Addr(), false)

	session := &Session{config: config}
	if resp := streamCall(t, session, router, "PHUNKNOWN", key, "arg"); !resp.IsString() {
		t.Fatalf("PHUNKNOWN resp = %s %q", resp.Type, resp.Value)
	}
	if expected.CountCommand("PHUNKNOWN") != 1 || wrong.CountCommand("PHUNKNOWN") != 0 {
		t.Fatalf("legacy counts: expected=%d wrong=%d", expected.CountCommand("PHUNKNOWN"), wrong.CountCommand("PHUNKNOWN"))
	}
}
