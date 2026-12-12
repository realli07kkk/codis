# 数据集成控制台 / 数据迁移

Codis Dashboard 提供“数据集成控制台”：在 codis-fe 的 `数据集成 / 数据迁移` 页面创建、查看、停止、删除数据迁移任务，在单机版 Redis（standalone，含主从）、集群版 Redis（Redis Cluster）和 Codis 集群之间迁移数据。每个任务由 dashboard 拉起一个 `codis-shake` 子进程执行，内核是内嵌的 RedisShake v4.8.0（见 [pkg/shake/README.md](../pkg/shake/README.md)）；Codis 不作为 Redis Cluster 参与自动发现，而是由 dashboard 在**创建任务时**从 topom 快照导出 Group Master + 1024 slot 归属的静态分片拓扑。

## 概述

| 项 | 内容 |
| --- | --- |
| 入口 | codis-fe 的 `数据集成 / 数据迁移` 页面；HTTP API `/api/topom/data-migration/*`。本功能没有 `codis-admin` 子命令 |
| 源 / 目标 | `standalone`（单机或主从）、`cluster`（Redis Cluster，`CLUSTER NODES` 自动发现）、`codis`（当前集群自动拓扑，或手动填写分片） |
| 模式 | `sync` 全量 RDB + 增量 AOF，持续运行到手动停止；`scan` SCAN + DUMP/RESTORE 一次性；`rdb` 仅 RDB 一次性 |
| 执行器 | 每个任务一个 `codis-shake` 子进程，dashboard 只做任务管理、进程监管、状态采集和日志读取 |
| 状态存储 | Dashboard 本地 workspace 按 product 隔离，保存 `jobs/<id>/` 与脱敏的 `jobs.json` |
| 不提供 | 断点续传、任务编排/依赖、跨 dashboard 分布式调度、数据校验、自动切换编排 |

- 支持 Codis 与 Redis 之间的迁入、迁出，以及 Codis ↔ Codis（另一个 Codis 集群以手动填写分片的方式接入）。
- 表单默认屏蔽源端 `FLUSHALL` 和 `FLUSHDB`。通过 API 创建的任务同样受 worker 的危险命令检查约束。默认 `rewrite` 会覆盖同名 key。
- 迁移期间保持拓扑稳定。Dashboard 会检查当前 product 的槽表和主节点，发现变化时终止任务。手工拓扑和外部 Cluster 需要单独监控。

### 升级和开跑前检查

1. 同步更新 Dashboard、FE 和 `codis-shake`。旧版 RDB worker 缺少完成标记，新版 Dashboard 无法据此判定成功。升级前先结束任务，保留旧目录。重建任务会重新全量读取。
2. 优先用隔离的空目标。源、目标都要允许 `PING` 和 `INFO`。按模式开放复制或扫描命令，涉及多 DB 时还需 `SELECT`。worker 在连接后检查实例身份、引擎、源端已有的非零 DB 和目标切库能力，连接预检失败会留下失败任务。
3. 未选择清库的 `sync` 在启动时扫描目标，按 DB 和前缀对源端批量执行 `EXISTS`。需要目标 `SCAN`、源端 `EXISTS` 权限，大目标会延长 `starting`。发现额外 key 时保留原数据并记录 `extra_keys`，任务不会显示已追平。该检查仅在启动时执行一次，写入或过期与扫描并发时结果可能变化。
4. 选中 `empty_db_before_sync` 会先在本地暂存各源分片的全量结果，校验后对所有目标分片执行 **FLUSHALL**，包括过滤范围之外的 DB 和 key。Redis 7+ 和 Valkey 还需要目标账号的 `ACL DRYRUN` 权限，用于检查清库和暂存写入。旧引擎不支持时记录告警。预留全量暂存、RDB 及增量积压的磁盘空间。清库后如发生断网、权限变更或写入失败，需从备份恢复。

## 架构与进程模型

```mermaid
flowchart LR
  FE[codis-fe 数据迁移页] -->|xauth + JSON| API[dashboard /api/topom/data-migration/*]
  API --> M[DataMigrationManager]
  M -->|写 spec.json / 起进程| W[codis-shake worker]
  W -->|PSYNC / SCAN| S[源 Redis / Codis Server]
  W -->|RESTORE / 写命令| T[目标 Redis / Codis Server]
  M -->|GET http://127.0.0.1:port/ 轮询| W
  M -->|读取任务日志| L[jobs/ID/shake.log]
```

- Dashboard 的 `DataMigrationManager` 管理并发、进程、状态和日志。每个任务的路径以所属 product 的目录为根。关闭 Dashboard 会停止所有 worker。
- worker 侧：`codis-shake --spec <job>/spec.json`，工作目录为任务目录；spec 里携带 `status_port` 和 dashboard 的 `parent_pid`。worker 通过 loopback `status_port` 暴露 RedisShake 原生状态 JSON，dashboard 直接 `GET http://127.0.0.1:<status_port>/`（没有 `/api` 前缀，接口无鉴权，仅本机可访问）。
- 创建流程：校验功能开关、worker、并发上限和请求，解析拓扑并选择状态端口，再在任务目录写入 `spec.json`、打开 `console.log` 并启动 worker。写 spec、打开日志或启动进程出错时返回错误，并尝试清理任务目录。worker 启动后任务进入 `starting`，dashboard 尝试保存 `jobs.json`，随后每秒轮询状态端口，首次成功后进入 `running`。
- 停止语义：
  - API `stop` 发 SIGTERM。`sync` 先记录各源分片的复制历史标识与 `cutover_offset`，使用 `prefer_replica` 时从原主节点采样。最多用 12 秒等待目标确认这些位置，再结束读取并排空 writer。全量未确认、复制历史变化或超时均返回非零。`scan` / `rdb` 中途取消也返回非零。Dashboard 等 15 秒后可发 SIGKILL，再等最多 5 秒，仍未收到退出通知时接口返回错误。对终态任务调用 `stop` 没有副作用。
  - dashboard 关闭（`Topom.Close` → `DataMigrationManager.Close`）：对非终态任务打 shutdown 标记后**并行**向所有 worker 发 SIGTERM，宽限只有 5 秒，超时 SIGKILL 后再等最多 5 秒；所有 worker 同时停止，因此总耗时最多约 10 秒，与任务数无关（不是“任务数 × 5 秒”），终态记为 `failed`（见“终态判定”）。
  - API stop 路径下，超过宽限期被 SIGKILL 的任务仍记为 `stopped`，`error` 写明 `worker stopped with exit code -1`。
- 孤儿保护：worker 每 5 秒检查一次 `parent_pid`。检测到 dashboard 退出后，worker 发起取消并按优雅停止流程排空已入队写入。
- 为什么不在 dashboard 进程内直接调用 RedisShake：RedisShake 是“一个进程一个任务”的模型，全局 `config.Opt` / status 状态、任何致命错误 `log.Panicf → os.Exit(1)`、`ChdirAndAcquireFileLock` 切换工作目录并用 `pid.lockfile` 加锁、scan_reader 持有每分片有界的 dump 队列（默认 65536 key），都不适合共享 dashboard 进程。

任务目录以 `<data_migration_workspace>/products/p-<产品名 UTF-8 字节的小写十六进制>/` 为根。例如 `demo` 使用 `products/p-64656d6f/`。下表为相对路径。

旧版根目录下的历史不含可靠的 product 归属，升级时不自动读取或删除。恢复旧历史前停掉 Dashboard，备份并确认每条记录归属，将对应的 `jobs/<id>/` 与筛选后的 `jobs.json` 一起复制到相应产品目录。已有历史时按 id 合并，保留现有记录。重启后 Dashboard 会基于产品目录重算路径。

