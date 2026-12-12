// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mcuadros/go-defaults"

	"github.com/CodisLabs/codis/pkg/shake/client"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/entry"
	"github.com/CodisLabs/codis/pkg/shake/filter"
	shakelog "github.com/CodisLabs/codis/pkg/shake/log"
	"github.com/CodisLabs/codis/pkg/shake/rdb"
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
	spec         *Spec
	ownership    []SlotRange
	convert      bool
	targetValkey bool
	w            writer.Writer
	transform    luaTransform
	computeSlots bool
	statusPort   int
	logCount     *status.EntryCount
}

func newCommandPipeline(spec *Spec, w writer.Writer, luaRuntime *filter.Runtime,
	statusPort int, logCount *status.EntryCount) *commandPipeline {
	p := &commandPipeline{
		spec:         spec,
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

// MOVE 和 COPY 的目的库也参与过滤。先判定两端范围，再决定是否可跳过整条命令。
func (s *Spec) checkDBScope(e *entry.Entry) error {
	var dest string
	switch e.CmdName {
	case "MOVE":
		if len(e.Argv) != 3 {
			return fmt.Errorf("invalid MOVE")
		}
		dest = e.Argv[2]
	case "COPY":
		hasDB := false
		for i := 3; i < len(e.Argv); i++ {
			if strings.EqualFold(e.Argv[i], "DB") {
				i++
				if i >= len(e.Argv) {
					return fmt.Errorf("missing COPY DB")
				}
				dest = e.Argv[i]
				hasDB = true
			}
		}
		if !hasDB {
			return nil
		}
	default:
		return nil
	}
	if len(s.Filter.AllowDB)+len(s.Filter.BlockDB) == 0 {
		return nil
	}
	db, err := strconv.Atoi(dest)
	if err != nil || db < 0 {
		return fmt.Errorf("invalid destination DB for %s", e.CmdName)
	}
	if s.includesDB(db) != s.includesDB(e.DbId) {
		return fmt.Errorf("%s crosses DB filter boundary (%d -> %d)", e.CmdName, e.DbId, db)
	}
	return nil
}

// prepare 在入队之前完成所有可能改变路由或语义的检查。
func (p *commandPipeline) prepare(e *entry.Entry, transaction bool) (bool, error) {
	e.ParseWithoutSlots()
	if p.computeSlots {
		e.ComputeSlots()
	}
	if p.statusPort != 0 {
		status.AddReadCount(e.CmdName)
	}
	atomic.AddUint64(&p.logCount.ReadCount, 1)

	if err := p.spec.checkDBScope(e); err != nil {
		return false, err
	}
	ok, err := filter.Apply(e, transaction)
	if err != nil {
		return false, err
	}
	if !ok {
		if shakelog.IsDebugEnabled() {
			shakelog.Debugf("skip command: %s", e.CmdName)
		}
		return false, nil
	}
	if p.computeSlots && len(e.Slots) != len(e.Keys) {
		e.ComputeSlots()
	}
	if len(p.ownership) > 0 {
		for _, key := range e.Keys {
			if !ownsSlot(p.ownership, CodisSlot(key)) {
				return false, fmt.Errorf("source shard does not own slot %d for %s", CodisSlot(key), e.CmdName)
			}
		}
	}
	if e.Group == "unknown" {
		return false, fmt.Errorf("unrecognized command %s, refusing broadcast", e.CmdName)
	}
	switch e.CmdName {
	case "FLUSHALL", "FLUSHDB", "SWAPDB":
		f := config.Opt.Filter
		if p.spec.Source.Kind != EndpointStandalone || p.spec.Target.Kind != EndpointStandalone ||
			len(f.AllowKeyPrefix)+len(f.BlockKeyPrefix)+len(f.AllowDB)+len(f.BlockDB) != 0 ||
			!slices.Contains(f.AllowCommand, e.CmdName) {
			return false, fmt.Errorf("unsafe global command %s blocked, check target before resuming", e.CmdName)
		}
	case "RESTORE", "RESTORE-ASKING":
		if p.convert {
			if len(e.Argv) < 4 {
				return false, fmt.Errorf("invalid RESTORE")
			}
			e.Argv[3], err = rdb.ConvertDump(e.Argv[3], p.targetValkey)
			if err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

func (p *commandPipeline) process(e *entry.Entry) {
	if e.Barrier {
		p.w.Write(e)
		return
	}
	if len(e.Transaction) > 0 {
		if err := p.transaction(e); err != nil {
			shakelog.Panicf("transaction rejected: %v", err)
		}
		return
	}
	ok, err := p.prepare(e, false)
	if err != nil {
		shakelog.Panicf("migration stopped: %v", err)
	}
	if !ok {
		e.Acknowledge()
		return
	}
	if p.transform == nil {
		p.write(e)
		return
	}
	defer e.Acknowledge()
	for _, out := range p.transform.RunFunction(e) {
		out.Parse()
		p.write(out)
	}
}

// 汇总所有 key 后交给正常的分片路由一次性检查，禁止写出半个事务。
func (p *commandPipeline) transaction(e *entry.Entry) error {
	if p.transform != nil {
		return fmt.Errorf("Lua transformation of transactions is unsupported")
	}
	included := 0
	for _, sub := range e.Transaction {
		ok, err := p.prepare(sub, true)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if sub.DbId != e.DbId || len(sub.Keys) == 0 {
			return fmt.Errorf("unsupported cross-DB or global transaction command %s", sub.CmdName)
		}
		included++
		e.Keys = append(e.Keys, sub.Keys...)
		e.Slots = append(e.Slots, sub.Slots...)
	}
	if included == 0 {
		e.Acknowledge()
		return nil
	}
	if included != len(e.Transaction) {
		return fmt.Errorf("partial transaction rejected by filter")
	}
	p.w.Write(e)
	for _, sub := range e.Transaction {
		if p.statusPort != 0 {
			status.AddWriteCount(sub.CmdName)
		}
		atomic.AddUint64(&p.logCount.WriteCount, 1)
	}
	return nil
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
// Codis topology. A successful return requires a complete one-shot task or
// a sync stop acknowledged through the sampled replication offsets.
// Runtime failures inside RedisShake still go through
// its log.Panicf -> os.Exit(1) path; the dashboard reports the exit code.
func Run(ctx context.Context, spec *Spec) error {
	if err := spec.Validate(); err != nil {
		return fmt.Errorf("invalid spec: %w", err)
	}
	config.Opt = spec.ShakeOptions()
	advanced := config.Opt.Advanced
	configureRedisBuffers(advanced.RedisClientBufferSize)

	shakelog.Init(advanced.LogLevel, LogFileName, advanced.Dir,
		true, 64, 7, 3, false)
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

	src, dst, err := preflight(ctx, spec)
	if err != nil {
		return err
	}
	extra, misplaced, err := extraKeys(ctx, spec, src, dst)
	if err != nil {
		return err
	}
	if extra > 0 {
		shakelog.Warnf("target has %d extra keys in scope, reconcile or use a clean target before cutover", extra)
	}

	// SIGTERM 后，先获取停写位置并等待确认，再终止 AOF 读取。
	readCtx, stopRead := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRead()
	theReader, err := buildReader(readCtx, spec, src)
	if err != nil {
		return fmt.Errorf("build reader: %w", err)
	}
	theWriter, err := buildWriter(ctx, spec, dst)
	if err != nil {
		return fmt.Errorf("build writer: %w", err)
	}
	theWriter.StartWrite(ctx)
	chrs := theReader.StartRead(readCtx)
	if advanced.StatusPort != 0 {
		status.InitMigrationWithPlacement(theReader, theWriter, spec.OneShot(), extra, misplaced)
	}

	var counts status.EntryCount
	p := newCommandPipeline(spec, theWriter, luaRuntime, advanced.StatusPort, &counts)
	p.convert = src.valkey != dst.valkey
	p.targetValkey = dst.valkey
	pipes := make([]commandPipeline, len(chrs))
	for i := range pipes {
		pipes[i] = *p
		if spec.Source.Kind == EndpointStatic {
			pipes[i].ownership = spec.Source.Shards[i].Slots
		}
	}
	done := make(chan error, 1)
	go func() {
		if advanced.EmptyDBBeforeSync {
			if err := stageSnapshot(ctx, pipes, chrs, dst); err != nil {
				done <- err
				return
			}
		}
		var wg sync.WaitGroup
		for i, ch := range chrs {
			wg.Go(func() {
				for e := range ch {
					pipes[i].process(e)
				}
			})
		}
		wg.Wait()
		done <- nil
	}()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var stats status.EntryCount
	var ticks int
	var stopErr error
	stopping := ctx.Done()
	for {
		select {
		case <-stopping:
			stopping = nil
			if spec.Mode == ModeSync {
				stopErr = waitForCutover(spec, src, theReader)
			}
			stopRead()
		case err := <-done:
			theWriter.Close()
			if err != nil {
				return err
			}
			if spec.OneShot() && ctx.Err() != nil {
				return fmt.Errorf("snapshot interrupted: %w", ctx.Err())
			}
			if stopErr != nil {
				return stopErr
			}
			if advanced.StatusPort != 0 {
				final := status.Snapshot()
				final.Completed = spec.OneShot()
				if final.Completed {
					final.Consistent = theWriter.StatusConsistent() && final.ExtraKeys == 0
				}
				if err := saveFinalStatus(final); err != nil {
					return err
				}
			}
			shakelog.Infof("all done")
			return nil
		case <-ticker.C:
			theWriter.Write(entry.NewKeepAliveEntry())
			ticks++
			if advanced.LogInterval > 0 && ticks%advanced.LogInterval == 0 {
				stats.ReadCount = atomic.LoadUint64(&counts.ReadCount)
				stats.WriteCount = atomic.LoadUint64(&counts.WriteCount)
				stats.UpdateOPS()
				shakelog.Infof("%s, %s", stats.String(), theReader.StatusString())
			}
		}
	}
}

func saveFinalStatus(final *status.Stat) error {
	data, err := json.Marshal(final)
	if err != nil {
		return err
	}
	if err = os.WriteFile(StatusFileName+".tmp", data, 0600); err != nil {
		return err
	}
	return os.Rename(StatusFileName+".tmp", StatusFileName)
}

func endpointSummary(e Endpoint) string {
	switch e.Kind {
	case EndpointStatic:
		return fmt.Sprintf("%d shards", len(e.Shards))
	default:
		return e.Address
	}
}

func buildReader(ctx context.Context, spec *Spec, plan nodes) (reader.Reader, error) {
	src := spec.Source
	queueBytes := int64(256<<20) / int64(len(plan.addresses))
	switch spec.Mode {
	case ModeScan:
		opts := scanReaderOptions(spec)
		opts.PreferAbsoluteTTL = true
		opts.QueueBytes = queueBytes
		opts.PreferReplica = false
		opts.ReadOnly = src.PreferReplica
		if src.Kind == EndpointStandalone {
			opts.Address = plan.addresses[0]
			return reader.NewScanStandaloneReader(ctx, opts), nil
		}
		return NewStaticScanReader(ctx, opts, plan.addresses)
	case ModeSync, ModeRDB:
		opts := syncReaderOptions(spec)
		opts.QueueBytes = queueBytes
		opts.PreferReplica = false
		opts.TrackApplied = spec.Mode == ModeSync
		if src.Kind == EndpointStandalone {
			opts.Address = plan.addresses[0]
			return reader.NewSyncStandaloneReader(ctx, opts), nil
		}
		return NewStaticSyncReader(ctx, opts, plan.addresses)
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

func buildWriter(ctx context.Context, spec *Spec, plan nodes) (writer.Writer, error) {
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
		return writer.NewRedisClusterWriterWithNodes(ctx, opts, plan.addresses, plan.slots), nil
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
