# codis-bench — Codis 自研 Go 性能压测组件

`codis-bench` 是仓库内独立的 Go 语言性能压测模块（`tools/codis-bench`，零外部依赖，纯标准库实现），按 [`doc/validation/perf_harness_requirements_zh.md`](../../doc/validation/perf_harness_requirements_zh.md) 的全部验收口径设计，用于替代对 `valkey-benchmark` / `memtier_benchmark` 的依赖，并可直接交叉编译为静态单二进制传输到 Linux 真机运行。

核心设计原则：**每一个输出的数字都能自证其有效**——真实键空间、1024 slot 与分片分布校验、0 错误判据、预热与多次采样离散度（CV）门限、持久化干扰检测、压测端自身 CPU 饱和度自证、A/B 交替统计显著性判定。

---

## 1. 构建与交叉编译（传输到真机）

本模块为独立 `go.mod`，不改动主仓库产品代码与根 `go.mod`/`go.sum`，`CGO_ENABLED=0` 零依赖静态编译：

```bash
# 本地编译（宿主机架构）
make -C tools/codis-bench build
# -> tools/codis-bench/bin/codis-bench

# 在 macOS / 任意开发机上直接交叉编译 Linux 真机二进制
make -C tools/codis-bench build-linux-amd64
# -> tools/codis-bench/bin/linux-amd64/codis-bench

make -C tools/codis-bench build-linux-arm64
# -> tools/codis-bench/bin/linux-arm64/codis-bench

# 传输到目标机器即可直接运行（无需 Go/Python/valkey-benchmark 环境）
scp tools/codis-bench/bin/linux-amd64/codis-bench root@<ecs-ip>:/root/bin/codis-bench
```

运行自检与竞态测试：

```bash
make -C tools/codis-bench test
make -C tools/codis-bench race
make -C tools/codis-bench vet
```

---

## 2. 解决的已知缺陷（P-02 ~ P-05）

| 缺陷 | 根治机制 |
| --- | --- |
| **P-02** 占位符退化（`key:__rand_int__` 单键坍缩） | 确定性键名 `cb:000000000`..`cb:000999999`；预填充后核对各 master `DBSIZE` + `SLOTSINFO 0 1024` + `SCAN` 样本占位符校验；样本中统计全部 1024 个 Codis slot（CRC32 IEEE + `{tag}`）与分片占比，任一分片占比 < 期望值 50% 则样本自动作废。 |
| **P-03** 高噪声（20–40% 离散度） | 独立预热窗口（不计入统计）+ 默认 5 次重复采样 + 计算中位数/均值/min/max/stddev/相对离散/CV；`CV > --max-cv`（默认 5%）标记 `noisy` 并自动追加采样（`--max-extra-samples`），不产出误导结论。 |
| **P-04** 持久化状态发散与后台干扰 | 测量窗口前/中/后持续轮询所有 master 的 `INFO persistence`，检测到 `aof_rewrite_in_progress` / `rdb_bgsave_in_progress` / `aof_last_bgrewrite_status != ok` 即作废当前样本并重跑；另支持 `--persistence=disable` 窗口内临时关闭 AOF/RDB 并在 `defer` 还原。 |
| **P-05** 证据缺 `command` 与实际参数 | 每个 case 的 `data` 完整记录 `command`、全部 N/M/P/keyspace/value/rw-ratio/warmup/samples 配置、目标地址、二进制 `sha256`、`bin_dir`、git `HEAD`、机器指纹与绑核结果。 |

---

## 3. 快速用法

### 3.1 查看帮助与测量项列表

```bash
codis-bench --help
codis-bench --list            # 默认 5 项核心测量
codis-bench --list --all      # 全部 11 项测量
```

### 3.2 对 Codis 集群运行（`cluster.json` 模式）

配合 `scripts/validation/env/setup_cluster.py` 产出的 `cluster.json`：