| 路径 | 内容 | 权限 |
| --- | --- | --- |
| `jobs/<id>/` | 任务目录（`jobs/` 与 workspace 根目录同样由 dashboard 创建） | 0700 |
| `jobs/<id>/spec.json` | 本次迁移的完整 spec，含明文用户名/密码 | 0600 |
| `jobs/<id>/console.log` | worker 进程 stdout/stderr（含 `log.Panicf` 的栈） | 0600 |
| `jobs/<id>/shake.log` | 每 64 MiB 轮转，最多保留 3 份历史文件，最长保留 7 天。`console.log` 单独保存 | 0600 |
| `jobs/<id>/pid.lockfile` | worker 的单实例文件锁 | 0600 |
| `jobs/<id>/status.json` | worker 正常收尾时原子写入的最终状态。一次性任务需有完整结束记录 | 0600 |
| `jobs.json` | 脱敏任务快照（源/目标只保留 `has_password` 标记，不含明文密码），供 dashboard 重启后恢复历史 | 0600 |

新建目录使用 0700，已存在的目录不自动改权限。Dashboard 在 worker 退出后清理本次任务的 `reader_*` 临时目录。进程崩溃或文件系统错误可能留下数据，需要检查。磁盘可用空间低于 1 GiB 时 Dashboard 发出告警。

`spec.json` 是 `pkg/migration.Spec` 的 JSON：`id`、`name`、`mode`、`source` / `target`（内部 `kind` 为 `standalone` / `cluster` / `static`，含地址、凭据、`shards` 与 slot 区间）、`filter`、`advanced` 和 `parent_pid`；API 层的 `kind = codis` 在 spec 里落成 `static`（显式分片列表）。`advanced` 含 `restore_behavior`、`target_redis_max_qps`、`pipeline_count_limit`、`empty_db_before_sync`、`status_port`、`log_level = info`，以及读取/写入调优字段 `scan_count`、`scan_dump_parallel`、`scan_queue_size`、`writer_parallel`、`stream_rdb`、`redis_client_buffer_size`（其中 `redis_client_buffer_size` 不在 dashboard 创建请求里，dashboard 生成的 spec 不会设置它；见下文“配置项”与“读写端调优与保序”）。

## 支持矩阵

下表列出可选择的端点和模式。具体对象兼容性、DB 数量、权限和拓扑还需满足下方限制。

| 源 \ 目标 | standalone | cluster | codis（自动 / 手动） |
| --- | --- | --- | --- |
| standalone（含主从） | sync / scan / rdb | sync / scan / rdb | sync / scan / rdb |
| cluster（Redis Cluster） | sync / scan / rdb | sync / scan / rdb | sync / scan / rdb |
| codis（静态分片） | sync / scan / rdb | sync / scan / rdb | sync / scan / rdb |

| 模式 | 读取路径 | 写入与结束条件 | 典型用途 |
| --- | --- | --- | --- |
| `sync` | PSYNC 拉取 RDB 全量，再持续消费 AOF 增量 | 持续运行；操作者在追平后手动停止 | 在线切换（全量 + 增量） |
| `scan` | SCAN 遍历 keyspace，DUMP 后以 RESTORE 写入 | 一次性；扫描 + 写入队列排空后自动结束 | 数据量较小、或不能用 PSYNC 的场景 |
| `rdb` | 复用 sync reader，只同步 RDB、关闭 AOF | 一次性；RDB 传完并加载完自动结束 | 只需要一次性快照 |

组合限制

- `scan`、`rdb` 和 `sync` 都要回放全量快照。若命令白名单非空，必须包含 `RESTORE`，黑名单不得包含它。拆分的大对象及其过期时间也按一个快照对象过滤。勾选清库后，空源或过滤后没有任何可回放的键都会在 `FLUSHALL` 前失败并保留目标数据。
- 配置 DB 过滤时，增量 `MOVE` 和带 `DB` 选项的 `COPY` 会同时核对源库与目的库。两端都在范围外时跳过，一端在范围外时终止任务，事务同样检查。
- 每条写连接必须收到 `SELECT` 的 `OK` 才能写新 DB。目标 DB 数不足、拒绝切库或不支持非零 DB 时任务失败。只需 DB0 可配置 `allow_db = [0]`。
- `cluster` 源端的拓扑由 `CLUSTER NODES` 自动发现；`cluster` 目标由 RedisShake 的 cluster writer 写入（按 16384 个 Redis Cluster slot 路由）。
- FE 在确认当前集群的端点时，将拓扑预览的 `groups` 原样放入该端点的 `expected_groups`。创建时若分组、Master 或槽范围已变化，Dashboard 拒绝本次请求。此字段可选，旧客户端可继续省略。
- `codis` 目标要求完整的 1024 槽表。`current` 端不允许正在执行的 slot action。源分片有槽表时会逐 key 检查归属。
- `prefer_replica` 支持 standalone 和 Cluster 源，按在线副本的数值 offset 选择并固定读节点。仅 Cluster 副本使用 `READONLY`。Codis 端使用所选 Master。使用副本切流前须先确认该副本已追上原主。
- `rdb` 在实现上复用 sync reader，只是把 AOF 同步关掉，因此仍然需要源端支持 PSYNC。
- 未识别的命令拒绝执行。多 key 操作或事务要求所有写入落在同一 Codis 分片或同一 Redis Cluster slot。支持同一 DB 内可完整路由的 `MULTI/EXEC`，逐项核对 EXEC 回复。跨 DB、包含全局命令、部分过滤、负载超过 64 MiB 或超过 65536 条命令的事务会失败。

#### Redis 与 Valkey 的对象兼容性

- 同引擎保留原始对象版本。跨引擎时对照 Redis 8.6.3 与 Valkey 9.2.1 的对象布局，普通共享编码使用 RDB 11 封装，带字段过期的 Hash 按目标格式编码。Redis Stream 类型 26 保留消息、消费组和待确认列表，仅允许移除默认且空的 IDMP 元数据。带 IDMP 状态的 Redis Stream、Valkey path hash 反向转换和无法识别的跨引擎类型会失败。
- `scan` 优先使用 `PEXPIRETIME`。不支持时以发出批次的时间加 `PTTL` 估算，可能略早到期。`rdb` 和 `sync` 的全量沿用源端绝对时间。目标需支持 `RESTORE ABSTTL`，各机器需同步时钟。
- 全量校验包括 RDB 非零 CRC64 和需要转码的 DUMP 校验和。无清库的流式任务可能在发现错误前已经写入部分数据。

## 读写端调优与保序

以下字段属于 `spec.advanced`，由 dashboard 创建请求透传（`redis_client_buffer_size` 例外，见下）。`0` 或缺省保持 reader / writer 默认值，负值在 `Spec.Validate` 被拒绝。

| 字段 | 默认 | 语义 |
| --- | --- | --- |
| `scan_count` | `2000` | SCAN 每次游标往返的 COUNT 提示（`pkg/shake/reader/scan_standalone_reader.go:27-29,59-60`） |
| `scan_queue_size` | `65536` | scan reader 每分片有界 dump 队列的 key 数，约数 MB，替代了旧的 1 亿容量队列（`pkg/shake/reader/scan_standalone_reader.go:30-33,61-64`） |
| `scan_dump_parallel` | `4` | 并行读取 DUMP 和过期时间的连接数，上限 16（`pkg/shake/reader/scan_standalone_reader.go:34-38,65-67`） |
| `writer_parallel` | `4` | 每目标分片的有序写连接数，取值 1..16；0 保持默认（`pkg/shake/writer/redis_standalone_writer.go:21-25,52-55,388-397`；`pkg/migration/spec.go:304-312`） |
| `stream_rdb` | 按模式 | K6 流式 RDB：`rdb` 模式默认开，`sync` 模式默认关；显式 true/false 覆盖（`pkg/migration/spec.go:124-129`；`pkg/shake/reader/sync_standalone_stream.go:285-299`） |
| `redis_client_buffer_size` | `256 KiB` | 每条 Redis 连接双向 bufio 大小；上限 1 MiB，非正值回退 256 KiB。dashboard 创建请求不暴露该字段，只有 spec.json 的 `advanced` 能设置（`pkg/shake/config/config.go:78-83`；`pkg/shake/client/redis.go:24-28,50-78`；`pkg/topom/topom_data_migration.go:274-296` 无该字段） |

