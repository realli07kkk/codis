package cases

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/CodisLabs/codis/tools/codis-bench/internal/cluster"
	"github.com/CodisLabs/codis/tools/codis-bench/internal/engine"
	"github.com/CodisLabs/codis/tools/codis-bench/internal/evidence"
	"github.com/CodisLabs/codis/tools/codis-bench/internal/keyspace"
	"github.com/CodisLabs/codis/tools/codis-bench/internal/resp"
	"github.com/CodisLabs/codis/tools/codis-bench/internal/sysinfo"
)

// AllCaseIDs defines the canonical execution order of all 11 measurement cases (§7).
var AllCaseIDs = []string{
	"direct-master",
	"direct-shards",
	"proxy-single",
	"proxy-multi",
	"multikey",
	"scenario-qps",
	"scenario-acl",
	"scenario-hotkey",
	"scenario-mirror",
	"soak",
	"pprof",
}

// DefaultCaseIDs is the core throughput/multikey set run when --only is omitted.
var DefaultCaseIDs = []string{
	"direct-master",
	"direct-shards",
	"proxy-single",
	"proxy-multi",
	"multikey",
}

// CaseDescriptions documents every case for --list and --help.
var CaseDescriptions = map[string]string{
	"direct-master":   "Direct benchmark against group-1 master (or --target), bypassing Proxy",
	"direct-shards":   "Direct benchmark against all group masters (per-shard + aggregate)",
	"proxy-single":    "Single Proxy independent capacity (proxy 0 active, others idle)",
	"proxy-multi":     "All Proxies concurrently (cluster end-to-end capacity)",
	"multikey":        "Cross-slot N-key MGET/MSET (default 100 keys/op)",
	"scenario-qps":    "Product QPS limiter enabled via Dashboard API (restored in defer)",
	"scenario-acl":    "Codis ACL enabled via Dashboard API with AUTH per conn (restored in defer)",
	"scenario-hotkey": "HotKeyCache enabled via static proxy TOML + restart (restored in defer)",
	"scenario-mirror": "Mirror enabled via static proxy TOML + disposable target (restored in defer)",
	"soak":            "Long-running soak test (throughput stability, errors, memory/FD/goroutine growth)",
	"pprof":           "Aligned cpu.pprof + allocs.pprof capture from proxy admin HTTP endpoint",
}

const (
	aclBenchUser     = "perfbench"
	aclBenchPassword = "perf-bench-pass"
	hotKeyPrefix     = "cb:hk:"
	hotKeyCount      = 100
	hotKeyTTL        = "30s"
)

// Options holds all user-configured benchmark and scenario options.
type Options struct {
	CommandLine          string
	ClusterPath          string
	RepoDir              string
	BinDir               string
	StandaloneTargets    []string
	Workdir              string
	BaseConfig           engine.Config
	OpsList              []string // e.g. ["get", "set"] or ["mixed"]
	SkipPrepopulate      bool
	ShardsMode           string // "sequential" or "parallel"
	Calibrate            bool
	CalibrateDurationSec float64
	ScenarioQPSLimit     int
	SoakDuration         time.Duration
	SoakInterval         time.Duration
	PprofProxyIndex      int
	PprofSeconds         int
	PprofDelay           time.Duration
}

// Context bundles resolved cluster, binary fingerprints, and runtime state for a run.
type Context struct {
	Opts       Options
	Cluster    *cluster.Spec
	Control    *cluster.Control
	BinDir     string
	Binaries   map[string]sysinfo.BinaryDigest
	Head       sysinfo.GitInfo
	Host       sysinfo.HostFingerprint
	ShardMap   keyspace.ShardMap
	ShardLive  bool
	Calibrated float64

	// Measured stores primary RPS & p99 series per case/op for A/B aggregation.
	Measured map[string]CaseMetrics
}

// CaseMetrics captures extracted primary metrics from a case for A/B comparisons.
type CaseMetrics struct {
	CaseID           string
	Metrics          map[string]MetricSeries // key e.g. "get.rps", "get.p99_ms"
	GeneratorLimited bool
}

// MetricSeries stores valid sample values for one metric.
type MetricSeries struct {
	Values         []float64
	HigherIsBetter bool
	Noisy          bool
}

// ResolveSelection computes the ordered case list from --only, --skip, and --all.
func ResolveSelection(only, skip []string, runAll bool) ([]string, error) {
	known := make(map[string]bool, len(AllCaseIDs))
	for _, id := range AllCaseIDs {
		known[id] = true
	}
	selected := make(map[string]bool)
	if len(only) > 0 {
		for _, id := range only {
			if !known[id] {
				return nil, fmt.Errorf("unknown case %q (known: %s)", id, strings.Join(AllCaseIDs, ", "))
			}
			selected[id] = true
		}
	} else if runAll {
		for _, id := range AllCaseIDs {
			selected[id] = true
		}
	} else {
		for _, id := range DefaultCaseIDs {
			selected[id] = true
		}
	}
	for _, id := range skip {
		if !known[id] {
			return nil, fmt.Errorf("unknown --skip case %q (known: %s)", id, strings.Join(AllCaseIDs, ", "))
		}
		delete(selected, id)
	}
	var ordered []string
	for _, id := range AllCaseIDs {
		if selected[id] {
			ordered = append(ordered, id)
		}
	}
	if len(ordered) == 0 {
		return nil, fmt.Errorf("no measurement cases left after --only/--skip")
	}
	return ordered, nil
}

// ParseRWRatio parses strings like "9:1", "get:set=9:1", "1:0", "0:1".
func ParseRWRatio(spec string) (int, int, error) {
	s := strings.TrimSpace(strings.ToLower(spec))
	s = strings.TrimPrefix(s, "get:set=")
	parts := strings.Split(s, ":")
	if len(parts) != 2 {
		return 0, 0, fmt.Errorf("invalid --rw-ratio %q (want e.g. 9:1 or get:set=9:1)", spec)
	}
	r, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	w, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || r < 0 || w < 0 || (r == 0 && w == 0) {
		return 0, 0, fmt.Errorf("invalid --rw-ratio %q (weights must be >= 0 and not both 0)", spec)
	}
	return r, w, nil
}

