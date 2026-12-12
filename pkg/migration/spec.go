// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

// Package migration is the Codis side of the data integration console. It
// defines the JSON spec that codis-dashboard hands to a codis-shake worker
// process, the Codis (static shard topology) reader / writer compositions built
// on top of the vendored RedisShake packages, and the worker pipeline itself.
package migration

import (
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/CodisLabs/codis/pkg/models"
	"github.com/CodisLabs/codis/pkg/shake/config"
	"github.com/CodisLabs/codis/pkg/shake/reader"
	"github.com/CodisLabs/codis/pkg/shake/writer"
)

// Endpoint kinds accepted by Spec.Source / Spec.Target.
const (
	// EndpointStandalone is a single Redis instance or a master-replica pair.
	EndpointStandalone = "standalone"
	// EndpointCluster is a Redis Cluster; topology is discovered with CLUSTER NODES.
	EndpointCluster = "cluster"
	// EndpointStatic is an explicit shard list (Codis, or any sharded Redis
	// deployment without a cluster bus). Targets additionally carry the Codis
	// slot ranges owned by every shard.
	EndpointStatic = "static"
)

// Migration modes.
const (
	// ModeSync replicates the RDB snapshot and then streams the AOF until the
	// task is stopped. It is the "全量 + 增量" mode used for cutover.
	ModeSync = "sync"
	// ModeScan walks the keyspace with SCAN + DUMP and finishes on its own.
	ModeScan = "scan"
	// ModeRDB transfers only the RDB snapshot and finishes on its own.
	ModeRDB = "rdb"
)

// Restore behaviours for "Target key name is busy" RESTORE replies.
const (
	RestoreRewrite = "rewrite"
	RestoreSkip    = "skip"
	RestorePanic   = "panic"
)

// SlotRange is an inclusive Codis slot range owned by one shard.
type SlotRange struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// Shard is one server of a static endpoint.
type Shard struct {
	Address string      `json:"address"`
	Slots   []SlotRange `json:"slots,omitempty"`
}

// Endpoint describes one side of a migration.
type Endpoint struct {
	Kind     string  `json:"kind"`
	Address  string  `json:"address,omitempty"`
	Username string  `json:"username,omitempty"`
	Password string  `json:"password,omitempty"`
	TLS      bool    `json:"tls,omitempty"`
	Shards   []Shard `json:"shards,omitempty"`

	// PreferReplica 在预检时固定所选读副本，三种模式共用。
	PreferReplica bool `json:"prefer_replica,omitempty"`
}

// Filter is the console-facing subset of RedisShake's filter options.
type Filter struct {
	AllowKeyPrefix []string `json:"allow_key_prefix,omitempty"`
	BlockKeyPrefix []string `json:"block_key_prefix,omitempty"`
	AllowDB        []int    `json:"allow_db,omitempty"`
	BlockDB        []int    `json:"block_db,omitempty"`
	AllowCommand   []string `json:"allow_command,omitempty"`
	BlockCommand   []string `json:"block_command,omitempty"`
}

