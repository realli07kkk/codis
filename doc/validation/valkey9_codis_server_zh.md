# Valkey 9.2.1 Codis Server · Linux 真机验证记录（2026-12-04，ENV-03）

本文记录 [Valkey 9.2.1 引擎契约](../valkey9_codis_server_contract_zh.md) A0–A8 在 Linux 真机环境上的脚本化验证结果。性能基准与 A6 30 分钟长稳压测不在本轮范围（按要求暂不执行性能测试）。

**结论先行：功能与集成面通过（2026-12-04，ENV-03）。** `scripts/validation/valkey/run_valkey_engine.py` 10/10 用例全部通过，一键功能回归套件（不含性能与浏览器）105 passed / 1 failed（既有 Linux flaky `TestACLDBUnboundUserSelectTakesEffect`，已用纯 HEAD 对照证实非本次回归）/ 4 skipped，本地 Playwright 远端直连 FE 10 passed / 4 `@serverOnly` skipped / 0 failed，全过程 `codis-server` 0 次崩溃。验证过程中暴露并修复了两处真实产品缺陷（见第 4 节）。

---

## 1. 环境字段（ENV-03）

| 项 | 值 |
| --- | --- |
| 云环境 | 华为云 `cn-east-3a`，`s7.xlarge.2`（4 vCPU / 8 GiB，CPU `Intel(R) Xeon(R) Platinum 8378C @ 2.80GHz`，内存 7.4 GiB，磁盘 `/dev/vda1` ext4） |
| OS / 内核 | Ubuntu 22.04.5 LTS，x86_64，Linux `5.15.0-186-generic`（glibc 2.35） |
| 工具链 | Go `go1.27.4 linux/amd64`（`CGO_ENABLED=1`）、gcc `11.4.0`、GNU Make `4.3`、Python `3.10.12`、`redis-py 8.1.0`、`govulncheck` |
| coordinator | etcd `3.7.4`（单机套件使用本地单成员 etcd，产品名 `codis-validation-suite`） |
| 后端二进制 | `bin/codis-server`：`Valkey server v=9.2.1 sha=c667a504:1 malloc=jemalloc-5.3.0 bits=64`（sha256 前缀 `2231841e…`）；构建后 `git status` 对已跟踪构建目录零污染 |
| 集群布局 | 单机验证集群：1 dashboard + 1 fe + 2 proxy + 2 group ×（1 master + 1 replica）+ 本地单成员 etcd |
| 执行时 HEAD | `c667a50432de4a0cf18c3861fbdfc14e8e3c4ff5` + 本轮修复与脚本工作树（含 `extern/valkey-9.2.1/src/slots_async.c`、`pkg/proxy/mapper.go`、`scripts/validation/{valkey,mirror}`）；两处产品修复在执行时尚未提交，入库后须回填实际 commit |
| 执行日期 | 2026-12-04（共 4 轮收敛；第 4 轮整轮耗时 222.8s） |
| 环境状态 | **已销毁**（3 台 ECS、系统盘、EIP、带宽、安全组及密钥对均已释放复查；远端 `.runtime/realmachine/` 187 个文件已完整拉回 `.runtime/codis-val-1204/released/realmachine/`，核销记录见 `RELEASED.md`） |

> 真实 EIP、私网 IP、云资源 ID、安全组规则 ID 仅保留在本地 `.runtime/codis-val-1204/`，不写入本文。

---

## 2. 执行脚本与命令

```bash
# Phase 0：安装 Python SDK
pip3 install -r scripts/validation/requirements.txt

# Phase 1：全量功能回归套件（含 build / gate / security / valkey / cluster / proxy / acl / qps / mirror / pitr / rdb / migration / ha）
PATH="$HOME/go/bin:$PATH" python3 scripts/validation/suite/run_suite.py --skip browser --skip benchmark

# Phase 2：FE 远端直连（服务器监听 0.0.0.0:8080/18080，本机 Playwright 直连 EIP）
CODIS_CLUSTER=<cluster.remote.json> npx playwright test --reporter=list,json

# Phase 3：linux/amd64 完整发布产物目录核对（第一轮构建产物验证）
make build-platform-artifact && ls -la bin/linux-amd64/
```

---

## 3. A0–A8 逐项结果

### 3.1 `scripts/validation/valkey/run_valkey_engine.py`（10/10 passed，11.7s）

证据：`round4/suite/valkey-20261204T152914Z.json`（本地证据，位于 `.runtime/codis-val-1204/`）。