```bash
# 核心 5 项（direct-master / direct-shards / proxy-single / proxy-multi / multikey）
codis-bench \
  --cluster /root/.runtime/realmachine/cluster.json \
  --cpu-affinity 24-29 \
  --workers 8 --conns 8 --pipeline 16 \
  --keyspace 1000000 --value-size 32 \
  --ops get,set \
  --warmup 5 --duration 10 --samples 5 \
  --output /root/perf/head-32B-p16.json

# 指定单项（例如只跑 proxy-single + multikey + pprof）
codis-bench \
  --cluster /root/.runtime/realmachine/cluster.json \
  --only proxy-single,multikey,pprof \
  --pprof-seconds 30 --pprof-delay 3s \
  --cpu-affinity 24-29 \
  --output /root/perf/proxy-pprof.json

# 先做压测端自校准，再执行测量（目标 RPS > 校准上限 70% 时自动标记 generator_limited）
codis-bench \
  --cluster /root/.runtime/realmachine/cluster.json \
  --calibrate --only proxy-single,proxy-multi \
  --cpu-affinity 24-29 --target-rps 500000
```

### 3.3 独立直连模式（无需 `cluster.json`）

```bash
# 直接压测任意单个或多个 host:port（如单个 Valkey 实例或独立 Proxy）
codis-bench \
  --target 127.0.0.1:19000 \
  --only proxy-single,multikey \
  --ops mixed --rw-ratio 9:1 \
  --keyspace 1000000 --value-size 32 \
  --workers 8 --conns 4 --pipeline 16 \
  --output /tmp/bench.json
```

### 3.4 A/B 交替对比模式（ABAB）

同一二进制、同一参数、自动交替编排，内置两侧 `codis-proxy` / `codis-server` `sha256` 校验与基于离散度的显著性判定：

```bash
codis-bench \
  --cluster-a /root/p3/cluster-base.json --label-a base --repo-a /root/codis-baseline \
  --cluster-b /root/p3/cluster-head.json --label-b head --repo-b /root/codis \
  --ab-order ABAB \
  --only direct-master,proxy-single,proxy-multi,multikey \
  --cpu-affinity 24-29 \
  --workers 8 --conns 8 --pipeline 16 \
  --keyspace 1000000 --value-size 32 \
  --ops get,set --warmup 5 --duration 10 --samples 5 \
  --output /root/perf/ab-32B-p16.json
```

---

## 4. 全部 11 个测量项说明

| Case ID | 语义 | 前置/还原说明 |
| --- | --- | --- |
| `direct-master` | 直连 group-1 master（参照基线，不经过 Proxy） | 默认先 `FLUSHALL` + 预填充并校验 `DBSIZE`/`SLOTSINFO` |
| `direct-shards` | 直连全部 group master，逐分片 + 汇总（`--shards-mode sequential\|parallel`） | 记录每个分片独立结果与总吞吐/最差 P99 |
| `proxy-single` | 单 Proxy 独立容量（仅打 proxy 0，其余空闲），记录 `capacity_mode="single-proxy"` | 校验 1024 slot 与各分片请求均衡 |
| `proxy-multi` | 全部 Proxy 并发（集群端到端容量），记录 `capacity_mode="all-proxies-concurrent"` 与总连接数 | 集群 `< 2` 个 proxy 时记 `blocked` |
| `multikey` | N 键 `MGET`/`MSET`（默认 `--multikey-batch 100`），通过槽位交错表保证每批跨 slot / 跨分片 | 记录 `avg_unique_slots_per_batch`、cmd/s 与 keys/s |
| `scenario-qps` | 通过 Dashboard API 动态开启 QPS 限流（`--scenario-qps-limit`），对比 off/on 并记录 `rejected_delta` | `defer` 自动复位为 `0` |
| `scenario-acl` | 通过 Dashboard API 开启 Codis ACL，校验未认证被拒，再以 `perfbench` 认证压测对比 off/on | `defer` 自动关闭 ACL |
| `scenario-hotkey` | 改写 proxy 0 TOML 开启 HotKeyCache 并重启，Zipf 热键 GET 对比 off/on，校验 `hot_key_cache.hits > 0` | `defer` 还原原 TOML 并重启 proxy |
| `scenario-mirror` | 启动一次性 `codis-server` 目标，改写 proxy 0 TOML 开启 Mirror 并重启，SET 对比 off/on，校验 `mirror.commands > 0` | `defer` 还原原 TOML、重启 proxy 并停止目标进程 |
| `soak` | 长稳浸泡（默认 `--soak-duration 30m`，采样间隔 `--soak-interval 30s`），记录吞吐稳定性、错误率、proxy RSS/FD/goroutine 增长及后端内存/连接数 | 任意错误判失败 |
| `pprof` | 负载窗口与 `/debug/pprof/profile?seconds=W` 对齐采集（相对延迟 `--pprof-delay`），同步抓 `allocs.pprof` 并落盘记录路径/字节数/pid/admin_addr 与 `go tool pprof -top` | 仅 loopback 可访问（非 200 记 `blocked`） |

