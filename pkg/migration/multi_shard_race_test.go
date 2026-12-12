// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package migration

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

// TestMultiShardTaskBroadcastNoRace is the end-to-end regression guard for the
// two data races of the K4 WriteTo change.
//
//   - Every key-less command is broadcast to every target shard with the same
//     *entry.Entry pointer. The once-per-second keep-alive PING and
//     EmptyDBBeforeSync's FLUSHALL both take that path, so a multi-shard task
//     that runs longer than one second used to write e.SerializedSize from
//     several shard goroutines at once (and read it from their reply
//     goroutines): WARNING: DATA RACE under -race.
//   - One of the scanned keys carries a >256KiB payload, so the target write
//     cannot be buffered whole: bufio.Writer flushes in the middle of WriteTo,
//     exercising the zero-copy path with an entry that is observable by the
//     target while the lane is still writing. Pre-fix, WriteTo re-assigned
//     e.SerializedSize after that same entry was published to the reply
//     goroutine.
//
// The task is deliberately kept alive for ~3 seconds (4 slow SCAN rounds) so
// the keep-alive ticker fires more than once.
func TestMultiShardTaskBroadcastNoRace(t *testing.T) {
	if testing.Short() {
		t.Skip("multi-second keep-alive test skipped in -short mode")
	}

	// 300KiB > the 256KiB connection buffer, so WriteTo must flush mid-payload.
	bigPayload := "payload:" + strings.Repeat("x", 300*1024)
	const slowScan = 700 * time.Millisecond

	keys := []string{"ka", "kb", "kc", "kd", "big"}
	source := startFakeRedis(t, func(cmd []string) []byte {
		switch strings.ToUpper(cmd[0]) {
		case "PING":
			return respSimple("PONG")
		case "INFO":
			if len(cmd) > 1 && strings.EqualFold(cmd[1], "keyspace") {
				return respBulk("# Keyspace\ndb0:keys=5,expires=0,avg_ttl=0\n")
			}
			return respBulk("# Server\nredis_version:7.2.4\nrun_id:source\n")
		case "SCAN":
			// Four cursor round trips, ~700ms each: the task lives ~3s, i.e.
			// several keep-alive ticks.
			time.Sleep(slowScan)
			switch cmd[1] {
			case "0":
				return respScan("1", keys[:2]...)
			case "1":
				return respScan("2", keys[2:4]...)
			case "2":
				return respScan("3", keys[4:]...)
			default:
				return respScan("0")
			}
		case "DUMP":
			if cmd[1] == "big" {
				return respBulk(bigPayload)
			}
			return respBulk("payload:" + cmd[1])
		case "PTTL":
			return respInt(-1)
		}
		return respSimple("OK")
	})

	okHandler := func(id string) func([]string) []byte {
		return func(cmd []string) []byte {
			if strings.EqualFold(cmd[0], "INFO") {
				return respBulk("redis_version:7.2.4\nrun_id:" + id + "\n")
			}
			if strings.EqualFold(cmd[0], "PING") {
				return respSimple("PONG")
			}
			return respSimple("OK")
		}
	}
	shardA := startFakeRedis(t, okHandler("left"))
	shardB := startFakeRedis(t, okHandler("right"))

	dir := t.TempDir()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(cwd) })

	spec := &Spec{
		ID:     "job-multishard-race",
		Name:   "multishard race",
		Mode:   ModeScan,
		Source: Endpoint{Kind: EndpointStandalone, Address: source.addr},
		Target: Endpoint{
			Kind: EndpointStatic,
			Shards: []Shard{
				{Address: shardA.addr, Slots: []SlotRange{{Start: 0, End: 511}}},
				{Address: shardB.addr, Slots: []SlotRange{{Start: 512, End: 1023}}},
			},
		},
		Advanced: Advanced{
			Dir:               dir,
			LogLevel:          "warn",
			RestoreBehavior:   RestoreRewrite,
			EmptyDBBeforeSync: true, // broadcasts FLUSHALL to every shard
			ScanCount:         17,
			ScanDumpParallel:  2,
			ScanQueueSize:     64,
			WriterParallel:    4,
		},
	}

	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- Run(context.Background(), spec) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("Run did not finish")
	}
	elapsed := time.Since(start)
	if elapsed < time.Second {
		t.Fatalf("the task finished in %v; it must outlive the 1s keep-alive ticker to exercise the broadcast", elapsed)
	}

	// Every target shard must have been written: the data is routed by Codis
	// slot, and both shards own half of the keyspace.
	for name, target := range map[string]*fakeRedis{"shardA": shardA, "shardB": shardB} {
		if !target.hasCommand("FLUSHALL") {
			t.Fatalf("%s never received the broadcast FLUSHALL of empty_db_before_sync: %v", name, target.commands())
		}
	}

	// The keep-alive PING is broadcast to both shards once per tick. Each
	// connection sends one handshake PING, so anything above the lane count is
	// a keep-alive.
	const lanes = 4
	keepAlives := 0
	for name, target := range map[string]*fakeRedis{"shardA": shardA, "shardB": shardB} {
		pings := 0
		for _, cmd := range target.commands() {
			if strings.EqualFold(cmd[0], "PING") {
				pings++
			}
		}
		if pings <= lanes {
			t.Fatalf("%s saw %d PINGs for %d lanes: no keep-alive tick was broadcast while the task ran %v",
				name, pings, lanes, elapsed.Round(time.Millisecond))
		}
		keepAlives += pings - lanes
	}
	if keepAlives < 4 {
		t.Fatalf("only %d keep-alive PINGs reached the shards over %v, want at least 4 (two ticks x two shards)",
			keepAlives, elapsed.Round(time.Millisecond))
	}

	// Data consistency: every scanned key was restored somewhere, including the
	// >256KiB one.
	all := append(shardA.commands(), shardB.commands()...)
	for _, key := range keys {
		found := false
		for _, cmd := range all {
			if strings.EqualFold(cmd[0], "RESTORE") && len(cmd) > 3 && cmd[1] == key {
				found = true
				if key == "big" && cmd[3] != bigPayload {
					t.Fatalf("the large RESTORE payload is %d bytes, want %d", len(cmd[3]), len(bigPayload))
				}
			}
		}
		if !found {
			t.Fatalf("key %q was never restored to any shard", key)
		}
	}

	t.Logf("multi-shard task ran %v, %d keep-alive PINGs broadcast, %d commands per shard",
		elapsed.Round(time.Millisecond), keepAlives, len(all)/2)
}