// BuildContext loads cluster.json (if provided), resolves shard maps, and fingerprints binaries.
func BuildContext(opts Options, host sysinfo.HostFingerprint) (*Context, error) {
	var spec *cluster.Spec
	if opts.ClusterPath != "" {
		var err error
		spec, err = cluster.Load(opts.ClusterPath)
		if err != nil {
			return nil, err
		}
	}
	repoDir := opts.RepoDir
	if repoDir == "" && spec != nil && spec.Repo != "" {
		repoDir = spec.Repo
	}
	binDir := opts.BinDir
	if binDir == "" && spec != nil && spec.BinDir != "" {
		binDir = spec.BinDir
	}
	if binDir == "" && repoDir != "" {
		binDir = filepath.Join(repoDir, "bin")
	}

	ctrl := cluster.NewControl(spec, opts.ClusterPath, repoDir)
	var sm keyspace.ShardMap
	var live bool
	if spec != nil && len(spec.Groups) > 0 {
		sm, live = ctrl.FetchShardMap()
	} else {
		shards := make([]keyspace.ShardInfo, len(opts.StandaloneTargets))
		for i, addr := range opts.StandaloneTargets {
			shards[i] = keyspace.ShardInfo{ID: i + 1, Label: fmt.Sprintf("target-%d", i+1), Target: addr}
		}
		sm = keyspace.EqualShardMap(shards)
	}

	if len(opts.OpsList) == 0 {
		opts.OpsList = []string{"mixed"}
	}
	if opts.ShardsMode == "" {
		opts.ShardsMode = "sequential"
	}
	if opts.ScenarioQPSLimit <= 0 {
		opts.ScenarioQPSLimit = 1_000_000
	}
	if opts.SoakDuration <= 0 {
		opts.SoakDuration = 30 * time.Minute
	}
	if opts.SoakInterval <= 0 {
		opts.SoakInterval = 30 * time.Second
	}
	if opts.PprofSeconds <= 0 {
		opts.PprofSeconds = 10
	}
	if opts.PprofDelay <= 0 {
		opts.PprofDelay = 2 * time.Second
	}
	if opts.CalibrateDurationSec <= 0 {
		opts.CalibrateDurationSec = 5
	}

	return &Context{
		Opts:       opts,
		Cluster:    spec,
		Control:    ctrl,
		BinDir:     binDir,
		Binaries:   sysinfo.FingerprintBinDir(binDir),
		Head:       sysinfo.CollectGitInfo(repoDir),
		Host:       host,
		ShardMap:   sm,
		ShardLive:  live,
		Calibrated: opts.BaseConfig.CalibratedCeilingRPS,
		Measured:   map[string]CaseMetrics{},
	}, nil
}

// RunCalibration measures the generator's own direct RPS ceiling (§6.3).
func RunCalibration(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("calibrate", "Self-calibration: measure generator RPS ceiling against direct backend")
	defer c.Finish()
	attachCommonMeta(c, bctx)

	targets := bctx.masterAddrs()
	if len(targets) == 0 {
		c.Blocked("no direct master or --target available for calibration")
		return
	}
	cfg := bctx.Opts.BaseConfig.WithDefaults()
	cfg.Targets = targets
	cfg.Masters = targets
	cfg.ShardMap = bctx.ShardMap
	cfg.Workload = engine.WorkloadGet
	cfg.WarmupSec = 2
	cfg.DurationSec = bctx.Opts.CalibrateDurationSec
	cfg.Requests = 0
	cfg.Samples = 3
	cfg.MaxRetries = 1
	cfg.MaxExtraSamples = 0
	cfg.CheckShardBalance = false
	cfg.AllowNilGet = true
	if cfg.Pipeline < 64 {
		cfg.Pipeline = 64
	}

	c.Set("targets", targets)
	c.Step("running direct calibration workload", map[string]any{
		"targets": targets, "workers": cfg.Workers, "conns": cfg.ConnsPerWorker,
		"pipeline": cfg.Pipeline, "duration_sec": cfg.DurationSec,
	})
	res, err := engine.RunBenchmark(ctx, cfg)
	if err != nil {
		c.Fail(err.Error())
		return
	}
	c.Set("result", res)
	if res.AllInvalid {
		c.Blocked("all calibration samples were invalidated")
		return
	}
	bctx.Calibrated = res.RPS.Max
	bctx.Opts.BaseConfig.CalibratedCeilingRPS = res.RPS.Max
	c.Set("calibrated_ceiling_rps", res.RPS.Max)
	c.Set("limit_threshold_70pct_rps", res.RPS.Max*0.70)
	c.Set("summary_line", fmt.Sprintf("ceiling=%.0f rps (70%% threshold=%.0f rps, genCPU=%.1f%%)",
		res.RPS.Max, res.RPS.Max*0.70, meanGenCPU(res.Samples)))
	c.Step("calibration complete", map[string]any{"ceiling_rps": res.RPS.Max})
}

// RunSelected executes the selected measurement cases in canonical order.
func RunSelected(ctx context.Context, doc *evidence.Document, bctx *Context, selected []string) {
	if bctx.Opts.Calibrate {
		RunCalibration(ctx, doc, bctx)
	}
	for _, id := range selected {
		if ctx.Err() != nil {
			break
		}
		switch id {
		case "direct-master":
			runDirectMaster(ctx, doc, bctx)
		case "direct-shards":
			runDirectShards(ctx, doc, bctx)
		case "proxy-single":
			runProxySingle(ctx, doc, bctx)
		case "proxy-multi":
			runProxyMulti(ctx, doc, bctx)
		case "multikey":
			runMultikey(ctx, doc, bctx)
		case "scenario-qps":
			runScenarioQPS(ctx, doc, bctx)
		case "scenario-acl":
			runScenarioACL(ctx, doc, bctx)
		case "scenario-hotkey":
			runScenarioHotKey(ctx, doc, bctx)
		case "scenario-mirror":
			runScenarioMirror(ctx, doc, bctx)
		case "soak":
			runSoakCase(ctx, doc, bctx)
		case "pprof":
			runPprofCase(ctx, doc, bctx)
		}
	}
}

func attachCommonMeta(c *evidence.Case, bctx *Context) {
	c.Set("command", bctx.Opts.CommandLine)
	c.Set("bin_dir", bctx.BinDir)
	c.Set("binaries", bctx.Binaries)
	c.Set("head", bctx.Head)
	c.Set("host", bctx.Host)
	c.Set("shard_map_live_from_topom", bctx.ShardLive)
	c.Set("no_thresholds", true)
}

func (b *Context) masterAddrs() []string {
	if b.Cluster != nil {
		ms := b.Cluster.GroupMasters()
		out := make([]string, len(ms))
		for i, m := range ms {
			out[i] = m.Addr
		}
		return out
	}
	return append([]string(nil), b.Opts.StandaloneTargets...)
}

func (b *Context) proxyAddrs() []string {
	if b.Cluster != nil {
		out := make([]string, len(b.Cluster.Proxies))
		for i, p := range b.Cluster.Proxies {
			out[i] = p.ConnectAddr()
		}
		return out
	}
	return append([]string(nil), b.Opts.StandaloneTargets...)
}