// Advanced holds the RedisShake advanced options the console exposes.
type Advanced struct {
	RestoreBehavior string `json:"restore_behavior,omitempty"`
	// TargetRedisMaxQPS is the per-target-shard QPS cap. It is presence
	// sensitive: when the JSON field is absent the RedisShake default (300000)
	// is kept, while an explicit 0 (also accepted as the string "unlimited")
	// disables the limiter entirely so the target is written as fast as it can
	// acknowledge. The exported field stays an int for source compatibility;
	// targetRedisMaxQPSSet records whether the JSON document carried the key.
	TargetRedisMaxQPS  int    `json:"target_redis_max_qps,omitempty"`
	PipelineCountLimit int    `json:"pipeline_count_limit,omitempty"`
	EmptyDBBeforeSync  bool   `json:"empty_db_before_sync,omitempty"`
	Ncpu               int    `json:"ncpu,omitempty"`
	StatusPort         int    `json:"status_port,omitempty"`
	LogLevel           string `json:"log_level,omitempty"`
	// TargetRedisMaxQPSUnlimited lets Go callers (codis-dashboard) express the
	// explicit "0 means unlimited" that a JSON document says with
	// target_redis_max_qps:0. It exists because the exported int cannot record
	// presence; setting TargetRedisMaxQPS=0 alone still means "keep the 300000
	// default" for source/backward compatibility.
	TargetRedisMaxQPSUnlimited bool `json:"-"`
	// ScanCount is the SCAN COUNT hint of a scan-mode task (K2). 0 keeps the
	// reader default of 2000 keys per cursor round trip.
	ScanCount int `json:"scan_count,omitempty"`
	// ScanDumpParallel is the number of DUMP/PTTL connections of a scan-mode
	// task (K2). 0 keeps the reader default of 4. It follows the same
	// validation policy as WriterParallel: values outside 1..16 are rejected,
	// never silently clamped (see validateParallelLimit).
	ScanDumpParallel int `json:"scan_dump_parallel,omitempty"`
	// ScanQueueSize bounds the scan reader's dump queue (K2). 0 keeps the
	// reader default of 65536 keys (a few MB per shard).
	ScanQueueSize int `json:"scan_queue_size,omitempty"`
	// WriterParallel is the number of ordered write connections per target
	// shard (K5). 0 keeps the writer default of 4; values outside 1..16 are
	// rejected with the same policy as ScanDumpParallel.
	WriterParallel int `json:"writer_parallel,omitempty"`
	// StreamRDB forces the K6 in-memory RDB streaming parser on or off. nil
	// (absent) keeps the mode-derived default: on for ModeRDB, off for ModeSync
	// where the incremental AOF phase follows the snapshot. An explicit value
	// wins, so an operator can enable it in ModeSync or force the disk fallback
	// in ModeRDB.
	StreamRDB *bool `json:"stream_rdb,omitempty"`
	// RedisClientBufferSize is the bufio buffer size applied to both directions
	// of every Redis connection (K4). 0 keeps the 256KiB default and values
	// above 1MiB are clamped to 1MiB.
	RedisClientBufferSize int `json:"redis_client_buffer_size,omitempty"`
	// Dir is the RedisShake working directory. codis-shake already runs inside
	// the job directory, so the dashboard leaves it empty (meaning "."). Tests
	// point it at a temp directory.
	Dir string `json:"dir,omitempty"`

	// targetRedisMaxQPSSet distinguishes an absent target_redis_max_qps (keep
	// the 300000 default) from an explicit 0 (unlimited). It is set only by
	// UnmarshalJSON and is not serialized itself.
	targetRedisMaxQPSSet bool
}

// advancedJSON is the plain field view used by MarshalJSON / UnmarshalJSON to
// avoid recursing into the custom methods below.
type advancedJSON Advanced

// UnmarshalJSON decodes Advanced while remembering whether the document
// carried target_redis_max_qps. An explicit 0 stops meaning "keep the default"
// and starts meaning "unlimited"; the string "unlimited" is accepted as well.
func (a *Advanced) UnmarshalJSON(data []byte) error {
	aux := struct {
		*advancedJSON
		TargetRedisMaxQPS json.RawMessage `json:"target_redis_max_qps"`
	}{advancedJSON: (*advancedJSON)(a)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	if qps := aux.TargetRedisMaxQPS; len(qps) > 0 && string(qps) != "null" {
		a.targetRedisMaxQPSSet = true
		var n int
		if err := json.Unmarshal(qps, &n); err == nil {
			a.TargetRedisMaxQPS = n
			return nil
		}
		var s string
		if err := json.Unmarshal(qps, &s); err == nil && strings.EqualFold(strings.TrimSpace(s), "unlimited") {
			a.TargetRedisMaxQPS = 0
			return nil
		}
		return fmt.Errorf("invalid target_redis_max_qps %s: want a non-negative integer or \"unlimited\"", qps)
	}
	return nil
}

// MarshalJSON keeps the Spec wire format stable. An explicit 0 that means
// "unlimited" is emitted even though the field has omitempty, so a spec that
// was loaded with an explicit 0 round-trips through codis-dashboard unchanged.
func (a Advanced) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(advancedJSON(a))
	if err != nil {
		return nil, err
	}
	if !a.targetRedisMaxQPSSet && !a.TargetRedisMaxQPSUnlimited && a.TargetRedisMaxQPS == 0 {
		return b, nil
	}
	m := make(map[string]json.RawMessage)
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	qps, err := json.Marshal(a.TargetRedisMaxQPS)
	if err != nil {
		return nil, err
	}
	m["target_redis_max_qps"] = qps
	return json.Marshal(m)
}