`scan` 模式的读取路径：

- SCAN 游标按 `scan_count` 批量取 key，DUMP 和过期时间由 `scan_dump_parallel` 条连接并行执行，每条连接一次最多批量发送 256 个 key 的 DUMP 和过期时间查询（`pkg/shake/reader/scan_standalone_reader.go:39-42`）。
- 队列是有界的 `chan dbKey`（typed，不做 `interface{}` 装箱）。队列满时生产者（SCAN 循环）阻塞，因此内存上界由 `scan_queue_size` 决定，而不是把整个 keyspace 预分配进内存（`pkg/shake/reader/scan_standalone_reader.go:96-160`）。

`rdb` / `sync` 模式的流式 RDB（K6）：

- 开启时网络收到的 RDB 字节通过默认 64 MiB 的有界内存管道直接送入 `rdb.NewLoader`，不再先整份落盘再重读，省掉两倍磁盘 I/O（`pkg/shake/reader/sync_standalone_stream.go:1-16,32-40`）。
- 解析器跟不上时，接收端在默认 5 秒的 stall 超时后把剩余字节追加写入受控临时文件，并由 feeder 把“已缓冲前缀 + 落盘后缀”拼成同一字节流继续解析；这是无损的自动落盘回退。平台无法用 `/dev/fd/<n>` 暴露管道（或建管道失败）时同样回退经典落盘路径（`pkg/shake/reader/sync_standalone_stream.go:114-116,195-283,317-371`）。
- 相关配置是 `stream_rdb`、`stream_rdb_buffer_bytes`（默认 67108864）与 `stream_rdb_stall_timeout_secs`（默认 5）（`pkg/shake/config/config.go:89-102`）。

写入端（K5）：

- 单 key 命令按 `FNV-1a(key) % writer_parallel` 固定到一条车道，同一个 key 永远走同一条连接，因此同 key 严格 FIFO（`pkg/shake/writer/redis_standalone_writer.go:52-55,459-470`）。
- 四类顺序敏感边界分别处理（“排空”指等待本目标分片全部车道 Flush 并收完全部 inflight 应答）：
  1. 通过策略检查的全局命令及显式清库操作，
  2. key 落在不同车道的多 key 命令（`MSET` / `DEL` / `RENAME` 等）；
  3. 各车道独立切换 DB，等 `SELECT` 成功后再发送后续写入，
  4. RDB → AOF 阶段边界及增量确认点。每个源分片向所有目标发送屏障，全部连接确认之前的写入后才推进该源的 `aof_applied_offset`，复制 ACK 使用该位置。
  实现见 `writerLane.switchDbTo`、`redisStandaloneWriter.processWrite`、`writer.Broadcast` 和 `syncStandaloneReader.checkpoint`。
- 周期保活 PING 在车道间轮询（不固定 0 号车道），且不触发全局栅栏；它不改变 keyspace，因此不破坏上述顺序（`pkg/shake/writer/redis_standalone_writer.go:511-526`；`pkg/migration/worker.go:256-260`）。
- 明确**不使用 `CLIENT REPLY OFF`**：`off_reply` 仅保留兼容，配置后只打印告警并被忽略；writer 始终校验每条回复，`Close()` 始终等待全部车道排空（`pkg/shake/writer/redis_standalone_writer.go:46-50,335-356,419-435`）。

限速：

- 每个目标分片只有一个 `shardRateLimiter`，由该分片的全部 `writer_parallel` 条车道共享；配置的 `target_redis_max_qps` 是**整个分片**的上限，不会乘以车道数（`pkg/shake/writer/redis_standalone_writer.go:406-414`；`pkg/shake/writer/shard_rate_limiter.go:8-13,30-40`）。
- 车道按小批量从共享虚拟时间线借用 slot，批量大小随 QPS 自适应（低频时为 1，高频时最多 16），避免低 QPS 下单条车道长时间占住预算（`pkg/shake/writer/shard_rate_limiter.go:42-59,78-116`）。
- 显式 0（手写 spec.json 的 `target_redis_max_qps: 0` 或字符串 `"unlimited"`）表示**不限速**，限速器为 nil、wait 直接返回；缺省则保留 300000。注意 dashboard 创建请求里该字段是普通 int、无法表达“显式 0”，因此通过 console 传 `0` 仍然表示保留默认 300000（`pkg/shake/writer/shard_rate_limiter.go:61-67`；`pkg/migration/spec.go:91-108,149-175,232-238`；`pkg/topom/topom_data_migration.go:281-283`）。

K3 的 slot 计算：

- worker 只为每个 key 计算 CRC16 slot（`e.ComputeSlots()`），当且仅当满足任一条件：目标是原生 Redis Cluster、配置了 slot 过滤器（`filter.allow_slot` / `filter.block_slot`）、或配置了 Lua function（`filter.function`）。standalone / Codis 静态目标在这三者都不满足时只解析 argv，不计算 CRC16（`pkg/migration/worker.go:96-111,125-128`）。
- `allow_slot` / `block_slot` / `function` 是 RedisShake 原生配置项，Codis 创建请求与 `pkg/migration.Filter` 都不暴露它们（`pkg/migration/spec.go:78-86`），所以 console 任务实际上只在目标是原生 `cluster` 时计算 CRC16。
- Codis 静态目标的路由用的是 `CodisSlot(key)`（CRC32）而不是 CRC16，因此它不构成需要 CRC16 slot 的条件（`pkg/migration/worker.go:96-102`；`pkg/migration/topology.go:18-23`）。

## 配置项

dashboard 配置（`pkg/topom/config.go` 的 `DefaultConfig`，`make` / `make codis-dashboard` 会刷新到 tracked 的 `config/dashboard.toml`）：

```toml
data_migration_enabled = true
data_migration_workspace = "/tmp/codis-data-migration"
data_migration_shake_bin = "bin/codis-shake"
data_migration_max_concurrent_jobs = 2
data_migration_max_jobs_retained = 50
```

| 配置项 | 默认值 | 含义 |
| --- | --- | --- |
| `data_migration_enabled` | `true` | 功能总开关。为 `false` 时所有 `/api/topom/data-migration/*` 返回 800 `data migration is disabled`，不拉起 worker |
| `data_migration_workspace` | `/tmp/codis-data-migration` | 任务根目录，按 `products/p-<hex>/` 隔离。空值回退为 `$TMPDIR/codis-data-migration`，启动时转成绝对路径 |
| `data_migration_shake_bin` | `bin/codis-shake` | dashboard 主机上的 `codis-shake` 路径。空值回退为 `bin/codis-shake`，启动时转成绝对路径；create 阶段检查文件存在且至少一个执行位，否则返回 `codis-shake binary not found or not executable: ...` |
| `data_migration_max_concurrent_jobs` | `2` | 非终态任务上限，超出时 create 返回 `too many running data migration jobs (limit N)`；`<= 0` 按 1 处理 |
| `data_migration_max_jobs_retained` | `50` | 终态任务保留条数上限；任务结束时若超限，按结束时间从旧到新删除多余任务并移除其任务目录；`<= 0` 按 50 处理 |

部署要求：

- `codis-shake` 必须能从 dashboard 主机直连源端和目标端 Redis / Codis Server 的地址；不经过 Codis Proxy。
- `spec.json` 含明文用户名和密码（权限 0600），随任务目录保留。Remove 或保留策略淘汰时，dashboard 尝试删除目录。若文件系统清理失败，文件会残留。`jobs/<id>/` 与 workspace 目录按 0700 创建，保护其中可能含 key 名的日志。
- 状态端口由 dashboard 在 `127.0.0.1` 上挑选空闲端口，worker 只绑定 loopback，不对外暴露。
- 修改 `data_migration_*` 配置后需要重启 dashboard 生效（manager 在 `topom.New` 时读取配置）。

## HTTP API

