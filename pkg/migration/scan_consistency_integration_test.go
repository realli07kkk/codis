// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package migration

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	redisc "github.com/CodisLabs/codis/pkg/utils/redis"
)

// scanKeysForTest enumerates every key of one database through SCAN.
func scanKeysForTest(t *testing.T, c *redisc.Client, db int) []string {
	t.Helper()
	if _, err := c.Do("SELECT", db); err != nil {
		t.Fatalf("select db %d: %v", db, err)
	}
	cursor := "0"
	keys := make([]string, 0)
	for {
		reply, err := c.Do("SCAN", cursor, "COUNT", 1000)
		if err != nil {
			t.Fatalf("scan db %d: %v", db, err)
		}
		array, ok := reply.([]any)
		if !ok || len(array) != 2 {
			t.Fatalf("unexpected SCAN reply %T %v", reply, reply)
		}
		cursor = fmt.Sprint(array[0])
		for _, item := range array[1].([]any) {
			keys = append(keys, fmt.Sprint(item))
		}
		if cursor == "0" {
			return keys
		}
	}
}

// TestScanMigrationConsistency runs a real SCAN-mode migration between two
// codis-server instances and compares the target with the source key by key: the
// keys of several DBs, keys without and with a TTL, a hash, a list, a key that
// was overwritten before the scan and a key that was deleted before the scan.
func TestScanMigrationConsistency(t *testing.T) {
	src := startTestValkeyCodisServer(t)
	dst := startTestValkeyCodisServer(t)
	sc := dialTestServer(t, src.addr)
	dc := dialTestServer(t, dst.addr)

	const db0Keys = 200
	const db3Keys = 50

	mustDo(t, sc, "SELECT", 0)
	for i := 0; i < db0Keys; i++ {
		key := fmt.Sprintf("k:%04d", i)
		mustDo(t, sc, "SET", key, fmt.Sprintf("v:%d", i))
		if i%10 == 0 {
			mustDo(t, sc, "PEXPIRE", key, 600000)
		}
	}
	// Overwritten before the scan: the final value must win.
	mustDo(t, sc, "SET", "k:0005", "v:rewritten")
	// Deleted before the scan: it must not appear on the target at all.
	mustDo(t, sc, "SET", "k:0006", "v:deleted")
	mustDo(t, sc, "DEL", "k:0006")
	mustDo(t, sc, "HSET", "h:1", "f1", "a", "f2", "b", "f3", "c")
	mustDo(t, sc, "RPUSH", "l:1", "x", "y", "z")

	mustDo(t, sc, "SELECT", 3)
	for i := 0; i < db3Keys; i++ {
		mustDo(t, sc, "SET", fmt.Sprintf("s:%03d", i), fmt.Sprintf("sv:%d", i))
	}
	mustDo(t, sc, "SET", "only-in-db3", "yes")

	// Keys that are rewritten while the scan is running. SCAN mode (without KSN)
	// does not promise to capture concurrent writes, so the target may hold either
	// the old or the new value — but every key must exist and no value may be torn.
	const racingKeys = 500
	mustDo(t, sc, "SELECT", 0)
	for i := 0; i < racingKeys; i++ {
		mustDo(t, sc, "SET", fmt.Sprintf("c:%04d", i), fmt.Sprintf("orig:%d", i))
	}

	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	spec := &Spec{
		ID:     "job-scan-consistency",
		Name:   "scan consistency",
		Mode:   ModeScan,
		Source: Endpoint{Kind: EndpointStandalone, Address: src.addr},
		Target: Endpoint{Kind: EndpointStandalone, Address: dst.addr},
		Advanced: Advanced{
			Dir:              dir,
			LogLevel:         "warn",
			RestoreBehavior:  RestoreRewrite,
			ScanCount:        17,
			ScanDumpParallel: 3,
			ScanQueueSize:    512,
		},
	}
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), spec) }()

	// Rewrite the racing keys while the scan is running.
	racer := dialTestServer(t, src.addr)
	racerDone := make(chan struct{})
	go func() {
		defer close(racerDone)
		_, _ = racer.Do("SELECT", 0)
		time.Sleep(2 * time.Millisecond)
		for i := 0; i < racingKeys; i++ {
			_, _ = racer.Do("SET", fmt.Sprintf("c:%04d", i), fmt.Sprintf("new:%d", i))
		}
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(120 * time.Second):
		t.Fatal("scan migration did not finish")
	}

	// Join the racer before the test returns: its client is closed by a
	// t.Cleanup, and closing it while the goroutine can still issue commands is
	// a data race inside the connection pool.
	<-racerDone

	// DB 0: values, TTL presence and the deleted key.
	mustDo(t, dc, "SELECT", 0)
	for i := 0; i < db0Keys; i++ {
		key := fmt.Sprintf("k:%04d", i)
		if i == 6 {
			if got := mustDo(t, dc, "GET", key); got != nil {
				t.Fatalf("deleted key %s was restored: %v", key, got)
			}
			continue
		}
		want := fmt.Sprintf("v:%d", i)
		if i == 5 {
			want = "v:rewritten"
		}
		if got := mustDo(t, dc, "GET", key); got != want {
			t.Fatalf("target %s = %v, want %q", key, got, want)
		}
		pttl, ok := mustDo(t, dc, "PTTL", key).(int64)
		if !ok {
			t.Fatalf("PTTL %s: unexpected reply type", key)
		}
		if i%10 == 0 {
			if pttl <= 0 || pttl > 600000 {
				t.Fatalf("target %s has no TTL (pttl=%d), source had one", key, pttl)
			}
		} else if pttl != -1 {
			t.Fatalf("target %s gained a TTL (pttl=%d)", key, pttl)
		}
	}
	if got := mustDo(t, dc, "HGET", "h:1", "f2"); got != "b" {
		t.Fatalf("hash h:1 f2 = %v, want b", got)
	}
	if got := mustDo(t, dc, "HGET", "h:1", "f3"); got != "c" {
		t.Fatalf("hash h:1 f3 = %v, want c", got)
	}
	if got := mustDo(t, dc, "LLEN", "l:1"); got != int64(3) {
		t.Fatalf("list l:1 len = %v, want 3", got)
	}
	// DB separation: DB 0 must not receive the DB 3 keys.
	if got := mustDo(t, dc, "GET", "only-in-db3"); got != nil {
		t.Fatalf("db3 key leaked into db0: %v", got)
	}
	if got := mustDo(t, dc, "GET", "s:000"); got != nil {
		t.Fatalf("db3 key s:000 leaked into db0: %v", got)
	}

	// DB 3.
	mustDo(t, dc, "SELECT", 3)
	for i := 0; i < db3Keys; i++ {
		key := fmt.Sprintf("s:%03d", i)
		if got := mustDo(t, dc, "GET", key); got != fmt.Sprintf("sv:%d", i) {
			t.Fatalf("target db3 %s = %v", key, got)
		}
	}
	if got := mustDo(t, dc, "GET", "only-in-db3"); got != "yes" {
		t.Fatalf("db3 only-in-db3 = %v, want yes", got)
	}
	// DB 0 keys must not be duplicated into DB 3.
	if got := mustDo(t, dc, "GET", "k:0000"); got != nil {
		t.Fatalf("db0 key leaked into db3: %v", got)
	}

	// The target must not hold anything the source does not have in DB 3.
	if got := len(scanKeysForTest(t, dc, 3)); got != db3Keys+1 {
		t.Fatalf("target db3 holds %d keys, want %d", got, db3Keys+1)
	}

	// Keys rewritten during the scan: present with either the old or the new value.
	mustDo(t, dc, "SELECT", 0)
	oldValues, newValues := 0, 0
	for i := 0; i < racingKeys; i++ {
		key := fmt.Sprintf("c:%04d", i)
		got := mustDo(t, dc, "GET", key)
		switch got {
		case fmt.Sprintf("orig:%d", i):
			oldValues++
		case fmt.Sprintf("new:%d", i):
			newValues++
		default:
			t.Fatalf("racing key %s = %v, want the old or the new value", key, got)
		}
	}
	if oldValues+newValues != racingKeys {
		t.Fatalf("racing keys: %d old + %d new != %d", oldValues, newValues, racingKeys)
	}
	t.Logf("racing keys: %d kept the pre-scan value, %d captured the concurrent rewrite", oldValues, newValues)
}