// withPersistence applies --persistence=disable if configured and restores in defer.
func withPersistence(c *evidence.Case, masters []string, cfg engine.Config) (func(), error) {
	if cfg.PersistenceMode != engine.PersistenceDisable || len(masters) == 0 {
		return func() {}, nil
	}
	opts := resp.Options{
		DialTimeout:  time.Duration(cfg.DialTimeoutSec * float64(time.Second)),
		ReadTimeout:  time.Duration(cfg.IOTimeoutSec * float64(time.Second)),
		WriteTimeout: time.Duration(cfg.IOTimeoutSec * float64(time.Second)),
	}
	saved, restore, err := engine.ApplyPersistenceDisable(masters, opts)
	if err != nil {
		return func() {}, err
	}
	c.Step("persistence disabled via CONFIG SET for measurement window", map[string]any{"masters": len(saved)})
	return func() {
		if errs := restore(); len(errs) > 0 {
			c.Step("warning: restoring persistence config had errors", map[string]any{"errors": errs})
		} else {
			c.Step("persistence config restored", map[string]any{"masters": len(saved)})
		}
	}, nil
}

// runPhases executes every configured op in OpsList (e.g. get, set, or mixed)
// against target(s) and records full results and metrics.
func runPhases(
	ctx context.Context,
	c *evidence.Case,
	bctx *Context,
	caseID string,
	baseCfg engine.Config,
	directByShard bool,
) (map[string]*engine.BenchmarkResult, bool) {
	baseCfg = baseCfg.WithDefaults()
	baseCfg.CalibratedCeilingRPS = bctx.Calibrated

	restorePersist, err := withPersistence(c, baseCfg.Masters, baseCfg)
	if err != nil {
		c.Fail("disable persistence failed: " + err.Error())
		return nil, false
	}
	defer restorePersist()

	if !bctx.Opts.SkipPrepopulate {
		c.Step("prepopulating deterministic keyspace", map[string]any{
			"keyspace": baseCfg.Keyspace, "value_size": baseCfg.ValueSize,
			"allow_flushall": baseCfg.AllowFlushAll,
		})
		prep, err := engine.Prepopulate(ctx, baseCfg, directByShard)
		c.Set("prepopulate", prep)
		if err != nil {
			c.Fail("prepopulate failed: " + err.Error())
			return nil, false
		}
		c.Step("prepopulate verified", map[string]any{
			"keys_written": prep.KeysWritten, "total_dbsize": prep.TotalDBSize,
			"duration_sec": prep.DurationSec, "covered_slots": prep.KeySlotCoverage.CoveredSlots,
		})
	} else {
		baseCfg.AllowNilGet = true
	}

	results := make(map[string]*engine.BenchmarkResult, len(bctx.Opts.OpsList))
	cm := CaseMetrics{CaseID: caseID, Metrics: map[string]MetricSeries{}}
	var summaryParts []string
	anyAllInvalid := false

	for _, op := range bctx.Opts.OpsList {
		opCfg := baseCfg
		switch strings.ToLower(op) {
		case "get":
			opCfg.Workload = engine.WorkloadGet
		case "set":
			opCfg.Workload = engine.WorkloadSet
		case "mixed":
			opCfg.Workload = engine.WorkloadMixed
		default:
			c.Fail(fmt.Sprintf("unsupported op %q", op))
			return results, false
		}
		c.Step("running workload "+op, map[string]any{
			"targets": opCfg.Targets, "workers": opCfg.Workers,
			"conns_per_worker": opCfg.ConnsPerWorker, "pipeline": opCfg.Pipeline,
			"samples": opCfg.Samples, "duration_sec": opCfg.DurationSec,
		})
		res, err := engine.RunBenchmark(ctx, opCfg)
		if err != nil {
			c.Fail(fmt.Sprintf("%s error: %v", op, err))
			return results, false
		}
		results[op] = res
		if res.AllInvalid {
			anyAllInvalid = true
		}
		if res.GeneratorLimited {
			cm.GeneratorLimited = true
		}
		var rpsVals, p99Vals []float64
		for _, s := range res.Samples {
			if s.Valid {
				rpsVals = append(rpsVals, s.RPS)
				p99Vals = append(p99Vals, s.Latency.P99Ms)
			}
		}
		cm.Metrics[op+".rps"] = MetricSeries{Values: rpsVals, HigherIsBetter: true, Noisy: res.Noisy}
		cm.Metrics[op+".p99_ms"] = MetricSeries{Values: p99Vals, HigherIsBetter: false, Noisy: res.Noisy}

		summaryParts = append(summaryParts, fmt.Sprintf("%s=%.0f rps (p99=%.2fms cv=%.2f%% %s)",
			op, res.RPS.Median, res.Latency.P99Ms, res.RPS.CV*100, res.Verdict))
	}

	c.Set("phases", results)
	c.Set("summary_line", strings.Join(summaryParts, " | "))
	bctx.Measured[caseID] = cm
	if anyAllInvalid {
		c.Blocked("one or more phases had all samples invalidated (see data.phases.*.samples for reasons)")
		return results, false
	}
	return results, true
}

func runDirectMaster(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("direct-master", "Direct benchmark against group-1 master (no Proxy)")
	defer c.Finish()
	attachCommonMeta(c, bctx)

	masters := bctx.masterAddrs()
	if len(masters) == 0 {
		c.Blocked("no master server or --target configured")
		return
	}
	target := masters[0]
	c.Set("component", "codis-server-master-1")
	c.Set("target", target)
	c.Set("capacity_mode", "direct-single-master")

	cfg := bctx.Opts.BaseConfig
	cfg.Targets = []string{target}
	cfg.Masters = []string{target}
	cfg.ShardMap = keyspace.EqualShardMap([]keyspace.ShardInfo{{ID: 1, Label: "master-1", Target: target}})
	runPhases(ctx, c, bctx, "direct-master", cfg, false)
}