所有接口均需 `xauth`；错误沿用 dashboard 的 HTTP 状态码 800 + JSON 错误体（`{"Cause": "...", "Stack": ...}`）。功能关闭时全部返回 800 `data migration is disabled`。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/topom/data-migration/jobs/{xauth}` | 任务列表（JSON 数组，按 `created_at` 新 → 旧），不含 `console_tail` |
| PUT | `/api/topom/data-migration/create/{xauth}` | 创建并立即启动任务，返回 `{"id": "<uuid-v7>"}` |
| GET | `/api/topom/data-migration/get/{xauth}/{id}` | 任务详情，额外带 `console_tail`（`console.log` 最后 4KB） |
| PUT | `/api/topom/data-migration/stop/{xauth}/{id}` | 停止任务（SIGTERM → 15s → SIGKILL），返回 `"OK"`；终态任务 no-op |
| PUT | `/api/topom/data-migration/remove/{xauth}/{id}` | 移除终态任务并尝试清理快照和任务目录，返回 `"OK"`。非终态返回 `... is not terminal (state=running); stop it first` |
| GET | `/api/topom/data-migration/log/{xauth}/{id}?offset=&max_bytes=` | 增量读取 `shake.log`，文件不存在时回退 `console.log` |
| GET | `/api/topom/data-migration/topology/codis/{xauth}` | 当前集群 Group Master + slot 范围预览 |

`log` 接口：

- `max_bytes` 缺省或 `<= 0` 取 64KB，上限 1MB（超出按 1MB 截断）；`offset` 缺省 0，负数或超过文件大小时重置为 0 从头重放。
- 返回 `{file, text, offset, next_offset, size, truncated}`：`file` 是实际读取的文件名（`shake.log` 或 `console.log`），`next_offset` 供下一页使用，`truncated = next_offset < size`。

`topology/codis` 返回：

```json
{
  "groups": [
    {"group_id": 1, "master": "10.0.0.1:6379", "slot_count": 512,
     "slots": [{"start": 0, "end": 511}]},
    {"group_id": 2, "master": "10.0.0.2:6379", "slot_count": 512,
     "slots": [{"start": 512, "end": 1023}]}
  ],
  "unassigned_slots": 0,
  "slot_actions": 0,
  "complete": true,
  "online": true
}
```

- `groups` 只包含至少拥有一个 slot 的 Group，`master` 取该 Group 的第一台 server（可能为空字符串），`slots` 是合并后的连续区间。
- `complete = (unassigned_slots == 0 && slot_actions == 0 && 没有缺 master 的 Group && groups 非空)`，即“可作为 Codis 目标”的判据。
- `online` 目前恒为 true（保留字段，不反映真实连通性）。

创建请求 body 字段：

| 字段 | 说明 |
| --- | --- |
| `name` | 必填，任务名 |
| `mode` | `sync` / `scan` / `rdb`；缺省或空串按 `sync` |
| `source` / `target` | `kind` 缺省 `standalone`，可选 `standalone` / `cluster` / `codis` |
| `source` / `target`（standalone、cluster） | `address`（必填，`host:port`）、`username`、`password`、`tls`、`prefer_replica`（仅源端生效，三种模式均支持） |
| `source.codis_scope` / `target.codis_scope` | 缺省 `current`：使用当前 Codis 集群的自动拓扑和 dashboard backend auth（忽略请求里的 `username`/`password`）；`manual`：使用 `shards` 描述另一个集群，凭据取自请求 |
| `shards` | 仅 `codis` 使用。目标必须无重叠覆盖 0..1023。手工源可只给地址，提供的 `slot_start` / `slot_end` 要合法且互斥，两者都为 0 按未提供处理 |
| `filter` | `allow_key_prefix`、`block_key_prefix`、`allow_db`、`block_db`、`allow_command`、`block_command`。命令名去除首尾空白并转为大写 |
| `restore_behavior` | `rewrite`（默认）、`skip`、`panic`，只对全量生成的 RESTORE 生效。增量 BUSYKEY 会终止任务 |
| `target_redis_max_qps` | 每个目标分片所有写车道共享的 QPS 上限；`0` 或缺省表示不覆盖默认值 300000。dashboard 请求是普通 int，无法表达“显式 0 = 不限速”，该语义只对 spec.json 生效（见“读写端调优与保序”） |
| `pipeline_count_limit` | writer pipeline 上限；`0` 或缺省表示不覆盖默认值 1024 |
| `empty_db_before_sync` | 默认关闭。全量暂存和预检通过后清空所有目标 DB，再回放暂存内容 |
| `scan_count` | `scan` 模式的 SCAN COUNT；`0`/缺省 = 2000 |
| `scan_dump_parallel` | `scan` 模式读取 DUMP 和过期时间的连接数；`0`/缺省 = 4，上限 16 |
| `scan_queue_size` | `scan` 模式每分片 dump 队列容量；`0`/缺省 = 65536 |
| `writer_parallel` | 每目标分片有序写连接数；`0`/缺省 = 4，取值 1..16 |
| `stream_rdb` | K6 流式 RDB；缺省按模式（`rdb` 开、`sync` 关），`true`/`false` 显式覆盖 |

Dashboard 在创建前做以下请求校验，失败时不创建任务。涉及真实实例的检查由 worker 在启动后执行。

- `name` 为空 → `missing name`。
- `mode` 不在 `sync|scan|rdb` → `invalid mode "x"`。
- `kind` 不在 `standalone|cluster|codis` → `invalid kind "x"`。
- standalone / cluster 的 `address` 必须能解析成 `host:port`（端口为数字），否则 `<side> address: "x" is not host:port`；这两种 kind 不允许带 `shards`。
- 地址比较会处理主机名大小写、常见 loopback 别名和数字端口。worker 展开 Cluster、固定读副本后还会检查实际连接地址和 `run_id`。
- 两端出现同一个 server 地址（忽略大小写）→ `source and target both contain server x; migrating a server into itself is not allowed`。这里的地址包括 standalone / cluster 的 `address`，也包括 `codis`（`current` 自动拓扑 / `manual` 手动分片）静态分片的每个 `shards[].address`，因此把 Codis 集群迁到自己、或把某个分片同时填在两端都会被拒绝。
- `codis_scope` 不在 `current|manual` → `invalid codis_scope "x"`。
- `codis` + `manual`：`shards` 至少一个；地址必须是 `host:port` 且不重复（`duplicate shard address x`）；目标端必须无重叠地覆盖 0..1023（`slot N is not covered by any shard` / `slot N is owned by both A and B`）。
- `restore_behavior` 不在 `rewrite|skip|panic` → `invalid restore_behavior "x"`。
- `target_redis_max_qps` / `pipeline_count_limit` 为负 → `advanced limits must not be negative`（`ncpu` 不在创建请求里，固定为 0）。
- `scan_count` / `scan_dump_parallel` / `scan_queue_size` 为负 → `advanced scan limits must not be negative`。
- `writer_parallel` 不在 0..16 → `invalid writer_parallel N (valid values are 1..16, 0 keeps the default)`。
- `redis_client_buffer_size` 为负 → `invalid redis_client_buffer_size N`；该字段只在 spec.json 的 `advanced` 生效，创建请求不暴露它。

请求示例（Codis → 另一个 Codis，手动分片）：

```json
{
  "name": "prod-to-new-codis",
  "mode": "sync",
  "source": {"kind": "codis", "codis_scope": "current", "prefer_replica": false},
  "target": {
    "kind": "codis",
    "codis_scope": "manual",
    "username": "",
    "password": "***",
    "shards": [
      {"address": "10.0.0.11:6379", "slot_start": 0, "slot_end": 511},
      {"address": "10.0.0.12:6379", "slot_start": 512, "slot_end": 1023}
    ]
  },
  "filter": {"block_command": ["FLUSHALL", "FLUSHDB"]},
  "restore_behavior": "rewrite",
  "target_redis_max_qps": 0,
  "pipeline_count_limit": 0,
  "empty_db_before_sync": false
}
```

- 列表与详情返回源/目标摘要（`kind`、`address`、`username`、`has_password`、`tls`、`shards`），不回显明文密码。
- `remove` 只接受终态任务，运行中的任务需先停止。它先从内存移除任务，再尝试更新 `jobs.json` 和删除目录。落盘或目录清理失败时可在 dashboard 日志中排查，接口仍可能返回 `"OK"`。

## 任务状态、终态与阶段

状态机：

```text
pending → starting → running → succeeded | failed | stopped
```

| 状态 | 含义 |
| --- | --- |
| `pending` | 保留值。Create 在返回前已把记录置为 `starting`，API 正常观察不到 `pending` |
| `starting` | worker 已启动，尚未从状态端口读到第一份状态 |
| `running` | 至少成功轮询到一次状态；`stats` / `phase` 从这时开始更新 |
| `succeeded` | 一次性任务自然结束，退出码为 0 且最终状态证明已完成 |
| `failed` | worker 非 0 退出（且未收到 stop 请求）、dashboard 关闭/重启打断了运行中的任务，或重启后加载到的非终态任务 |
| `stopped` | 收到过 stop 请求（含宽限超时被 SIGKILL），或 `sync` 任务自行以退出码 0 结束 |

终态判定顺序（`finalize`）：

1. dashboard 关闭标记 → `failed`，`error = interrupted by dashboard shutdown or restart; RedisShake cannot resume, create a new task`。
2. `current` 拓扑变化或无法确认时记为 `failed`。其余收到 stop 请求的任务记为 `stopped`，退出码非 0 时记录 `error`。
3. 一次性任务退出码为 0 且最终状态中 `completed` 和 `consistent` 均为真时记为 `succeeded`。`scan` 还需每个 reader 的 `scan_finished` 和 `dump_finished` 为真。旧版 scan 兼容检查单独使用其扫描结束标记。缺少完成依据时记为 `failed`。
4. 退出码 0 且是 `sync` → `stopped`，`error = worker exited on its own; create a new task to resume replication`（例如父进程看门狗取消、或 RedisShake 自行结束）。
5. 其它 → `failed`，`error = codis-shake exited with code N; check the task log`。

退出码：正常 exit 0 / `log.Panicf` 的 `os.Exit(1)` / 被信号杀死时 Go 的 `ExitCode()` 返回 -1；非 `*exec.ExitError` 的 wait 错误同样记为 -1。任务结束时 `pid` 置 0、写入 `exit_code` 与 `finished_at`。

补充说明：

- 一次性任务也可以手动 `stop`，此时终态是 `stopped` 而不是 `succeeded`。
- dashboard 被强杀（SIGKILL）后，worker 在周期检查发现父进程退出时发起取消，实际退出时间取决于剩余写入。dashboard 重启后从 `jobs.json` 恢复，已持久化的非终态任务改为 `failed`、`exit_code = -1`。

阶段 `phase` 由 RedisShake 的 reader 状态归一化得到（`status` 字段优先，其次 `scan_finished` / `name`）：

| phase | 含义 | 模式 |
| --- | --- | --- |
| `hand shaking` | 与源端 PSYNC 握手 | sync / rdb |
| `waiting bgsave` | 等待源端生成/发送 RDB | sync / rdb |
| `receiving rdb` | 接收 RDB 字节流 | sync / rdb |
| `syncing rdb` | 目标端加载 RDB | sync / rdb |
| `syncing aof` | 追平 AOF 增量 | sync |
| `scanning` | SCAN 遍历源端 keyspace | scan |
| `draining` | scan reader 已扫描完成，等待 dump/restore 队列排空 | scan |
| 空串 | worker 还没发布状态，或状态里没有可判定的 reader | — |

多分片（`static` / `cluster` 源）时 `phase` 只取第一个能判定的 reader，不代表所有分片都处于该阶段；判断整体进度请看 `consistent` / `consistent_shards` / `aof_lag_bytes`。

## 状态 JSON 与任务记录字段

`stats` 是 RedisShake 状态文档的紧凑视图：

| 字段 | 含义 |
| --- | --- |
| `read_count` / `write_count` | 已读 / 已提交的业务命令数。写入确认由 writer 回复和屏障判断 |
| `read_ops` / `write_ops` | 读/写速率 |
| `consistent` | 采样时各分片满足进度条件、无积压且未发现目标额外 key。一次性任务仅在最终快照置真。业务数据仍需独立核对 |
| `phase` | 见上表 |
| `rdb_received_bytes` | 各分片 `max(rdb_received_bytes, rdb_sent_bytes)` 之和 |
| `rdb_total_bytes` | 各分片 `rdb_file_size_bytes` 之和（RDB 总大小） |
| `aof_lag_bytes` | `sync` 各分片 `max(aof_received_offset - aof_applied_offset, 0)` 之和。只覆盖 worker 已收到的增量，状态失联时不提供 |
| `shards` | reader 数量：standalone 源为 1，`static` / `cluster` 源为分片数 |
| `consistent_shards` | 符合读取阶段条件的分片数，sync 需要全量已确认、接收/解析/确认位置相等，scan 需要扫描和 DUMP 完成 |
| `pending_entries` | 分发、连接队列、限速等待及等待回复的在途条目总数 |
| `extra_keys` | 不清库的 sync 任务启动时发现的范围内目标额外 key 数量，含错分片键。保持到任务结束，0 时省略 |
| `misplaced_keys` | `extra_keys` 中与目标静态分片槽范围不符的数量。即使源端存在同名键也计入，保留原数据并阻止 `consistent=true` |
| `stale` | 轮询失败或同步停止时缺少最终位置证明，置为 true 并撤销追平标记。其他统计可能仍为前一次结果 |

任务记录里的其它字段：

| 字段 | 说明 |
| --- | --- |
| `id` / `name` / `mode` | UUID v7 id、任务名、模式 |
| `source` / `target` | `EndpointView`：`kind`、`address`、`username`、`has_password`、`tls`、`shards` |
| `filter`、`restore_behavior`、`empty_db_before_sync`、`target_redis_max_qps`、`pipeline_count_limit` | 创建时的有效值（默认值已填充） |
| `state` / `phase` / `stats` / `error` | 运行状态 |
| `reader` / `writer` | RedisShake 状态文档里的原始 `reader` / `writer` JSON，原样透传（standalone 源是对象，`static` / `cluster` 源是数组） |
| `pid` | worker 进程号；任务结束或从 `jobs.json` 恢复后为 0 |
| `created_at` / `started_at` / `finished_at` / `updated_at` | 时间戳 |
| `exit_code` | 只在任务结束后出现（重启恢复的打断任务记为 -1） |
| `dir` / `log_file` / `console_file` | 任务目录与两个日志文件的绝对路径 |
| `console_tail` | 只有 `GET get` 填充：`console.log` 最后 4KB |

任务记录存在 dashboard 内存中，脱敏快照尽力写到本地 workspace。重启只恢复已落盘的记录，已落盘的非终态任务会标记为 `failed`。写入快照失败会记日志，创建接口仍可能成功。被打断的任务需要重新创建。

## Codis 拓扑规则

- 拓扑快照在**创建任务时**从 topom 生成：遍历 1024 个 slot，`Action.State != ActionNothing` 计入 slot action，`GroupId == 0` 计入未分配 slot；每个拥有 slot 的 Group 按 group id 排序，Master 取 `servers[0]`，slot 列表合并成连续区间（`pkg/topom/topom_data_migration.go:362-399`；`pkg/topom/context.go:235-240`；`pkg/topom/topom_data_migration.go:336-347`）。它读取已发布的拓扑快照（`readTopoSnapshot`，不持 `Topom.mu`），因此创建任务不会被拓扑写阻塞。
- `current` 源端每个有 slot 的 Group Master 启一个 reader。过滤后仍需迁移的 key 若落在非归属 slot，任务失败。手工源省略槽表时无法执行归属校验。
- 目标端 Codis：要求 1024 个 slot 全部分配到 Group。
- 两端使用 `current` 时都会检查进行中的 slot action、已分配 slot 的 Group 是否有 master，以及当前 product 是否有 Group 拥有 slot。`manual` 使用请求提供的分片。
- 创建前可用 `GET /api/topom/data-migration/topology/codis/{xauth}` 预览 `unassigned_slots`、`slot_actions`、`complete`；`complete = true` 等价于“可作为目标端”。
- 凭据：`codis_scope = current` 时自动使用 dashboard 的 backend auth（`backend_auth_username` / `backend_auth_password`，未配置时回退 `product_auth`）；`manual` 时使用请求里的 `username` / `password`。
- Codis 端写入直连 codis-server，不经过 proxy：proxy 不支持 `RESTORE`、`SCAN`、`PSYNC`（`FlagNotAllow`），默认也不提供 `CLUSTER NODES`（启用兼容输出时返回的只是伪节点）。
- 静态目标按 `crc32(hashTagOrKey) % 1024` 路由，与 `pkg/proxy.Hash` 一致。内部 PING、确认屏障和明确指定的清库操作会广播。跨分片多 key 命令和事务在写出前拒绝。
- `current` 任务在轮询和收尾时重新比对快照，发现 slot action、主节点或归属变化时失败。轮询存在时间间隔，迁移期间仍应冻结拓扑。手工分片和外部 Cluster 不自动跟随变化。
- 手动接入另一个 Codis 集群时：源端每行 `host:port`；目标端每行 `host:port slot_start-slot_end`，必须无重叠地覆盖 0..1023，重复地址会被拒绝。

```text
# manual 源端：每个有 slot 的 Group Master
10.0.0.1:6379
10.0.0.2:6379