// Spec is the complete description of one migration task. codis-dashboard
// writes it as spec.json into the job directory and codis-shake executes it.
type Spec struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Mode     string   `json:"mode"`
	Source   Endpoint `json:"source"`
	Target   Endpoint `json:"target"`
	Filter   Filter   `json:"filter"`
	Advanced Advanced `json:"advanced"`

	// ParentPID is the codis-dashboard pid. The worker stops itself when the
	// parent disappears so a crashed dashboard never leaves orphan workers.
	ParentPID int `json:"parent_pid,omitempty"`
}

// ShakeOptions converts the spec into the RedisShake global option set used by
// the vendored packages.
func (s *Spec) ShakeOptions() config.ShakeOptions {
	opt := config.Default()
	f := &opt.Filter
	f.AllowKeyPrefix = append([]string(nil), s.Filter.AllowKeyPrefix...)
	f.BlockKeyPrefix = append([]string(nil), s.Filter.BlockKeyPrefix...)
	f.AllowDB = append([]int(nil), s.Filter.AllowDB...)
	f.BlockDB = append([]int(nil), s.Filter.BlockDB...)
	f.AllowCommand = normalizedCommands(s.Filter.AllowCommand)
	f.BlockCommand = normalizedCommands(s.Filter.BlockCommand)

	a := &opt.Advanced
	if s.Advanced.RestoreBehavior != "" {
		a.RDBRestoreCommandBehavior = s.Advanced.RestoreBehavior
	}
	// target_redis_max_qps is presence sensitive: only an explicit value (a
	// positive cap, or an explicit 0 / "unlimited" that disables the limiter)
	// overrides the 300000 default. A programmatic positive value is explicit
	// too, so existing callers that set the field directly keep working.
	if s.Advanced.targetRedisMaxQPSSet || s.Advanced.TargetRedisMaxQPSUnlimited || s.Advanced.TargetRedisMaxQPS > 0 {
		a.TargetRedisMaxQPS = s.Advanced.TargetRedisMaxQPS
	}
	if s.Advanced.PipelineCountLimit > 0 {
		a.PipelineCountLimit = uint64(s.Advanced.PipelineCountLimit)
	}
	if s.Advanced.RedisClientBufferSize > 0 {
		a.RedisClientBufferSize = s.Advanced.RedisClientBufferSize
	}
	a.EmptyDBBeforeSync = s.Advanced.EmptyDBBeforeSync
	a.Ncpu = s.Advanced.Ncpu
	a.StatusPort = s.Advanced.StatusPort
	if s.Advanced.LogLevel != "" {
		a.LogLevel = s.Advanced.LogLevel
	}
	// The worker always runs inside its own job directory unless the spec
	// names another working directory.
	a.Dir = s.Advanced.Dir
	if a.Dir == "" {
		a.Dir = "."
	}
	return opt
}

func normalizedCommands(commands []string) []string {
	var out []string
	for _, c := range commands {
		out = append(out, strings.ToUpper(strings.TrimSpace(c)))
	}
	return out
}

// IsStaticTarget reports whether the target uses the Codis slot router.
func (s *Spec) IsStaticTarget() bool {
	return s.Target.Kind == EndpointStatic
}

// OneShot reports whether the task finishes on its own (scan / rdb modes).
func (s *Spec) OneShot() bool {
	return s.Mode == ModeScan || s.Mode == ModeRDB
}