func runDirectShards(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("direct-shards", "Direct benchmark against all group masters (per-shard + aggregate)")
	defer c.Finish()
	attachCommonMeta(c, bctx)

	masters := bctx.masterAddrs()
	if len(masters) == 0 {
		c.Blocked("no group masters configured")
		return
	}
	c.Set("component", "codis-server-all-masters")
	c.Set("targets", masters)
	c.Set("shard_count", len(masters))
	c.Set("shards_mode", bctx.Opts.ShardsMode)

	if bctx.Opts.ShardsMode == "parallel" {
		cfg := bctx.Opts.BaseConfig
		cfg.Targets = masters
		cfg.Masters = masters
		cfg.ShardMap = bctx.ShardMap
		runPhases(ctx, c, bctx, "direct-shards", cfg, true)
		return
	}

	// Sequential per-shard measurement + aggregate sum throughput & worst tail latency.
	perShard := make(map[string]map[string]*engine.BenchmarkResult, len(masters))
	aggSum := make(map[string]float64)
	aggP99 := make(map[string]float64)
	anyInvalid := false

	for idx, mAddr := range masters {
		label := fmt.Sprintf("shard-%d", idx+1)
		if bctx.Cluster != nil && idx < len(bctx.Cluster.Groups) {
			label = fmt.Sprintf("group-%d", bctx.Cluster.Groups[idx].GroupID(idx+1))
		}
		cfg := bctx.Opts.BaseConfig.WithDefaults()
		cfg.Targets = []string{mAddr}
		cfg.Masters = []string{mAddr}
		cfg.ShardMap = keyspace.EqualShardMap([]keyspace.ShardInfo{{ID: idx + 1, Label: label, Target: mAddr}})
		cfg.CalibratedCeilingRPS = bctx.Calibrated

		restorePersist, err := withPersistence(c, cfg.Masters, cfg)
		if err != nil {
			c.Fail(fmt.Sprintf("%s disable persistence: %v", label, err))
			return
		}
		if !bctx.Opts.SkipPrepopulate {
			prep, err := engine.Prepopulate(ctx, cfg, false)
			if err != nil {
				restorePersist()
				c.Fail(fmt.Sprintf("%s prepopulate: %v", label, err))
				return
			}
			c.Step(label+" prepopulated", map[string]any{"dbsize": prep.TotalDBSize, "duration_sec": prep.DurationSec})
		} else {
			cfg.AllowNilGet = true
		}

		shardRes := make(map[string]*engine.BenchmarkResult, len(bctx.Opts.OpsList))
		for _, op := range bctx.Opts.OpsList {
			opCfg := cfg
			switch strings.ToLower(op) {
			case "get":
				opCfg.Workload = engine.WorkloadGet
			case "set":
				opCfg.Workload = engine.WorkloadSet
			default:
				opCfg.Workload = engine.WorkloadMixed
			}
			res, err := engine.RunBenchmark(ctx, opCfg)
			if err != nil {
				restorePersist()
				c.Fail(fmt.Sprintf("%s %s: %v", label, op, err))
				return
			}
			shardRes[op] = res
			if res.AllInvalid {
				anyInvalid = true
			}
			aggSum[op] += res.RPS.Median
			if res.Latency.P99Ms > aggP99[op] {
				aggP99[op] = res.Latency.P99Ms
			}
		}
		restorePersist()
		perShard[label] = shardRes
	}

	agg := make(map[string]any, len(aggSum))
	var parts []string
	cm := CaseMetrics{CaseID: "direct-shards", Metrics: map[string]MetricSeries{}}
	for _, op := range bctx.Opts.OpsList {
		agg[op] = map[string]any{
			"throughput_rps_sum": aggSum[op],
			"worst_p99_ms":       aggP99[op],
		}
		parts = append(parts, fmt.Sprintf("%s_sum=%.0f rps (worst_p99=%.2fms)", op, aggSum[op], aggP99[op]))
		cm.Metrics[op+".rps"] = MetricSeries{Values: []float64{aggSum[op]}, HigherIsBetter: true}
		cm.Metrics[op+".p99_ms"] = MetricSeries{Values: []float64{aggP99[op]}, HigherIsBetter: false}
	}
	bctx.Measured["direct-shards"] = cm
	c.Set("per_shard", perShard)
	c.Set("aggregate", agg)
	c.Set("summary_line", strings.Join(parts, " | "))
	if anyInvalid {
		c.Blocked("one or more shards had all samples invalidated")
	}
}

func runProxySingle(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("proxy-single", "Single Proxy independent capacity (proxy 0 active, others idle)")
	defer c.Finish()
	attachCommonMeta(c, bctx)

	proxies := bctx.proxyAddrs()
	if len(proxies) == 0 {
		c.Blocked("no proxy or --target configured")
		return
	}
	active := proxies[0]
	var idle []string
	if len(proxies) > 1 {
		idle = proxies[1:]
	}
	c.Set("component", "codis-proxy-0")
	c.Set("capacity_mode", "single-proxy")
	c.Set("active_proxies", []string{active})
	c.Set("idle_proxies", idle)
	c.Set("target", active)

	cfg := bctx.Opts.BaseConfig
	cfg.Targets = []string{active}
	cfg.Masters = bctx.masterAddrs()
	cfg.ShardMap = bctx.ShardMap
	runPhases(ctx, c, bctx, "proxy-single", cfg, false)
}

func runProxyMulti(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("proxy-multi", "All Proxies concurrent capacity (cluster end-to-end)")
	defer c.Finish()
	attachCommonMeta(c, bctx)

	proxies := bctx.proxyAddrs()
	if len(proxies) < 2 {
		c.Blocked(fmt.Sprintf("proxy-multi requires >= 2 proxies (found %d)", len(proxies)))
		return
	}
	cfg := bctx.Opts.BaseConfig.WithDefaults()
	c.Set("component", "codis-proxy-all")
	c.Set("capacity_mode", "all-proxies-concurrent")
	c.Set("targets", proxies)
	c.Set("proxy_count", len(proxies))
	c.Set("total_clients", cfg.Workers*cfg.ConnsPerWorker)

	cfg.Targets = proxies
	cfg.Masters = bctx.masterAddrs()
	cfg.ShardMap = bctx.ShardMap
	runPhases(ctx, c, bctx, "proxy-multi", cfg, false)
}

func runMultikey(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("multikey", "Cross-slot N-key MGET/MSET through Proxy")
	defer c.Finish()
	attachCommonMeta(c, bctx)

	proxies := bctx.proxyAddrs()
	if len(proxies) == 0 {
		c.Blocked("no proxy or --target configured")
		return
	}
	target := proxies[0]
	cfg := bctx.Opts.BaseConfig.WithDefaults()
	cfg.Targets = []string{target}
	cfg.Masters = bctx.masterAddrs()
	cfg.ShardMap = bctx.ShardMap
	cfg.CalibratedCeilingRPS = bctx.Calibrated

	c.Set("component", "codis-proxy-0")
	c.Set("target", target)
	c.Set("multikey_batch", cfg.MultikeyBatch)

	restorePersist, err := withPersistence(c, cfg.Masters, cfg)
	if err != nil {
		c.Fail("disable persistence failed: " + err.Error())
		return
	}
	defer restorePersist()

	if !bctx.Opts.SkipPrepopulate {
		prep, err := engine.Prepopulate(ctx, cfg, false)
		c.Set("prepopulate", prep)
		if err != nil {
			c.Fail("multikey prepopulate failed: " + err.Error())
			return
		}
		c.Step("multikey keyspace prepopulated", map[string]any{"dbsize": prep.TotalDBSize})
	} else {
		cfg.AllowNilGet = true
	}

	phases := map[string]*engine.BenchmarkResult{}
	cm := CaseMetrics{CaseID: "multikey", Metrics: map[string]MetricSeries{}}
	var parts []string
	anyInvalid := false

	for _, kind := range []engine.WorkloadKind{engine.WorkloadMGet, engine.WorkloadMSet} {
		opCfg := cfg
		opCfg.Workload = kind
		res, err := engine.RunBenchmark(ctx, opCfg)
		if err != nil {
			c.Fail(fmt.Sprintf("%s failed: %v", kind, err))
			return
		}
		phases[string(kind)] = res
		if res.AllInvalid {
			anyInvalid = true
		}
		if res.GeneratorLimited {
			cm.GeneratorLimited = true
		}
		var rpsVals, p99Vals []float64
		for _, s := range res.Samples {
			if s.Valid {
				rpsVals = append(rpsVals, s.RPS)
				p99Vals = append(p99Vals, s.Latency.P99Ms)
			}
		}
		cm.Metrics[string(kind)+".rps"] = MetricSeries{Values: rpsVals, HigherIsBetter: true, Noisy: res.Noisy}
		cm.Metrics[string(kind)+".p99_ms"] = MetricSeries{Values: p99Vals, HigherIsBetter: false, Noisy: res.Noisy}
		parts = append(parts, fmt.Sprintf("%s=%.0f cmd/s (%.0f keys/s, p99=%.2fms, %s)",
			kind, res.RPS.Median, res.KeysPerSec.Median, res.Latency.P99Ms, res.Verdict))
	}
	bctx.Measured["multikey"] = cm
	c.Set("phases", phases)
	c.Set("summary_line", strings.Join(parts, " | "))
	if anyInvalid {
		c.Blocked("multikey had all samples invalidated")
	}
}