# manual 目标端：每个分片拥有的 Codis slot 范围（必须完整覆盖 0-1023）
10.0.1.1:6379 0-511
10.0.1.2:6379 512-1023
```

## 前端页面

- 入口：codis-fe 左侧 `数据集成 / 数据迁移`。页面是 `data-migration.js` 里的 `migrationPage` 组件；`shell.js` 注册菜单与 `migration` 页面切换，`dashboard-fe.js` 打开 `migration` 页面开关，`index.html` 引入脚本，`mock-api.js` 提供 Mock 路由与任务状态。
- 任务列表按新 → 旧展示；非终态任务轮询刷新，非终态可停止、终态可删除；详情展示 `phase`、统计（`read_count` / `write_count` / `read_ops` / `write_ops` / `rdb_received_bytes` / `rdb_total_bytes` / `aof_lag_bytes` / `consistent_shards` / `shards` / `consistent`）、`console_tail` 和增量日志（每页 64KB）。
- 创建表单按 kind 切换字段：standalone / cluster 填写地址、用户名、密码、TLS、`prefer_replica`；Codis 选择 `current` 自动拓扑或 `manual` 手动分片。
- 表单默认值：源端 `standalone`、目标端 `codis`、`mode = sync`、`codis_scope = current`、`block_command = FLUSHALL,FLUSHDB`、`restore_behavior = rewrite`、`target_redis_max_qps = 300000`、`pipeline_count_limit = 1024`、`empty_db_before_sync = false`。
- 勾选 `empty_db_before_sync` 后表单内出现红色告警，创建确认框也会列出该参数。
- 选择 Codis 端时可调用拓扑预览接口，展示未分配 slot、进行中的 slot action 和是否可用。
- 功能关闭时 API 全部返回 800，页面无法创建、查询或操作任务。

## 安全默认值与边界

| 项 | 值 | 说明 |
| --- | --- | --- |
| `block_command` | 表单默认 `FLUSHALL,FLUSHDB` | 显式过滤的命令跳过。其余 `FLUSHALL`、`FLUSHDB`、`SWAPDB` 只有在两端均为 standalone、没有 DB 或前缀限制且 `allow_command` 明确列出时才可执行，否则终止任务 |
| `restore_behavior` | `rewrite` | 用 `RESTORE ... REPLACE` 覆盖同名 key；RedisShake 上游默认是 `panic`，dashboard 在创建时填入 `rewrite` |
| `empty_db_before_sync` | 关闭 | 全量暂存、权限检查后对所有目标分片清库，操作不可撤销 |
| 状态端口 | `127.0.0.1` 上的空闲端口 | 只允许同机 dashboard 轮询，不暴露给网络，接口本身无鉴权 |
| `spec.json` | 0600、明文凭据 | worker 需要凭据直连 Redis。Remove 或淘汰后，凭据随任务目录清理；文件系统错误可能留下目录。 |
| `jobs.json` | 0600、脱敏快照 | 只保留 `has_password` 标记，不含密码；包含任务目录/日志的绝对路径 |
| 单实例 | 一个任务 = 一个 worker 进程 | worker 在任务目录持有 `pid.lockfile`，重复启动会 `log.Panicf` |
| 自迁移防护 | 创建及启动检查 | 比较规范化地址、实际连接和 `run_id`。清库前再核对目标实例身份 |

边界 / 不做什么：

- 不做断点续传：RedisShake 4.x 不支持。`stop`、worker 崩溃、dashboard 关闭/重启后都只能新建任务；`sync` 任务会重新走一次全量 RDB + AOF。
- 切流由运维控制。启动时的重建检查不比较同名 key 内容，也无法排除检查后发生的变动。显式过滤、跳过同名 key 和源端停写时机都会影响结果。
- 当前 product 出现拓扑变化时停止任务。不会自动重路由或追随 failover。
- 不做 Codis slot 迁移/重平衡；不经过 proxy、不写 coordinator：Codis 源/目标都直连 codis-server，任务记录只在 dashboard 本地 workspace。
- CROSSSLOT 是 fatal：多 key 命令（`MSET` / `MGET` / `DEL` 多个 key、Lua 脚本的 `KEYS`、`MULTI` 事务）的 key 落在不同分片时 `log.Panicf`，worker 退出 1。不带 hash tag 的 key 会按 key 自身 hash 分散到各分片，因此来自非 Codis 源的这类命令很容易触发。
- 混合范围的 `DEL`、`UNLINK`、`MSET` 仅保留命中 key。其他无法保持原语义的混合命令和部分命中的事务会终止任务。显式屏蔽 FLUSH 会保留目标旧数据。
- TLS 只做 `InsecureSkipVerify`（上游行为），控制台只暴露 `tls` 布尔值，不提供 CA/客户端证书配置。
- `scan_queue_size` 默认每分片 65536 个 key。载荷达到 4 KiB 的命令按源分片平分 256 MiB 队列预算，单条超限值可独占额度。清库回放另设 256 MiB 预算。连接缓冲、解析中对象、小命令、流式 RDB 管道及单个超大值另占内存。
- 清库不提供备份或回滚。写入失败时应先排查目标状态，必要时使用干净目标重建。
- 不提供 `codis-admin` 子命令，也没有独立 CLI；所有操作只能通过 codis-fe 页面或 dashboard HTTP API。

## 真机验证脚本

[`../scripts/validation/migration/run_migration.py`](../scripts/validation/migration/run_migration.py) 在验证集群里跑数据迁移控制台的端到端链路：dashboard 的 `data_migration_*` 配置可用、HTTP API 能建任务并驱动 `codis-shake`、任务终态与生命周期正确。共 8 个 case：`migration-precheck`（功能开启、清理 `validation-*` 残留任务、目标拓扑预览 `complete`）、`migration-rejects`（非法建任务请求被拒且不落任务）、standalone → codis 的 `scan` / `rdb` / `sync`（`sync` 含追平后的增量写入与 stop → `stopped`）、codis → standalone 的 `scan`、单节点 cluster-mode Redis → codis 的 `scan`、`migration-lifecycle`（终态 stop no-op、remove 拒绝非终态、log 接口分页、并发上限 2）。浏览器用例 [`../scripts/validation/browser/tests/migration.spec.js`](../scripts/validation/browser/tests/migration.spec.js) 另在一个一次性 codis-server 上种数据、建 `scan` 任务，然后验证 FE 列表反映任务及终态、再 remove。不覆盖 FE 表单交互（浏览器用例只验证列表反映任务），也不覆盖大数据量与增量同步失败恢复。

实测约束：

- cluster-mode 源必须 `codis-enabled no` 且显式 `cluster-port`；`ADDSLOTS` 之后 `cluster_state:ok` 需要轮询。
- dashboard 的 `data_migration_enabled` / `data_migration_workspace` / `data_migration_shake_bin` / `data_migration_max_concurrent_jobs` 由 `scripts/validation/env/setup_cluster.py` 生成：workspace 在集群 workdir 下，`bin/codis-shake` 缺失时该功能关闭，相关 case 记 blocked。

```bash
python3 scripts/validation/env/setup_cluster.py --product codis-validation --groups 2 --replicas 1 --proxies 2
python3 scripts/validation/migration/run_migration.py --cluster <cluster.json>
```

- 证据：`run_migration-<run-id>.json`（默认 `.runtime/realmachine/`）；退出码 0 = 全部 case passed、1 = 有 failed、2 = 仅 blocked / skipped。
- 历史记录见 [功能回归 §6.7](validation/functional_regression_zh.md)。2026-12-04 ENV-03 的 8/8 是旧版结果。当前脚本已增加双向 key 集合、分片归属、字符串和 Hash 的类型与值、绝对过期时间以及停止退出码和错误检查，需重新做 Linux 真机验证。

## 端到端验证

`go test -count=1 ./pkg/topom -run TestDataMigrationRealWorker` 在临时目录构建 worker 并启动隔离实例。先运行 `make codis-server`。常规用例（含副本读取）只依赖 `bin/codis-server`。

跨引擎用例需要将 `CODIS_TEST_REDIS_SERVER` 设为外部 `redis-server` 可执行文件路径。未设置时跳过这四项，显式指定错误路径会失败。用例覆盖含字段过期时间的 Hash 和带消费组的 Stream。已在本地验证 Redis RDB v13（Stream 类型 26）与 Valkey v81 的双向 `scan`、`rdb`。Redis 8.12.0 生成的 Stream 类型 27 暂不支持，作为源时上述两种模式均会报错。

以下是早期 8.x 冒烟记录，耗时仅供参考。

- `scan`：standalone → standalone。
- `standalone` → 2 分片 Codis 静态目标：5000 个 key 全部按 `crc32(hashTagOrKey) % 1024` 落到正确分片，0 误路由。
- `codis` 静态源（多分片）→ standalone 汇总；`rdb` 模式一次性导入。
- `sync` + 实时 AOF 增量：追平后发 SIGTERM，约 15ms 内退出码 0（空闲状态下）。
- Redis Cluster 目标；多 DB 源（db0/1/2）按 `SELECT` 逐库搬运。
- 开启 `requirepass` 的 Codis 静态目标：凭据透传到每个分片 writer。
- `empty_db_before_sync` 广播到所有目标分片。
- hash tag 边界用例 22 个，与 `pkg/proxy.Hash` 的 slot 计算结果 0 不一致。
- 限速下 stop 的耗时受 `target_redis_max_qps` 约束：100 QPS 排空 2000 条积压约 18 秒。

## 运维手顺

1. 构建：`make codis-shake`（默认 `make` / `make build-all` 也会产出 `bin/codis-shake`，`make build-platforms` 产出 `bin/<os>-<arch>/codis-shake`）。`make gotest` 运行 `./cmd/... ./pkg/...`，覆盖 `pkg/migration`、`cmd/shake`、`pkg/topom` 的测试。
2. 配置 `data_migration_*`，确认 `data_migration_shake_bin` 在 dashboard 主机上可执行，并确认 dashboard 主机能直连源/目标地址；重启 dashboard。
3. 在 `数据集成 / 数据迁移` 页面新建任务（本功能没有 `codis-admin` 入口），选择源、目标、模式和过滤条件；Codis 目标先确认拓扑预览 `complete = true`。
4. 观察任务进入 `syncing aof`，`aof_lag_bytes` 降为 0，`consistent` 为 true。
5. 业务停写。
6. 等待副本追上主库，确认 `stale` 不为真、`extra_keys` 与 `pending_entries` 为零、`consistent = true`。若有额外 key，先核实并隔离或重建目标。
7. 停止任务后确认 `stopped`、`exit_code = 0`、无 `error`、`stale` 不为真，且每个 reader 的 `aof_applied_offset` 达到 `cutover_offset`。超过宽限后被强制终止的任务也会显示 `stopped`，需核对退出信息。
8. 对过滤范围内的源、目标双向核对 key 集合、槽归属、类型、值、绝对过期时间和关键业务读。发现差异时保持停写并排查。
9. 切换客户端到新集群。
10. 保留或删除终态任务。超过 `data_migration_max_jobs_retained` 时优先淘汰最旧的终态任务。需要确认凭据清理时，检查对应任务目录是否已删除。

补充：

- `scan` / `rdb` 是一次性任务，等待 `succeeded` 后直接校验、切换，不需要手动停止。
- `sync` 任务运行期间不要重启 dashboard：dashboard 关闭会停止 worker，该任务被标记 `failed`，只能重新创建。
- 迁移窗口内不要做 Codis slot 迁移、重平衡或依赖 failover 的运维操作。

## 排障

| 现象 | 可能原因 | 处置 |
| --- | --- | --- |
| 所有 API 返回 800 `data migration is disabled` | `data_migration_enabled = false` | 打开开关并重启 dashboard |
| create 返回 `codis-shake binary not found or not executable: <path>` | 未构建或路径不对 | `make codis-shake`，修正 `data_migration_shake_bin` 后重启 dashboard |
| create 返回 `too many running data migration jobs (limit N)` | 非终态任务达到并发上限 | 等待或停止其他任务；必要时调大 `data_migration_max_concurrent_jobs` |
| create 返回 `N slots are not assigned to any group; ...` | Codis 目标有未分配 slot | 调用拓扑预览；先补齐 slot 分配 |
| create 返回 `N slot migration action(s) in progress; ...` | Codis 端有进行中的 slot 迁移/重平衡 | 等 action 完成后再创建 |
| create 返回 `no group owns any slot in the current product` / `group [ids] has no server` | 当前 product 未分配 slot，或 Group 缺 server | 先修复 Codis 拓扑 |
| create 返回 `slot N is not covered by any shard` / `slot N is owned by both A and B` | 手动分片范围有缺口或重叠 | 修正 `slot_start` / `slot_end` |
| create 返回 `source and target are the same address x` | 两端填了同一个 standalone/cluster 地址 | 改成不同实例（自迁移没有意义） |
| `dial failed` / `i/o timeout` / `WRONGPASS` | 地址、认证、网络或防火墙问题 | 在 dashboard 主机用 `redis-cli` 验证连通性、认证和 TLS 配置 |
| `BUSYKEY` 后任务 `failed` | 同名 key 冲突，可能发生在增量 RESTORE | 先核对冲突数据。全量可按需选择 `rewrite` 或 `skip`，增量冲突需处理数据后重建 |
| `CROSSSLOT Keys in request don't hash to the same Codis shard` 后任务 `failed` | 多 key 命令的 key 被路由到不同静态分片 | 该命令无法按当前拓扑迁移；拆分 key 的 hash tag / 清理数据 / 在过滤器中排除 |
| `invalid cluster nodes slots` / `invalid cluster nodes line` 后任务 `failed` | 源端 Redis Cluster 的 `CLUSTER NODES` 输出不完整或不合法 | 检查源集群健康与 `CLUSTER INFO` / `CLUSTER NODES` |
| `failed to lock file, maybe another instance is running` 后任务 `failed` | 同一个任务目录被两个 worker 打开 | 确认没有手工重跑同一份 `spec.json`；新建任务而不是复用旧目录 |
| `no online replica found` | 源端设置了 `prefer_replica` 但没有可用副本 | 关闭 `prefer_replica` 或补齐副本 |
| worker 退出码非 0，任务 `failed` | RedisShake 内部 `Panicf`、认证失败、拓扑变化等 | 看详情页 `console_tail`、`jobs/<id>/shake.log` 和 dashboard 日志中的退出码 |
| 停止任务长时间不停 | 剩余积压多，或 `target_redis_max_qps` 限速较低 | 等待排空；超过 15 秒会被 SIGKILL，终态 `stopped` 且 `error` 记录退出码 |
| 状态/日志为空 | worker 还在启动，或已失败在 `shake.log` 创建前 | 查看 `console_tail` 与 `console.log`，确认 `codis-shake` 路径和权限 |
| dashboard 重启后任务 `failed` | RedisShake 4.x 不支持断点续传 | 重新创建任务，不要复用旧任务目录 |

