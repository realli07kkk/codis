// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mcuadros/go-defaults"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/filter"
	shakelog "github.com/CodisLabs/codis/pkg/shake/log"
	"github.com/CodisLabs/codis/pkg/shake/reader"
	"github.com/CodisLabs/codis/pkg/shake/status"
	"github.com/CodisLabs/codis/pkg/shake/utils"
	"github.com/CodisLabs/codis/pkg/shake/writer"
)

// LogFileName is the RedisShake log file written inside the job directory.
const LogFileName = "shake.log"

// SpecFileName is the spec file name inside the job directory.
const SpecFileName = "spec.json"

// StatusFileName is the last status document the worker captures right before
// it exits. A one-shot task can drain before codis-dashboard polls the status
// port the first time, so the manager falls back to this file to report the
// final counters instead of an empty stats block.
const StatusFileName = "status.json"

// LoadSpec reads a spec written by codis-dashboard.
func LoadSpec(path string) (*Spec, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read spec %s: %w", path, err)
	}
	var spec Spec
	if err := json.Unmarshal(b, &spec); err != nil {
		return nil, fmt.Errorf("decode spec %s: %w", path, err)
	}
	if err := spec.Validate(); err != nil {
		return nil, fmt.Errorf("invalid spec %s: %w", path, err)
	}
	return &spec, nil
}

// luaTransform is the optional Lua function stage. *filter.Runtime implements
// it. RedisShake's identity behaviour for "no function configured" is produced
// by leaving the stage nil, which skips both the call and the re-parse of the
// entry it returns, instead of calling RunFunction on a nil runtime.
type luaTransform interface {
	RunFunction(e *entry.Entry) []*entry.Entry
}

// commandPipeline is the per-command hot path of Run: parse the entry, count the
// read, apply the filters, run the optional Lua function and write. One
// instance is shared by all reader goroutines; it holds no mutable state of its
// own (the counters it updates are atomics).
type commandPipeline struct {
	w            writer.Writer
	transform    luaTransform
	computeSlots bool
	statusPort   int
	logCount     *status.EntryCount
}

func newCommandPipeline(spec *Spec, w writer.Writer, luaRuntime *filter.Runtime,
	statusPort int, logCount *status.EntryCount) *commandPipeline {
	p := &commandPipeline{
		w:            w,
		computeSlots: needsSlots(spec),
		statusPort:   statusPort,
		logCount:     logCount,
	}
	// Gate on the configured text, not on the runtime pointer: it is the text
	// that decides whether a function is configured, and the same expression
	// feeds the third needsSlots condition.
	if config.Opt.Filter.Function != "" {
		p.transform = luaRuntime
	}
	return p
}

// needsSlots reports whether anything downstream reads entry.Slots, in which
// case the worker has to run the CRC16 slot hash for every key. The consumers
// are the native Redis Cluster writer (redis_cluster_writer.go routing), the
// slot filters (filter_slot.go) and a Lua function (the SLOTS global built in
// function.go). Codis/static targets route on CodisSlot(key) instead, so a
// standalone or static target without slot filters and without a function
// needs no slots at all.
func needsSlots(spec *Spec) bool {
	// buildWriter maps EndpointCluster to writer.NewRedisClusterWriter and
	// every other kind to a writer that routes on keys, not slots.
	if spec.Target.Kind == EndpointCluster {
		return true
	}
	f := &config.Opt.Filter
	return len(f.AllowSlot)+len(f.BlockSlot) > 0 || f.Function != ""
}