func runScenarioQPS(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("scenario-qps", fmt.Sprintf("Product QPS limiter enabled (limit=%d, restored in defer)", bctx.Opts.ScenarioQPSLimit))
	defer c.Finish()
	attachCommonMeta(c, bctx)

	if bctx.Cluster == nil || bctx.Cluster.Dashboard == nil || len(bctx.Cluster.Proxies) == 0 {
		c.Blocked("scenario-qps requires --cluster with dashboard and at least 1 proxy")
		return
	}
	proxy := bctx.Cluster.Proxies[0]
	adminAddr := proxy.ConnectAdminAddr()
	if adminAddr == "" {
		c.Blocked("proxy 0 has no admin_addr")
		return
	}
	limit := bctx.Opts.ScenarioQPSLimit
	c.Set("target", proxy.ConnectAddr())
	c.Set("admin_addr", adminAddr)
	c.Set("qps_limit", limit)

	applied := false
	defer func() {
		if applied {
			if _, err := bctx.Control.PutQPSLimit(0); err != nil {
				c.Step("ERROR restoring qps-limit to 0", map[string]any{"error": err.Error()})
				if c.Status == evidence.StatusRunning {
					c.Fail("failed to reset qps-limit to 0: " + err.Error())
				}
			} else {
				c.Step("qps-limit reset to 0", nil)
			}
		}
	}()

	initial, err := bctx.Control.GetQPSLimit()
	if err != nil {
		c.Fail("GET qps-limit failed: " + err.Error())
		return
	}
	c.Set("initial_view", initial)
	if _, err := bctx.Control.PutQPSLimit(0); err != nil {
		c.Fail("reset residual qps-limit failed: " + err.Error())
		return
	}

	cfg := bctx.Opts.BaseConfig.WithDefaults()
	cfg.Targets = []string{proxy.ConnectAddr()}
	cfg.Masters = bctx.masterAddrs()
	cfg.ShardMap = bctx.ShardMap
	cfg.CalibratedCeilingRPS = bctx.Calibrated

	if !bctx.Opts.SkipPrepopulate {
		prep, err := engine.Prepopulate(ctx, cfg, false)
		c.Set("prepopulate", prep)
		if err != nil {
			c.Fail("prepopulate failed: " + err.Error())
			return
		}
	} else {
		cfg.AllowNilGet = true
	}

	baseline, err := engine.RunBenchmark(ctx, cfg)
	if err != nil {
		c.Fail("baseline run failed: " + err.Error())
		return
	}
	appliedView, err := bctx.Control.PutQPSLimit(limit)
	if err != nil {
		c.Fail("PUT qps-limit failed: " + err.Error())
		return
	}
	applied = true
	c.Set("applied_view", appliedView)
	before, err := bctx.Control.WaitLimiter(adminAddr, limit, 30*time.Second)
	if err != nil {
		c.Fail(err.Error())
		return
	}

	scenario, err := engine.RunBenchmark(ctx, cfg)
	if err != nil {
		c.Fail("scenario run failed: " + err.Error())
		return
	}
	after, _ := bctx.Control.ReadLimiterCounters(adminAddr)
	rejectedDelta := after.Rejected - before.Rejected
	c.Set("baseline", baseline)
	c.Set("scenario", scenario)
	c.Set("limiter_before", before)
	c.Set("limiter_after", after)
	c.Set("rejected_delta", rejectedDelta)
	ratio := safeRatio(scenario.RPS.Median, baseline.RPS.Median)
	c.Set("throughput_ratio", ratio)
	c.Set("summary_line", fmt.Sprintf("off=%.0f on=%.0f ratio=%.3fx rejected_delta=%d",
		baseline.RPS.Median, scenario.RPS.Median, ratio, rejectedDelta))
	if baseline.AllInvalid || scenario.AllInvalid {
		c.Blocked("all samples invalidated in scenario-qps")
	}
}

