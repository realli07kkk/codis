// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package proxy

import (
	"bytes"
	"math"
	"net"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/CodisLabs/codis/pkg/utils/bytesize"
	"github.com/CodisLabs/codis/pkg/utils/errors"
	"github.com/CodisLabs/codis/pkg/utils/log"
	redisutils "github.com/CodisLabs/codis/pkg/utils/redis"
	"github.com/CodisLabs/codis/pkg/utils/timesize"
)

// deprecatedJodisSHA is the last commit that supported the jodis_* options of
// the proxy config; errors for those options point at it.
const deprecatedJodisSHA = "c635ade0424a1448fb251f32b88d64ca7cf9a555"

// deprecatedJodisOptions are the removed Jodis registration fields. They are
// only recognized so a TOML file that still carries one is rejected by name,
// even when its value is empty.
var deprecatedJodisOptions = []string{
	"jodis_name",
	"jodis_addr",
	"jodis_auth",
	"jodis_timeout",
	"jodis_compatible",
}

const DefaultConfig = `
##################################################
#                                                #
#                  Codis-Proxy                   #
#                                                #
##################################################

# Set Codis Product Name/Auth.
product_name = "codis-demo"
product_auth = ""

# Set auth for client session
#   1. product_auth is used for auth validation among codis-dashboard,
#      codis-proxy and codis-server.
#   2. session_auth is different from product_auth, it requires clients
#      to issue AUTH <PASSWORD> before processing any other commands.
session_auth = ""

# Enable IP-based brute-force protection for session AUTH. Disabled by default.
session_auth_bruteforce_enabled = false
session_auth_bruteforce_max_failures = 5
session_auth_bruteforce_lock_duration = "60s"

# Enable Codis-managed Redis 8 ACL for client sessions. Disabled by default.
codis_acl_enabled = false

# Set backend service auth. Empty values keep using product_auth.
backend_auth_username = ""
backend_auth_password = ""

# Set bind address for admin(rpc), tcp only.
admin_addr = "0.0.0.0:11080"

# Set bind address for proxy, proto_type can be "tcp", "tcp4", "tcp6", "unix" or "unixpacket".
proto_type = "tcp4"
proxy_addr = "0.0.0.0:19000"

# Data-plane engine. "legacy" is the default and keeps the per-session
# goroutine model; "reactor" is the experimental sharded per-core event-loop
# engine (doc/performance_10x_optimization_design_zh.md §4.2 P8). The reactor
# needs epoll, so any other platform logs a warning and falls back to legacy.
# It has never been validated on a real Linux machine: enabling it is a two-key
# operation, proxy_engine = "reactor" is rejected unless the opt-in below is
# true, and a prominent warning is logged at startup.
proxy_engine = "legacy"
proxy_engine_experimental = false

# Enable limited CLUSTER NODES compatibility for cluster-mode SDK bootstrap.
# Allowed values: "disabled", "self", "all".
cluster_nodes_compat = "disabled"
cluster_nodes_refresh_period = "30s"

# Enable online proxy registration/discovery through the coordinator.
#   1. Once the proxy is online it publishes an online record for its token.
#      The lease TTL is fixed at 30s and maintained by the registration
#      implementation, not by this config.
#   2. cluster_nodes_compat = "all" requires this to be enabled: it then polls
#      the online records of the same product to answer CLUSTER NODES.
#   3. Leaving it false with cluster_nodes_compat = "all" is rejected by
#      validation; a proxy without it never connects to the coordinator.
etcd_register_online = false

# Set datacenter of proxy.
proxy_datacenter = ""

# Set max number of alive sessions.
proxy_max_clients = 1000

# Set total accepted requests per second for this proxy process. 0 to disable.
proxy_qps_limit = 0

# Write ordinary single-key commands to the backend and back as raw RESP frames
# instead of decoding and re-encoding the AST. Falls back automatically for
# multi-key, locally handled, migrating and hot-key-cache/mirror paths.
proxy_raw_passthrough = true

# Aggregate MGET/MSET/DEL/EXISTS keys that share one stable backend into a
# single backend command instead of one sub-request per key. Only stable slots
# (not migrating, not locked) are aggregated; every other key keeps the
# ordinary per-key path (slotsmgrt while migrating). A single-backend MSET is
# then atomic on that shard and its backend error is passed through verbatim,
# which is exactly why this first version ships disabled: enable it only after
# grayscale checks of return values, actual writes, the migration fence and the
# mirror behavior.
proxy_multikey_aggregate = false

# Set max offheap memory size. (0 to disable)
proxy_max_offheap_size = "1024mb"

# Set heap placeholder to reduce GC frequency.
proxy_heap_placeholder = "256mb"

# Set a soft memory limit for the Go runtime (debug.SetMemoryLimit). (0 to disable, GOGC stays untouched)
proxy_memory_limit = "0"

# Proxy will ping backend redis (and clear 'MASTERDOWN' state) in a predefined interval. (0 to disable)
backend_ping_period = "5s"

# Set backend recv buffer size & timeout.
backend_recv_bufsize = "128kb"
backend_recv_timeout = "30s"

# Set backend send buffer & timeout.
backend_send_bufsize = "128kb"
backend_send_timeout = "30s"

# Set backend pipeline buffer size.
backend_max_pipeline = 20480

# Set backend never read replica groups, default is false
backend_primary_only = false

# Set backend parallel connections per server
backend_primary_parallel = 1
backend_replica_parallel = 1

# Set backend tcp keepalive period. (0 to disable)
backend_keepalive_period = "75s"

# Set number of databases of backend.
backend_number_databases = 16

# If there is no request from client for a long time, the connection will be closed. (0 to disable)
# Set session recv buffer size & timeout.
session_recv_bufsize = "128kb"
session_recv_timeout = "30m"

# Set session send buffer size & timeout.
session_send_bufsize = "64kb"
session_send_timeout = "30s"

# Make sure this is higher than the max number of requests for each pipeline request, or your client may be blocked.
# Set session pipeline buffer size.
session_max_pipeline = 10000

# Set session tcp keepalive period. (0 to disable)
session_keepalive_period = "75s"

# Set session to be sensitive to failures. Default is false, instead of closing socket, proxy will send an error response to client.
session_break_on_failure = false

# Enable local short-TTL cache for configured string hot keys. Disabled by default.
# The cache is per proxy process. Writes through the same proxy invalidate local
# entries, while writes through other proxies or direct Redis connections converge
# after hot_key_cache_ttl unless best-effort broadcast invalidation is enabled.
hot_key_cache_enabled = false
hot_key_cache_ttl = "1s"
hot_key_cache_max_entries = 1024
hot_key_cache_max_value_size = "64kb"
hot_key_cache_keys = []
hot_key_cache_broadcast_enabled = false
hot_key_cache_broadcast_timeout = "100ms"
hot_key_cache_broadcast_queue_size = 1024

# Mirror (shadow) client commands to a secondary Redis-compatible endpoint, fire-and-forget,
# in the spirit of Envoy's Redis request_mirror_policy. Disabled by default.
# This is command-level dual write, NOT replication: replies are discarded, failures only
# increment stats and never affect the client reply; each client command is mirrored once
# (original argv) over one pipelined connection per database.
mirror_enabled = false
# host:port of the mirror target: standalone Valkey/Redis, or another Codis proxy.
mirror_addr = ""
# Optional credentials for AUTH on the mirror connection (password-only AUTH if username is empty).
# Authenticated connections verify their effective DB with CLIENT INFO (requires +client|info).
mirror_username = ""
mirror_password = ""
# "write": mirror only commands that may write (OpFlag Write|MayWrite); "all": every routed command.
mirror_mode = "write"
# "success": submit when a non-error primary reply is processed, before client socket I/O.
# "dispatch": submit on forwarding. Incompatible with codis_acl_enabled.
# Each DB sends in mirror enqueue order. Concurrent sessions can differ from primary execution order.
mirror_trigger = "success"
# Bounded queue capacity per database and process-wide byte budget across all DB queues.
# Overflow is dropped without blocking clients and counted in stats.
mirror_queue_size = 1024
mirror_queue_max_bytes = "64mb"
# Max in-flight pipelined commands per mirror DB connection.
mirror_max_pipeline = 4096
# Dedicated dial/IO timeouts. Zero disables idle PING. Recovery after a long outage requires PING.
mirror_dial_timeout = "2s"
mirror_io_timeout = "5s"
mirror_ping_period = "5s"

# Set metrics server (such as http://localhost:28000), proxy will report json formatted metrics to specified server in a predefined period.
metrics_report_server = ""
metrics_report_period = "1s"

# Set influxdb server (such as http://localhost:8086), proxy will report metrics to influxdb.
metrics_report_influxdb_server = ""
metrics_report_influxdb_period = "1s"
metrics_report_influxdb_username = ""
metrics_report_influxdb_password = ""
metrics_report_influxdb_database = ""

# Set statsd server (such as localhost:8125), proxy will report metrics to statsd.
metrics_report_statsd_server = ""
metrics_report_statsd_period = "1s"
metrics_report_statsd_prefix = ""
`