排障入口：

- 详情页：任务状态、`phase`、`stats`、`console_tail`。
- `GET /api/topom/data-migration/log/{xauth}/{id}?offset=&max_bytes=`：增量读取 `shake.log`（无则 `console.log`）。
- `jobs/<id>/`：`spec.json`、`console.log`、`shake.log` 原始文件；`jobs.json`：脱敏历史快照。
- dashboard 日志：任务创建、worker 启动/退出、退出码、SIGKILL 告警和保留策略清理。

## 与上游 RedisShake 的差异

RedisShake 源码取自上游仓库 `v4` 分支、tag `v4.8.0` 之后的第 2 个提交 `ec0b08a`（`git describe = v4.8.0-2-gec0b08a`，两个提交都是上游修复），来源与提交的完整记录见 [pkg/shake/README.md](../pkg/shake/README.md)（`pkg/shake/README.md:7-19`）；`codis-shake --version` 打印 `redis-shake v4.8.0`（`cmd/shake/main.go:52-55`）。Go 的 internal 包规则不允许其它 module 导入上游 `internal/`，因此其 `internal/` 被逐文件拷贝到 `pkg/shake/`，import path 改为 `github.com/CodisLabs/codis/pkg/shake/...`（初始 vendor 提交为 `2298133d`）。

