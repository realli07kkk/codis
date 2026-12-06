// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/filter"
	"github.com/CodisLabs/codis/pkg/shake/status"
	"github.com/CodisLabs/codis/pkg/shake/writer"
)

// ---------------------------------------------------------------------------
// defect 1: the barrier must bypass the filter and the Lua transform
// ---------------------------------------------------------------------------

// TestBarrierBypassesFilterAndLua is the regression guard: under any command /
// group / db filter, or with a configured Lua function, the pipeline must still
// forward the barrier entry unchanged (Barrier=true, same pointer) and the
// writer must be able to drain on it.
func TestBarrierBypassesFilterAndLua(t *testing.T) {
	const luaScript = `shake.call(DB, ARGV)`

	cases := []struct {
		name   string
		mutate func()
		lua    bool
	}{
		{"block_command PING", func() { config.Opt.Filter.BlockCommand = []string{"PING"} }, false},
		{"allow_command SET only", func() { config.Opt.Filter.AllowCommand = []string{"SET"} }, false},
		{"block_command_group connection", func() { config.Opt.Filter.BlockCommandGroup = []string{"connection"} }, false},
		{"allow_db without 0", func() { config.Opt.Filter.AllowDB = []int{7} }, false},
		{"lua function", func() { config.Opt.Filter.Function = luaScript }, true},
		{"all of the above", func() {
			config.Opt.Filter.BlockCommand = []string{"PING"}
			config.Opt.Filter.BlockCommandGroup = []string{"connection"}
			config.Opt.Filter.AllowDB = []int{7}
			config.Opt.Filter.AllowCommand = []string{"SET"}
			config.Opt.Filter.Function = luaScript
		}, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withDefaultConfig(t)
			tc.mutate()

			var runtime *filter.Runtime
			if tc.lua {
				runtime = filter.NewFunctionFilter(config.Opt.Filter.Function)
			}
			w := &countingWriter{}
			p := newCommandPipeline(&Spec{Target: Endpoint{Kind: EndpointStandalone}}, w, runtime, 0, new(status.EntryCount))

			barrier := entry.NewBarrierEntry(0)
			p.process(barrier)

			if w.writes != 1 {
				t.Fatalf("barrier writes = %d, want 1: the filter/Lua stage dropped it", w.writes)
			}
			if w.last != barrier {
				t.Fatal("pipeline rebuilt the barrier entry: the Lua function turned it into a real command")
			}
			if !w.last.Barrier {
				t.Fatal("Barrier flag lost through the pipeline")
			}
			if p.logCount.ReadCount != 0 || p.logCount.WriteCount != 0 {
				t.Fatalf("barrier counted as read/write: read=%d write=%d", p.logCount.ReadCount, p.logCount.WriteCount)
			}
		})
	}
}