type Config struct {
	ProtoType string `toml:"proto_type" json:"proto_type"`
	ProxyAddr string `toml:"proxy_addr" json:"proxy_addr"`
	AdminAddr string `toml:"admin_addr" json:"admin_addr"`

	// ProxyEngine selects the client data-plane engine: EngineLegacy (the
	// default, one reader and one writer goroutine per session) or
	// EngineReactor (the sharded per-core event-loop engine, Linux only).
	ProxyEngine string `toml:"proxy_engine" json:"proxy_engine"`

	// ProxyEngineExperimental is the deliberate second switch required to run
	// the experimental reactor engine. proxy_engine = "reactor" is rejected by
	// Validate unless this is true, so the engine cannot be enabled by
	// accident or by copying a config that only flips one field.
	ProxyEngineExperimental bool `toml:"proxy_engine_experimental" json:"proxy_engine_experimental"`

	HostProxy string `toml:"-" json:"-"`
	HostAdmin string `toml:"-" json:"-"`

	ClusterNodesCompat        string            `toml:"cluster_nodes_compat" json:"cluster_nodes_compat"`
	ClusterNodesRefreshPeriod timesize.Duration `toml:"cluster_nodes_refresh_period" json:"cluster_nodes_refresh_period"`
	EtcdRegisterOnline        bool              `toml:"etcd_register_online" json:"etcd_register_online"`

	ProductName string `toml:"product_name" json:"product_name"`
	ProductAuth string `toml:"product_auth" json:"-"`
	SessionAuth string `toml:"session_auth" json:"-"`

	SessionAuthBruteforceEnabled      bool              `toml:"session_auth_bruteforce_enabled" json:"session_auth_bruteforce_enabled"`
	SessionAuthBruteforceMaxFailures  int               `toml:"session_auth_bruteforce_max_failures" json:"session_auth_bruteforce_max_failures"`
	SessionAuthBruteforceLockDuration timesize.Duration `toml:"session_auth_bruteforce_lock_duration" json:"session_auth_bruteforce_lock_duration"`

	CodisACLEnabled     bool   `toml:"codis_acl_enabled" json:"codis_acl_enabled"`
	BackendAuthUsername string `toml:"backend_auth_username" json:"backend_auth_username"`
	BackendAuthPassword string `toml:"backend_auth_password" json:"-"`

	ProxyDataCenter        string         `toml:"proxy_datacenter" json:"proxy_datacenter"`
	ProxyMaxClients        int            `toml:"proxy_max_clients" json:"proxy_max_clients"`
	ProxyQPSLimit          int64          `toml:"proxy_qps_limit" json:"proxy_qps_limit"`
	ProxyRawPassthrough    bool           `toml:"proxy_raw_passthrough" json:"proxy_raw_passthrough"`
	ProxyMultiKeyAggregate bool           `toml:"proxy_multikey_aggregate" json:"proxy_multikey_aggregate"`
	ProxyMaxOffheapBytes   bytesize.Int64 `toml:"proxy_max_offheap_size" json:"proxy_max_offheap_size"`
	ProxyHeapPlaceholder   bytesize.Int64 `toml:"proxy_heap_placeholder" json:"proxy_heap_placeholder"`
	ProxyMemoryLimit       bytesize.Int64 `toml:"proxy_memory_limit" json:"proxy_memory_limit"`

	BackendPingPeriod      timesize.Duration `toml:"backend_ping_period" json:"backend_ping_period"`
	BackendRecvBufsize     bytesize.Int64    `toml:"backend_recv_bufsize" json:"backend_recv_bufsize"`
	BackendRecvTimeout     timesize.Duration `toml:"backend_recv_timeout" json:"backend_recv_timeout"`
	BackendSendBufsize     bytesize.Int64    `toml:"backend_send_bufsize" json:"backend_send_bufsize"`
	BackendSendTimeout     timesize.Duration `toml:"backend_send_timeout" json:"backend_send_timeout"`
	BackendMaxPipeline     int               `toml:"backend_max_pipeline" json:"backend_max_pipeline"`
	BackendPrimaryOnly     bool              `toml:"backend_primary_only" json:"backend_primary_only"`
	BackendPrimaryParallel int               `toml:"backend_primary_parallel" json:"backend_primary_parallel"`
	BackendReplicaParallel int               `toml:"backend_replica_parallel" json:"backend_replica_parallel"`
	BackendKeepAlivePeriod timesize.Duration `toml:"backend_keepalive_period" json:"backend_keepalive_period"`
	BackendNumberDatabases int32             `toml:"backend_number_databases" json:"backend_number_databases"`

	SessionRecvBufsize     bytesize.Int64    `toml:"session_recv_bufsize" json:"session_recv_bufsize"`
	SessionRecvTimeout     timesize.Duration `toml:"session_recv_timeout" json:"session_recv_timeout"`
	SessionSendBufsize     bytesize.Int64    `toml:"session_send_bufsize" json:"session_send_bufsize"`
	SessionSendTimeout     timesize.Duration `toml:"session_send_timeout" json:"session_send_timeout"`
	SessionMaxPipeline     int               `toml:"session_max_pipeline" json:"session_max_pipeline"`
	SessionKeepAlivePeriod timesize.Duration `toml:"session_keepalive_period" json:"session_keepalive_period"`
	SessionBreakOnFailure  bool              `toml:"session_break_on_failure" json:"session_break_on_failure"`

	HotKeyCacheEnabled            bool              `toml:"hot_key_cache_enabled" json:"hot_key_cache_enabled"`
	HotKeyCacheTTL                timesize.Duration `toml:"hot_key_cache_ttl" json:"hot_key_cache_ttl"`
	HotKeyCacheMaxEntries         int               `toml:"hot_key_cache_max_entries" json:"hot_key_cache_max_entries"`
	HotKeyCacheMaxValueSize       bytesize.Int64    `toml:"hot_key_cache_max_value_size" json:"hot_key_cache_max_value_size"`
	HotKeyCacheKeys               []string          `toml:"hot_key_cache_keys" json:"hot_key_cache_keys"`
	HotKeyCacheBroadcastEnabled   bool              `toml:"hot_key_cache_broadcast_enabled" json:"hot_key_cache_broadcast_enabled"`
	HotKeyCacheBroadcastTimeout   timesize.Duration `toml:"hot_key_cache_broadcast_timeout" json:"hot_key_cache_broadcast_timeout"`
	HotKeyCacheBroadcastQueueSize int               `toml:"hot_key_cache_broadcast_queue_size" json:"hot_key_cache_broadcast_queue_size"`

	MirrorEnabled       bool              `toml:"mirror_enabled" json:"mirror_enabled"`
	MirrorAddr          string            `toml:"mirror_addr" json:"mirror_addr"`
	MirrorUsername      string            `toml:"mirror_username" json:"mirror_username"`
	MirrorPassword      string            `toml:"mirror_password" json:"-"`
	MirrorMode          string            `toml:"mirror_mode" json:"mirror_mode"`
	MirrorTrigger       string            `toml:"mirror_trigger" json:"mirror_trigger"`
	MirrorQueueSize     int               `toml:"mirror_queue_size" json:"mirror_queue_size"`
	MirrorQueueMaxBytes bytesize.Int64    `toml:"mirror_queue_max_bytes" json:"mirror_queue_max_bytes"`
	MirrorMaxPipeline   int               `toml:"mirror_max_pipeline" json:"mirror_max_pipeline"`
	MirrorDialTimeout   timesize.Duration `toml:"mirror_dial_timeout" json:"mirror_dial_timeout"`
	MirrorIOTimeout     timesize.Duration `toml:"mirror_io_timeout" json:"mirror_io_timeout"`
	MirrorPingPeriod    timesize.Duration `toml:"mirror_ping_period" json:"mirror_ping_period"`

	MetricsReportServer           string            `toml:"metrics_report_server" json:"metrics_report_server"`
	MetricsReportPeriod           timesize.Duration `toml:"metrics_report_period" json:"metrics_report_period"`
	MetricsReportInfluxdbServer   string            `toml:"metrics_report_influxdb_server" json:"metrics_report_influxdb_server"`
	MetricsReportInfluxdbPeriod   timesize.Duration `toml:"metrics_report_influxdb_period" json:"metrics_report_influxdb_period"`
	MetricsReportInfluxdbUsername string            `toml:"metrics_report_influxdb_username" json:"metrics_report_influxdb_username"`
	MetricsReportInfluxdbPassword string            `toml:"metrics_report_influxdb_password" json:"-"`
	MetricsReportInfluxdbDatabase string            `toml:"metrics_report_influxdb_database" json:"metrics_report_influxdb_database"`
	MetricsReportStatsdServer     string            `toml:"metrics_report_statsd_server" json:"metrics_report_statsd_server"`
	MetricsReportStatsdPeriod     timesize.Duration `toml:"metrics_report_statsd_period" json:"metrics_report_statsd_period"`
	MetricsReportStatsdPrefix     string            `toml:"metrics_report_statsd_prefix" json:"metrics_report_statsd_prefix"`

	// deprecatedJodis lists the removed jodis_* options found in the TOML
	// file. LoadFromFile fills it; Validate rejects any occurrence.
	deprecatedJodis []string
}