`pkg/shake/` 包含本地集成、M2 性能和迁移正确性改动。升级上游时按 [内嵌内核说明](../pkg/shake/README.md) 逐文件合并。

差异清单（维护在 [pkg/shake/README.md](../pkg/shake/README.md)）：

| 文件 | 差异 | 原因 |
| --- | --- | --- |
| 全部 `.go` | `RedisShake/internal/...` → `github.com/CodisLabs/codis/pkg/shake/...` | 包路径迁移（`pkg/shake/README.md:32`；`grep -rn "RedisShake/internal" pkg/shake` 只剩文档里的说明） |
| 上游 `*_test.go` | 未拷贝；本目录的 `*_test.go` 全部是 Codis 自己写的（默认值/命令表、`utils` 解析、`status` 计数、K1–K6 性能与一致性等） | 上游测试依赖 `testify`；Codis 侧集成测试在 `pkg/migration` / `pkg/topom`（`pkg/shake/README.md:33`） |
| `client/proto/license.txt` | 未拷贝（上游只有一行来源说明） | 纯注释，不影响构建（`ls pkg/shake/client/proto/` 只有 reader.go / strconv.go / writer.go） |
| `config/config.go` | 去掉 viper/TOML 的 `LoadConfig` / `envWithFallback`，改为 `Default()`（内部只调 `defaults.SetDefaults`） | `codis-shake` 通过 JSON spec 接收配置，避免引入 viper（`pkg/shake/config/config.go:128-135`） |
| `log/func.go` | `Panicf` 的栈帧前缀调整为 `github.com/CodisLabs/codis/cmd/shake/main.go`（显示为 `codis/cmd/...`） | 栈日志指向真正入口；`os.Exit(1)` 语义不变（`pkg/shake/log/func.go:45,54`） |
| `status/handler.go` | 状态端口只绑定 `127.0.0.1:<status_port>` | 状态由同机 dashboard 轮询，不对网络暴露（`pkg/shake/status/handler.go:31-36`） |
| `utils/UniqueQueue.go` | **已删除**：K2 用有界强类型 `chan dbKey` 队列替代后再无调用方 | 清理 M2 遗留死代码（`pkg/shake/README.md:38`；替代实现见 `pkg/shake/reader/scan_standalone_reader.go:105-160`） |
| 格式化 | **已变化**：M2 之前不对上游文件执行 `gofmt`（保持可 diff）；M2 起按 `AGENTS.md` 要求，**对本次改动过的文件执行了 `gofmt`**，因此 `gofmt -l pkg/shake` 现为空。代价是这些文件与上游不再逐字节可 diff | 升级上游时：未改动的文件仍保持上游原样（不要顺手 gofmt），已改动文件按表人工合并（`pkg/shake/README.md:39`） |