| 验收项 | Case ID | 结果 | 关键实测数据 |
| --- | --- | --- | --- |
| **A0** 构建与配置 | `valkey-a0-config-and-guards` | **通过** | `server_name=valkey`、`valkey_version=9.2.1`；6 项 `codis-*` 默认值正确；`codis-enabled` immutable 拒绝；`CONFIG SET codis-rdb-export-rate-limit 1mb` + `CONFIG REWRITE` 重启后回读 `1048576`；`cluster-enabled` / 无 auth 导出 / `forkless-infrastructure-enabled` 三项启动互斥守卫均 exit 1 并匹配预期文案 |
| **A1** slot 哈希与 tag 索引 | `valkey-a1-slot-hash-and-tagindex` | **通过** | 1000 个混合 key（plain / `{tag}` / 空 `{}` / 多 `{}` / 未闭合 / 中文与 emoji / 512B 长 key）`SLOTSHASHKEY` 与 CRC32 对拍 `mismatches=0`；`SELECT 15` 下 `SLOTSINFO`/`SLOTSSCAN`/`SLOTSCHECK` 通过；`SWAPDB` 后 `db0 OK keys=40 tagged=40 slots_used=5`、`db15 OK keys=250 tagged=200 slots_used=70`；`DEBUG RELOAD` 与 `FLUSHDB ASYNC` 后断言均通过 |
| **A1** 全量同步 tempDb 交换 | `valkey-a1-replication-swapdb` | **通过** | `repl-diskless-load swapdb` 全量同步后副本 `DBSIZE=700`、旧 key 清除、`DEBUG CODIS-TAGINDEX-ASSERT` 返回 `OK keys=700 tagged=600 slots_used=160`、`SLOTSCHECK` OK |
| **A2** 同步迁移与 wrapper | `valkey-a2-sync-migration-wrapper` | **通过** | 目标无认证 / `databases 1` 切库失败均不删源；`SLOTSMGRTONE` / `TAGONE` / `SLOT` (`[1,0]`) / `TAGSLOT` (`[2,0]`) 通过；`SLOTSMGRT-EXEC-WRAPPER` status `-1` / `0` / `2` 符合契约 |
| **A3** 异步迁移与围栏 | `valkey-a3-async-migration-fence` | **通过** | `ONE-ASYNC`（4 key）、`TAGSLOT-ASYNC`（`[3,0]`）、`-DUMP`（2 条离线报文且不删源）通过；key-aware 围栏实测 `migrating=1` / `same_tag=1` / `unrelated=2`；目标中途 `SIGKILL` 触发 `interrupted: connection closed`，60/60 源 key 全部保留 |
| **A4** `SLOTSRESTORE` 与 TTL | `valkey-a4-slotsrestore-types-ttl` | **通过** | 7 种对象类型（string / list / hash+`HPEXPIRE` / set / 220 成员 `btree` zset / `PHSET` Path Hash / 带 TTL）批量恢复全部一致；重复 key 后项覆盖前项并清 TTL；损坏 payload 报 `dump payload version or checksum are wrong` 且服务存活；AOF 重放前后 `PEXPIRETIME` 严格一致（`1796398410701` → `1796398410701`） |
| **A5** RDB 导出与混合 v81 分析 | `valkey-a5-mixed-rdb-export-parse` | **通过** | 文件头 `VALKEY081`；403 / 404 / 200 正确；1,577,605 字节与 `BGSAVE` 文件 sha256 一致且通过 `valkey-check-rdb`；限速 `788802 B/s` 下耗时由 `0.007s` 节流至 `2.026s`；经 dashboard 上传分析混合 v81 样本（含 HFE / `btree` zset / Path Hash / stream）`objects_read=14 == expected_keys=14` |
| **A6** IO 线程共存（功能版） | `valkey-a6-iothreads-coexistence` | **通过（不含 30 分钟压测）** | `io-threads 4` + `io-threads-always-active yes` 下 `io_threads_active=1`（`io_threaded_reads_processed=66`、`io_threaded_writes_processed=77`），并发运行 HTTP RDB 导出 + RESP 读写 + 400 key 异步迁移 + 20 条 PubSub 收发，0 错、`SLOTSCHECK` OK |
| **A7** Proxy Valkey 9.2 命令 | `valkey-a7-proxy-valkey-commands` | **通过** | 经 `codis-proxy` 验证全部 14 条 Valkey 新命令（`INCREX`/`DELIFEQ` 与 12 条 Path Hash）落点正确；slot 187 由 group 1 迁往 group 2 并迁回后回读一致；`MSETEX` 显式返回 `handle request, command 'MSETEX' is not allowed` 且连接不中断 |
| **A8** 节点准入与版本展示 | `valkey-a8-node-admission` | **通过** | 裸 Valkey（`codis-enabled no`）`--group-add` 被 dashboard 拒绝（`does not support SLOTSINFO: ERR codis mode is disabled`）且未进入拓扑；topom stats 对 4 台 server 均返回 `valkey_version=9.2.1` |

### 3.2 整体集群回归与 Go 组件集成（A8 补充）

证据：`round4/suite/suite-20261204T152914Z.md` 与 `round2/browser/results.json`（均在 `.runtime/codis-val-1204/`）。