func NewDefaultConfig() *Config {
	c := &Config{}
	if _, err := toml.Decode(DefaultConfig, c); err != nil {
		log.PanicErrorf(err, "decode toml failed")
	}
	if err := c.Validate(); err != nil {
		log.PanicErrorf(err, "validate config failed")
	}
	return c
}

func (c *Config) LoadFromFile(path string) error {
	md, err := toml.DecodeFile(path, c)
	if err != nil {
		return errors.Trace(err)
	}
	c.deprecatedJodis = c.deprecatedJodis[:0]
	for _, name := range deprecatedJodisOptions {
		if md.IsDefined(name) {
			c.deprecatedJodis = append(c.deprecatedJodis, name)
		}
	}
	return c.Validate()
}

// Mirror modes and trigger timings. See doc/proxy_mirror_design_zh.md.
const (
	// MirrorModeWrite mirrors only commands that may write (OpFlag
	// FlagWrite|FlagMayWrite).
	MirrorModeWrite = "write"
	// MirrorModeAll mirrors every command that was routed to a backend.
	MirrorModeAll = "all"

	// MirrorTriggerSuccess mirrors after the primary returned a non-error
	// reply is processed in session order.
	MirrorTriggerSuccess = "success"
	// MirrorTriggerDispatch mirrors as soon as the command was forwarded to
	// the primary, without waiting for its reply.
	MirrorTriggerDispatch = "dispatch"
)