func runScenarioACL(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("scenario-acl", "Codis ACL enabled via Dashboard API (restored in defer)")
	defer c.Finish()
	attachCommonMeta(c, bctx)

	if bctx.Cluster == nil || bctx.Cluster.Dashboard == nil || len(bctx.Cluster.Proxies) == 0 {
		c.Blocked("scenario-acl requires --cluster with dashboard and at least 1 proxy")
		return
	}
	proxy := bctx.Cluster.Proxies[0]
	target := proxy.ConnectAddr()
	c.Set("target", target)
	c.Set("acl_user", aclBenchUser)

	applied := false
	defer func() {
		if applied {
			if _, err := bctx.Control.PutACL(map[string]any{"enabled": false, "users": []any{}}); err != nil {
				c.Step("ERROR disabling ACL", map[string]any{"error": err.Error()})
				if c.Status == evidence.StatusRunning {
					c.Fail("failed to disable ACL: " + err.Error())
				}
			} else {
				c.Step("ACL disabled again", nil)
			}
		}
	}()

	initial, err := bctx.Control.GetACL()
	if err != nil {
		c.Fail("GET acl failed: " + err.Error())
		return
	}
	c.Set("initial_view", initial)
	if _, err := bctx.Control.PutACL(map[string]any{"enabled": false, "users": []any{}}); err != nil {
		c.Fail("reset residual ACL failed: " + err.Error())
		return
	}

	cfg := bctx.Opts.BaseConfig.WithDefaults()
	cfg.Targets = []string{target}
	cfg.Masters = bctx.masterAddrs()
	cfg.ShardMap = bctx.ShardMap
	cfg.CalibratedCeilingRPS = bctx.Calibrated

	if !bctx.Opts.SkipPrepopulate {
		prep, err := engine.Prepopulate(ctx, cfg, false)
		c.Set("prepopulate", prep)
		if err != nil {
			c.Fail("prepopulate failed: " + err.Error())
			return
		}
	} else {
		cfg.AllowNilGet = true
	}

	baseline, err := engine.RunBenchmark(ctx, cfg)
	if err != nil {
		c.Fail("baseline run failed: " + err.Error())
		return
	}

	aclBody := map[string]any{
		"enabled": true,
		"users": []map[string]any{{
			"name":         aclBenchUser,
			"enabled":      true,
			"new_password": aclBenchPassword,
			"rules":        []string{"+@all", "~*"},
		}},
	}
	appliedView, err := bctx.Control.PutACL(aclBody)
	if err != nil {
		c.Fail("PUT acl failed: " + err.Error())
		return
	}
	applied = true
	c.Set("applied_view", appliedView)

	// Verify unauthenticated PING is rejected by proxy.
	probeCli, err := resp.Dial(target, resp.Options{DialTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second})
	if err != nil {
		c.Fail("ACL probe dial failed: " + err.Error())
		return
	}
	_, pingErr := probeCli.Ping()
	_ = probeCli.Close()
	if pingErr == nil {
		c.Fail("unauthenticated PING succeeded after enabling ACL")
		return
	}
	c.Step("ACL enforcement verified", map[string]any{"unauth_ping_error": pingErr.Error()})

	aclCfg := cfg
	aclCfg.Username = aclBenchUser
	aclCfg.Password = aclBenchPassword
	scenario, err := engine.RunBenchmark(ctx, aclCfg)
	if err != nil {
		c.Fail("ACL benchmark failed: " + err.Error())
		return
	}
	c.Set("baseline", baseline)
	c.Set("scenario", scenario)
	ratio := safeRatio(scenario.RPS.Median, baseline.RPS.Median)
	c.Set("throughput_ratio", ratio)
	c.Set("summary_line", fmt.Sprintf("acl_off=%.0f acl_on=%.0f ratio=%.3fx",
		baseline.RPS.Median, scenario.RPS.Median, ratio))
	if baseline.AllInvalid || scenario.AllInvalid {
		c.Blocked("all samples invalidated in scenario-acl")
	}
}

func runScenarioHotKey(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("scenario-hotkey", "HotKeyCache enabled (static TOML + proxy restart, restored in defer)")
	defer c.Finish()
	attachCommonMeta(c, bctx)

	if bctx.Cluster == nil || len(bctx.Cluster.Proxies) == 0 {
		c.Blocked("scenario-hotkey requires --cluster with at least 1 proxy")
		return
	}
	proxy := bctx.Cluster.Proxies[0]
	if proxy.Conf == "" {
		c.Blocked("proxy 0 has no conf path in cluster.json")
		return
	}
	originalBytes, err := os.ReadFile(proxy.Conf)
	if err != nil {
		c.Blocked(fmt.Sprintf("cannot read proxy 0 conf %s: %v", proxy.Conf, err))
		return
	}
	adminAddr := proxy.ConnectAdminAddr()
	if adminAddr == "" {
		c.Blocked("proxy 0 has no admin_addr")
		return
	}

	hotKeys := make([]string, hotKeyCount)
	for i := 0; i < hotKeyCount; i++ {
		hotKeys[i] = keyspace.KeyString(hotKeyPrefix, uint64(i))
	}
	c.Set("target", proxy.ConnectAddr())
	c.Set("conf", proxy.Conf)
	c.Set("hot_key_count", len(hotKeys))
	c.Set("hot_key_sample", hotKeys[:5])

	modified := false
	defer func() {
		if modified {
			if err := os.WriteFile(proxy.Conf, originalBytes, 0o644); err != nil {
				c.Step("ERROR restoring proxy conf", map[string]any{"error": err.Error()})
				return
			}
			if _, err := bctx.Control.RestartProxy(0, "restore-hotkey", 60*time.Second); err != nil {
				c.Step("ERROR restarting proxy after restore", map[string]any{"error": err.Error()})
				if c.Status == evidence.StatusRunning {
					c.Fail("restore proxy failed: " + err.Error())
				}
			} else {
				c.Step("original proxy conf restored and proxy restarted", nil)
			}
		}
	}()

	cfg := bctx.Opts.BaseConfig.WithDefaults()
	cfg.Targets = []string{proxy.ConnectAddr()}
	cfg.Masters = bctx.masterAddrs()
	cfg.ShardMap = bctx.ShardMap
	cfg.KeyPrefix = hotKeyPrefix
	cfg.Keyspace = hotKeyCount
	cfg.Workload = engine.WorkloadGet
	cfg.KeyDist = keyspace.DistZipf
	cfg.CheckShardBalance = false
	cfg.CalibratedCeilingRPS = bctx.Calibrated

	prep, err := engine.Prepopulate(ctx, cfg, false)
	c.Set("prepopulate", prep)
	if err != nil {
		c.Fail("prepopulate hot keys failed: " + err.Error())
		return
	}

	baseline, err := engine.RunBenchmark(ctx, cfg)
	if err != nil {
		c.Fail("hotkey baseline failed: " + err.Error())
		return
	}

	modified = true
	if err := cluster.RewriteTOML(proxy.Conf, map[string]any{
		"hot_key_cache_enabled":     true,
		"hot_key_cache_ttl":         hotKeyTTL,
		"hot_key_cache_max_entries": 1024,
		"hot_key_cache_keys":        hotKeys,
	}); err != nil {
		c.Fail("rewrite proxy TOML failed: " + err.Error())
		return
	}
	pid, err := bctx.Control.RestartProxy(0, "enable-hotkey", 60*time.Second)
	if err != nil {
		c.Fail("restart proxy with HotKeyCache failed: " + err.Error())
		return
	}
	c.Step("proxy restarted with HotKeyCache", map[string]any{"pid": pid})

	scenario, err := engine.RunBenchmark(ctx, cfg)
	if err != nil {
		c.Fail("hotkey scenario failed: " + err.Error())
		return
	}
	pStats, _ := bctx.Control.ProxyStats(adminAddr)
	hkStats, _ := pStats["hot_key_cache"].(map[string]any)
	c.Set("baseline", baseline)
	c.Set("scenario", scenario)
	c.Set("hot_key_cache", hkStats)
	hits := int64(floatFromMap(hkStats, "hits"))
	if hits <= 0 {
		c.Fail(fmt.Sprintf("hot_key_cache.hits=%d; cache was not exercised", hits))
		return
	}
	ratio := safeRatio(scenario.RPS.Median, baseline.RPS.Median)
	c.Set("throughput_ratio", ratio)
	c.Set("summary_line", fmt.Sprintf("hk_off=%.0f hk_on=%.0f ratio=%.3fx hits=%d",
		baseline.RPS.Median, scenario.RPS.Median, ratio, hits))
	if baseline.AllInvalid || scenario.AllInvalid {
		c.Blocked("all samples invalidated in scenario-hotkey")
	}
}