func (p *commandPipeline) process(e *entry.Entry) {
	// A K5 barrier is a control marker, not a command. It must bypass the
	// command filter, the Lua transform and the read/write counters, and reach
	// the writer unchanged (where it drains every lane). Sending it through the
	// filter would silently drop it under block_command:["PING"] / allow_command
	// / block_command_group:["connection"] / allow_db, and sending it through a
	// Lua function would rebuild it with Barrier=false and turn it into a real
	// PING. Both are wrong.
	if e.Barrier {
		p.w.Write(e)
		return
	}
	e.ParseWithoutSlots()
	if p.computeSlots {
		e.ComputeSlots()
	}
	if p.statusPort != 0 {
		status.AddReadCount(e.CmdName)
	}
	atomic.AddUint64(&p.logCount.ReadCount, 1)

	if !filter.Filter(e) {
		// Skipped commands are common (every filtered key), so keep the zerolog
		// call chain off this path: the guard costs one atomic level read, and
		// %v of e — which calls e.String() and joins the whole argv, the entire
		// RESTORE payload — is only formatted when debug is really on.
		if shakelog.IsDebugEnabled() {
			shakelog.Debugf("skip command: %v", e)
		}
		return
	}
	if p.transform == nil {
		p.write(e)
		return
	}
	for _, theEntry := range p.transform.RunFunction(e) {
		theEntry.Parse()
		p.write(theEntry)
	}
}

func (p *commandPipeline) write(theEntry *entry.Entry) {
	p.w.Write(theEntry)
	if p.statusPort != 0 {
		status.AddWriteCount(theEntry.CmdName)
	}
	atomic.AddUint64(&p.logCount.WriteCount, 1)
}

// Run executes one migration inside a dedicated codis-shake process. The
// pipeline is the upstream cmd/redis-shake/main.go flow (reader -> filter ->
// lua function -> writer, with status counting, periodic logging and the PING
// keepalive); only reader / writer construction differs to support the static
// Codis topology. It returns nil when ctx is cancelled (graceful stop) or a
// one-shot task drained, and an error when the spec is invalid or a reader /
// writer cannot be built. Runtime failures inside RedisShake still go through
// its log.Panicf -> os.Exit(1) path; the dashboard reports the exit code.
func Run(ctx context.Context, spec *Spec) error {
	if err := spec.Validate(); err != nil {
		return fmt.Errorf("invalid spec: %w", err)
	}
	config.Opt = spec.ShakeOptions()
	advanced := config.Opt.Advanced
	configureRedisBuffers(advanced.RedisClientBufferSize)

	shakelog.Init(advanced.LogLevel, LogFileName, advanced.Dir,
		false, 0, 0, 0, false)
	utils.ChdirAndAcquireFileLock()
	defer utils.ReleaseFileLock()
	utils.SetNcpu()
	luaRuntime := filter.NewFunctionFilter(config.Opt.Filter.Function)
	shakelog.Infof("codis-shake start. id=[%s] name=[%s] mode=[%s] source=[%s/%s] target=[%s/%s]",
		spec.ID, spec.Name, spec.Mode, spec.Source.Kind, endpointSummary(spec.Source),
		spec.Target.Kind, endpointSummary(spec.Target))

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if spec.ParentPID > 0 {
		go watchParent(ctx, cancel, spec.ParentPID)
	}

	theReader, err := buildReader(ctx, spec)
	if err != nil {
		return fmt.Errorf("build reader failed: %w", err)
	}
	theWriter, err := buildWriter(ctx, spec)
	if err != nil {
		return fmt.Errorf("build writer failed: %w", err)
	}
	if advanced.StatusPort != 0 {
		status.Init(theReader, theWriter)
	}
	if advanced.EmptyDBBeforeSync {
		e := entry.NewEntry()
		e.Argv = []string{"FLUSHALL"}
		theWriter.Write(e)
		shakelog.Warnf("empty_db_before_sync enabled: FLUSHALL sent to the target before syncing")
	}

	shakelog.Infof("start syncing...")

	chrs := theReader.StartRead(ctx)
	theWriter.StartWrite(ctx)

	readerDone := make(chan bool)
	var logEntryCount status.EntryCount
	thePipeline := newCommandPipeline(spec, theWriter, luaRuntime, advanced.StatusPort, &logEntryCount)

	for _, chr := range chrs {
		go func(ch chan *entry.Entry) {
			for e := range ch {
				thePipeline.process(e)
			}
			readerDone <- true
		}(chr)
	}

	go func() {
		if advanced.LogInterval <= 0 {
			shakelog.Infof("log interval is 0, will not log to screen")
			return
		}
		ticker := time.NewTicker(time.Duration(advanced.LogInterval) * time.Second)
		defer ticker.Stop()
		for range ticker.C {
			logEntryCount.UpdateOPS()
			shakelog.Infof("%s, %s", logEntryCount.String(), theReader.StatusString())
		}
	}()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	readerCnt := len(chrs)
Loop:
	for {
		select {
		case done := <-readerDone:
			if done {
				readerCnt--
			}
			if readerCnt == 0 {
				break Loop
			}
		case <-ticker.C:
			// Keep-alive PING: the writer round-robins it over the lanes
			// instead of taking the global-command barrier, so one PING per
			// second neither drains every lane of every target shard nor lets
			// an idle connection be closed by the target.
			theWriter.Write(entry.NewKeepAliveEntry())
		}
	}

	theWriter.Close()
	captureFinalStatus(advanced.Dir, advanced.StatusPort, theReader, theWriter)
	shakelog.Infof("all done")
	return nil
}