// Client data-plane engines, selected by proxy_engine.
const (
	// EngineLegacy is the default: one reader goroutine and one writer
	// goroutine per client session, with one goroutine per backend
	// connection. It is byte-for-byte the pre-M4 behavior.
	EngineLegacy = "legacy"
	// EngineReactor is the sharded per-core event-loop engine described by
	// doc/performance_10x_optimization_design_zh.md §4.2 P8. It needs epoll
	// and therefore only runs on Linux; everywhere else the proxy logs a
	// warning and falls back to EngineLegacy.
	EngineReactor = "reactor"
)

// mirror limits shared by validation and the mirror sink.
const (
	MaxMirrorQueueSize   = 65536
	MaxMirrorMaxPipeline = 65536
)

const redactedSecret = "<redacted>"

func redactSecret(s string) string {
	if s == "" {
		return ""
	}
	return redactedSecret
}

// Redacted returns a copy of the config with credentials replaced by a
// placeholder. It is intended for logs and API responses.
func (c *Config) Redacted() *Config {
	if c == nil {
		return nil
	}
	x := *c
	x.ProductAuth = redactSecret(x.ProductAuth)
	x.SessionAuth = redactSecret(x.SessionAuth)
	x.BackendAuthPassword = redactSecret(x.BackendAuthPassword)
	x.MetricsReportInfluxdbPassword = redactSecret(x.MetricsReportInfluxdbPassword)
	x.MirrorPassword = redactSecret(x.MirrorPassword)
	return &x
}