func runScenarioMirror(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("scenario-mirror", "Mirror enabled (static TOML + disposable target, restored in defer)")
	defer c.Finish()
	attachCommonMeta(c, bctx)

	if bctx.Cluster == nil || len(bctx.Cluster.Proxies) == 0 {
		c.Blocked("scenario-mirror requires --cluster with at least 1 proxy")
		return
	}
	proxy := bctx.Cluster.Proxies[0]
	if proxy.Conf == "" {
		c.Blocked("proxy 0 has no conf path in cluster.json")
		return
	}
	originalBytes, err := os.ReadFile(proxy.Conf)
	if err != nil {
		c.Blocked(fmt.Sprintf("cannot read proxy 0 conf %s: %v", proxy.Conf, err))
		return
	}
	adminAddr := proxy.ConnectAdminAddr()
	if adminAddr == "" {
		c.Blocked("proxy 0 has no admin_addr")
		return
	}

	target, err := cluster.StartMirrorTarget(bctx.BinDir, bctx.Opts.Workdir)
	if err != nil {
		c.Blocked("cannot start disposable mirror target: " + err.Error())
		return
	}
	defer target.Stop()
	c.Set("mirror_target", target.Addr)
	c.Step("disposable mirror target started", map[string]any{"addr": target.Addr})

	modified := false
	defer func() {
		if modified {
			if err := os.WriteFile(proxy.Conf, originalBytes, 0o644); err != nil {
				c.Step("ERROR restoring proxy conf", map[string]any{"error": err.Error()})
				return
			}
			if _, err := bctx.Control.RestartProxy(0, "restore-mirror", 60*time.Second); err != nil {
				c.Step("ERROR restarting proxy after restore", map[string]any{"error": err.Error()})
				if c.Status == evidence.StatusRunning {
					c.Fail("restore proxy failed: " + err.Error())
				}
			} else {
				c.Step("original proxy conf restored and proxy restarted", nil)
			}
		}
	}()

	cfg := bctx.Opts.BaseConfig.WithDefaults()
	cfg.Targets = []string{proxy.ConnectAddr()}
	cfg.Masters = bctx.masterAddrs()
	cfg.ShardMap = bctx.ShardMap
	cfg.Workload = engine.WorkloadSet
	cfg.CalibratedCeilingRPS = bctx.Calibrated

	baseline, err := engine.RunBenchmark(ctx, cfg)
	if err != nil {
		c.Fail("mirror baseline failed: " + err.Error())
		return
	}

	modified = true
	if err := cluster.RewriteTOML(proxy.Conf, map[string]any{
		"mirror_enabled":      true,
		"mirror_addr":         target.Addr,
		"mirror_mode":         "write",
		"mirror_trigger":      "success",
		"mirror_queue_size":   4096,
		"mirror_max_pipeline": 4096,
	}); err != nil {
		c.Fail("rewrite proxy TOML failed: " + err.Error())
		return
	}
	pid, err := bctx.Control.RestartProxy(0, "enable-mirror", 60*time.Second)
	if err != nil {
		c.Fail("restart proxy with Mirror failed: " + err.Error())
		return
	}
	c.Step("proxy restarted with Mirror", map[string]any{"pid": pid})

	scenario, err := engine.RunBenchmark(ctx, cfg)
	if err != nil {
		c.Fail("mirror scenario failed: " + err.Error())
		return
	}
	mStats := bctx.Control.WaitMirrorDrained(adminAddr, 15*time.Second)
	c.Set("baseline", baseline)
	c.Set("scenario", scenario)
	c.Set("mirror", mStats)
	cmds := int64(floatFromMap(mStats, "commands"))
	if cmds <= 0 {
		c.Fail(fmt.Sprintf("mirror.commands=%d; mirror path was not exercised", cmds))
		return
	}
	ratio := safeRatio(scenario.RPS.Median, baseline.RPS.Median)
	c.Set("throughput_ratio", ratio)
	c.Set("summary_line", fmt.Sprintf("mirror_off=%.0f mirror_on=%.0f ratio=%.3fx commands=%d",
		baseline.RPS.Median, scenario.RPS.Median, ratio, cmds))
	if baseline.AllInvalid || scenario.AllInvalid {
		c.Blocked("all samples invalidated in scenario-mirror")
	}
}

func runSoakCase(ctx context.Context, doc *evidence.Document, bctx *Context) {
	c := doc.StartCase("soak", fmt.Sprintf("Soak test (%s, interval %s)", bctx.Opts.SoakDuration, bctx.Opts.SoakInterval))
	defer c.Finish()
	attachCommonMeta(c, bctx)

	proxies := bctx.proxyAddrs()
	if len(proxies) == 0 {
		c.Blocked("no proxy or --target configured for soak")
		return
	}
	cfg := bctx.Opts.BaseConfig.WithDefaults()
	cfg.Targets = proxies
	cfg.Masters = bctx.masterAddrs()
	cfg.ShardMap = bctx.ShardMap

	if !bctx.Opts.SkipPrepopulate {
		prep, err := engine.Prepopulate(ctx, cfg, false)
		c.Set("prepopulate", prep)
		if err != nil {
			c.Fail("soak prepopulate failed: " + err.Error())
			return
		}
	} else {
		cfg.AllowNilGet = true
	}

	var proxyPID int
	var fetchStats func() map[string]any
	if bctx.Cluster != nil && len(bctx.Cluster.Proxies) > 0 {
		proxyPID = bctx.Cluster.Proxies[0].PID
		adminAddr := bctx.Cluster.Proxies[0].ConnectAdminAddr()
		if adminAddr != "" {
			fetchStats = func() map[string]any {
				st, _ := bctx.Control.ProxyStats(adminAddr)
				return st
			}
		}
	}

	c.Set("targets", proxies)
	c.Set("soak_duration_sec", bctx.Opts.SoakDuration.Seconds())
	c.Set("soak_interval_sec", bctx.Opts.SoakInterval.Seconds())

	res, err := engine.RunSoak(ctx, cfg, bctx.Opts.SoakDuration, bctx.Opts.SoakInterval, proxyPID, fetchStats)
	if err != nil {
		c.Fail(err.Error())
		return
	}
	c.Set("soak", res)
	c.Set("summary_line", fmt.Sprintf("ops=%d errs=%d median=%.0f rps cv=%.2f%% rss_delta=%+dKB",
		res.TotalOps, res.TotalErrors, res.RPSStability.Median, res.RPSStability.CV*100, res.ProxyRSSGrowthKB))
	if res.TotalErrors > 0 {
		c.Fail(fmt.Sprintf("soak encountered %d errors (error_rate=%.6f)", res.TotalErrors, res.ErrorRate))
	}
}

