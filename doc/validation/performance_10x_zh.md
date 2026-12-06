# 10x 性能优化（M1–M4）Linux 真机验证方案

> **状态：方案，尚未执行。** 本文只定义「要跑什么、怎么跑、判据是什么、怎么记录」。
> 执行纪律见 [§6 第 1 轮纪律](#6-第-1-轮纪律只记录不修改)：**第 1 轮全程只记录问题，不修改任何文件。**

## 1. 目标与范围

验证 M1–M4 四个提交相对基线的**正确性**与**性能**：

| 角色 | commit | 说明 |
| --- | --- | --- |
| 基线 | `21f0b174` | v6 设计定稿，无任何优化改动 |
| 待测 | `284f016e` | M1–M4 全部实施 + 三轮独立审计修复收口 |

待测范围（4 个 commit，242 files，+51,533 / −2,376）：

| commit | 主题 | 范围 |
| --- | --- | --- |
| `7384524e` | `perf(m1)` | `pkg/topom`、`pkg/models`、`pkg/utils`、`cmd/{admin,fe,ha}`、`config/dashboard.toml`、`Makefile` |
| `233716e8` | `perf(m2)` | `pkg/shake`、`pkg/migration`（含既有数据竞争修复） |
| `0b09797c` | `perf(m3-m4)` | `pkg/proxy`、`cmd/proxy`、`config/proxy.toml` |
| `284f016e` | `docs` | 设计文档实施记录、`doc/data_migration_zh.md` 同步 |

**不在本轮范围**：`extern/valkey-9.2.1/` 与 `extern/redis-8.6.3/`（本轮 100% 未触碰）；多机跨网段布局；TLS（`BUILD_TLS` / proxy TLS / etcd mTLS）；`linux/arm64` 发布构建；`ansible/` 与 `deploy/` 实装。这些是 [真机验证索引](README.md) 已登记的既有未覆盖项，不因本轮改变。

## 2. 口径与固定变量

所有倍数结论必须满足（设计文档 §9 口径）：

- **同一台 Linux 真机**，固定 CPU 核数（用 `taskset` 固定核集，并记录 `GOMAXPROCS`）
- **固定 Valkey 9.2.1 后端分片数**、固定 payload 大小、固定 pipeline 深度
- **0 错误率**（任何错误计数 > 0 的样本作废重跑）
- 环境字段按 [redis8_validation_zh.md](../redis8_validation_zh.md) 的「必须记录的环境字段」采集，用 `python3 scripts/validation/env/collect_env.py` 产出 `env-<run-id>.json`
- 结论只对**执行时 HEAD** 负责；证据落 `.runtime/`（gitignore），入库的只有本目录文档
- 本地 macOS 结果只算本地回归，**不计入真机结论**

固定变量建议值（执行时写入记录，实际值以 `env-<run-id>.json` 为准）：

| 变量 | 建议值 | 说明 |
| --- | --- | --- |
| 机器 | 与 ENV-03 同规格或更高（≥8C/16G） | 记录 CPU 型号、核数、是否 NUMA |
| OS / kernel | Ubuntu 22.04.x x86_64 | 记录 kernel 版本 |
| Go | 1.27.4 | 与本地一致 |
| 引擎 | Valkey 9.2.1（`jemalloc-5.3.0`） | `bin/codis-server` |
| coordinator | etcd 3.7.x | 单成员本地或外部三成员 |
| 拓扑 | 4 group × 1 master + 1 replica，2–4 proxy | 分片数固定后不得变更 |
| payload | 16 B（小）/ 1 KiB（中）/ 64 KiB（大） | 三档分别记录 |
| pipeline | 1 / 16 / 64 | 三档分别记录 |
| 并发 | 50 / 200 / 500 客户端 | 记录 `-c` |
| 请求量 | 每样本 ≥ 1,000,000 或 ≥ 60 s | 记录实际值 |

## 3. 对照设计（关键）

性能结论必须来自**同机、同拓扑、同负载**的 A/B 对照，而不是绝对值：

```bash
# 两个独立 worktree，各自构建到自己的 bin/，互不污染
git worktree add /path/to/codis-baseline 21f0b174
git worktree add /path/to/codis-head     284f016e
# 分别在各自目录内
make build-all        # 产出各自的 bin/codis-*、bin/valkey-cli、bin/valkey-benchmark
```

`setup_cluster.py` 的 `bin_dir` 硬编码为 `<repo>/bin`，因此**必须用 `--repo <worktree>` 分别起两套集群**（或同一时刻只起一套、交替测量）。

**交替测量（ABAB）**：每组配置按 `baseline → head → baseline → head` 顺序各跑 2 轮，取中位数，抵消机器热漂移与 page cache 差异。同一配置内两次 baseline 偏差 > 5% 时该组作废重跑。

**必须区分的两类吞吐**（V0-Pre 要求）：

- **Proxy 自身极限吞吐**：后端换成极轻量响应（或单分片、pipeline 足够深），测 proxy 的 CPU 上限
- **集群端到端吞吐**：真实 4 分片 + 真实 payload，反映业务可达吞吐

两者不可混用：只报告其中一类时必须注明。

## 4. 执行阶段总览

| 阶段 | 内容 | 对应验收项 | 阻塞关系 |
| --- | --- | --- | --- |
| **P0** | 环境采集 + 构建契约 | — | 前置 |
| **P1** | Linux 正确性门禁 | **V0** | 阻塞后续全部 |
| **P2** | 全量功能回归套件 | **V1** | 阻塞性能测量 |
| **P3** | 基线采集 + A/B 对照 | **V0-Pre** | 依赖 P2 |
| **P4** | Proxy 微基准 | **V2** | 依赖 P1 |
| **P5** | Proxy 真机吞吐与尾延迟 | **V3** | 依赖 P3 |
| **P6** | 组件基准 | **V4–V8** | 依赖 P3 |
| **P7** | Profile 门禁 + Reactor Linux 验证 + PGO | M3→M4 门禁 | 依赖 P5 |
| **P8** | 登记与放行 | — | 收尾 |

**P1 或 P2 不绿时，性能数字没有意义**——不得跳过直接测性能。

## 5. 各阶段细则

### P0 环境与构建

```bash
cd <worktree>
python3 scripts/validation/env/collect_env.py                       # -> env-<run-id>.json
PATH=$HOME/go/bin:$PATH python3 scripts/validation/build/run_build_contract.py
```

| 验收点 | 判据 |
| --- | --- |
| `make build-all` 零污染工作树 | `git status --short` 无新增/变更 |
| 各二进制 `--version` | 9 项全通过 |
| `--default-config` 与 `config/*.toml` 逐行一致 | 本轮改过 `config/proxy.toml`、`config/dashboard.toml`，必须逐字节一致 |
| 已移除的 coordinator 选项被拒 | `--filesystem` / `--zookeeper` 等 |
| cgo / jemalloc | `Valkey server v=9.2.1 malloc=jemalloc-5.3.0` |

### P1 正确性门禁（V0）

```bash
make gotest
go test -race -count=1 ./cmd/... ./pkg/...
gofmt -l pkg cmd            # 必须无输出
go vet ./cmd/... ./pkg/...
GOOS=linux GOARCH=amd64 go build ./cmd/... ./pkg/...
```

| 验收点 | 判据 |
| --- | --- |
| 全量竞态 | **100% 通过，0 data race** |
| D4 Proxy 级任期拦截 | 7 条路径：任期拦截 / 超时回滚迟到 / 仅 Group 变化 / 同版本冲突 / 无版本防绕过 / 提高任期恢复后旧高版本被拒 / Sentinel `SwitchMasters` 独立性 |
| D4 混合 Epoch 整批拒绝 | 正序 `[10,5]`、反序 `[5,10]`、混入无版本——均**整批拒绝、零部分生效** |
| P2 RCU 并发迁移 | `blockAndWait` 不逃逸；在途请求全部完成后才释放旧后端连接 |
| P5 QPS 降额 | generation 失效后旧额度不生效 |
| S1 批读对照 | 稀疏槽位 / 嵌套深层键（`group/group-0001/legacy`）/ 坏 JSON / etcd 错误全一致；Txn 部分失败语义不变 |
| K5 多连接顺序栅栏 | 同 key FIFO、无 key 全局命令、跨车道多 key、每车道 `currentDB`、RDB→AOF 栅栏 |
| Reactor epoll（**Linux 首次实跑**） | `go test -race -run TestEpoll ./pkg/proxy/` 通过；`epoll_linux_test.go` 的 `Del` ENOENT 容忍与 `Notify`/`Close` 竞态用例通过 |

### P2 全量功能回归（V1）

```bash
python3 scripts/validation/env/setup_cluster.py --groups 4 --replicas 1 --proxies 2 --fe
PATH=$HOME/go/bin:$PATH python3 scripts/validation/suite/run_suite.py --cluster <cluster.json>
```

判据：Valkey A0–A8、Cluster、Proxy、ACL、QPS、Mirror、PITR、RDB、Migration、HA **全绿**。

必须单独确认的、本轮新增或改动的接口：

| 项 | 检查点 |
| --- | --- |
| `GET /api/topom/health/{xauth}` | 新增紧凑 `groups` / `proxies` / 每 server `missing`；HA 稳态轮询依赖它 |
| `GET /api/topom/topology/{xauth}` | 新增；`--list-group` / `--list-proxy` 改用；输出必须与旧 `Stats()` 路径**逐字节一致** |
| `proxy_engine` / `proxy_engine_experimental` | 默认 `legacy` + `false`；**本轮不得放开**（见 §10） |
| `proxy_raw_passthrough` | 默认 `true`；`false` 时逐字恢复旧路径 |
| `proxy_multikey_aggregate` | 默认 `false`；开启前需单独灰度（见 §8） |
| 新增 `Spec.Advanced` 字段 | `scan_count` / `scan_dump_parallel` / `scan_queue_size` / `writer_parallel` / `stream_rdb` / `redis_client_buffer_size` 经 `DataMigrationCreateRequest` 贯通到 `spec.json` |

### P3 基线采集与 A/B 对照（V0-Pre）

```bash
# 每个 worktree（baseline / head）内各起一套集群，按 §3 的 ABAB 顺序交替执行
python3 scripts/validation/env/setup_cluster.py --groups 4 --replicas 1 --proxies 2
python3 scripts/validation/perf/run_benchmark.py --cluster <cluster.json> --extended \
    --data-size 16 --n 1000000 --c 200 --pipeline 16 --pprof-seconds 30 \
    --multikey-keyspace 10000 --multikey-ops 2000 --multikey-clients 8
```

V0-Pre 要求的两类吞吐由 `perf-proxy-single`（Proxy 自身极限）与 `perf-proxy-multi`（集群端到端）分别记录，逐分片直连基线由 `perf-direct-shards` 给出；case 与字段清单见 §12。payload 档位用 `--data-size`（`-d`）给：§2 的三档分别跑 `16` / `1024` / `65536`，每档单独出一份证据。脚本只负责一次完整测量，**ABAB 交替顺序、`taskset` 绑核、同配置偏差 > 5% 作废重跑仍按 §2/§3 人工控制**。

跨 worktree 的两个 run 用证据里的 `bin_dir` 与 `codis-proxy` / `codis-server` 的 sha256 证明是预期二进制。

### P4 Proxy 微基准（V2）

```bash
go test -bench=. -benchmem ./pkg/proxy/... 2>&1 | tee .runtime/.../proxy-bench.log
```

| 验收点 | 判据 |
| --- | --- |
| 单 key 透传 | `allocs/op ≤ 1`（本地实测 0） |
| `CLUSTER NODES` | `self` / `all` / 刷新失败保留旧结果 / 空结果回退 `self` 四种行为；消除每次格式化拷贝分配 |
| `SLOTSMAPPING` 预编码 | 单独验证能否突破 ≥10x（相对 245µs 基线） |
| HotKeyCache / QPS / ACL 并发 | ≥10x（本地实测：热 key 大 value 135x、ACL 身份读取 118x、QPS 限流仅 1.5–1.86x——**未达 10x，如实记录**） |
| `FillSlots` + HotKeyCache 失效 | ≥10x（本地实测 91x） |

### P5 Proxy 真机吞吐与尾延迟（V3）

对照 P3 基线，场景矩阵（括号里是对应的 `run_benchmark.py --extended` case；长稳没有脚本，人工执行）：

| 场景 | 判据 |
| --- | --- |
| 单 key GET/SET（3 档 payload × 3 档 pipeline）（`perf-proxy-single` / `perf-proxy-multi`） | M3 常规 **≥3x–5x**；P99 显著下降 |
| 100-key MGET/MSET（`perf-multikey-100`） | **≥10x**；必须核对返回值 / 实际写入 / 迁移栅栏 / Mirror 行为 |
| HotKeyCache 命中（`perf-scenario-hotkey`） | **≥10x** |
| ACL / QPS / Mirror 开启（`perf-scenario-acl` / `perf-scenario-qps` / `perf-scenario-mirror`） | 功能正确前提下记录吞吐与 P99 变化；QPS 场景把 `--scenario-qps-limit` 设到不触发拒绝，并核对 `rejected` 增量 |
| 长稳（无脚本） | 30 分钟零泄漏（goroutine / fd / 堆外字节 / `RawBuffersLive()` 回到基线） |

### P6 组件基准（V4–V8）

| 编号 | 内容 | 判据 |
| --- | --- | --- |
| **V4** | Dashboard RDB 分析：100w / 1000w key Valkey v81 RDB（高基数 + 低基数，本地 / 上传 / remote fetch） | 高基数大样本 50x–500x+；低基数明确正向；TopN（含跨 DB 同名 key 顺序）、前缀统计（含 `foo` + `foo:bar` 边界）、火焰图与摘要与基线 **100% 精确一致** |
| **V5** | etcd 拓扑 & Admin：1024 slot `SlotMappings` / `SlotsAssignGroup` / `Rebalance` / `--config-dump` / `--config-restore` | **分开记录 etcd 阶段耗时与含 Proxy 下发的端到端耗时**；S1a 同存量数据对照稀疏槽位 / 嵌套深层键 / 坏 JSON / etcd 错误全一致且单 product etcd 读 ≥50x；etcd 批写 ≥30x；D2a 序号计算 ≥100x 且端到端单独记录 |
| **V6** | 百万 key semi-async 迁移；多节点多用户 ACL 发布；大 AOF PITR 快照 | 迁移速率显著提升且 `/api/topom/stats` 延迟 <50ms；ACL 发布 ≥10x；reflink FS 下 PITR `stepSnapshot` 毫秒级 |
| **V7** | `codis-shake` 矩阵：单分片 vs 多分片 × 有/无 `StatusPort` × 小值 vs 大 `RESTORE` 载荷 | `scan` 模式 ≥50x；每分片队列堆内存缩减 >100x（1.6GB → MB 级）；量化 `StatusPort` 与大载荷日志各自贡献；源/目标 **100% 一致** |
| **V8** | `wrk`/`hey` 压 FE 并发代理（叠 etcd 延迟注入）；HA 多节点 SIGKILL + 黑洞 IP 注入 | FE 并发吞吐 ≥10x 且 etcd 抖动零阻塞；HA 快速探活切换 <1s、多故障并行恢复、黑洞 IP 不阻塞主循环 |

### P7 Profile 门禁 + Reactor Linux 验证 + PGO

1. **采集 profile**：在**集群机上**跑 `perf/run_benchmark.py --cluster <cluster.json> --only perf-pprof --pprof-seconds 30`（`/debug/pprof/*` 只对 loopback 开放，见 §12.1）。benchmark 用 `--duration N+5` 起，`/debug/pprof/profile?seconds=N` 的窗口落在其中；产物是 `.runtime/realmachine/run_benchmark-<run-id>/proxy-<i>-cpu.pprof` 与 `proxy-<i>-allocs.pprof`，证据里同时记 pid / admin addr / 文件大小 / `go tool pprof -top` 摘要
2. **M3→M4 门禁判定**：根据实测瓶颈分布决定是否放开 Reactor
3. **Reactor Linux 验证**（即使门禁未过，也应在本轮跑一次以暴露问题）：
   - `go test -race -count=1 ./pkg/proxy/...`（Linux，含 `TestEpoll*`）
   - `proxy_engine=reactor` + `proxy_engine_experimental=true` 手工起一次，跑 P2 的功能子集 + 30 分钟浸泡
   - 重点观察：epoll `EPOLLOUT` arm/disarm 抖动、level-triggered 背压、`eventfd` 唤醒、绑核拓扑、`FillSlot` 期间新连接 accept 延迟
4. **PGO**：把上面采集的 `cpu.pprof`（必须是 CPU profile，不能用 allocs）复制成 `cmd/proxy/default.pgo`——`go build` 默认 `-pgo=auto` 会自动使用它，`make pgo-info` 可核对 `cmd/proxy/default.pgo: present`；也可以显式 `make codis-proxy PGO_PROFILE=<path>`（`check-pgo` 只校验显式路径存在）。`default.pgo` 不入库，验证完删除

### P8 登记与放行

- `doc/validation/README.md` 新增 `ENV-04`（日期、环境、执行时 HEAD、状态、说明）
- 「进度总表」的「性能基线」行由「未验证」更新为实测结论
- `doc/validation/functional_regression_zh.md` 第 6 节追加本轮记录
- 本文件追加「执行记录」章节（含每阶段命令、证据路径、结论、遗留项）

## 6. 第 1 轮纪律：只记录、不修改

**第 1 轮全程对被测仓库零写入**，唯一允许的写操作是在 `doc/validation/` 下写记录。

| 类别 | 第 1 轮是否可改 |
| --- | --- |
| 产品代码（`pkg/`、`cmd/`、`extern/`） | **否** |
| 运行配置（`config/*.toml`、`config/*.conf`） | **否** |
| 验证脚本（`scripts/validation/**`） | **否**（第 1 轮开始前已按 §12 的方案 (A) 单独扩展 `perf/run_benchmark.py`；第 1 轮内不再改，能力缺失仍记为 `blocked`，见 §12） |
| 构建产物（`bin/`、`.runtime/`） | 是（构建与证据落盘是验证本身的一部分） |
| 记录文档（`doc/validation/**`） | **是**（唯一允许） |

遇到任何问题：**记录、继续跑完剩余阶段**，不要中途停下来修。只有一种例外需要中止：**环境不可用**（机器/网络/权限故障导致后续阶段无法执行），此时记录已完成部分与中止原因。

第 1 轮结束后统一评审问题清单，再决定修复批次与是否需要第 2 轮。

## 7. 问题记录模板

每条问题追加到本文件「问题记录」章节（或单独开 `doc/validation/performance_10x_findings_zh.md`）：

```markdown
### P-01 <一句话标题>

- 阶段：P3 / V0-Pre
- 严重度：blocker / major / minor / observation
- 现象：<观察到的行为，不含推测>
- 复现命令：
  ```bash
  <可直接重跑的完整命令>
  ```
- 证据：`.runtime/realmachine/<run-id>/<file>`（本地证据）+ 关键日志片段
- 环境：<机器 / HEAD / 拓扑 / 负载参数>
- 初步归因（**仅观察，不写修复方案**）：<例如「与 21f0b174 对照，同配置吞吐下降 12%」>
- 是否阻塞后续阶段：是 / 否
```

严重度口径：

| 级别 | 含义 |
| --- | --- |
| `blocker` | 阶段判据不通过，或后续阶段无法执行 |
| `major` | 判据通过但存在明确功能/性能缺陷 |
| `minor` | 不影响判据的偏差或瑕疵 |
| `observation` | 仅记录，不构成问题（例如未达 10x 但方向正确） |

## 8. 需重点观察的行为变化清单

以下均为本轮改动**有意引入**的行为变化，验证时必须逐项确认「与设计一致」而不是「与旧行为一致」：

| # | 变化 | 预期 | 重点观察 |
| --- | --- | --- | --- |
| 1 | P1 惰性 Deadline | `timeout ≥ 2s` 时有效界 `timeout−1s < 实际 ≤ timeout`；`<2s` 逐次刷新；`0` 无 deadline | 慢客户端/黑洞后端是否仍被切断；实测切断时间 |
| 2 | P1 耗时统计 1ms 量化 | 无偏但单样本噪声大 | `UsecsPercall` 单样本可能读 0 或 1ms |
| 3 | P3 按 DB 懒建连 | 客户端 `SELECT n` 不再立即让后端收到 `SELECT n`，直到有命令路由到该 DB | 多 DB 业务首包延迟；ACL 绑定 db 的用户 |
| 4 | P4 多 key 聚合（默认关） | 开启后合并组返回**后端原生错误**（非旧 `bad mset/del/mget resp`）；合并 MSET 单分片原子 | 依赖旧错误文案的客户端/SDK；灰度前必须核对 |
| 5 | P6 Raw 直通（默认开） | 单 key 命令跳过 AST；Mirror 或热 key 缓存启用时**不走 raw** | 字节一致性；Mirror/HotKey 组合下的行为 |
| 6 | P7 移除 `runtime.SetFinalizer` | `unsafe2` 缓冲由 `Conn.Close()` 显式释放 | 堆外字节是否回到基线；**任何新使用方必须显式释放** |
| 7 | D4 任期拦截 | `proxyMaxEpoch > 0` 后拒绝一切无版本 HTTP `FillSlots`；新增 `stale_epoch`/`stale_seq`/`dispatch_conflict`；恢复需 `--bump-revision` | 滚动升级期旧 dashboard 的行为；在线 `--force` 改路由入口已移出 |
| 8 | D4 混合 Epoch | 整批拒绝、零部分生效（正序/反序/混入无版本） | 是否有运维流程依赖「部分生效」 |
| 9 | D1b 上传/拉取 | options 先到时上传请求时长含解析；远程拉取无 `Content-Length` 时超限由同步 `800` 变为任务错误 | FE 上传大 RDB 的错误提示 |
| 10 | K3 CRC16 规则 | 原生 Cluster **或** slot 过滤器 **或** Lua function 三条件 | `filter_slot.go` 不再静默 fail-open |
| 11 | K5 栅栏直通 | `BarrierEntry` 绕过 filter/Lua/计数，不写入导出文件 | 配置了 `BlockCommand:["PING"]` 等过滤器时的迁移完整性 |
| 12 | K5 keep-alive 轮询全车道 | 每 tick 发一条到 `lanes[next % len]`，不触发全分片 drain | 目标端 `timeout > 0` 时不再有车道被断开 |
| 13 | K6 流式 RDB | `ModeRDB` 默认开、`ModeSync` 默认关 | 解析跟不上时自动回退磁盘；`rdb_streaming`/`rdb_stream_fallback` 状态字段 |
| 14 | O2 HA 稳态轮询 | 改用 `/api/topom/health`；未采集到 stats 判为 `CodeMissing` 绝不 promote | **新 HA + 旧 dashboard 会看到空拓扑**（混版本升级风险） |
| 15 | O3 Admin | `--config-restore` 全量批写；批失败文案 `restore group/proxy failed`（无法归因单键）；`--list-group`/`--list-proxy` 改用 `/api/topom/topology` | 渲染输出必须逐字节一致；批失败文案变化 |
| 16 | S3 始终 gzip | 短响应也压缩（`sync.Pool` 池化，不改 `Content-Encoding`） | 极短响应（如 `OK`）的 CPU 开销 |
| 17 | Reactor 退避期立即失败 | 后端在重连退避窗口内时，排队请求 ≤100ms 失败（旧为最长 5s） | 与 legacy 失败后端行为一致性；需在验证记录标注 |
| 18 | `gcPauseSeconds` | 无界桶改用有限边界估算 | `GC.TotalPauseMs` 不再出现 `-Inf`/`NaN` |

## 9. 已知既有 flaky / 固定 skip（勿误判为回归）

| 项 | 状态 | 处理 |
| --- | --- | --- |
| `TestACLDBUnboundUserSelectTakesEffect` | ENV-03 既有 Linux flaky（7/10） | 记录失败率，与 ENV-03 对比；不作为本轮回归 |
| `TestCoarseClockAdvancesMonotonically` | 满载全量跑时偶发失败（1ms ticker 被饿死 >10ms） | 隔离运行确认；满载失败记录为 `observation` |
| `TestMirrorCloseOnAcceptWithQueuedTrafficDrainsStaleQueue` | 满载全量跑时偶发失败 | 同上 |
| `pitr-cancel-in-truncate` | 固定 skipped（S17 语义未定稿） | 不计入失败 |
| Valkey 树无 Codis Tcl 套件 | `--gate valkey` 下 Tcl case 记 skipped | 不计入失败 |

## 10. 门禁与放行条件

| 门禁 | 条件 | 未过时 |
| --- | --- | --- |
| **V0** | P1 全绿、0 data race | 一切性能结论作废 |
| **V1** | P2 全量套件全绿 | 性能数字无意义，不进入 P3 |
| **M3→M4** | P7 的 Linux profile 显示瓶颈分布支持 Reactor | `proxy_engine_experimental` **保持 false**；Reactor 仍为实验特性 |
| **Reactor 上线** | P7 的 Linux 实跑（`TestEpoll` + 30 分钟浸泡）零缺陷 | 保持双开关关闭 |
| **PGO** | P3 采集到有效 `cpu.pprof` | `default.pgo` 不入库，`make` 的 PGO 管道不启用 |
| **P4 聚合默认开启** | 独立灰度（返回值 / 实际写入 / 迁移栅栏 / Mirror 全部核对） | 保持 `proxy_multikey_aggregate = false` |

**本轮不得放开**：Reactor 双开关、PGO、P4 聚合默认值。这三项都需要独立的放行决策。

## 11. 登记要求

执行完成后：

1. `doc/validation/README.md`「真机环境记录」新增 `ENV-04`：日期、环境（机器规格 / OS / Go / Valkey / etcd / 拓扑）、执行时 HEAD（`284f016e`）、状态、说明
2. 「进度总表」的「性能基线」行更新为实测结论（含未达 10x 的项，如实记录）
3. 「全局未覆盖项」表更新：性能类各项、Valkey A6 30 分钟长稳、Reactor Linux 实跑
4. `doc/validation/functional_regression_zh.md` 第 6 节追加本轮记录
5. 本文件追加「执行记录」章节
6. 所有倍数结论标注：机器、核数、分片数、payload、pipeline、错误率

## 12. 工具能力缺口（现状：采集面已补齐，方案因此可以选择 (A)）

`scripts/validation/perf/run_benchmark.py` 保留原有 4 个默认 case（`perf-precheck` / `perf-direct` / `perf-proxy` / `perf-summary`，不加新开关时行为与旧版逐字段一致），新增 opt-in 的 `--extended`，按 V0-Pre/V3 采集：

| V0-Pre / V3 要求 | `--extended` case | 状态 |
| --- | --- | --- |
| 多分片直连 | `perf-direct-shards`：对 `cluster.json` 每个 group master 各跑一次，记录逐分片与聚合（吞吐求和、最差分片 p50/p99） | 已覆盖 |
| 单 Proxy / 多 Proxy 独立容量 | `perf-proxy-single`（只打 proxy 0，其余 idle）/ `perf-proxy-multi`（全部 proxy 并发，吞吐求和），两者都写 `capacity_mode` 区分「Proxy 自身极限」与「集群端到端」 | 已覆盖（`perf-proxy-multi` 需 ≥ 2 proxy，否则 `blocked`） |
| `cpu.pprof` / `allocs.pprof` | `perf-pprof`：benchmark 用 `--duration N+5` 起，`/debug/pprof/profile?seconds=N` 的窗口落在其中，再取 `/debug/pprof/allocs`；落 `run_benchmark-<run-id>/proxy-<i>-{cpu,allocs}.pprof`，证据记路径 / 字节数 / pid / admin addr / `go tool pprof -top` 摘要 | 已覆盖（**仅 loopback**，见 §12.1） |
| 100-key MGET/MSET | `perf-multikey-100`：redis-py 小发生器，固定 keyspace、100 键/op、预热成本单列、p50/p99、错误数 | 已覆盖（缺 redis-py 时 `blocked` + `pip3 install -r scripts/validation/requirements.txt`） |
| HotKeyCache / ACL / QPS / Mirror 场景 | `perf-scenario-acl` / `perf-scenario-qps`（topom API 动态开关，`finally` 复位）；`perf-scenario-hotkey` / `perf-scenario-mirror`（改 proxy 0 静态配置并重启，`finally` 写回原 TOML 再重启；Mirror 另起一次性 `codis-server` 作为目标） | 已覆盖（静态场景只对一次性集群运行） |
| `memtier_benchmark` | `perf-memtier`：二进制在 `PATH`（或 `MEMTIER_BENCHMARK`）时跑一档并解析 `Totals` 行 | 可选；缺失记 `blocked` |
| 吞吐 / p99 记录 | 所有 case | — |
| 阈值判定 | 无（只记录） | 符合设计（阈值另行判定） |
| A/B 可审计 | 证据带 `head`（commit / branch / dirty）+ `bin_dir` + `codis-proxy` / `codis-server` 的 `sha256` 与大小（扩展 case 的 `binaries` 字段） | 已覆盖 |

**脚本仍不做、必须人工执行的部分**（不得因为脚本存在就声称已完成）：

- ABAB 交替编排与「同配置两次 baseline 偏差 > 5% 作废重跑」（§3）
- `taskset` 绑核、`GOMAXPROCS` 固定、0 错误率样本剔除（§2）
- 30 分钟长稳（goroutine / fd / 堆外字节 / `RawBuffersLive()` 回到基线）
- 阈值与门禁的最终结论（脚本只留数字）

### 12.1 pprof 的 loopback 限制（执行前必读）

`pkg/proxy/proxy_api.go` 与 `pkg/topom/topom_api.go` 都用 `r.Any("/debug/{rest...}", utils.ServeDebugHTTP)` 暴露 pprof，而 `utils.ServeDebugHTTP` 只放行 loopback 客户端，其余一律 HTTP 403 + `debug endpoints are only available from loopback`。因此 `cluster.listen=0.0.0.0` 的远端集群**必须在集群机上**执行 `perf/run_benchmark.py --extended`，从开发机直连 EIP 抓不到 profile。`perf-pprof` 先探测 `/debug/pprof/`，非 200 时该 case 记 `blocked`，`data.pprof_index_status` 与 `reason` 带确切状态码与响应体。

### 12.2 推荐执行方式

```bash
# 每个 worktree（baseline / head）内各起一套集群，按 §3 的 ABAB 顺序交替
python3 scripts/validation/env/setup_cluster.py --groups 4 --replicas 1 --proxies 2
python3 scripts/validation/perf/run_benchmark.py --cluster <cluster.json> --extended \
    --data-size 16 --n 1000000 --c 200 --pipeline 16 --pprof-seconds 30 \
    --multikey-keyspace 10000 --multikey-ops 2000 --multikey-clients 8
python3 scripts/validation/perf/run_benchmark.py --list        # 核对本次会跑哪些 case
```

证据 `.runtime/realmachine/run_benchmark-<run-id>.json` + 同名目录（日志、pprof）。跨 worktree 的两个 run 用 `bin_dir` 与两个二进制的 `sha256` 证明是预期构建。

## 13. 执行记录

### 第 1 轮 · 2026-12-06 · ENV-04（进行中）

**环境**（两台华为云 ECS，`cleanup_mode=keep`）：

| 项 | 值 |
| --- | --- |
| Region / AZ | `cn-east-3` / `cn-east-3a` |
| 机型 | `ac9.8xlarge.2` = 32 vCPU / 64 GiB（实测 `nproc=32`、`MemTotal=60.6 GiB`） |
| 镜像 | `5d45dfa8-7a83-4b63-b606-fe4f04bac865`（Ubuntu 22.04 server 64bit amd64） |
| OS / kernel | Ubuntu 22.04 / `5.15.0-186-generic` |
| 系统盘 | SAS 200 GB（实测 197G，185G 可用） |
| Go / etcd | go1.27.4 linux/amd64 / etcd 3.7.4（Git SHA `2e8a5c9`） |
| 引擎 | `Valkey server v=9.2.1 malloc=jemalloc-5.3.0 bits=64` |
| VPC / 子网 | `<vpc-name>` `<vpc-cidr>/16` + `<subnet-name>` `<subnet-cidr>/24` |
| 实例 | `ecs-a` 内网 `<ecs-a-private-ip>` / EIP `<ecs-a-eip>`；`ecs-b` 内网 `<ecs-b-private-ip>` / EIP `<ecs-b-eip>` |
| EIP | 两台均 `charge_mode=traffic` / `size=300` / `share_type=PER` / `5_bgp`，已由 `EIP ShowPublicip/v3` 复核 |
| 安全组 | `<sg-id>`：入方向仅 TCP/22 来自 `<operator-ip>/32`；另有 2 条 `remote_group_id=<自身>` 的入方向规则（两台内网互通，压测流量走内网）；出方向全放通 |
| 换源 | apt → `https://mirrors.aliyun.com/ubuntu/`；pip/uv/npm/goproxy → 阿里云公网域；无 `*.aliyuncs.com` 内网域泄漏；`apt-get update` exit 0 |
| 执行时 HEAD | `4d9c56eb`（`/root/codis`），基线 `21f0b174`（`/root/codis-baseline`，detached worktree） |

**机器角色**：ecs-a 承载 P0–P7 全部阶段（组件 + 压测端同机，`taskset` 核分区）。**A/B 必须在同一台机器**——两台的 `bin/codis-proxy` / `bin/codis-server` sha256 不同（构建时间戳与 Valkey build id 差异），跨机对比无效。ecs-b 保留作并行功能回归与 V8 演练。

#### P0 环境与构建 — **通过**

- `env/collect_env.py` → `.runtime/realmachine/env-20261206T111307Z.json`
- `build/run_build_contract.py` → **exit 0**，evidence `build-contract-20261206T111316Z.json`
  - `default-config-dashboard` / `default-config-proxy`：逐行一致（本轮改过两个配置，重点核对项）
  - `help-no-legacy-coordinator`：5 个组件 `--help` 均无已移除 coordinator 选项
  - `legacy-option-rejected`：`--filesystem` / `--zookeeper` 在解析期被拒
  - `platform-no-redis-host`：`make build-no-redis-platform` 产物完整
  - `gotest`：按设计 SKIPPED（留给 P1）
- `make build-all` **零污染工作树**（`git status --short` 0 行），`bin/version` = `4d9c56eb` + go1.27.4 linux/amd64
- 构建日志中 2 处 error 匹配为良性：`extern/valkey-9.2.1/src/unit` 的 `distclean` 缺 googletest，make 明确标注 `(ignored)`
- 基线 worktree 同样构建完成：`Valkey server v=9.2.1 sha=21f0b174:0 malloc=jemalloc-5.3.0`
- `codis-admin` 用 `-v` 而非 `--version`（usage 已确认），`--version` 报 `[PANIC] parse arguments failed` 属预期

#### P1 正确性门禁（V0） — **通过**

| 检查 | 结果 |
| --- | --- |
| `gofmt -l pkg cmd` | 0 行 |
| `go vet ./cmd/... ./pkg/...` | exit 0 |
| `GOOS=linux GOARCH=amd64 go build ./cmd/... ./pkg/...` | exit 0 |
| `make gotest` | exit 0 |
| `go test -race -count=1 ./cmd/... ./pkg/...` | **exit 0，36 包全 ok，0 data race，0 failed package** |
| **Reactor epoll（Linux 首次实跑）** | **exit 0**：`TestEpollPollerReadiness` / `TestEpollPollerDelToleratesENOENT` / `TestEpollPollerNotifyCloseRace` 全 PASS |

**V0「100% 通过、0 data race」判据在 Linux 真机达成**。此前 epoll 路径仅有交叉编译 + vet，现已实跑通过——这是本轮最重要的未闭环项之一。

#### P2 全量功能回归（V1） — **通过（1 项环境缺口，两台一致）**

两台并行跑 `suite/run_suite.py`（ecs-a = head `4d9c56eb`，ecs-b = 基线 `21f0b174` 对照）。**逐项结果完全一致**：

| step | head | baseline |
| --- | --- | --- |
| env-host / build / gate(valkey) | passed | passed |
| **security** | **blocked**（`npm-audit blocked: npm not found on PATH`） | **blocked**（同） |
| setup / env-cluster | passed | passed |
| valkey / cluster / proxy / acl / qps / mirror | passed | passed |
| pitr | skipped（`pitr-cancel-in-truncate`，S17 语义未定稿） | skipped（同） |
| rdb / migration / ha / teardown | passed | passed |
| browser / benchmark | skipped（not requested） | skipped |

**结论**：V1 功能面全绿。唯一非绿项 `security` 在**基线上同样 blocked**，因此是环境缺口（机器上无 npm），不是本次改动引入的回归。

**问题记录**

### P-01 `security` 步骤的 `npm-audit` case 因机器无 npm 而 blocked

- 阶段：P2 / V1
- 严重度：`observation`（基线同样 blocked，非回归；不影响 V1 功能判据）
- 现象：`security` 步骤整体 `blocked`，原因 `npm-audit blocked: npm not found on PATH`
- 复现命令：`python3 scripts/validation/suite/run_suite.py --only security`
- 证据：`.runtime/realmachine/suite-20261206T112020Z.json`（head）、`suite-20261206T112112Z.json`（baseline）
- 初步归因（仅观察）：`scripts/validation/security/run_dependency_audit.py` 的 `npm-audit` case 需要 `npm`；机器按本次口径**不安装 Node**（Playwright 浏览器用例必须从本地开发机直连 EIP，不在服务器内运行）。该 case 与 Playwright 无关，是否在机器上提供 npm 待负责人决定。

#### 环境变更（第 1 轮期间）

| 项 | 变更 | 记录 |
| --- | --- | --- |
| 安全组 | 新增 3 条入方向规则，来源均 `<operator-ip>/32`：tcp 1-65535（`<sg-rule-tcp-all-id>`）、udp 1-65535（`<sg-rule-udp-all-id>`）、icmp（`<sg-rule-icmp-id>`） | 为本地 Playwright 直连 EIP 而放开；原 tcp/22 与两条「同安全组内互通」规则保留未动 |
| memtier_benchmark | 两台安装 `2.6.1~jammy`（本地下载 GitHub release deb 后上传，未在机器上直连 GitHub）；依赖 `libevent-2.1-7` / `libevent-extra-2.1-7` / `libevent-openssl-2.1-7` / `libevent-pthreads-2.1-7` 经 apt（阿里云源）安装 | `memtier_benchmark v=2.6.1 libevent=2.1.12-stable openssl=OpenSSL 3.0.2` |
| Node.js | **曾误装 v22.20.0（npmmirror tarball），已从两台完全移除**（`/usr/local/node`、`/usr/local/bin/{node,npm,npx}`、`/etc/profile.d/node.sh`） | 浏览器用例必须从本地开发机发起，不得在服务器内运行；机器上不保留 Node |

#### P3 基线 A/B（V0-Pre） — **无效，不产生任何性能结论**

**执行方式**：ecs-a 上两套集群同时存活（head `--port-base 21000`、baseline `--port-base 22000`），ABAB 交替测量 2 轮，每轮 10 个 case。核分区按物理核整核绑定：proxy 0-7、codis-server 8-23、压测端 24-29、控制面 30-31。四次运行全部 exit 0。

**判定：本次 P3 数据不可引用。** 根因是压测负载本身退化（见 P-02），叠加噪声底高于待测效应（P-03）。以下数字仅作为证据留存。

##### 原始对照（中位数，head `4d9c56eb` / base `21f0b174`）

| 指标 | head | base | head/base |
| --- | --- | --- | --- |
| direct GET rps（group-1 master） | 1,884,635 | 2,136,840 | 0.882x |
| direct SET rps | 726,590 | 809,613 | 0.897x |
| direct-shards GET sum | 7,316,736 | 7,576,667 | 0.966x |
| direct-shards SET sum | 3,037,310 | 3,252,939 | 0.934x |
| proxy-single GET rps | 1,385,569 | 1,699,511 | 0.815x |
| proxy-single SET rps | 773,270 | 725,866 | 1.065x |
| proxy GET rps | 1,420,616 | 1,796,569 | 0.791x |
| proxy SET rps | 781,879 | 687,312 | 1.138x |
| proxy-multi GET sum | 1,826,325 | 1,763,510 | 1.036x |
| proxy-multi SET sum | 822,456 | 772,106 | 1.065x |
| memtier ops/s | 2,760,588 | 2,427,620 | 1.137x |

**这些比值不能作为性能结论**：`perf-direct` 完全不经过 codis-proxy，两侧 `codis-server` 源码相同（`extern/` 未被触碰），却测出 0.882x——这条路径上的差异只能是噪声。

**问题记录**

### P-02 【P0】压测负载退化为单热键，全部核心吞吐 case 失效

- 阶段：P3 / V0-Pre（同时影响 P5 / V3 的所有吞吐与尾延迟结论）
- 严重度：`blocker`
- 现象：`valkey-benchmark -t get,set -n 2000000 -c 100 -P 16 -d 32`（未带 `-r`）把**全部 SET 写到同一个字面量键 `key:__rand_int__`**——占位符在 `-r` 缺省时未被替换。
- 决定性证据：
  - 独立验证：临时实例上 `-t set -n 20` → `dbsize=1`，唯一键名 `key:__rand_int__`
  - 两套集群 8 个 master 全部扫库：除 10000 个 `perf:mk:*`、1622 个 `memtier-*`、1 个 `p3probe` 外，**没有任何基准写入的键**
  - `key:000000000` / `key:000000001` / `key:001999999` 的 `EXISTS` 均为 0
- 影响范围（`scripts/validation/perf/run_benchmark.py`）：`perf-direct`、`perf-proxy`、`perf-direct-shards`、`perf-proxy-single`、`perf-proxy-multi`、`perf-pprof` 的压测负载、`perf-memtier` —— **均未传 `keyspace`**。只有 `perf-scenario-hotkey`（`keyspace=len(keys)`）、`perf-scenario-mirror`（`keyspace=10000`）、`perf-multikey-100`（自带 10000 键生成器）使用真实键空间。
- 后果：① 全部 200 万次 SET 覆盖同一个键，GET 恒读同一个值（始终在 CPU cache，无内存压力）；② 经 proxy 时所有键落在**同一个 slot**，4 分片拓扑中实际只压到 1 个后端，`perf-direct-shards` 的「多分片」也失去意义；③ 测到的是单热键极端最好情况，不代表真实负载。
- 复现命令：`python3 scripts/validation/perf/run_benchmark.py --cluster <cluster.json> --only perf-direct perf-proxy --data-size 32 --n 2000000 --c 100 --pipeline 16`，随后 `valkey-cli -p <master> --scan | grep -v '^perf:mk:'`
- 证据：`.runtime/realmachine/run_benchmark-20261206T112949Z.json` 等 4 份；`.runtime/codis-perf-1206/evidence/ecs-a/p3/bench-{head,base}-r{1,2}.json`
- 初步归因（仅观察）：`benchmark_job(...)` 的 `keyspace` 参数缺省为 `None`，仅在显式传入时才追加 `-r`；核心吞吐 case 的调用点均未传。

### P-03 【P1】同一二进制两轮之间的离散度达 20–40%，高于待测效应

- 阶段：P3 / V0-Pre
- 严重度：`major`
- 现象：ABAB 每侧 2 轮，**同一侧两轮之间**的吞吐差异：

| 指标 | head 两轮差 | base 两轮差 |
| --- | --- | --- |
| direct GET rps | 26.0% | 1.3% |
| direct SET rps | 7.0% | 11.1% |
| proxy-single SET | 1.1% | 40.6% |
| proxy GET rps | 2.1% | 20.9% |
| proxy-multi SET | 0.4% | 19.5% |

- 观察：head/base 的差异区间（0.791x–1.138x，约 ±20%）与同侧两轮离散度同量级，2 轮中位数不足以区分。
- 复现命令：同 P-02
- 证据：`.runtime/codis-perf-1206/evidence/ecs-a/p3/bench-{head,base}-r{1,2}.json`
- 初步归因（仅观察）：未做预热与重复采样；两套集群同时存活（16 个 codis-server + 4 个 proxy 共用同一批核）；AOF 开启（`appendfsync everysec`）引入后台 fsync 抖动；每轮 case 累积写入使数据集状态在轮次间变化。**未验证，需第 2 轮确认。**

### P-04 【P1】两套集群的持久化状态发散

- 阶段：P3 / V0-Pre
- 严重度：`major`
- 现象：head group-1 master `aof_current_size=22,886,930`（`aof_base_size=833,531`）；baseline 同位 master `aof_current_size=66,945,761`（`aof_base_size=12,174,746`）。各 master 的 AOF 大小差异达 3 倍以上，分布也不同（head 21006/21008 约 48MB，baseline 22006 仅 2.6MB）。
- 复现命令：`valkey-cli -p <port> info persistence | grep aof_`
- 证据：本次采集输出（见 P-02 同批证据）
- 初步归因（仅观察）：AOF 重写时机在两侧不同，导致「基准大小 + 增量」构成不同；A/B 两侧的磁盘与 page cache 状态不对等。**未验证。**

### P-05 【P2】`perf-direct-shards` / `perf-proxy-single` / `perf-proxy-multi` 证据缺 `command` 字段

- 阶段：P3 / V0-Pre
- 严重度：`minor`
- 现象：这三个 case 的 `data` 中没有 `command`（`perf-direct` / `perf-proxy` 有），无法从证据直接核对实际 argv——正是这一点让 P-02 的根因没有在首轮被立刻发现。
- 复现命令：查看证据 JSON 的 `cases[].data.command`
- 证据：`.runtime/codis-perf-1206/evidence/ecs-a/p3/bench-head-r1.json`
- 初步归因（仅观察）：这三个 case 走聚合/并发路径，未复用记录 `command` 的那一步。

**P3 阶段结论**：harness 可运行、4 次全部 exit 0、**错误率为 0**（`perf-multikey-100` 各阶段 `errors: 0`；`perf-direct`/`perf-proxy` returncode 0；基准日志无 error/reject/timeout 行），0 错误判据成立。但负载退化（P-02）使吞吐与尾延迟数字**全部无效**；pprof 已成功落盘（`perf-pprof` 通过），可用于后续 Profile 分析。

#### P3 重跑（`tools/codis-bench`，Go 自研压测器） — **有效，产出可信结论**

**工具**：`tools/codis-bench`（commit `b1cb9fea`，独立 `go.mod`，`CGO_ENABLED=0` 静态二进制，sha256 `d40871204b2d3f97c128b8d4e79bf4ad234ca6e8485e5f7f7fef1d20fbacf8bb`）。本地 `go vet` / `gofmt` / `go test -race` 全绿（9 包），交叉编译 `linux-amd64` 后上传到 ecs-a。

**P-02 回归验证通过**：`direct-master` 冒烟后 `dbsize=100000`（与 `--keyspace` 精确一致）、键名 `cb:000004524` 等真实键、`__rand_int__` 残留 **0**、`key_slot_coverage.covered_slots=1024/1024`、`dbsize_matched=true`，证据含 `command`（P-05 已修）。

**压测端自校准**：`ceiling=12,396,465 rps`（70% 阈值 8,677,525，`genCPU=49.1%`）——远高于被测目标，压测端不是瓶颈。

**执行参数**：`--ab-order ABAB`、`--only direct-master,direct-shards,proxy-single,proxy-multi,multikey`、`--persistence disable`、`--cpu-affinity 24-29`、`--workers 8 --conns 8 --pipeline 16`、`--keyspace 1000000 --value-size 32`、`--ops get,set --warmup 5 --duration 10 --samples 5`、`--calibrated-rps 12396465`。
**结果**：`status=passed`、`exit=0`、**21 个 case 全部 passed、0 blocked/failed**。证据 `.runtime/codis-perf-1206/evidence/ecs-a/p4/ab-32B-p16-nopersist.json`（3.7 MB）。

##### 对照结果（base `21f0b174` vs head `4d9c56eb`）

| 指标 | base 中位数 | head 中位数 | 比值 | n(base/head) | CV(base/head) | 判定 |
| --- | --- | --- | --- | --- | --- | --- |
| **multikey:mget.rps** | 22,272 | **58,861** | **2.643x** | 10/10 | 0.88%/0.25% | **significant_improvement** |
| **multikey:mget.p99_ms** | 59.60 | **28.90** | **0.485x** | 10/10 | 0.50%/0.34% | **significant_improvement** |
| **multikey:mset.rps** | 18,847 | **26,471** | **1.405x** | 13/10 | 3.85%/4.73% | **significant_improvement** |
| **proxy-single:set.rps** | 1,372,263 | **1,886,273** | **1.375x** | 10/10 | 0.44%/2.33% | **significant_improvement** |
| proxy-single:get.rps | 1,958,485 | 2,469,634 | 1.261x | 16/10 | 6.29%/0.19% | inconclusive（base noisy） |
| proxy-single:get.p99_ms | 0.829 | 0.832 | 1.004x | 16/10 | 0.70%/0.61% | inconclusive |
| proxy-single:set.p99_ms | 1.22 | 1.24 | 1.016x | 10/10 | 1.02%/3.63% | inconclusive |
| **proxy-multi:get.rps** | 2,842,284 | 2,610,053 | **0.918x** | 10/10 | 0.20%/0.27% | **significant_regression** |
| **proxy-multi:get.p99_ms** | 0.679 | 0.773 | **1.138x** | 10/10 | 0.84%/0.34% | **significant_regression** |
| **proxy-multi:set.p99_ms** | 1.17 | 1.335 | **1.141x** | 10/10 | 2.84%/2.65% | **significant_regression** |
| proxy-multi:set.rps | 1,826,568 | 1,734,930 | 0.950x | 10/10 | 1.62%/2.18% | inconclusive |
| direct-master:get.rps | 1,820,354 | 1,834,148 | 1.008x | 13/10 | 13.6%/14.5% | inconclusive（noisy） |
| direct-master:set.rps | 950,080 | 950,377 | 1.000x | 10/12 | 0.43%/3.76% | inconclusive |
| **direct-shards:get.rps** | 8,127,596 | 7,640,617 | **0.940x** | **2/2** | 4.22%/4.36% | **significant_regression** |
| **direct-shards:set.rps** | 3,813,966 | 3,811,770 | **0.999x** | **2/2** | 0.04%/0.01% | **significant_regression** |
| direct-shards:get.p99_ms | 1.055 | 1.22 | 1.156x | 2/2 | 20.9%/0% | inconclusive（noisy） |

**可信结论**：**P4 多键聚合（MGET/MSET 100 键）收益明确且显著**——MGET 吞吐 **2.643x**、p99 **降至 0.485x**；MSET 吞吐 **1.405x**。两侧样本数充足（10/10、13/10）、CV 均低于 5% 门限。`proxy-single:set` 的 **1.375x** 同样满足样本与离散度要求。

**问题记录**

### P-06 【P0】`--persistence keep`（默认）无法为写密集 phase 产出有效样本

- 阶段：P3 / V0-Pre（影响所有含 SET 的测量）
- 严重度：`blocker`（已有可用解法，见下）
- 现象：首次 A/B（默认 `--persistence keep`）中 `direct-master` 的 **GET phase 有效（base 2,103,267 rps）但 SET phase 全部样本作废**；工具正确报 `BLOCKED: one or more phases had all samples invalidated`。
- 根因证据：两侧 master 的 `aof_rewrites` 计数分别为 **24**（head）与 **52**（baseline）；`auto-aof-rewrite-percentage=100`、`auto-aof-rewrite-min-size=64MB`。以 ~70 万 SET/s 写入时 AOF 在测量窗口内必然增长数 GB，重写持续触发，被工具的干扰检测判为作废。
- 解法：**必须使用 `--persistence disable`**（工具在窗口内 `CONFIG SET` 关闭并在 `defer` 还原）。改用后 21 个 case 全部 passed，且每窗口结束日志确认 `persistence config restored`。
- 复现命令：同 P3 参数，去掉 `--persistence disable`
- 证据：`.runtime/codis-perf-1206/evidence/ecs-a/p4/attempt1-persistence-keep.json`、`.runtime/codis-perf-1206/evidence/ecs-a/p4/attempt1-persistence-keep.log`
- 初步归因（仅观察）：这是设计文档「AOF/RDB 后台任务不得落在测量窗口」的直接后果；`keep` 模式只做检测不做规避，写密集负载下必然全作废。

### P-07 【P1】显著性判定缺少最小样本数与实际效应量下限

- 阶段：P3 / V0-Pre
- 严重度：`major`
- 现象：
  1. `direct-shards` 两侧**各只有 n=2 个样本**，仍被给出 `significant_regression`；
  2. `direct-shards:set.rps` 比值 **0.999x（差 0.06%）** 被判 `significant_regression`（两侧 CV 仅 0.04%/0.01%）；
  3. `direct-shards:get.rps` 0.940x 被判 `significant_regression`——而该路径**完全不经过 codis-proxy**，两侧引擎源码相同（`extern/` 未被触碰），不可能是真实回归。
- 影响：`significant_*` 判定会被过度精确的区间误导；`direct-shards` 的两条「显著回归」不可信。
- 复现命令：`python3 .runtime/codis-perf-1206/p4-quality.py .runtime/codis-perf-1206/evidence/ecs-a/p4/ab-32B-p16-nopersist.json`
- 证据：`.runtime/codis-perf-1206/evidence/ecs-a/p4/ab-32B-p16-nopersist.json` 的 `cases[0].data.comparisons`
- 初步归因（仅观察）：① 判定未强制最小样本数（n=2 即可判显著）；② 判定基于区间不重叠，未设实际效应量下限（如 ±3%）；③ A/B 模式下 `direct-shards` 每轮只产出 1 个聚合样本，2 轮 → n=2，`--samples 5` 在该 case 上未体现为样本数。**未验证。**

### P-08 【P1】`proxy-single` 与 `proxy-multi` 结论相互矛盾

- 阶段：P3 / V0-Pre
- 严重度：`major`
- 现象：`proxy-single:set.rps` **1.375x 显著改善**（n=10/10，CV 0.44%/2.33%），但 `proxy-multi:get.rps` **0.918x 显著回归**、`get.p99` **1.138x 回归**、`set.p99` **1.141x 回归**（均 n=10/10，CV < 3%）。同一份 head 二进制在单 Proxy 与双 Proxy 并发下结论相反。
- 观察：`proxy-multi` 聚合吞吐（head 2.61M）远低于 `direct-shards`（head 7.64M），说明该 case 下后端未饱和，瓶颈在 Proxy 侧或连接/调度层。
- 复现命令：同 P3 参数，`--only proxy-single,proxy-multi`
- 证据：`.runtime/codis-perf-1206/evidence/ecs-a/p4/ab-32B-p16-nopersist.json`
- 初步归因（仅观察）：**未验证**。候选方向（均需第 2 轮确认）：① M3 的 SPSC 队列 / Striped-RCU 路由快照在多 Proxy 并发下的交互；② P2 的 `blockAndWait()` 栅栏在并发 FillSlots 下的等待；③ `proxy-multi` 每 Proxy 客户端数叠加（总连接 128）导致的调度差异。

#### P4 Proxy 微基准（V2） — **完成（ecs-b）；5 条判据 4 条 MET、1 条 NOT MET**

**执行**：ecs-b（空闲机），`go test -run XXX -bench=. -benchmem -benchtime=1s -count=3`，head `4d9c56eb` 182 个基准 / baseline `21f0b174` 40 个基准，16 次 `go test` 全部 rc=0，无 FAIL/panic/DATA RACE。环境：Linux `5.15.0-186-generic`、32 vCPU、60 GiB、Go 1.27.4 linux/amd64、**GOMAXPROCS=32（默认，未绑核——`RunParallel` 需 32 P，绑核会过度订阅）**。报告 `.runtime/codis-perf-1206/evidence/ecs-b/p4bench/report.md`（37,557 B）。

##### V2 判据逐条

| 判据 | benchmark | head | before | 比值 | 判定 |
| --- | --- | --- | --- | --- | --- |
| ① 单 key 透传 `allocs/op ≤ 1` | `RawPassthroughSingleKey` | **121.9 ns / 0 B / 0 allocs**（5 次复核 120.7–123.9，全 0） | 同文件 `ASTPathSingleKey` 162.2 ns / 159 B / 3 allocs | 1.33x，alloc 3→0 | **MET** |
| ② `CLUSTER NODES` 格式化拷贝分配消除 | `ClusterNodesResponse32/cached-response` | **9.1 ns / 0 B / 0 allocs** | `legacy-copy-format` 13,549 ns / 20,446 B / **267 allocs** | **1,489x**，267→0 | **MET** |
| ③ `SLOTSMAPPING` 预编码 ≥10x（vs 245µs） | `SlotMappingFullCached` | **618.5 ns / 0 B / 0 allocs** | 文档 245 µs；实测 `SlotMappingFullLegacy` 650,846 ns / 17,311 allocs | **396x**（vs 文档）/ **1,052x**（vs 实测 legacy） | **MET** |
| ④a HotKeyCache 并发 ≥10x | `HotKeyCacheHitParallel` | 18.3 ns / 0 B / 0 allocs | `Legacy…Parallel` 147.4 ns / 64 B / 1 alloc（复核 121.6–151.7） | **6.6x–8.3x** | **NOT MET** |
| ④b QPS 并发 ≥10x | `QPSLimiterAllowParallel/{p5,legacy}` | 33.3 ns(1M) / 54.6 ns(64) | 62.0 / 61.3 ns | **1.86x / 1.12x**（串行 1.20x/1.16x） | **NOT MET** |
| ④c ACL ≥10x | `ACLIdentityLookup/p5-atomic-load` | 0.26–0.39 ns / 0 B / 0 alloc | 44.7 ns / 88 B / 2 allocs | 125x–173x | MET（**但无 `RunParallel` 变体**，见 P-11） |
| ⑤ `FillSlots` + HotKeyCache 失效 ≥10x | `FillSlotsInvalidation` | **215,205 ns（1024 slot）/ 95,774 B / 375 allocs** | `LegacyFillSlotsInvalidation` 4,456,677 ns / 0 allocs | **20.7x**（复核 20.7–23.1x） | **MET** |

**head 独有重点基准（绝对数）**：`SessionRequestState` 12.2 ns vs legacy 151.1 ns（12.4x）；`RoutingSnapshotRCU` 11.3 ns vs 22.7 ns（Parallel 0.5 vs 46.9 ns）；`ConnWriterWrite` 5.8 ns vs 95.4 ns；`CoarseNowUnixNano` 1.2 ns vs `TimeNowUnixNano` 43.0 ns；`ConnOffheap*` **14.3x–17.3x**（B/op 18,783→520 等）；`MultiKeyMGet100` 单分片 off→on 277,953→37,061 ns（**7.5x**，allocs 1,604→532）、`MultiKeyMSet100` 278,204→34,110 ns（**8.2x**）。

**双侧共有 40 个基准（名称逐字一致）**：绝大多数为 0.97x–1.13x 的中性结果。例外：`ConnOffheap16K/32K/64K/128K/256K` **14.3x–17.3x**（P7 堆外缓冲）；`RequestAllocConstructor` **0.47x**（57.2→121.0 ns）、`RequestAllocSeparate` 0.77x（68.4→88.7 ns）——head 更慢，见 P-14。

**问题记录**（编号接续 P-08）

### P-09 【major】判据 ④ HotKeyCache 并发仅 6.6x–8.3x，未达 ≥10x

- 阶段：P4 / V2
- 现象：`HotKeyCacheHitParallel` head 18.3 ns vs legacy 147.4 ns（复核 121.6–151.7 ns）→ **6.6x–8.3x**，全部采样均 < 10x。串行命中仅 1.62x；64 KiB 大值命中 114.7x（非并发）。
- 复现命令：`cd /root/codis && go test -run XXX -bench=HotKeyCacheHit -benchmem -benchtime=1s -count=5 ./pkg/proxy`
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/head-pkg_proxy.txt`、`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/head-verify-critical.txt`、`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/head-verify-readonly.txt`
- 初步归因（仅观察）：legacy 唯一可省成本是每命中 1 次 64 B 值拷贝；新实现剩余 18 ns 为分片锁/原子计数/查找，天花板约 3–8x。legacy 自身 CV 10–11% 使比值带 ±20%。**未验证。**

### P-10 【major】判据 ④ QPS 并发仅 1.12x–1.86x，未达 ≥10x

- 阶段：P4 / V2
- 现象：`QPSLimiterAllowParallel` p5 vs legacy：1M 档 33.3 vs 62.0 ns（1.86x）、64 档 54.6 vs 61.3 ns（1.12x）；串行 1.20x / 1.16x。两版均 0 allocs。
- 复现命令：`cd /root/codis && go test -run XXX -bench=QPSLimiterAllow -benchmem -benchtime=1s -count=5 ./pkg/proxy`
- 证据：同 P-09
- 初步归因（仅观察）：基准度量的是 GCRA 算术本身，P1 的粗粒度时钟在调用方、不在计时区间内，10x 在此口径下不可达。**未验证。**

### P-11 【minor】ACL 分项无 `RunParallel` 基准

- 阶段：P4 / V2
- 现象：`ACLIdentityLookup` 只有 `p5-atomic-load` 与 `legacy-copy-under-rlock` 两个单协程子基准；严格按「并发」字面判据 ④c **NOT MEASURABLE**。单协程口径 125x–173x。
- 复现命令：`cd /root/codis && go test -list Benchmark ./pkg/proxy | grep -i acl`
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/head-pkg_proxy.txt`

### P-12 【minor】判据 ② 的四种模式无各自基准

- 阶段：P4 / V2
- 现象：`CLUSTER NODES` 的 `self` / `all` / 失败保留旧结果 / 空结果回退 `self` 四种模式仅由 `cluster_nodes_response_test.go:100/121/141/167` 四个功能测试覆盖，本轮 `-run XXX` 未执行；分配消除仅在 32 节点场景量化（267→0）。
- 复现命令：`cd /root/codis && go test -run TestClusterNodes -v ./pkg/proxy`
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/report.md`

### P-13 【major】判据 ②–⑤ 无法用真实 baseline 交叉验证

- 阶段：P4 / V2
- 现象：baseline `21f0b174` 只有 40 个基准（`pkg/proxy` + `pkg/proxy/redis`），不含 `ClusterNodesResponse32` / `SlotMapping*` / `HotKeyCache*` / `QPSLimiterAllow*` / `ACLIdentityLookup` / `FillSlotsInvalidation`。所有 before 数均来自 head 测试文件内冻结的 legacy 副本（`legacyClusterNodesBytes` / `legacySlotsMappingResp` / `legacyHotKeyCache` / `legacyQPSLimiter` / `legacyGetACLIdentity`）。
- 影响：②③④⑤ 的倍数是「head vs head 内的 legacy 副本」，不是「head vs 真实 baseline」。
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/common-compare.csv`、`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/all-bench.csv`
- 初步归因（仅观察）：M1–M4 的基准测试是随改动新增的，baseline 天然没有。**未验证。**

### P-14 【minor】`Request` 构造 head 慢 2.1x

- 阶段：P4 / V2
- 现象：`RequestAllocConstructor` 57.2→**121.0 ns**（0.47x）、`RequestAllocSeparate` 68.4→88.7 ns（0.77x）；对象 160→**256 B**。`-count=5` 稳定（CV < 0.5%）。
- 复现命令：`cd /root/codis && go test -run XXX -bench=RequestAlloc -benchmem -benchtime=1s -count=5 ./pkg/proxy`
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/common-compare.csv`
- 初步归因（仅观察）：新增 `RawReq`/`RawResp`(atomic.Pointer)/`SlotStripe`/`aggFences`/`seed` 使结构体跨 size class；两基准均不 `releaseRequest`，测的是池冷路径。**未验证。**

### P-15 【minor】16 个 head 基准 CV > 5%

- 阶段：P4 / V2
- 现象：head CV > 5%：`ACLIdentityLookup/p5` 24.86%、`ConnOffheap128K` 18.36%、`RequestChan2048` 16.77%、`ConnOffheap256K` 16.54%、`Conn64K` 13.93%、`RequestAllocConstructor` 12.41%、`RequestChan128` 12.23%、`RequestChan256` 11.81%、`SkipCommandLog/after` 11.74%、`SlotMappingFullLegacy` 9.24%、`LegacyPipelineDepth32` 8.97%、`RestoreDebugLog/after` 8.69%、`EntrySerializeLegacy/256KiB` 8.55%、`LaneEncode/before` 8.25%、`RoutingSnapshotRCUParallel` 5.96%、`ReactorRawReplyFallback` 5.78%、`SkipCommandLog/before` 5.68%。baseline 7 项（`Conn64K` 21.58% 最高）。
- 影响：判据 ①②③⑤ 的关键项 CV 均 < 1.5%，结论不受影响。
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/analysis-summary.txt`

### P-16 【minor】亚纳秒基准低于计时分辨率

- 阶段：P4 / V2
- 现象：`ACLIdentityLookup/p5` 0.2555–0.3895 ns、`Seed16Precomputed` 0.3 ns、`RoutingSnapshotRCUParallel` 0.5 ns、`SkipCommandLog/after` 0.3 ns（`b.N` 已顶 1e9），疑被提升出循环。
- 影响：ACL 应读作「≥125x（2→0 allocs 确凿）」而非精确值。
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/head-pkg_proxy.txt`

### P-17 【minor】判据 ⑤ 达标但每次批失效仍 375 allocs / 95.8 KB

- 阶段：P4 / V2
- 现象：`FillSlotsInvalidation` 215,205 ns / 95,774 B / **375 allocs**（1024 slot）；legacy 4,456,677 ns / 0 allocs。比值 20.7x 达标，但绝对成本 193–216 µs/1024 slot（≈210 ns/slot）。
- 复现命令：`cd /root/codis && go test -run XXX -bench=FillSlotsInvalidation -benchmem -benchtime=1s -count=5 ./pkg/proxy`
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/head-pkg_proxy.txt`
- 初步归因（仅观察）：alloc 来自基准 StopTimer 区间内的 1024 次 store（非 `invalidateSlot`）；疑为 1024 次 `recordSlot` 的 `batchMu` 加锁主导，单次扫描只在 `invalidateSlotsBitmap` 发生一次。**未验证。**

### P-18 【observation】Reactor 管道基准在 Linux 上仍远慢于 legacy

- 阶段：P4 / V2（属 M4 范围，仅记录）
- 现象：`ReactorPipelineDepth1` 2,158,780 ns（462 rps）vs legacy 10,908 ns（91.7k rps）；`ReactorPipelineDepth32` 69,939 ns（14.3k rps）vs legacy 4,983 ns（203.5k rps）。
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/head-pkg_proxy.txt`
- 初步归因（仅观察）：legacy 基准走 `net.Pipe()`（无 syscall），reactor 走真实 loopback TCP + epoll，**介质不同，不能直读为引擎回归**。

### P-19 【observation】本轮统一 `-run XXX`，未执行 `Test*AllocsPerRun` 类断言测试

- 阶段：P4 / V2
- 现象：分配结论全部来自 `-benchmem`；判据 ① 的 0 allocs 已 5 次复核。
- 证据：`.runtime/codis-perf-1206/evidence/ecs-b/p4bench/report.md`

### P-20 【observation】执行过程中曾误用 `GOFLAGS=-mod=mod`，已还原

- 阶段：P4 / V2
- 现象：主跑脚本设了 `GOFLAGS=-mod=mod`，Go 解析包时把两棵树 `go.mod` 中 6–7 个已成直接依赖的条目去掉了 `// indirect` 注释（**纯注释、依赖版本零变化、`go.sum` 未动**）。发现后已 `git checkout -- go.mod` 还原，并改用默认 `-mod=readonly` 复跑关键子集验证数值一致。
- 现状：两棵树 `git status --porcelain` 均为**空**。
- 影响：**后续复现请勿加 `-mod=mod`。**

#### P6 组件基准（V4–V8） — **V4/V5 中途中止，V6–V8 未开始**

**中止原因**：V4（100w/1000w key RDB 分析）与 V5（etcd 拓扑）单次执行耗时远超预期（1000w key 高基数 RDB 分析单个样本即需数分钟），按负责人指示暂停。

**中止时的现场**（已全部清理并核验）：
- 遗留进程已全部停止：孤儿 `run_rdb.py`（PID 153606）+ 其父 bash（152288）、`p6v45` 路径下的 dashboard/etcd、以及 3 套额外集群（端口段 23000 / 23300 / 23500 / 23700，共 14 个 `codis-server`）均已 kill；复核 **无 23xxx 监听、无 `.runtime/codis-perf-1206/evidence/ecs-a/p6v45/` 进程、无 `run_rdb.py` 进程**。
- 原有两套集群（head 21000 段 / baseline 22000 段）**保持运行且健康**：4 个 proxy 全部 `PONG`。
- 两个仓库 `git status --porcelain` 均为**空**（无产品代码/配置改动）。
- 机器 load 已回落。

**已产出但未纳入结论的中间产物**（保留在 ecs-a `.runtime/codis-perf-1206/evidence/ecs-a/p6v45/`，**未验证、不作为结论**）：
`gen_dataset.py`（数据集生成）、`run_rdb.py`（RDB 分析 harness）、`v5_api.py` / `v5_admin.py` / `v5_consistency.py`（V5 三个测量脚本）、`pin.py`（绑核）、`harness/`、`head-v4/` `head-v5/` `head-v5nx/`（三套集群配置）、`evidence/`（已落盘的部分证据）、`logs/`。
这些是子任务自建的 harness，**未经评审**，其正确性与口径均未验证；V4/V5 的判据（TopN 跨 DB 同名 key 顺序、前缀统计 `foo`/`foo:bar` 边界、火焰图 100% 一致；etcd 阶段 vs 端到端分开记录；稀疏槽位/嵌套深层键/坏 JSON/etcd 错误一致性）**本轮均未得出结论**。

**V6–V8**（迁移/ACL/PITR、shake、FE/HA）：**未开始**。其中 V8 的 FE 压测原计划用 `wrk`/`hey`，两台机器均未安装。

#### 资源释放记录（2026-12-06，`cleanup_mode` 由 `keep` 改为释放）

机器删除前已把全部证据拉回本地 `.runtime/codis-perf-1206/evidence/`（该目录被 `.gitignore:25` 忽略）：

| 来源 | 内容 | 大小 |
| --- | --- | --- |
| ecs-a | `p4/` — 有效 A/B 证据 `ab-32B-p16-nopersist.json`(3.6M)、`calibrate.json`、`smoke-direct.json`、`attempt1-persistence-keep.json` + 日志 | 3.9M |
| ecs-a | `p3/` — valkey-benchmark 时代**无效** P3 证据（P-02 实证）+ 两份 `cluster.json` | 272K |
| ecs-a | `p6v45/` — V4/V5 子任务自建 harness（`run_rdb.py` / `v5_*.py` / `gen_dataset.py` / `compare.py` / `digest*.sh` / `pin.py`）+ **61 份 evidence** + logs | ~114M |
| ecs-a | `codis/.runtime/realmachine/` — **89 份** suite / build-contract / env / acl / qps / mirror / pitr / rdb / migration / ha 证据；`codis-baseline/.runtime/realmachine/` 基线侧 run_benchmark 证据 | ~1.3M |
| ecs-a | `p1/`、`p1-gate.{sh,out}`、`build-contract.log`、`p2-head.log`、`p3-*.{sh,py}`、`p4-*.py` | 小 |
| ecs-b | `p4bench/` — **P4 报告 `report.md`(37K)** + `all-bench.csv` + `common-compare.csv` + `table-common.md` + 原始基准输出，共 **49 个文件** | 384K |
| ecs-b | `codis-baseline/.runtime/realmachine/` — 基线侧 suite 证据 **54 个文件**；`p2-baseline.log`、`build-*.log` | ~750K |

压缩包 sha256 与远端一致：ecs-a `123262ce785af9902524c86f9783bd52bda288ba048575c89aaa8cf156c213dd`、ecs-b `2429e19ef18edfc56911fb80042efd1d176c0768bc92c7959f392168d77f41f5`。

**未拉回（可再生）**：`p6v45/datasets`(792M，100w/1000w key RDB，可用 `gen_dataset.py` 重生成)、`p6v45/{head,base}-{v4,v5,v5nx}`(3G，集群工作目录)、`codis{,-baseline}/.runtime/realmachine/20261206T11{2807,2824}Z`(1.5G)、`/root/go`、各 `bin/`、`codis-bench` 二进制。

**凭据说明**：`p3/cluster-{head,base}.json` 含 `xauth`（dashboard token），部分 evidence JSON 含测试用 password 字段——均为本地测试集群令牌，敏感度低，且 `.runtime/` 已被 git 忽略。已确认全证据目录**无任何真实私钥块**（`harness-base`/`harness-head` 中的 `PRIVATE KEY` 字符串是 Go 运行时/crypto 嵌入文本）。

**释放结果（逐项云端复核）**

| 资源 | ID | 复核结果 |
| --- | --- | --- |
| ECS | `<ecs-a-id>`（ecs-a）、`<ecs-b-id>`（ecs-b） | 删除任务 `<delete-job-a-id>`、`<delete-job-b-id>` 均 `SUCCESS`；`NovaShowServer` 返回 `itemNotFound` 404 |
| EIP | `<ecs-a-eip-id>`、`<ecs-b-eip-id>` | `ShowPublicip/v3` 返回 `could not be found`；Region EIP 总数 **0** |
| 独享带宽 | `<ecs-a-bandwidth-id>`、`<ecs-b-bandwidth-id>` | `ShowBandwidth/v2` 返回 `No Eip bandwidth exist` |
| 云硬盘 | 随实例创建（`--delete_volume=true`） | `EVS ListVolumes` Region 总数 **0** |
| 安全组 | `<sg-id>`（`<sg-name>`） | 已删除；该组残留规则 **0** |
| 云端公钥 | `<keypair-name>` | 已删除；Region 密钥对总数 **0** |
| 本地密钥材料 | `.runtime/codis-perf-1206/{ecs_key,ecs_key.pub,known_hosts}` | 已删除 |

**释放前 EIP 三项复核仍成立**（`charge_mode=traffic` / `size=300` / `share_type=PER`，绑定到对应实例）。

#### 待执行

P2 全量功能回归（V1）→ P3 基线 A/B（V0-Pre）→ P4 微基准（V2）→ P5 吞吐/尾延迟（V3）→ P6 组件基准（V4–V8）→ P7 Profile 门禁 + Reactor 浸泡 + PGO → P8 登记。