| 模块 / 步骤 | 结果 | 关键摘要 |
| --- | --- | --- |
| `build`（`build/run_build_contract.py`） | **passed**（7/0/0/1） | `make build-all`（jemalloc-5.3.0）、9 项二进制版本、默认配置逐行一致、旧 coordinator 选项拒绝、`build-no-redis-platform` 通过 |
| `gate`（`redis8/run_functional_gate.py --gate valkey`） | **failed**（2/1/0/2） | `gate-artifacts`、`e2e-local`（semi-async + sync 均通过）；`tcl-codis` 预期跳过；`make gotest` 失败于既有 Linux flaky `TestACLDBUnboundUserSelectTakesEffect`（纯 HEAD 与修复树各跑 10 次均 7 过 3 败，非本次回归） |
| `security`（`security/run_dependency_audit.py`） | **passed**（6/0/0/0） | `govulncheck`、`go build`/`test`、`npm audit`（官方源）、Redis 3 移除、Valkey 9.2.1 断言通过 |
| `cluster`（`cluster/run_cluster_functions.py`） | **passed**（8/0/0/0） | 拓扑、路由、单 slot 与 32-slot 带负载迁移、rebalance、在线注册全绿，耗时 9.5s，0 崩溃 |
| `proxy`（`proxy/run_proxy_functions.py`） | **passed**（7/0/0/0） | `CLUSTER NODES` / `CLIENT LIST` / Stream / 热 key 广播失效 / AUTH 防暴破全绿 |
| `acl` / `qps` / `rdb` / `migration` / `ha` | **全 passed** | `acl` 18/18、`qps` 11/11、`rdb` 7/7（`VALKEY081`）、`migration` 8/8（standalone/cluster/codis × scan/rdb/sync）、`ha` 4/4（SIGKILL master 自动提升与恢复） |
| `pitr`（`pitr/run_pitr.py`） | **11/0/0/1**（S17 固定 skip） | `valkey-check-aof` 真机截断恢复、并发锁、cancel 与 xauth 守卫通过 |
| FE 远端浏览器直连（Round 2，已含全部产品修复） | **10 passed / 4 skipped** | 本地 Playwright 直连 `EIP:8080/18080`，0 failed / 0 flaky；`fe-remote-stats.txt` 确认 4 台 server 显示 `server_name=valkey valkey=9.2.1` |
| `linux/amd64` 发布目录（`make build-platform-artifact`） | **passed**（第一轮留证） | `bin/linux-amd64/` 12 个可执行文件 + 4 份配置 + `assets/` 齐全（`phase3-artifact.txt`；基于第一轮构建树验证目录结构） |

---

## 4. 真机发现并修复的产品缺陷

本轮 Linux 真机验证暴露出两处真实的运行期缺陷，均已在同轮修复并通过后续三轮 Linux 真机复测确认闭环：

1. **`extern/valkey-9.2.1/src/slots_async.c`（`slotsmgrtAsyncDeleteSourceKeys`）**：`slotsmgrtAsyncReadHandler()` 从事件循环直接调用 `slotsmgrtAsyncComplete()` → `alsoPropagate(DEL)`，不在 `call()` 内执行，导致 `server.also_propagate.numops` 残留非 0，随后在 `handleClientsBlockedOnKeys()`（`blocked.c:431`）触发 `serverAssert(server.also_propagate.numops == 0)` 崩溃。按上游 `cluster_migrateslots.c:1051-1054` 模式包裹 `enterExecutionUnit(1, 0)` / `exitExecutionUnit()` + `postExecutionUnitOperations()` 立即刷出传播队列后，第 2–4 轮全部集群日志中 `ASSERTION FAILED` / `BUG REPORT` 计数为 **0**，`cluster` 耗时由 723s（崩溃超时）恢复至 8.5–9.5s 全绿。
2. **`pkg/proxy/mapper.go`（`opTable` 缺 `HELLO`）**：`redis-py 8.x` 等现代 SDK 建连默认发送 `HELLO 3`；原先 proxy 未注册 `HELLO`，按未知命令透传到后端 Valkey 并把共享后端连接切换为 RESP3，触发 `bad resp type <unknown-0x25>` 与 `backend conn reset`。加入 `{"HELLO", FlagNotAllow}` 并补充 `TestHelloRejected` 单测后，客户端优雅回退 RESP2，不再污染后端连接。

---

## 5. 遗留项与明确未覆盖

- **性能基线与 A6 30 分钟长稳压测**：本次按要求未执行（`perf/run_benchmark.py` 跳过、A6 仅验证 `io-threads 4` 功能并发共存）。
- **既有 Linux flaky 单测**：`pkg/proxy` `TestACLDBUnboundUserSelectTakesEffect` 在 Linux 上纯 HEAD 与修复树均呈 7/10 通过率，建议单开 issue 修复测试状态残留。
- **单机与架构边界**：本次仅在单机 `linux/amd64` 上验证；`linux/arm64` 交叉/原生发布构建、多机跨网段迁移以及 RedisShake 的 sentinel/cluster 读取器、`PreferReplica`、diskless EOF 帧未在真机覆盖。
- **2026-12-12 补记**　Redis 8 源码与构建入口已移除，当前功能验证入口为 `scripts/validation/valkey/run_functional_gate.py`。上表沿用 ENV-03 执行时的脚本名与结果。