func runPprofCase(ctx context.Context, doc *evidence.Document, bctx *Context) {
	window := bctx.Opts.PprofSeconds
	c := doc.StartCase("pprof", fmt.Sprintf("Aligned cpu.pprof (%ds) and allocs.pprof capture", window))
	defer c.Finish()
	attachCommonMeta(c, bctx)

	if bctx.Cluster == nil || len(bctx.Cluster.Proxies) == 0 {
		c.Blocked("pprof requires --cluster with proxy admin_addr")
		return
	}
	idx := bctx.Opts.PprofProxyIndex
	if idx < 0 || idx >= len(bctx.Cluster.Proxies) {
		c.Blocked(fmt.Sprintf("proxy index %d out of range (%d proxies)", idx, len(bctx.Cluster.Proxies)))
		return
	}
	proxy := bctx.Cluster.Proxies[idx]
	adminAddr := proxy.ConnectAdminAddr()
	if adminAddr == "" {
		c.Blocked(fmt.Sprintf("proxy %d has no admin_addr", idx))
		return
	}

	c.Set("proxy", map[string]any{
		"index":      idx,
		"addr":       proxy.ConnectAddr(),
		"admin_addr": adminAddr,
		"pid":        proxy.PID,
	})

	status, body, err := bctx.Control.FetchPprof(adminAddr, "/debug/pprof/", 10*time.Second)
	if err != nil || status != 200 {
		c.Blocked(fmt.Sprintf("GET /debug/pprof/ on %s failed (status=%d err=%v): pprof is loopback-only", adminAddr, status, err))
		return
	}
	_ = body
	c.Step("pprof index reachable", map[string]any{"admin_addr": adminAddr, "status": status})

	cfg := bctx.Opts.BaseConfig.WithDefaults()
	cfg.Targets = []string{proxy.ConnectAddr()}
	cfg.Masters = bctx.masterAddrs()
	cfg.ShardMap = bctx.ShardMap
	cfg.WarmupSec = 0
	cfg.Samples = 1
	cfg.MaxRetries = 0
	cfg.MaxExtraSamples = 0
	cfg.Requests = 0
	delay := bctx.Opts.PprofDelay
	// Ensure load completely brackets [delay, delay+window] with margin.
	cfg.DurationSec = delay.Seconds() + float64(window) + 3.0

	if !bctx.Opts.SkipPrepopulate {
		prep, err := engine.Prepopulate(ctx, cfg, false)
		c.Set("prepopulate", prep)
		if err != nil {
			c.Fail("pprof prepopulate failed: " + err.Error())
			return
		}
	} else {
		cfg.AllowNilGet = true
	}

	var loadRes *engine.BenchmarkResult
	var loadErr error
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		loadRes, loadErr = engine.RunBenchmark(ctx, cfg)
	}()

	time.Sleep(delay)
	cpuStart := time.Now()
	cpuStatus, cpuBody, cpuErr := bctx.Control.FetchPprof(adminAddr, fmt.Sprintf("/debug/pprof/profile?seconds=%d", window), time.Duration(window+60)*time.Second)
	cpuElapsed := time.Since(cpuStart).Seconds()
	wg.Wait()

	c.Set("load", loadRes)
	if loadErr != nil {
		c.Step("warning: load during pprof returned error", map[string]any{"error": loadErr.Error()})
	}
	if cpuErr != nil || cpuStatus != 200 || len(cpuBody) < 100 {
		c.Fail(fmt.Sprintf("cpu.pprof capture failed: status=%d bytes=%d err=%v", cpuStatus, len(cpuBody), cpuErr))
		return
	}
	_ = os.MkdirAll(bctx.Opts.Workdir, 0o755)
	cpuPath := filepath.Join(bctx.Opts.Workdir, fmt.Sprintf("proxy-%d-cpu.pprof", idx))
	if err := os.WriteFile(cpuPath, cpuBody, 0o644); err != nil {
		c.Fail("write cpu.pprof failed: " + err.Error())
		return
	}
	c.Set("cpu_profile", map[string]any{
		"path":       cpuPath,
		"bytes":      len(cpuBody),
		"delay_sec":  delay.Seconds(),
		"window_sec": float64(int64(cpuElapsed*1000+0.5)) / 1000,
	})
	c.Step("cpu.pprof written", map[string]any{"path": cpuPath, "bytes": len(cpuBody)})

	allocStatus, allocBody, allocErr := bctx.Control.FetchPprof(adminAddr, "/debug/pprof/allocs", 60*time.Second)
	if allocErr != nil || allocStatus != 200 || len(allocBody) == 0 {
		c.Fail(fmt.Sprintf("allocs.pprof capture failed: status=%d bytes=%d err=%v", allocStatus, len(allocBody), allocErr))
		return
	}
	allocPath := filepath.Join(bctx.Opts.Workdir, fmt.Sprintf("proxy-%d-allocs.pprof", idx))
	if err := os.WriteFile(allocPath, allocBody, 0o644); err != nil {
		c.Fail("write allocs.pprof failed: " + err.Error())
		return
	}
	c.Set("allocs_profile", map[string]any{
		"path":  allocPath,
		"bytes": len(allocBody),
	})
	c.Step("allocs.pprof written", map[string]any{"path": allocPath, "bytes": len(allocBody)})

	proxyBin := filepath.Join(bctx.BinDir, "codis-proxy")
	if _, err := os.Stat(proxyBin); err == nil {
		pctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		c.Set("cpu_top", cluster.PprofTop(pctx, proxyBin, cpuPath, ""))
		c.Set("allocs_top", cluster.PprofTop(pctx, proxyBin, allocPath, "alloc_space"))
	}
	c.Set("summary_line", fmt.Sprintf("cpu.pprof=%dB allocs.pprof=%dB pid=%d admin=%s",
		len(cpuBody), len(allocBody), proxy.PID, adminAddr))
}

func safeRatio(num, den float64) float64 {
	if den <= 0 {
		return 0
	}
	return float64(int64((num/den)*10000+0.5)) / 10000
}

func meanGenCPU(samples []engine.SampleResult) float64 {
	if len(samples) == 0 {
		return 0
	}
	var sum float64
	for _, s := range samples {
		sum += s.GeneratorCPU.UtilizationPct
	}
	return sum / float64(len(samples))
}

func floatFromMap(m map[string]any, key string) float64 {
	if m == nil {
		return 0
	}
	v, _ := m[key].(float64)
	return v
}
