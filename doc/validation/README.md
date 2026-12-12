# 真机验证进度索引

本目录记录 Codis 各能力在**真机**上的验证进度。本文只是索引：状态在这里汇总，每个能力的环境、步骤、结果与证据单独开文档放在本目录，不写进这里。

新建或复用真机前，按[真机验证部署契约](deployment_contract_zh.md)选择单机或三机，核对主机角色、端口和部署验收项。

## 口径

- **真机**指 Linux 真实部署环境（云 ECS 或等价的物理机/虚拟机），不是 macOS 本机。macOS 上的单测、`make gotest`、`scripts/redis8_local_validation.py` e2e、Playwright headless 都只算本地回归，不计入真机验证。
- 真机结论只对**执行时的 HEAD** 负责。之后新增的提交不继承旧结论：改动到已通过能力的代码时，状态回到"待确认"，或在备注里注明"基于 HEAD xxx 验证"。
- 真机报告、日志和截图保存在本地 `.runtime/`（`.gitignore` 忽略，不入库）；入库的只有本目录的文档。引用 `.runtime/` 路径时注明是本地证据。脚本默认把工作目录与 evidence JSON 放在 `.runtime/realmachine/` 下：集群工作目录是 `<run-id>/`，evidence 是 `<脚本名>-<run-id>.json`（gate 类为 `redis8-gate-` / `security-audit-`）。
- 环境销毁后不可复现，所以每次真机验证都必须在详细文档里写清环境字段（参见 `../redis8_validation_zh.md` 的"必须记录的环境字段"）。

## 状态定义

| 状态 | 含义 |
| --- | --- |
| 未验证 | 明确没有在真机上跑过，或只有本地回归 |
| 部分通过 | 真机上跑过主要路径，但有未闭环项、跳过项或未覆盖的场景 |
| 已通过 | 真机上验证通过，遗留项已闭环或有明确记录的接受理由 |
| 待确认 | 本索引没有记录，需负责人确认后填写 |

## 真机环境记录