与上游合并时，请同时核对 [内嵌内核说明](../pkg/shake/README.md) 中的 M2 改动和迁移正确性改动，保留 RDB/Stream/Hash 编解码、过滤、目标确认、状态和资源限制相关补丁。

Codis 侧新增的胶水层（不属于上游）：

| 文件 | 内容 |
| --- | --- |
| `pkg/migration/spec.go` | `Spec`、`Endpoint`、`ModeSync` / `ModeScan` / `ModeRDB`、`Validate`、`ValidateSlotCoverage`、`SlotRouter`、`ShakeOptions()`；spec JSON 含 `parent_pid` / `status_port`（`pkg/migration/spec.go:39-43,66,101,202-218,272,377,445-469`） |
| `pkg/migration/topology.go` | `NewStaticSyncReader` / `NewStaticScanReader`（每个分片一个 standalone sync/scan reader，合并 channel，返回内部 `staticClusterReader`）、`StaticClusterWriter`（按 Codis slot 路由，无 key 命令广播，多 key 跨分片 `log.Panicf`）、`CodisSlot`（`pkg/migration/topology.go:21,41,60,113,171`） |
| `pkg/migration/worker.go` | `Run` 负责预检、读写、命令与事务处理、状态统计和正常停止，`watchParent` 每 5 秒检查父进程 |
| `pkg/migration/preflight.go`、`snapshot.go`、`cutover.go` | 实例身份、重建差异、清库前暂存和权限检查、停止时等待复制位置确认 |
| `cmd/shake` | `--spec=FILE`、`--version`、`--help`。参数或 spec 错误退出码 2，运行失败或一次性任务中断退出码 1，正常完成或同步正常停止为 0 |

新增依赖来自 RedisShake 上游：`go-stack/stack`、`gofrs/flock`、`mcuadros/go-defaults`、`rs/zerolog`、`yuin/gopher-lua`、`natefinch/lumberjack.v2`，没有引入 viper（`go.mod:30-31,40,43,46,67`；`grep -n viper go.mod` 无结果）。写入端的 QPS 限速已改为内嵌的每目标分片共享限速器（`pkg/shake/writer/shard_rate_limiter.go`），不再使用 `go.uber.org/ratelimit`（`grep -rn "uber.org/ratelimit" pkg/shake pkg/migration cmd/shake` 无结果；`go.mod:52` 仍把它列为间接依赖，因为本仓库不跑全量 `go mod tidy`）。

与上游运行方式的差异：

| 方面 | 上游 redis-shake | Codis 数据迁移 |
| --- | --- | --- |
| 配置 | TOML（viper，文件内支持 `${ENV}` 替换） | dashboard 生成 `spec.json`，worker 用 `Default()` + spec 覆盖（`pkg/shake/config/config.go:128-135`；`pkg/migration/spec.go:218`） |
| 拓扑 | Redis Cluster 用 `CLUSTER NODES` 自动发现 | 在预检中发现并复用 Cluster 路由，Codis 使用静态分片 |
| 生命周期 | 单进程单任务 | Dashboard 监管，联合退出码、停止请求和最终完成记录判定终态 |
| 状态端口 | 由配置决定，绑定全部网卡 | 只绑定 `127.0.0.1`，由 dashboard 选空闲端口（`pkg/shake/status/handler.go:31`；`pkg/topom/topom_data_migration.go:623-628`） |
| 任务记录 | 无 | 产品独立的 `jobs.json` 和任务目录 |