// String renders the config for logs. Credentials are always redacted.
func (c *Config) String() string {
	if c == nil {
		return "<nil>"
	}
	return c.Redacted().encode()
}

func (c *Config) encode() string {
	var b bytes.Buffer
	e := toml.NewEncoder(&b)
	e.Indent = "    "
	e.Encode(c)
	return b.String()
}

func (c *Config) BackendAuthIdentity() redisutils.RedisAuthIdentity {
	if c.BackendAuthUsername != "" || c.BackendAuthPassword != "" {
		return redisutils.RedisAuthIdentity{
			Username: c.BackendAuthUsername,
			Password: c.BackendAuthPassword,
		}
	}
	return redisutils.PasswordAuthIdentity(c.ProductAuth)
}

func (c *Config) Validate() error {
	if c.ProtoType == "" {
		return errors.New("invalid proto_type")
	}
	if c.ProxyAddr == "" {
		return errors.New("invalid proxy_addr")
	}
	if c.AdminAddr == "" {
		return errors.New("invalid admin_addr")
	}
	if c.ProxyEngine == "" {
		c.ProxyEngine = EngineLegacy
	}
	switch c.ProxyEngine {
	default:
		return errors.New("invalid proxy_engine")
	case EngineLegacy:
	case EngineReactor:
		if !c.ProxyEngineExperimental {
			return errors.New("proxy_engine = \"reactor\" is experimental and has not been validated on Linux; set proxy_engine_experimental = true to opt in")
		}
	}
	if len(c.deprecatedJodis) > 0 {
		return errors.Errorf("jodis_* options are no longer supported; Jodis registration was last supported at %s, use etcd_register_online (found: %s)",
			deprecatedJodisSHA, strings.Join(c.deprecatedJodis, ", "))
	}
	if c.ClusterNodesCompat == "" {
		c.ClusterNodesCompat = ClusterNodesCompatDisabled
	}
	switch c.ClusterNodesCompat {
	default:
		return errors.New("invalid cluster_nodes_compat")
	case ClusterNodesCompatDisabled, ClusterNodesCompatSelf, ClusterNodesCompatAll:
	}
	if c.ClusterNodesRefreshPeriod < 0 {
		return errors.New("invalid cluster_nodes_refresh_period")
	}
	if c.ClusterNodesCompat == ClusterNodesCompatAll {
		if !c.EtcdRegisterOnline {
			return errors.New("invalid cluster_nodes_compat, all mode requires etcd_register_online to be enabled")
		}
		if c.ClusterNodesRefreshPeriod <= 0 {
			return errors.New("invalid cluster_nodes_refresh_period")
		}
	}
	if c.ProductName == "" {
		return errors.New("invalid product_name")
	}
	if c.BackendAuthUsername != "" && c.BackendAuthPassword == "" {
		return errors.New("invalid backend_auth_password")
	}
	if c.SessionAuthBruteforceEnabled {
		if c.SessionAuthBruteforceMaxFailures <= 0 {
			return errors.New("invalid session_auth_bruteforce_max_failures")
		}
		if c.SessionAuthBruteforceLockDuration <= 0 {
			return errors.New("invalid session_auth_bruteforce_lock_duration")
		}
	}
	if c.ProxyMaxClients < 0 {
		return errors.New("invalid proxy_max_clients")
	}
	if c.ProxyQPSLimit < 0 {
		return errors.New("invalid proxy_qps_limit")
	}

	const MaxInt = bytesize.Int64(math.MaxInt)

	if d := c.ProxyMaxOffheapBytes; d < 0 || d > MaxInt {
		return errors.New("invalid proxy_max_offheap_size")
	}
	if d := c.ProxyHeapPlaceholder; d < 0 || d > MaxInt {
		return errors.New("invalid proxy_heap_placeholder")
	}
	if d := c.ProxyMemoryLimit; d < 0 || d > MaxInt {
		return errors.New("invalid proxy_memory_limit")
	}
	if c.BackendPingPeriod < 0 {
		return errors.New("invalid backend_ping_period")
	}

	if d := c.BackendRecvBufsize; d < 0 || d > MaxInt {
		return errors.New("invalid backend_recv_bufsize")
	}
	if c.BackendRecvTimeout < 0 {
		return errors.New("invalid backend_recv_timeout")
	}
	if d := c.BackendSendBufsize; d < 0 || d > MaxInt {
		return errors.New("invalid backend_send_bufsize")
	}
	if c.BackendSendTimeout < 0 {
		return errors.New("invalid backend_send_timeout")
	}
	if c.BackendMaxPipeline < 0 {
		return errors.New("invalid backend_max_pipeline")
	}
	if c.BackendPrimaryParallel < 0 {
		return errors.New("invalid backend_primary_parallel")
	}
	if c.BackendReplicaParallel < 0 {
		return errors.New("invalid backend_replica_parallel")
	}
	if c.BackendKeepAlivePeriod < 0 {
		return errors.New("invalid backend_keepalive_period")
	}
	if c.BackendNumberDatabases < 1 {
		return errors.New("invalid backend_number_databases")
	}

	if d := c.SessionRecvBufsize; d < 0 || d > MaxInt {
		return errors.New("invalid session_recv_bufsize")
	}
	if c.SessionRecvTimeout < 0 {
		return errors.New("invalid session_recv_timeout")
	}
	if d := c.SessionSendBufsize; d < 0 || d > MaxInt {
		return errors.New("invalid session_send_bufsize")
	}
	if c.SessionSendTimeout < 0 {
		return errors.New("invalid session_send_timeout")
	}
	if c.SessionMaxPipeline < 0 {
		return errors.New("invalid session_max_pipeline")
	}
	if c.SessionKeepAlivePeriod < 0 {
		return errors.New("invalid session_keepalive_period")
	}

	if c.HotKeyCacheTTL < 0 {
		return errors.New("invalid hot_key_cache_ttl")
	}
	if c.HotKeyCacheMaxEntries < 0 {
		return errors.New("invalid hot_key_cache_max_entries")
	}
	if d := c.HotKeyCacheMaxValueSize; d < 0 || d > MaxInt {
		return errors.New("invalid hot_key_cache_max_value_size")
	}
	if c.HotKeyCacheEnabled {
		if c.HotKeyCacheTTL <= 0 {
			return errors.New("invalid hot_key_cache_ttl")
		}
		if c.HotKeyCacheMaxEntries == 0 {
			return errors.New("invalid hot_key_cache_max_entries")
		}
	}
	if c.HotKeyCacheBroadcastTimeout < 0 {
		return errors.New("invalid hot_key_cache_broadcast_timeout")
	}
	if c.HotKeyCacheBroadcastQueueSize < 0 {
		return errors.New("invalid hot_key_cache_broadcast_queue_size")
	}
	if c.HotKeyCacheBroadcastEnabled && c.HotKeyCacheBroadcastTimeout <= 0 {
		return errors.New("invalid hot_key_cache_broadcast_timeout")
	}
	if c.HotKeyCacheBroadcastEnabled && c.HotKeyCacheBroadcastQueueSize == 0 {
		return errors.New("invalid hot_key_cache_broadcast_queue_size")
	}

	if err := c.validateMirror(); err != nil {
		return err
	}

	if c.MetricsReportPeriod < 0 {
		return errors.New("invalid metrics_report_period")
	}
	if c.MetricsReportInfluxdbPeriod < 0 {
		return errors.New("invalid metrics_report_influxdb_period")
	}
	if c.MetricsReportStatsdPeriod < 0 {
		return errors.New("invalid metrics_report_statsd_period")
	}
	return nil
}