// Validate checks the spec the same way in the dashboard (before spawning) and
// in the worker (before touching any Redis).
func (s *Spec) Validate() error {
	if s == nil {
		return fmt.Errorf("nil spec")
	}
	if strings.TrimSpace(s.ID) == "" {
		return fmt.Errorf("missing id")
	}
	if strings.TrimSpace(s.Name) == "" {
		return fmt.Errorf("missing name")
	}
	switch s.Mode {
	case ModeSync, ModeScan, ModeRDB:
	default:
		return fmt.Errorf("invalid mode %q", s.Mode)
	}
	if err := validateEndpoint("source", s.Source, false); err != nil {
		return err
	}
	if err := validateEndpoint("target", s.Target, true); err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, addr := range endpointAddresses(s.Source) {
		seen[canonicalAddress(addr)] = true
	}
	for _, addr := range endpointAddresses(s.Target) {
		if seen[canonicalAddress(addr)] {
			return fmt.Errorf("source and target both contain server %s", addr)
		}
	}
	// 三种模式均通过 RESTORE 回放全量，命令过滤不能丢掉快照。
	allow, block := normalizedCommands(s.Filter.AllowCommand), normalizedCommands(s.Filter.BlockCommand)
	if (len(allow) > 0 && !slices.Contains(allow, "RESTORE")) || slices.Contains(block, "RESTORE") {
		return fmt.Errorf("snapshot requires RESTORE: include it in allow_command and remove it from block_command")
	}
	switch s.Advanced.RestoreBehavior {
	case "", RestoreRewrite, RestoreSkip, RestorePanic:
	default:
		return fmt.Errorf("invalid restore_behavior %q", s.Advanced.RestoreBehavior)
	}
	if s.Advanced.TargetRedisMaxQPS < 0 || s.Advanced.PipelineCountLimit < 0 || s.Advanced.Ncpu < 0 {
		return fmt.Errorf("advanced limits must not be negative")
	}
	if s.Advanced.RedisClientBufferSize < 0 {
		return fmt.Errorf("invalid redis_client_buffer_size %d", s.Advanced.RedisClientBufferSize)
	}
	if s.Advanced.ScanCount < 0 || s.Advanced.ScanQueueSize < 0 {
		return fmt.Errorf("advanced scan limits must not be negative")
	}
	if err := validateParallelLimit("scan_dump_parallel", s.Advanced.ScanDumpParallel, reader.MaxScanDumpParallel); err != nil {
		return err
	}
	if err := validateParallelLimit("writer_parallel", s.Advanced.WriterParallel, writer.MaxWriterParallel); err != nil {
		return err
	}
	if s.Advanced.StatusPort < 0 || s.Advanced.StatusPort > 65535 {
		return fmt.Errorf("invalid status_port %d", s.Advanced.StatusPort)
	}
	switch s.Advanced.LogLevel {
	case "", "debug", "info", "warn":
	default:
		return fmt.Errorf("invalid log_level %q", s.Advanced.LogLevel)
	}
	return nil
}

// validateParallelLimit is the single validation policy of the bounded
// parallelism knobs (writer_parallel, scan_dump_parallel): 0 keeps the
// component default, 1..max is accepted, and anything else is rejected. The
// policy is deliberately "reject", not "clamp": silently truncating a value
// makes a typo look accepted while the task runs with a different parallelism
// than the operator asked for, and writer_parallel already rejected it before
// scan_dump_parallel did.
func validateParallelLimit(name string, n, max int) error {
	if n < 0 || n > max {
		return fmt.Errorf("invalid %s %d (valid values are 1..%d, 0 keeps the default)", name, n, max)
	}
	return nil
}