// captureFinalStatus asks the loopback status server for one last snapshot and
// writes it next to the spec. The server lives in this process, so it is still
// reachable after the pipeline drained; the dashboard reads the file when a
// one-shot task finished before its first poll. The status ticker refreshes the
// reader / writer sections only once per second, so a short task would persist
// nulls there: fill them from the live objects.
func captureFinalStatus(dir string, port int, r, w status.Statusable) {
	if port == 0 {
		return
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/", port))
	if err != nil {
		shakelog.Warnf("capture final status from port %d failed: %v", port, err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		shakelog.Warnf("capture final status from port %d: %s", port, resp.Status)
		return
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		shakelog.Warnf("capture final status from port %d failed: %v", port, err)
		return
	}
	doc := make(map[string]json.RawMessage)
	if err := json.Unmarshal(b, &doc); err != nil {
		shakelog.Warnf("decode final status from port %d failed: %v", port, err)
		return
	}
	if r != nil {
		if raw, err := json.Marshal(r.Status()); err == nil {
			doc["reader"] = raw
		}
	}
	if w != nil {
		if raw, err := json.Marshal(w.Status()); err == nil {
			doc["writer"] = raw
		}
	}
	b, err = json.Marshal(doc)
	if err != nil {
		shakelog.Warnf("encode final status failed: %v", err)
		return
	}
	path := filepath.Join(dir, StatusFileName)
	if err := os.WriteFile(path, b, 0644); err != nil {
		shakelog.Warnf("write final status %s failed: %v", path, err)
	}
}

func endpointSummary(e Endpoint) string {
	switch e.Kind {
	case EndpointStatic:
		return fmt.Sprintf("%d shards", len(e.Shards))
	default:
		return e.Address
	}
}

func buildReader(ctx context.Context, spec *Spec) (reader.Reader, error) {
	src := spec.Source
	switch spec.Mode {
	case ModeScan:
		opts := scanReaderOptions(spec)
		switch src.Kind {
		case EndpointStandalone:
			return reader.NewScanStandaloneReader(ctx, opts), nil
		case EndpointCluster:
			return reader.NewScanClusterReader(ctx, opts), nil
		case EndpointStatic:
			return NewStaticScanReader(ctx, opts, shardAddresses(src))
		}
	case ModeSync, ModeRDB:
		opts := syncReaderOptions(spec)
		switch src.Kind {
		case EndpointStandalone:
			return reader.NewSyncStandaloneReader(ctx, opts), nil
		case EndpointCluster:
			return reader.NewSyncClusterReader(ctx, opts), nil
		case EndpointStatic:
			return NewStaticSyncReader(ctx, opts, shardAddresses(src))
		}
	}
	return nil, fmt.Errorf("unsupported mode %q with source kind %q", spec.Mode, src.Kind)
}

// syncReaderOptions builds the sync (PSYNC) reader options of a sync / rdb
// spec. K6 exposes StreamRDB through Spec.Advanced: nil keeps the mode-derived
// default (on for ModeRDB, off for ModeSync), an explicit true/false overrides
// it. Streaming is only ever used when SyncRdb is true.
func syncReaderOptions(spec *Spec) *reader.SyncReaderOptions {
	src := spec.Source
	opts := new(reader.SyncReaderOptions)
	defaults.SetDefaults(opts)
	opts.Cluster = src.Kind == EndpointCluster
	opts.Address = src.Address
	opts.Username = src.Username
	opts.Password = src.Password
	opts.Tls = src.TLS
	opts.SyncRdb = true
	opts.SyncAof = spec.Mode == ModeSync
	opts.PreferReplica = src.PreferReplica
	opts.StreamRDB = spec.Advanced.StreamRDB
	return opts
}

// configureRedisBuffers applies the K4 connection buffer size to every Redis
// connection the worker opens afterwards. client.SetRedisBufferSizes clamps the
// size to 1MiB and falls back to the 256KiB default for non-positive values.
func configureRedisBuffers(size int) client.RedisBufferSizes {
	return client.SetRedisBufferSizes(client.RedisBufferSizes{
		ReaderSize: size,
		WriterSize: size,
	})
}

// scanReaderOptions builds the SCAN reader options of a scan-mode spec. K2
// exposes the SCAN COUNT hint, the dump queue capacity and the number of
// parallel DUMP connections through Spec.Advanced; a zero keeps the reader
// defaults.
func scanReaderOptions(spec *Spec) *reader.ScanReaderOptions {
	src := spec.Source
	opts := new(reader.ScanReaderOptions)
	defaults.SetDefaults(opts)
	opts.Cluster = src.Kind == EndpointCluster
	opts.Address = src.Address
	opts.Username = src.Username
	opts.Password = src.Password
	opts.Tls = src.TLS
	opts.PreferReplica = src.PreferReplica
	if spec.Advanced.ScanCount > 0 {
		opts.Count = spec.Advanced.ScanCount
	}
	if spec.Advanced.ScanDumpParallel > 0 {
		opts.DumpParallel = spec.Advanced.ScanDumpParallel
	}
	if spec.Advanced.ScanQueueSize > 0 {
		opts.QueueSize = spec.Advanced.ScanQueueSize
	}
	return opts
}

func buildWriter(ctx context.Context, spec *Spec) (writer.Writer, error) {
	dst := spec.Target
	// K5: the ordered write parallelism is a writer option only; the console
	// passes it through Advanced and 0 keeps the writer default.
	writerParallel := spec.Advanced.WriterParallel
	if dst.Kind == EndpointStatic {
		opts := new(writer.RedisWriterOptions)
		defaults.SetDefaults(opts)
		opts.Username = dst.Username
		opts.Password = dst.Password
		opts.Tls = dst.TLS
		if writerParallel > 0 {
			opts.WriterParallel = writerParallel
		}
		return NewStaticClusterWriter(ctx, opts, dst.Shards)
	}
	opts := new(writer.RedisWriterOptions)
	defaults.SetDefaults(opts)
	opts.Cluster = dst.Kind == EndpointCluster
	opts.Address = dst.Address
	opts.Username = dst.Username
	opts.Password = dst.Password
	opts.Tls = dst.TLS
	if writerParallel > 0 {
		opts.WriterParallel = writerParallel
	}
	if opts.Cluster {
		return writer.NewRedisClusterWriter(ctx, opts), nil
	}
	return writer.NewRedisStandaloneWriter(ctx, opts), nil
}

func shardAddresses(e Endpoint) []string {
	addresses := make([]string, 0, len(e.Shards))
	for _, shard := range e.Shards {
		addresses = append(addresses, shard.Address)
	}
	return addresses
}

// watchParent stops the worker when the dashboard that started it is gone.
func watchParent(ctx context.Context, cancel context.CancelFunc, pid int) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !processAlive(pid) {
				shakelog.Warnf("parent process %d is gone, stopping the migration", pid)
				cancel()
				return
			}
		}
	}
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return true
	}
	p, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return p.Signal(syscall.Signal(0)) == nil
}