// validateMirror checks the mirror_* options. The enums and ranges are
// validated even when the mirror is disabled, so a broken option cannot lie
// dormant in a config file until the mirror is switched on. The target
// requirement and the ACL/dispatch exclusion apply when mirroring is enabled.
func (c *Config) validateMirror() error {
	if c.MirrorAddr == "" {
		if c.MirrorEnabled {
			return errors.New("invalid mirror_addr, it is required when mirror_enabled is true")
		}
	} else {
		host, port, err := net.SplitHostPort(c.MirrorAddr)
		if err != nil || host == "" {
			return errors.New("invalid mirror_addr")
		}
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return errors.New("invalid mirror_addr")
		}
	}
	switch c.MirrorMode {
	case MirrorModeWrite, MirrorModeAll:
	default:
		return errors.New("invalid mirror_mode")
	}
	switch c.MirrorTrigger {
	case MirrorTriggerSuccess, MirrorTriggerDispatch:
	default:
		return errors.New("invalid mirror_trigger")
	}
	if c.MirrorEnabled && c.CodisACLEnabled && c.MirrorTrigger == MirrorTriggerDispatch {
		return errors.New("codis_acl_enabled requires mirror_trigger=success when mirror_enabled")
	}
	if c.MirrorUsername != "" && c.MirrorPassword == "" {
		return errors.New("invalid mirror_password")
	}
	if n := c.MirrorQueueSize; n < 1 || n > MaxMirrorQueueSize {
		return errors.New("invalid mirror_queue_size")
	}
	const MaxInt = bytesize.Int64(math.MaxInt)
	if d := c.MirrorQueueMaxBytes; d <= 0 || d > MaxInt {
		return errors.New("invalid mirror_queue_max_bytes")
	}
	if n := c.MirrorMaxPipeline; n < 1 || n > MaxMirrorMaxPipeline {
		return errors.New("invalid mirror_max_pipeline")
	}
	if c.MirrorDialTimeout <= 0 {
		return errors.New("invalid mirror_dial_timeout")
	}
	if c.MirrorIOTimeout <= 0 {
		return errors.New("invalid mirror_io_timeout")
	}
	if c.MirrorPingPeriod < 0 {
		return errors.New("invalid mirror_ping_period")
	}
	return nil
}