// statusTotals reads the global status counters through the real HTTP handler,
// so the test observes exactly what the dashboard would.
func statusTotals(t *testing.T) (read, write uint64) {
	t.Helper()
	rec := httptest.NewRecorder()
	status.Handler(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	var doc struct {
		TotalEntriesCount struct {
			ReadCount  uint64 `json:"read_count"`
			WriteCount uint64 `json:"write_count"`
		} `json:"total_entries_count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	return doc.TotalEntriesCount.ReadCount, doc.TotalEntriesCount.WriteCount
}

// TestBarrierNotCountedInStatus checks the status-port counters too: the barrier
// must not add a read or a write, while a normal command still does.
func TestBarrierNotCountedInStatus(t *testing.T) {
	withDefaultConfig(t)

	beforeRead, beforeWrite := statusTotals(t)

	w := &countingWriter{}
	// statusPort != 0 enables the status counters on the pipeline.
	p := newCommandPipeline(&Spec{Target: Endpoint{Kind: EndpointStandalone}}, w, nil, 1, new(status.EntryCount))
	p.process(entry.NewBarrierEntry(0))

	afterRead, afterWrite := statusTotals(t)
	if afterRead != beforeRead || afterWrite != beforeWrite {
		t.Fatalf("barrier changed status counters: read %d->%d write %d->%d", beforeRead, afterRead, beforeWrite, afterWrite)
	}

	e := entry.NewEntry()
	e.Argv = []string{"SET", "status:key", "v"}
	p.process(e)
	gotRead, gotWrite := statusTotals(t)
	if gotRead != afterRead+1 || gotWrite != afterWrite+1 {
		t.Fatalf("a normal command must still count: read %d->%d write %d->%d", afterRead, gotRead, afterWrite, gotWrite)
	}
}

// TestBarrierReachesRedisWriterUnderFilters drives the real multi-lane Redis
// writer: with BlockCommand PING, a blocked "connection" group and a Lua
// function configured, the barrier must still reach the writer (draining every
// lane) and must not be sent to the target as a PING.
func TestBarrierReachesRedisWriterUnderFilters(t *testing.T) {
	prevLevel := zerolog.GlobalLevel()
	zerolog.SetGlobalLevel(zerolog.WarnLevel)
	t.Cleanup(func() { zerolog.SetGlobalLevel(prevLevel) })

	const parallel = 4
	target := startFakeRedis(t, func(cmd []string) []byte {
		if strings.EqualFold(cmd[0], "PING") {
			return respSimple("PONG")
		}
		return respSimple("OK")
	})

	withDefaultConfig(t)
	const luaScript = `shake.call(DB, ARGV)`
	config.Opt.Filter.BlockCommand = []string{"PING"}
	config.Opt.Filter.BlockCommandGroup = []string{"connection"}
	config.Opt.Filter.Function = luaScript
	runtime := filter.NewFunctionFilter(luaScript)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rw := writer.NewRedisStandaloneWriter(ctx, &writer.RedisWriterOptions{
		Address:        target.addr,
		WriterParallel: parallel,
	})
	rw.StartWrite(ctx)
	p := newCommandPipeline(&Spec{Target: Endpoint{Kind: EndpointStandalone}}, rw, runtime, 0, new(status.EntryCount))

	const n = 200
	for i := 0; i < n; i++ {
		e := entry.NewEntry()
		e.Argv = []string{"RESTORE", fmt.Sprintf("phase:%03d", i), "0", fmt.Sprintf("rdb-%03d", i), "REPLACE"}
		p.process(e)
	}
	p.process(entry.NewBarrierEntry(0))
	e := entry.NewEntry()
	e.Argv = []string{"SET", "phase:000", "aof"}
	p.process(e)
	rw.Close()

	commands := target.commands()
	pings := 0
	lastRestore, setIdx := -1, -1
	for i, cmd := range commands {
		switch {
		case strings.EqualFold(cmd[0], "PING"):
			pings++
		case strings.EqualFold(cmd[0], "RESTORE"):
			lastRestore = i
		case strings.EqualFold(cmd[0], "SET") && len(cmd) > 1 && cmd[1] == "phase:000":
			setIdx = i
		}
	}
	if pings != parallel {
		t.Fatalf("target saw %d PINGs, want %d handshake PINGs: the barrier was sent as a real PING", pings, parallel)
	}
	if setIdx < 0 {
		t.Fatal("the incremental SET never reached the target")
	}
	if lastRestore < 0 {
		t.Fatal("no RESTORE reached the target")
	}
	if setIdx < lastRestore {
		t.Fatalf("the incremental SET (#%d) was applied before the last snapshot RESTORE (#%d): the barrier did not drain the lanes", setIdx, lastRestore)
	}
}

// ---------------------------------------------------------------------------
// defect 4: target_redis_max_qps absent vs explicit zero
// ---------------------------------------------------------------------------

func TestTargetRedisMaxQPSPresence(t *testing.T) {
	shakeQPS := func(t *testing.T, doc string) int {
		t.Helper()
		var spec Spec
		if doc != "" {
			if err := json.Unmarshal([]byte(doc), &spec); err != nil {
				t.Fatalf("unmarshal %s: %v", doc, err)
			}
		}
		return spec.ShakeOptions().Advanced.TargetRedisMaxQPS
	}

	if got := shakeQPS(t, `{}`); got != 300000 {
		t.Fatalf("absent target_redis_max_qps = %d, want the 300000 default", got)
	}
	if got := shakeQPS(t, `{"advanced":{"target_redis_max_qps":0}}`); got != 0 {
		t.Fatalf("explicit target_redis_max_qps=0 = %d, want 0 (unlimited)", got)
	}
	if got := shakeQPS(t, `{"advanced":{"target_redis_max_qps":12345}}`); got != 12345 {
		t.Fatalf("explicit target_redis_max_qps=12345 = %d", got)
	}
	if got := shakeQPS(t, `{"advanced":{"target_redis_max_qps":"unlimited"}}`); got != 0 {
		t.Fatalf(`target_redis_max_qps="unlimited" = %d, want 0`, got)
	}
	if got := shakeQPS(t, `{"advanced":{"target_redis_max_qps":null}}`); got != 300000 {
		t.Fatalf("null target_redis_max_qps = %d, want the 300000 default", got)
	}

	// A zero value set in Go code still means "keep the default": only the
	// dashboard's explicit JSON zero disables the limiter.
	if got := (&Spec{}).ShakeOptions().Advanced.TargetRedisMaxQPS; got != 300000 {
		t.Fatalf("zero-value spec qps = %d, want the 300000 default", got)
	}
	if got := (&Spec{Advanced: Advanced{TargetRedisMaxQPS: 500}}).ShakeOptions().Advanced.TargetRedisMaxQPS; got != 500 {
		t.Fatalf("programmatic qps = %d, want 500", got)
	}
	// A Go caller (codis-dashboard) can request unlimited explicitly through the
	// exported flag, since a bare zero still means "keep the default".
	if got := (&Spec{Advanced: Advanced{TargetRedisMaxQPSUnlimited: true}}).ShakeOptions().Advanced.TargetRedisMaxQPS; got != 0 {
		t.Fatalf("programmatic unlimited qps = %d, want 0", got)
	}

	// An explicit zero survives a spec.json round trip.
	var explicit Spec
	if err := json.Unmarshal([]byte(`{"advanced":{"target_redis_max_qps":0}}`), &explicit); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(&explicit)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"target_redis_max_qps":0`) {
		t.Fatalf("explicit zero was dropped from the encoded spec: %s", b)
	}
	var back Spec
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if got := back.ShakeOptions().Advanced.TargetRedisMaxQPS; got != 0 {
		t.Fatalf("explicit zero did not round-trip: %d", got)
	}
}

// ---------------------------------------------------------------------------
// defect 6: the redis buffer size is configurable end-to-end with a 1MiB clamp
// ---------------------------------------------------------------------------

func TestRedisClientBufferSizePlumbing(t *testing.T) {
	saved := client.RedisBufferConfig()
	t.Cleanup(func() { client.SetRedisBufferSizes(saved) })

	cases := []struct{ in, want int }{
		{0, client.DefaultRedisBufferSize},
		{128 << 10, 128 << 10},
		{client.MaxRedisBufferSize * 4, client.MaxRedisBufferSize},
	}
	for _, tc := range cases {
		applied := configureRedisBuffers(tc.in)
		if applied.ReaderSize != tc.want || applied.WriterSize != tc.want {
			t.Fatalf("configureRedisBuffers(%d) = %+v, want %d", tc.in, applied, tc.want)
		}
		if got := client.RedisBufferConfig(); got != applied {
			t.Fatalf("client config = %+v, want %+v", got, applied)
		}
	}

	spec := validSpec()
	spec.Advanced.RedisClientBufferSize = 512 << 10
	opt := spec.ShakeOptions()
	if got := opt.Advanced.RedisClientBufferSize; got != 512<<10 {
		t.Fatalf("spec buffer size = %d, want %d", got, 512<<10)
	}

	empty := (&Spec{}).ShakeOptions()
	if got := empty.Advanced.RedisClientBufferSize; got != client.DefaultRedisBufferSize {
		t.Fatalf("default buffer size = %d, want %d", got, client.DefaultRedisBufferSize)
	}

	big := validSpec()
	big.Advanced.RedisClientBufferSize = 8 << 20
	applied := configureRedisBuffers(big.ShakeOptions().Advanced.RedisClientBufferSize)
	if applied.WriterSize != client.MaxRedisBufferSize {
		t.Fatalf("8MiB spec was not clamped: %+v", applied)
	}

	if err := (&Spec{Advanced: Advanced{RedisClientBufferSize: -1}}).Validate(); err == nil {
		t.Fatal("negative redis_client_buffer_size accepted")
	}
}

// ---------------------------------------------------------------------------
// defect 7: stream_rdb reaches the reader options, mode defaults preserved
// ---------------------------------------------------------------------------

func TestSyncReaderOptionsStreamRDB(t *testing.T) {
	withDefaultConfig(t)

	spec := &Spec{
		Mode:   ModeRDB,
		Source: Endpoint{Kind: EndpointStandalone, Address: "127.0.0.1:6379"},
	}

	// ModeRDB: SyncAof=false, so streaming defaults on (nil = auto).
	opts := syncReaderOptions(spec)
	if opts.SyncAof {
		t.Fatal("ModeRDB must not sync the AOF")
	}
	if opts.StreamRDB != nil {
		t.Fatalf("absent stream_rdb = %v, want nil (mode-derived default)", *opts.StreamRDB)
	}

	// ModeSync: SyncAof=true, streaming defaults off.
	spec.Mode = ModeSync
	opts = syncReaderOptions(spec)
	if !opts.SyncAof {
		t.Fatal("ModeSync must sync the AOF")
	}
	if opts.StreamRDB != nil {
		t.Fatalf("absent stream_rdb in ModeSync = %v, want nil", *opts.StreamRDB)
	}

	// Explicit true wins in ModeSync.
	on := true
	spec.Advanced.StreamRDB = &on
	opts = syncReaderOptions(spec)
	if opts.StreamRDB == nil || !*opts.StreamRDB {
		t.Fatal("explicit stream_rdb=true was not forwarded to the reader options")
	}

	// Explicit false forces the disk path in ModeRDB.
	off := false
	spec.Mode = ModeRDB
	spec.Advanced.StreamRDB = &off
	opts = syncReaderOptions(spec)
	if opts.StreamRDB == nil || *opts.StreamRDB {
		t.Fatal("explicit stream_rdb=false was not forwarded to the reader options")
	}
}

func TestStreamRDBJSONRoundTrip(t *testing.T) {
	on := true
	spec := validSpec()
	spec.Advanced.StreamRDB = &on

	b, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"stream_rdb":true`) {
		t.Fatalf("stream_rdb missing from the encoded spec: %s", b)
	}
	var back Spec
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Advanced.StreamRDB == nil || !*back.Advanced.StreamRDB {
		t.Fatal("stream_rdb did not round-trip through spec.json")
	}

	// Absent stays omitted, so existing dashboards and stored specs are
	// byte-compatible.
	plain := validSpec()
	b, err = json.Marshal(plain)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "stream_rdb") {
		t.Fatalf("unset stream_rdb must be omitted: %s", b)
	}
}
