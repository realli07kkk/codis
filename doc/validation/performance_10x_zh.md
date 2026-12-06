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

（执行时追加：每阶段命令、证据路径、结论、遗留项）