---

## 5. 关键参数速查

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `--workers` / `--conns` / `--pipeline` | `8` / `4` / `16` | worker 组数 N × 每组连接数 M（总连接 `N*M`）× pipeline 深度 P |
| `--keyspace` / `--key-prefix` | `1000000` / `cb:` | 确定性键空间大小与前缀（禁止任何占位符） |
| `--key-dist` / `--zipf-s` | `uniform` / `1.1` | 键分布：`uniform` 或 `zipf` |
| `--value-size` / `--value-mode` | `32` / `fixed` | 值字节数；`fixed` 或确定性种子 `random` |
| `--ops` / `--rw-ratio` | `get,set` / `9:1` | 操作序列（`get` / `set` / `mixed`）；`mixed` 时的读写比 |
| `--warmup` / `--duration` / `--requests` | `5` / `10` / `0` | 预热秒数、每样本时长（秒）；设置 `--requests > 0` 时按固定请求数 |
| `--samples` / `--max-retries` / `--max-extra-samples` | `5` / `2` / `3` | 有效样本数、作废重试上限、超 CV 自动追加样本上限 |
| `--max-cv` / `--max-gen-cpu` | `0.05` / `0.80` | 噪声 CV 门限（5%）、压测端 CPU 饱和门限（80%） |
| `--persistence` | `keep` | `keep`（保留配置+干扰检测）或 `disable`（窗口内 `CONFIG SET` 关闭并在 `defer` 还原） |
| `--allow-flushall` / `--skip-prepopulate` | `true` / `false` | 预填充前是否清空各 master；或跳过预填充 |
| `--cpu-affinity` / `--gomaxprocs` | `""` / `0` | Linux 下通过 `sched_setaffinity` 对进程全线程绑核并校验生效结果 |
| `--calibrate` / `--calibrate-only` / `--calibrated-rps` | `false` / `false` / `0` | 自校准压测端 RPS 上限（超上限 70% 标记 `generator_limited`） |

---

## 6. 证据格式与退出码

- 输出严格兼容 `scripts/validation/vlib.py` 的 Evidence JSON 结构：
  - 顶层：`script` / `feature` / `scope` / `cluster` / `generated_at` / `host` / `head` / `status` / `error` / `notes` / `cases`
  - 单 case：`id` / `title` / `status` / `started_at` / `duration_sec` / `steps` / `data` / `error` / `reason`
  - 所有样本（含 `valid: false` 的作废样本及其 `invalid_reasons`、`error_types`、`interference`、`generator_cpu`、`slot_coverage`）全部保留，绝不静默丢弃。
- **不设性能 pass/fail 阈值**，脚本只测量与标注统计状态（`valid` / `noisy` / `generator_limited` / `all_invalid`；A/B 标注 `significant_improvement` / `significant_regression` / `inconclusive` / `invalid`），最终结论由人判定。
- **退出码**：
  - `0`：全部选中 case 有效通过
  - `1`：存在执行失败（如预填充校验不通过、soak 报错、还原配置失败等）
  - `2`：无失败，但存在 `blocked` / `skipped` 或某 case 全部样本作废

---

## 7. 已知限制与明确不做的事

- **绑核平台差异**：`--cpu-affinity` 在 Linux 上通过原生 `sched_setaffinity` 对进程内全部 OS 线程生效并回读验证；macOS 内核不支持 `sched_setaffinity`，会如实记录 `supported: false` 而不中断运行。macOS 本地数据仅用于流程验证，不作为 Linux 真机性能结论。
- **不做自动调参**：N / M / P 与负载参数全部由人显式给定，工具只执行与如实记录。
- **不做跨机分布式压测**：当前口径为压测端与集群同机（配合 `--cpu-affinity` 核分区）或单压测机通过内网直连。
- **不做 HTML/图表报告**：仅输出可审计 JSON 证据与终端文本摘要。
- **不替代 Go 微基准**：包级微基准（V2）继续使用 `go test -bench`。