| 编号 | 日期 | 环境 | 执行时 HEAD | 状态 | 说明 |
| --- | --- | --- | --- | --- | --- |
| ENV-01 | 2026-11-21 | 华为云 cn-east-3：ECS-A（4C/8G）/ ECS-B（2C/4G），Ubuntu 22.04 x86_64，Go 1.27.4，Redis 8.6.3 | `c99592b1` | 已销毁 | filesystem coordinator。A：dashboard 18080、fe 8080、group1 master 6379、group2 replica 6382、group3 6383；B：proxy 19000/19001、group2 master 6380、group1 replica 6381。未跑性能、codis-ha。详见本地 `.runtime/state.md` 与各 `REPORT.md` |
| ENV-02 | 2026-11-28 | 华为云 cn-east-3a：3 台 ECS `c7.xlarge.2`（4C/8G），Ubuntu 22.04.5 x86_64（kernel 5.15.0-186），Go 1.27.4（host1 Linux 原生 `make`），etcd 3.7.4 官方 release 包三成员（HTTP + `--auth-token simple` + RBAC），Redis 8.6.3 | `3a5890d4` + 未提交工作树 | 保留（未销毁；Codis 组件已停，etcd 三成员运行） | etcd coordinator 新线。host1：dashboard 18080；host2/host3：codis-server 6379（slots 0–511 / 512–1023）+ codis-proxy 19000/11080（`etcd_register_online=true`、`cluster_nodes_compat=all`）。A6 四场景结果见 [etcd_3_7_coordinator_a6_zh.md](etcd_3_7_coordinator_a6_zh.md)；证据在本地 `.runtime/codis-a6/a6/`（`report.md` + `ev/`） |
| ENV-03 | 2026-12-04 | 华为云 cn-east-3a：`s7.xlarge.2`（4C/8G，Intel Xeon Platinum 8378C），Ubuntu 22.04.5 x86_64（kernel `5.15.0-186-generic`），Go 1.27.4，gcc 11.4.0，Python 3.10.12，`redis-py 8.1.0`，etcd 3.7.4，Valkey 9.2.1（`jemalloc-5.3.0`） | `c667a504` + 修复与脚本工作树 | **已销毁** | Valkey 9.2.1 引擎切换 + Proxy 命令镜像一期全量功能验证（4 轮收敛，不含性能测试）。单机套件 105 passed / 1 failed（既有 Linux flaky `TestACLDBUnboundUserSelectTakesEffect`）/ 4 skipped，本地 Playwright 远端直连 10 passed / 4 `@serverOnly` skipped。执行时含两处未提交产品修复（`extern/valkey-9.2.1/src/slots_async.c`、`pkg/proxy/mapper.go`），入库后须回填实际 commit。3 台 ECS / 卷 / EIP / 带宽 / 安全组 / 密钥对已全部核销，本地留证 `.runtime/codis-val-1204/RELEASED.md` 与 `released/realmachine/`（187 个文件）。详见 [valkey9_codis_server_zh.md](valkey9_codis_server_zh.md)、[proxy_mirror_zh.md](proxy_mirror_zh.md) 与 [functional_regression_zh.md](functional_regression_zh.md#67-linux-2026-12-04-env-03valkey-921--proxy-命令镜像一期全量回归4-轮收敛) |

## 进度总表

按能力域排列。"详细文档"为空表示还没开，后续按 [详细文档约定](#详细文档约定) 补齐。

### 近期专项能力（ENV-03 验证闭环）

| 能力 | 范围 | 状态 | 已有覆盖 | 未覆盖 | 详细文档 |
| --- | --- | --- | --- | --- | --- |
| Go 现代化改造 | `../go_modernization_zh.md` 所述改造（slog、flag、ServeMux、proxy 运行时、CLI 契约、etcd 3.7 单后端） | **已通过（功能，ENV-03）** | Linux 原生 `make build-all`（cgo/jemalloc、工作树零污染）、`build/run_build_contract.py` 7/7、全量功能回归套件 105 passed、FE 远端直连 10/10 | 性能压测；`linux/arm64` 发布构建；`TestACLDBUnboundUserSelectTakesEffect` 既有 Linux flaky | [functional_regression_zh.md](functional_regression_zh.md#67-linux-2026-12-04-env-03valkey-921--proxy-命令镜像一期全量回归4-轮收敛) |
| 数据迁移控制台 | `pkg/shake`、`pkg/migration`、topom 任务管理与 HTTP API、FE 数据迁移页 | **已通过（ENV-03）** | Linux 真机 Valkey 9.2.1 下 `migration/run_migration.py` 8/8 通过（standalone / cluster / codis × scan / rdb / sync、生命周期与并发上限 2）；FE 迁移页远端冒烟通过 | 当前版本的确认位置、清库预检、跨引擎转换及脚本新断言待复跑。大数据量长时迁移、增量同步断连恢复；shake sentinel/cluster 读取器、`PreferReplica`、diskless EOF 帧 | [valkey9_codis_server_zh.md](valkey9_codis_server_zh.md) |
| Proxy 命令镜像（Mirror）一期 | `pkg/proxy/mirror.go` 与接线、`mirror_*` 静态配置与统计 | **已通过（功能，ENV-03）** | Linux 真机 `scripts/validation/mirror/run_mirror.py` 6/6 全过：自回环拒绝与脱敏、DB 0/2 零丢失写入基线（243 命令、`dropped=0`/`lost=0`）与 `ResetStats`、过滤/触发模式与热 key 缓存、`SIGKILL`/`SIGSTOP` 故障隔离与恢复、`codis_acl_enabled` 下 `NOPERM` 不镜像与 `ForcedDB` 路由 | 主路径 P50/P99 对照及跨机抖动。本次镜像修订及 Proxy→Proxy 多 DB 已在本地 macOS 验证，Linux 真机待复验。二期动态开关 | [proxy_mirror_zh.md](proxy_mirror_zh.md) |

### ENV-01 历史结果（`c99592b1`）

表中状态来自 ENV-01（Redis 8.6.3 时代），仅作历史记录。其中 ACL / QPS / PITR / RDB / FE / 构建等入口已在 ENV-03（Valkey 9.2.1）重新验证，以「近期专项能力」「其他能力项」与「Valkey 9.2 codis-server 引擎切换」三张表为准。

| 能力 | 状态 | 结果摘要 | 遗留 / 未覆盖 | 详细文档 |
| --- | --- | --- | --- | --- |
| Redis 8 内核接入（codis 模式、slot、同步/异步迁移、slotsrestore） | 已通过（功能） | `make gotest`、4 组 Tcl、e2e semi-async / sync、跨版本 Redis 3→8 成功 / 8→3 可观测失败（源 key 保留）、fork/RDB、复制断连恢复均 PASS；干净 Linux 树 `make build-all`（cgo）PASS，cgo proxy 实际运行 | 性能基线 SKIPPED；跨版本只有单向成功 | gate 见 `../redis8_validation_zh.md`；真机记录待开 |
| Redis 8 RDB HTTP 导出 + 限速 | 已通过 | Tcl `codis_rdb_export` 13 项 PASS；dashboard remote fetch PASS | 当前 dashboard HTTP 拉取入口待复验 | — |
| RDB Analysis（本地 / 远程拉取 / upload / codis-admin） | 已通过 | fork `third_party/rdb` 修复 RDB v13 解析后 PASS；stream / IDMP 元素计数正确 | 当前 CLI、管理 HTTP 和任务生命周期待复验 | — |
| Codis ACL | 已通过 | API + 两 proxy 实测：多账号、db 绑定、管理命令拒绝、revision 切换、`--acl-sync`；Playwright 新增/删除用户 | 浏览器只覆盖部分交互；当前 CLI、管理 HTTP 和 proxy 认证路径待复验 | — |
| Proxy QPS 限流 | 已通过 | 两 proxy 各 5/20 accepted、reinit 重放、负值拒绝；Playwright 0→3→0 | 未测被拒请求的后端 commandstats delta；当前管理 HTTP 与 proxy 运行时路径待复验 | — |
| PITR 数据闪回 | 部分通过 | happy path、并发锁、cancel-before、systemd `Restart=on-failure` 均 PASS；Playwright 成功 / 非法 ts / 副本失败 / 详情 / 删除 | `stepResync` 尚需核对复制结果；truncate 中 cancel 的终态为 `failed`（S17 未闭环）；当前 CLI 和管理 HTTP 待复验 | — |
| Redis 3 移除 + 依赖安全扫描回归 | 已通过 | govulncheck 无漏洞；go build / test PASS；npm audit 2→1 | AngularJS 1.8.3 high 为已知残留 | — |
| FE 控制台重设计（浏览器冒烟） | 已通过 | Playwright headless：总览 / 安全与限流 / RDB / PITR 四页加载无 console error；HTML 错误页渲染问题已修复 | 当前 FE 反向代理待复验；数据迁移页为后加，未覆盖 | — |

### A6 真机结果（2026-11-28，ENV-02）

| 能力 | 范围 | 状态 | 结果摘要 | 遗留 / 未覆盖 | 详细文档 |
| --- | --- | --- | --- | --- | --- |
| etcd 3.7 coordinator（新线单后端） | A6：三成员 etcd 3.7.4 Linux 真机（leader 切换、隔离一成员的 peer 流量、失去/恢复多数派、正常退出） | **已通过（2026-11-28 签收）** | S-A leader 切换：新 leader 2ms（leadership transfer）、端到端 9.18s，锁/在线记录不变；S-B 隔离单成员（仅 peer 2380 隔离 108s）：2/3 保持 leader、负载 0 失败、在线记录 TTL 27/28s 不丢、0.1s 归队、约 1.6min 追平；S-C 失去/恢复多数派：`--show-lock` 5011ms/848ms 报错不挂死、`--create-group` 5013ms `store: load slots failed`（加载 slots 失败、组未创建，符合预期）、恢复 19.2s、锁 owner/create_revision 不变、在线记录误删 0；S-D 正常退出：在线记录 ~0.2s 消失、锁 76ms 释放。S-A/B/C 故障窗口负载 0 失败，S-D 的 40 条/台 `Connection refused` 为主动停机后的负载计数 | 无阻塞项：启动期建连/鉴权失败（抢锁事务发出前）的非零退出由进程管理器退避重启、全隔离变体下 lease 按 TTL 过期并自动重注册，均已按契约 v1.3 裁决为预期；无仓库内真机脚本 | [etcd_3_7_coordinator_a6_zh.md](etcd_3_7_coordinator_a6_zh.md) |

### 其他能力项与遗留未验证项

| 能力 | 状态 | 备注 | 详细文档 |
| --- | --- | --- | --- |
| Consul coordinator（旧线 ≤ `c635ade0…`） | 已移除（旧线待确认） | ENV-01 用的是 filesystem；该后端已在新线移除 | — |
| ZooKeeper coordinator（旧线 ≤ `c635ade0…`，go-zookeeper SDK 迁移） | 已移除（旧线待确认） | 同上 | — |
| 热 key 缓存 + 跨 proxy 广播失效 | **已通过（ENV-03）** | `proxy/run_proxy_functions.py`（Valkey 9.2.1）通过 | [functional_regression_zh.md](functional_regression_zh.md#67-linux-2026-12-04-env-03valkey-921--proxy-命令镜像一期全量回归4-轮收敛) |
| CLUSTER NODES 兼容 | **已通过（ENV-03）** | `proxy/run_proxy_functions.py`（all / self / disabled）与 `cluster/run_cluster_functions.py` 通过 | 同上 |
| Stream 命令路由 | **已通过（ENV-03）** | `proxy/run_proxy_functions.py`（单 key / 同 tag / 跨 tag CROSSSLOT / BLOCK 拒绝）通过 | 同上 |
| AUTH 防暴力破解 | **已通过（ENV-03）** | `proxy/run_proxy_functions.py`（锁定与到期解锁）通过 | 同上 |
| CLIENT LIST | **已通过（ENV-03）** | `proxy/run_proxy_functions.py` 通过 | 同上 |
| 多平台发布构建 | **部分通过（ENV-03）** | `linux/amd64` `make build-all`、`build-no-redis-platform` 与 `build-platform-artifact`（`bin/linux-amd64/`）PASS；`linux/arm64` 未验证 | [valkey9_codis_server_zh.md](valkey9_codis_server_zh.md) |
| codis-ha | **已通过（ENV-03）** | `ha/run_ha.py` 4/4（SIGKILL Valkey master 自动提升与拓扑恢复）通过 | [functional_regression_zh.md](functional_regression_zh.md#67-linux-2026-12-04-env-03valkey-921--proxy-命令镜像一期全量回归4-轮收敛) |
| 构建与 CLI 契约 | **已通过（ENV-03）** | `build/run_build_contract.py` 7/7：`make build-all`（cgo/jemalloc、工作树零污染）、9 项 `--version`、默认配置逐行一致、旧 coordinator 选项拒绝、`build-no-redis-platform`、`bin/linux-amd64/` 目录 | [valkey9_codis_server_zh.md](valkey9_codis_server_zh.md) |
| 依赖与供应链安全 | **已通过（ENV-03）** | `security/run_dependency_audit.py` 6/6：`govulncheck` / `go build` / `go test` / `npm audit`（官方源）/ Redis 3 移除 / Valkey 9.2.1 断言 | [functional_regression_zh.md](functional_regression_zh.md#67-linux-2026-12-04-env-03valkey-921--proxy-命令镜像一期全量回归4-轮收敛) |
| Codis ACL | **已通过（ENV-03）** | `acl/run_acl.py` 18/18（Valkey 9.2.1 运行时 ACL）；FE 远端直连覆盖新增 / 删除用户 | [functional_regression_zh.md](functional_regression_zh.md#67-linux-2026-12-04-env-03valkey-921--proxy-命令镜像一期全量回归4-轮收敛) |
| Proxy QPS 限流 | **已通过（ENV-03）** | `qps/run_qps_limit.py` 11/11；FE 编辑 0→3→0 | 同上 |
| PITR 数据闪回 | **通过（ENV-03，1 项固定 skip）** | `pitr/run_pitr.py` 11 passed / 1 skipped（`pitr-cancel-in-truncate`，S17 语义未定稿）；`valkey-check-aof` 真机截断 | 同上 |
| RDB Analysis + RDB HTTP 导出 | **已通过（ENV-03）** | `rdb/run_rdb_analysis.py` 7/7：`VALKEY081` 导出、remote fetch、upload、workspace、拒绝类 | 同上 |
| FE 控制台（远端直连） | **已通过（ENV-03）** | 本地 Playwright 直连 `EIP:8080/18080` 10 passed / 4 `@serverOnly` skipped；总览页显示 `server_name=valkey valkey=9.2.1` | 同上 |
| 性能基线 | **未验证** | ENV-01 与 ENV-03 均按要求明确跳过性能测试；现有 Linux 数字只到 Redis 8.6.3（§6.5/§6.6）。采集脚本已就绪：`scripts/validation/perf/run_benchmark.py --extended`（4 个基础 case + 11 个 V0-Pre/V3 扩展 case） | 只差 Linux 真机执行窗口 |

### Valkey 9.2 codis-server 引擎切换（2026-12-04，ENV-03 Linux 真机登记）

引擎与契约见 [valkey_codis_server_zh.md](../valkey_codis_server_zh.md)、[valkey9_codis_server_contract_zh.md](../valkey9_codis_server_contract_zh.md)；实施与偏差见 [valkey9_implementation_record_zh.md](../valkey9_implementation_record_zh.md)；Linux 真机完整记录与证据见 [valkey9_codis_server_zh.md](valkey9_codis_server_zh.md)。

> 2026-12-12 补充的迁移修复及 `valkey-a3-async-retry` 用例尚未在 Linux 真机复验。下表的 ENV-03 结论仅对应 2026-12-04 记录的版本。

| 能力 | 范围 | 状态 | Linux 真机覆盖（ENV-03） | 未覆盖 / 遗留 | 详细文档 |
| --- | --- | --- | --- | --- | --- |
| A0 构建与版本 | `make codis-server`、`--version`、`codis-enabled` 启动、`cluster-enabled` 互斥、`CONFIG GET/SET/REWRITE` | **已通过（ENV-03）** | Linux 原生 `make build-all`（`Valkey server v=9.2.1 malloc=jemalloc-5.3.0`，工作树零污染）、`valkey-a0-config-and-guards` 通过（6 项默认值、immutable 拒绝、`CONFIG REWRITE` 重启重载、3 项互斥守卫） | `BUILD_TLS` 路径 | [valkey9_codis_server_zh.md](valkey9_codis_server_zh.md) |
| A1 slot 模型与 tag 索引 | 1024 slot、`SLOTSHASHKEY` ↔ Go `Hash()`、tag 索引生命周期、`DEBUG CODIS-TAGINDEX-ASSERT` | **已通过（ENV-03）** | `valkey-a1-slot-hash-and-tagindex`（1000 key 对拍 `mismatches=0`、DB 15、`SWAPDB`/`DEBUG RELOAD`/`FLUSHDB ASYNC`）与 `valkey-a1-replication-swapdb`（`repl-diskless-load swapdb` 全量同步后 `OK keys=700 tagged=600`）全部通过 | jemalloc 长时间长稳运行 | 同上 |
| A2 同步迁移 | `SLOTSMGRTSLOT`/`TAGSLOT`/`ONE`/`TAGONE`、`EXEC-WRAPPER` 四种 status | **已通过（ENV-03）** | `valkey-a2-sync-migration-wrapper`（同步迁移全家族、目标 AUTH/SELECT 失败保源、wrapper status -1/0/2）与 `e2e-local` sync 路径通过 | 真机跨机迁移与网络分区 | 同上 |
| A3 异步迁移 | `SLOTSMGRT*-ASYNC` 家族、ACK 流控、`-DUMP`、`FENCE`/`CANCEL`/`STATUS`、IO 线程并存 | **已通过（ENV-03）** | `valkey-a3-async-migration-fence`（全家族、`-DUMP`、key-aware 围栏 `1/1/2`、目标 `SIGKILL` 中断保源 60/60）与 `cluster` 32-slot 带负载迁移全绿；修复 `slots_async.c` 传播队列刷新后 0 崩溃 | 真机跨机长时批次与网络抖动 | 同上 |
| A4 `SLOTSRESTORE` | 7 种类型（含 field TTL / btree zset / Path Hash）、重复 key、绝对 `PEXPIREAT` 传播 | **已通过（ENV-03）** | `valkey-a4-slotsrestore-types-ttl`（7 种类型、重复 key 覆盖清 TTL、损坏 payload 报错存活、AOF 重放前后 `PEXPIRETIME` 差值为 0）通过 | 真机超大 payload、跨机 AOF+副本三方核对 | 同上 |
| A5 RDB 导出与分析 | `VALKEY081` 头、200/403/404/400、限速、dashboard 远程拉取与分析 | **已通过（ENV-03）** | `valkey-a5-mixed-rdb-export-parse`（`VALKEY081`、1.57MB sha256 一致、`valkey-check-rdb`、限速 `0.007s→2.026s`、混合 v81 样本 `objects_read=14`）与 `rdb/run_rdb_analysis.py` 7/7 通过 | 大文件与限速长时稳定性 | 同上 |
| A6 线程与稳定性 | IO 线程实际激活下的导出/迁移/压测共存 | **部分通过（ENV-03）** | `valkey-a6-iothreads-coexistence`：`io-threads 4`、`io_threads_active=1` 下并发 HTTP 导出 + RESP 读写 + 400 key 异步迁移 + PubSub 收发 0 错、`SLOTSCHECK` OK | 30 分钟长稳压测（本轮按要求跳过性能/压测） | 同上 |
| A7 Proxy | 14 条 Valkey 命令路由、`MSETEX` 与 `HELLO` 拒绝 | **已通过（ENV-03）** | `valkey-a7-proxy-valkey-commands`（14 条新命令落点与 slot 迁移回读、`MSETEX` 拒绝）；新增 `HELLO` 拒绝防止新版 SDK 污染 RESP2 后端连接 | `ForwardSync`/`ForwardSemiAsync` 迁移路径单测断言待补 | 同上 |
| A8 Go 组件集成 | 准入、迁移前校验、HA、PITR、ACL、数据迁移控制台、RedisShake | **已通过（功能，ENV-03）** | `valkey-a8-node-admission`（裸 Valkey 准入拒绝、`valkey_version=9.2.1`）、全量套件 `cluster`/`proxy`/`acl`/`qps`/`pitr`(`valkey-check-aof`)/`rdb`/`migration`(scan/rdb/sync)/`ha` 全绿、FE 远端直连 10/10 | shake sentinel/cluster 读取器、`PreferReplica`、diskless EOF 帧；`TestACLDBUnboundUserSelectTakesEffect` 既有 Linux flaky | 同上 |

A0–A8 功能与集成面已在 ENV-03 登记完成（见 [valkey9_codis_server_zh.md](valkey9_codis_server_zh.md)）；A6 30 分钟长稳与性能基线按要求延后，`make codis-server-redis8` 与 `extern/redis-8.6.3/` 是否清理交由负责人确认。

## 全局未覆盖项（截至 ENV-03，2026-12-04）

**结论**：功能面（构建与 CLI、Valkey 引擎 A0–A8、集群拓扑与迁移、Proxy 能力、ACL、QPS、PITR、RDB、数据迁移控制台、codis-ha、FE、etcd 3.7 coordinator）已在 Linux 真机通过（A6 长稳压测除外，见下表）。**尚未验证**的项全部列在下表，每一项都需要单独的验证窗口才能关闭；已通过项见上方的「近期专项能力」「其他能力项」「Valkey 9.2 引擎切换」三张当前状态表。

| 类别 | 未覆盖项 | 现状 / 影响 | 记录位置 |
| --- | --- | --- | --- |
| 性能 | Valkey 9.2.1 吞吐与 P50/P99 基线、阈值判定 | ENV-01/ENV-03 均按要求跳过；现有 Linux 数字只到 Redis 8.6.3。采集脚本已就绪（`scripts/validation/perf/run_benchmark.py --extended`），但尚未在 Linux 真机执行 | 本文件「性能基线」行、[functional_regression_zh.md](functional_regression_zh.md) §6.5/§6.6 |
| 性能 | Mirror 主路径 P50/P99 延迟对比 | 一期功能已验证，延迟影响未测 | [proxy_mirror_zh.md](proxy_mirror_zh.md) §3 |
| 稳定性 | A6 30 分钟长稳压测（`active_io_threads_num > 1`） | 只验证了 `io-threads 4` 下的功能并发共存 | [valkey9_codis_server_zh.md](valkey9_codis_server_zh.md) §5 |
| 平台 | `linux/arm64` 发布构建 / 交叉工具链 | 只在 `linux/amd64` 验证 | 本文件「多平台发布构建」行 |
| 部署 | `ansible/` 角色与 `deploy/` 模板的 Linux 实装、pidfile 命名 | ENV-03 用 `setup_cluster.py` 拉集群，未走部署包装 | [scripts/validation/README.md](../../scripts/validation/README.md)「限制」 |
| 网络 | 多机跨网段布局与跨机迁移 | 三次 ENV 都是单机集群 | [functional_regression_zh.md](functional_regression_zh.md) §6.7 |
| 安全 | TLS：`BUILD_TLS`、proxy TLS、etcd HTTPS/mTLS 的 Linux 行为 | ENV-02 用 HTTP + RBAC；mTLS 只在本地单成员验证 | [etcd_3_7_release_notes_zh.md](../etcd_3_7_release_notes_zh.md) §6 |
| 集成 | RedisShake sentinel/cluster 读取器、`PreferReplica`、diskless EOF 帧 | A8 允许的「部分通过」项 | [capability_boundaries_zh.md](../capability_boundaries_zh.md)「已知缺口」 |
| 集成 | proxy 14 条 Valkey 命令在 `ForwardSync` / `ForwardSemiAsync` 路径的单测断言 | 真机 e2e 已过，迁移路径断言待补 | [valkey9_implementation_record_zh.md](../valkey9_implementation_record_zh.md) 验收表 A7 |
| 功能 | PITR `pitr-cancel-in-truncate`（S17）与 `stepResync` 复制结果核对 | 固定 skip / 未核对 | [pitr_flashback_zh.md](../pitr_flashback_zh.md) |
| 功能 | QPS 被拒请求的后端 `commandstats` delta | 未纳入 `qps/run_qps_limit.py` | [proxy_qps_rate_limit_zh.md](../proxy_qps_rate_limit_zh.md) |
| 功能 | Mirror Proxy→Proxy 目标、跨机抖动、二期动态开关 | 一期只验证同机 standalone 目标 | [proxy_mirror_zh.md](proxy_mirror_zh.md) §3 |
| 功能 | HA 多副本选择策略、dashboard 的 server/proxy 修复路径 | 不在 `ha/run_ha.py` 范围 | [architecture_zh.md](../architecture_zh.md)「真机验证脚本」 |
| 功能 | Valkey sentinel 模式（`config/sentinel.conf`） | 无真机记录；HA 走 codis-ha | — |
| 基线 | `--gate redis8` / `make codis-server-redis8` | ENV-03 未复验；若删除 Redis 8 树则失效 | [redis8_validation_zh.md](../redis8_validation_zh.md) |
| 测试债务 | `TestACLDBUnboundUserSelectTakesEffect` Linux flaky（7/10） | ENV-03 唯一 failed，已确认非本次回归 | [functional_regression_zh.md](functional_regression_zh.md) §6.7 |

**不属于验证缺口的不支持项**：Codis 模式 forkless BGSAVE 在配置层拒绝；`MSETEX` 显式拒绝；Path Hash 的字段级 RDB 分析推迟到 P4（格式消费与 key 计数已覆盖）。

## 脚本索引

各能力的真机验证脚本已入库到 `scripts/validation/`。**整体功能回归**（一次迭代后把集群拉起来、把各功能跑一遍）的方法、模块 ↔ 脚本总表与长期验证记录见[真机整体功能回归手册](functional_regression_zh.md)；本轮验证清单与执行顺序见[真机脚本验证清单](realmachine_checklist_zh.md)；脚本总索引（目录说明、快速开始、能力↔文档↔脚本总表、证据约定、实测与文档差异、限制）见 [scripts/validation/README.md](../../scripts/validation/README.md)。

**10x 性能优化（M1–M4）的真机验证方案与第 1 轮执行记录**见 [performance_10x_zh.md](performance_10x_zh.md)：基线 `21f0b174` 对照待测 `284f016e`，P0–P8 阶段划分、V0-Pre–V8 判据、A/B 交替测量设计、第 1 轮「只记录不修改」纪律、18 项行为变化观察清单、门禁与采集工具现状。

**状态：第 1 轮已部分执行（2026-12-06，ENV-04 候选，2 × 华为云 `ac9.8xlarge.2`，已释放）**——P0/P1/P2 通过，P3 重跑产出可信结论（P4 多键聚合 MGET 2.643x / MSET 1.405x），P4（V2）5 条判据 4 条 MET，P6 的 V4/V5 中途中止、V6–V8 未开始。**全程零产品代码修改**；20 条问题记录（P-01–P-20）见其 §13，其中 6 条需改产品代码、7 条需改压测工具。资源已全部释放，证据拉回本地 `.runtime/`（git 忽略）。

**自研压测工具需求**（`tools/codis-bench` 的前身需求文档，最终以 Go 实现交付）见 [perf_harness_requirements_zh.md](perf_harness_requirements_zh.md)：记录了「每个数字都必须能自证有效」的硬要求、负载真实性/样本有效性/状态确定性/压测端性能四类需求，以及由 `valkey-benchmark` 单热键退化（P-02）引出的验收标准。浏览器用例路径相对 `scripts/validation/`。

状态：**2026-12-04 已在 ENV-03 完成 Linux 真机全量功能脚本回归**（Valkey 9.2.1 + Proxy 命令镜像一期，含新增 `valkey` 10/10 与 `mirror` 6/6，见[手册 6.7 节](functional_regression_zh.md#67-linux-2026-12-04-env-03valkey-921--proxy-命令镜像一期全量回归4-轮收敛)）。

| 能力 | 脚本 | 浏览器用例 | 对应文档 |
| --- | --- | --- | --- |
| 环境搭建 · 采集 · 清理 | `scripts/validation/env/collect_env.py`、`scripts/validation/env/setup_cluster.py`、`scripts/validation/env/teardown_cluster.py` | — | [redis8_validation_zh.md](../redis8_validation_zh.md)（必须记录的环境字段）、本文件（ENV 登记） |
| 构建与 CLI 契约 | `scripts/validation/build/run_build_contract.py` | — | [build_and_release_zh.md](../build_and_release_zh.md) |
| Valkey 9.2 功能 gate（默认） | `scripts/validation/redis8/run_functional_gate.py --gate valkey` | — | [valkey_codis_server_zh.md](../valkey_codis_server_zh.md)、[redis8_validation_zh.md](../redis8_validation_zh.md) |
| Redis 8 功能 gate（遗留基线） | `scripts/validation/redis8/run_functional_gate.py --gate redis8` | — | [redis8_validation_zh.md](../redis8_validation_zh.md) |
| 依赖安全扫描 | `scripts/validation/security/run_dependency_audit.py` | — | [redis8_validation_zh.md](../redis8_validation_zh.md)、[build_and_release_zh.md](../build_and_release_zh.md) |
| Valkey 9.2 引擎专项验收（A0–A8） | `scripts/validation/valkey/run_valkey_engine.py` | — | [valkey_codis_server_zh.md](../valkey_codis_server_zh.md)、[valkey9_codis_server_contract_zh.md](../valkey9_codis_server_contract_zh.md) |
| 集群基础功能（拓扑 / 路由 / 迁移 / rebalance / 在线注册） | `scripts/validation/cluster/run_cluster_functions.py` | — | [architecture_zh.md](../architecture_zh.md)、[tutorial_zh.md](../tutorial_zh.md) |
| Proxy 能力（CLUSTER NODES / CLIENT LIST / Stream / 热 key / AUTH 防暴破） | `scripts/validation/proxy/run_proxy_functions.py` | — | [proxy_protocol_extensions_zh.md](../proxy_protocol_extensions_zh.md)、[proxy_hot_key_cache_zh.md](../proxy_hot_key_cache_zh.md)、[proxy_session_auth_bruteforce_zh.md](../proxy_session_auth_bruteforce_zh.md) |
| Codis ACL | `scripts/validation/acl/run_acl.py` | `browser/tests/acl.spec.js` | [codis_acl_zh.md](../codis_acl_zh.md) |
| Proxy QPS 限流 | `scripts/validation/qps/run_qps_limit.py` | `browser/tests/qps-limit.spec.js` | [proxy_qps_rate_limit_zh.md](../proxy_qps_rate_limit_zh.md) |
| Proxy 命令镜像（Mirror 一期） | `scripts/validation/mirror/run_mirror.py` | — | [proxy_mirror_zh.md](../proxy_mirror_zh.md)、[proxy_mirror_design_zh.md](../proxy_mirror_design_zh.md) |
| PITR | `scripts/validation/pitr/run_pitr.py` | `browser/tests/pitr.spec.js` | [pitr_flashback_zh.md](../pitr_flashback_zh.md) |
| RDB Analysis | `scripts/validation/rdb/run_rdb_analysis.py` | `browser/tests/rdb-analysis.spec.js` | [rdb_analysis_zh.md](../rdb_analysis_zh.md) |
| 数据迁移控制台 | `scripts/validation/migration/run_migration.py` | `browser/tests/migration.spec.js` | [data_migration_zh.md](../data_migration_zh.md) |
| codis-ha | `scripts/validation/ha/run_ha.py` | — | [tutorial_zh.md](../tutorial_zh.md)（HA）、[architecture_zh.md](../architecture_zh.md) |
| 性能基线（只记录不判阈值） | `scripts/validation/perf/run_benchmark.py`（默认 4 case；`--extended` 追加多分片 / 单·多 Proxy / pprof / 100-key / QPS·ACL·HotKeyCache·Mirror 场景矩阵） | — | [benchmark.md](../benchmark.md)、[performance_10x_zh.md](performance_10x_zh.md) |
| FE 浏览器冒烟 | —（环境由 `scripts/validation/env/setup_cluster.py --fe` 提供） | `browser/tests/fe-smoke.spec.js`（5 页） | [../../cmd/fe/assets/README.md](../../cmd/fe/assets/README.md) |
| 一键套件（编排上述步骤） | `scripts/validation/suite/run_suite.py` | 经 `--with-browser` 触发 | [functional_regression_zh.md](functional_regression_zh.md) |

仍无脚本：旧线（≤ `c635ade0…`）Consul/ZooKeeper coordinator、多机部署、etcd 3.7 coordinator 的模块级故障注入（A6 只有 Go 集成测试入口 `CODIS_ETCD_SERVER_BINARY` 与临时脚本，不是真机脚本）。

## 详细文档约定

- 放在本目录，命名 `<topic>_zh.md`，例如 `data_migration_zh.md`、`go_modernization_zh.md`；一个能力一份，多次验证在同一份里按日期追加章节。
- 至少包含：环境字段（机器规格、OS、Go / Redis 版本、coordinator 类型、部署布局）、执行时 HEAD、场景与命令、结果、证据路径、遗留项。
- 必须列出本次使用的脚本路径（相对仓库根，例如 `scripts/validation/acl/run_acl.py`）与 evidence JSON 路径；脚本实测行为与文档描述不一致时，在详细文档写明实测值。
- 结论要区分"通过 / 可观测失败 / 未执行"；未执行就是未验证，不能用本地结果补位。
- 开好后在上面总表对应行填上链接。

## 维护流程

1. 用 `python3 scripts/validation/env/collect_env.py` 采集环境字段、用 `python3 scripts/validation/env/setup_cluster.py` 拉起验证集群；登记 ENV-xx 时引用 `env-<run-id>.json`（必要时同时引用 `cluster.json`）。
2. 逐能力运行 `scripts/validation/<能力>/run_*.py`（需要 FE 交互时另跑 `scripts/validation/browser/` 用例），把 evidence 路径与 case 状态写进详细文档，并更新总表的状态、结果摘要和遗留项。
3. 用 `python3 scripts/validation/env/teardown_cluster.py --cluster <cluster.json>` 产出 `cleanup.json` 后更新 ENV 状态，并确认 `.runtime/` 里保留的报告和日志可被详细文档引用。