func validateEndpoint(side string, e Endpoint, requireSlots bool) error {
	switch e.Kind {
	case EndpointStandalone, EndpointCluster:
		if err := validateAddress(e.Address); err != nil {
			return fmt.Errorf("%s address: %w", side, err)
		}
		if len(e.Shards) != 0 {
			return fmt.Errorf("%s: shards are only valid for kind %q", side, EndpointStatic)
		}
	case EndpointStatic:
		if e.Address != "" {
			return fmt.Errorf("%s: address is not used for kind %q, use shards", side, EndpointStatic)
		}
		if len(e.Shards) == 0 {
			return fmt.Errorf("%s: at least one shard is required", side)
		}
		seen := make(map[string]bool, len(e.Shards))
		for i, shard := range e.Shards {
			if err := validateAddress(shard.Address); err != nil {
				return fmt.Errorf("%s shard %d: %w", side, i, err)
			}
			addr := canonicalAddress(shard.Address)
			if seen[addr] {
				return fmt.Errorf("%s: duplicate shard address %s", side, shard.Address)
			}
			seen[addr] = true
		}
		if err := validateSlotRanges(e.Shards, requireSlots); err != nil {
			return fmt.Errorf("%s: %w", side, err)
		}
	default:
		return fmt.Errorf("%s: invalid kind %q", side, e.Kind)
	}
	return nil
}

// ValidateSlotCoverage verifies that the shard slot ranges are well formed,
// do not overlap and cover every Codis slot exactly once.
func ValidateSlotCoverage(shards []Shard) error {
	return validateSlotRanges(shards, true)
}

// 手工源不强求完整槽表，但提供的区间必须合法且互斥。
func validateSlotRanges(shards []Shard, complete bool) error {
	owner := make([]int, models.MaxSlotNum)
	for i := range owner {
		owner[i] = -1
	}
	for i, shard := range shards {
		if complete && len(shard.Slots) == 0 {
			return fmt.Errorf("shard %s has no slot range", shard.Address)
		}
		for _, r := range shard.Slots {
			if r.Start < 0 || r.End >= models.MaxSlotNum || r.Start > r.End {
				return fmt.Errorf("shard %s: invalid slot range %d-%d (slots are 0-%d)",
					shard.Address, r.Start, r.End, models.MaxSlotNum-1)
			}
			for sid := r.Start; sid <= r.End; sid++ {
				if owner[sid] != -1 {
					return fmt.Errorf("slot %d is owned by both %s and %s",
						sid, shards[owner[sid]].Address, shard.Address)
				}
				owner[sid] = i
			}
		}
	}
	for sid, o := range owner {
		if complete && o == -1 {
			return fmt.Errorf("slot %d is not covered by any shard", sid)
		}
	}
	return nil
}

func validateAddress(addr string) error {
	if strings.TrimSpace(addr) == "" {
		return fmt.Errorf("missing address")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host == "" || port == "" {
		return fmt.Errorf("%q is not host:port", addr)
	}
	if n, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("%q has a non-numeric port", addr)
	} else if n < 1 || n > 65535 {
		return fmt.Errorf("invalid port %q", port)
	}
	return nil
}

// Redacted returns a copy of the endpoint with the password replaced by a
// HasPassword marker; it is what the API and the persisted history expose.
type EndpointView struct {
	Kind        string  `json:"kind"`
	Address     string  `json:"address,omitempty"`
	Username    string  `json:"username,omitempty"`
	HasPassword bool    `json:"has_password"`
	TLS         bool    `json:"tls,omitempty"`
	Shards      []Shard `json:"shards,omitempty"`
}

func (e Endpoint) View() EndpointView {
	return EndpointView{
		Kind:        e.Kind,
		Address:     e.Address,
		Username:    e.Username,
		HasPassword: e.Password != "",
		TLS:         e.TLS,
		Shards:      append([]Shard(nil), e.Shards...),
	}
}

// SlotRouter maps a Codis slot to the shard index owning it.
type SlotRouter struct {
	owner []int
}

// NewSlotRouter builds the router from shard slot ranges. It returns an error
// when the ranges are not a complete, non-overlapping cover of 0..MaxSlotNum-1.
func NewSlotRouter(shards []Shard) (*SlotRouter, error) {
	if err := ValidateSlotCoverage(shards); err != nil {
		return nil, err
	}
	r := &SlotRouter{owner: make([]int, models.MaxSlotNum)}
	for i, shard := range shards {
		for _, rng := range shard.Slots {
			for sid := rng.Start; sid <= rng.End; sid++ {
				r.owner[sid] = i
			}
		}
	}
	return r, nil
}

// Shard returns the index of the shard owning slot.
func (r *SlotRouter) Shard(slot int) int {
	return r.owner[slot]
}
