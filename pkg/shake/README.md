# pkg/shake — 内嵌的 RedisShake 内核

本目录是 RedisShake `internal/` 的逐文件拷贝，用于给 Codis 数据集成控制台
（`cmd/shake` 的 `codis-shake` + dashboard `DataMigrationManager`）提供
Reader / Writer / RDB 解析 / 过滤 / 状态统计能力。

## 来源（provenance）

| 项 | 值 |
| --- | --- |
| 上游仓库 | `https://github.com/tair-opensource/RedisShake` |
| 分支 | `v4` |
| tag | `v4.8.0` |
| 提交 | `ec0b08a`，`git describe` = `v4.8.0-2-gec0b08a`（tag 之后 2 个上游提交：`083f034 fix: flush buffered commands before waiting for replies`、`ec0b08a fix: correct Valkey detection and HASH_2 TTL rewrite`；两者都是上游修复，不是 Codis 改动） |
| 拷贝范围 | 上游 `internal/` 下全部 67 个非测试 `.go` 文件（`aof`、`client`、`client/proto`、`commands`、`config`、`entry`、`filter`、`log`、`rdb`、`reader`、`status`、`utils`、`writer`） |
| 版本常量 | `cmd/shake --version` 打印 `redis-shake v4.8.0` |

Go 的 `internal` 包规则禁止其它 module 导入上游 `internal/`，因此这里采用
“源码拷贝 + 改写 import path”的方式集成，而不是 `go.mod replace`。

## 与上游的差异

本目录基于上游 `internal/`。核对时先将 `github.com/CodisLabs/codis/pkg/shake/` 前缀换回 `RedisShake/internal/`，再逐文件比较。下表、M2 表和迁移正确性章节涉及的文件需要人工合并。

| 文件 | 差异 | 原因 |
| --- | --- | --- |
| 全部 `.go` | `"RedisShake/internal/..."` → `"github.com/CodisLabs/codis/pkg/shake/..."` | 包路径迁移 |
| 全部本目录 `*_test.go` | 上游 `*_test.go` 未拷贝（依赖 `testify`）；本目录的测试全部是 Codis 自己写的（校验 `config.Default()` 默认值、命令表 key 位置、`utils` 解析、`status` 计数、K1–K6 性能/一致性等） | 上游测试依赖 `testify`；Codis 侧集成测试在 `pkg/migration`、`pkg/topom` |
| `client/proto/license.txt` | 未拷贝（上游只有一行 “port from go-redis/internal/proto” 的来源说明） | 纯注释，不影响构建；升级时如需严格保留可补拷 |
| `config/config.go` | 删除 `LoadConfig` / `envWithFallback`（viper + TOML + zerolog 控制台输出），新增 `Default()`（内部只调 `defaults.SetDefaults`） | `codis-shake` 通过 JSON spec 接收配置，不读 TOML，也不引入 viper |
| `log/func.go` | `Panicf` 的栈帧前缀从 `redis-shake/main.go` 改为 `github.com/CodisLabs/codis/cmd/shake/main.go`（输出显示为 `codis/cmd/...`）；`os.Exit(1)` 语义不变 | 栈日志指向真正的入口 |
| `status/handler.go` | 状态端口从 `:<port>` 改为只绑定 `127.0.0.1:<port>`，并只打印一行状态地址提示 | 状态由同机 dashboard 轮询，不对网络暴露 |
| `utils/UniqueQueue.go` | **已删除**：K2 用有界强类型队列替代后再无调用方 | 清理 M2 遗留死代码 |
| 格式化 | **已变化**：M2 之前一律不对上游文件执行 `gofmt`（保持与上游可 diff）；M2 起按仓库 `AGENTS.md` 要求，**对本次改动过的文件执行了 `gofmt`**，因此 `gofmt -l pkg/shake` 现已为空。代价是这些文件与上游不再逐字节可 diff | 升级上游时：未改动的文件仍应保持上游原样（不要顺手 gofmt）；已改动文件需人工合并 |

## 为什么每个迁移任务一个进程

RedisShake 的运行模型是“一个进程一个任务”：

- `config.Opt`、`status` 包的全局状态只支持单个任务；
- 任何致命错误都走 `log.Panicf` → `os.Exit(1)`；
- `utils.ChdirAndAcquireFileLock` 会 `chdir` 到任务目录并用 `pid.lockfile` 加文件锁（同一任务目录只允许一个实例）；
- `scan_reader` 的队列内存占用取决于配置：Codis 侧已把上游预分配 1 亿 key 的
  `utils.NewUniqueQueue(100000000)`（约 1.6 GB/分片）换成有界强类型队列
  （默认 65536，约 1.5 MB/分片），见下文「M2 性能改动」；`utils/UniqueQueue.go`
  随后已删除。

因此 Codis 不在 dashboard 进程内直接调用这些包，而是由 dashboard 为每个任务拉起
`bin/codis-shake --spec <job>/spec.json` 子进程（工作目录为任务目录），通过
`status_port`（只绑 `127.0.0.1`）的 HTTP 接口采集进度，用 SIGTERM / SIGKILL 控制
生命周期。运行方式与上游 `redis-shake <config>` 一样是“一进程一任务”，差别只在
配置来源：上游读 TOML，这里由 dashboard 生成 `spec.json`。

## Codis 相关的组合层

Codis 不是 Redis Cluster：proxy 不支持 `PSYNC`、`RESTORE`、`SCAN`（`pkg/proxy/mapper.go`
里均带 `FlagNotAllow`），默认也不提供 `CLUSTER NODES`（只有启用
`cluster_nodes_compat` 时才输出伪节点清单）。因此“Codis 作为源端 / 目标端”时，
dashboard 在创建任务时从 topom 快照导出 Group Master 地址与 1024 slot 归属写入 spec，
由 `pkg/migration` 用本目录的 `reader` / `writer` 组合出静态拓扑的
`StaticClusterReader` / `StaticClusterWriter`：每个分片一个 standalone reader，
写入按 Codis 的 `crc32(hashTagOrKey) % 1024`（与 `pkg/proxy.Hash` 同一实现）路由，
内部保活和确认屏障广播给所有目标。worker 拦截未知命令和不安全的全局操作，跨分片多 key 命令或事务按 CROSSSLOT 拒绝。

## Codis 侧性能改动（M2，2026-12-06）

按 `doc/performance_10x_optimization_design_zh.md` §6 K1–K6 实施，全部为**行为保持**改动
（状态端口 JSON、RESP 线字节、迁移一致性均不变），逐项登记如下。升级上游时这些文件需要人工合并。

| 项 | 文件 | 改动 |
| --- | --- | --- |
| **并发安全修复**（先于 M2） | `reader/sync_standalone_reader.go`、`reader/scan_standalone_reader.go`、`reader/rdb_reader.go`、`writer/redis_standalone_writer.go`、`writer/file_writer.go`、`writer/redis_cluster_writer.go`、`pkg/migration/topology.go` | 读者 `stat` 结构加 `statMu` + 整体快照（`updateStat` / `snapshotStat`），写者数值计数改 `sync/atomic` 快照读取，cluster writer 的可变 `stat` 切片改为每次新建；测试侧改为每协程独占一个 `*redis.Client` |
| **K1** | `status/status.go`、`status/handler.go` | 废除全局单消费者 `chan func()`；128 条常见命令映射为 `[128]atomic.Uint64` 固定槽，其余走 `sync.Map`；1s ticker 原子聚合 OPS。移除了仅因串行消费者才可能触发的 3s `408` 分支 |
| **K2** | `reader/scan_standalone_reader.go`、`client/redis.go`、`pkg/migration/spec.go` | `COUNT` 默认 `1 → 2000`（`Advanced.ScanCount`）；`utils.NewUniqueQueue(100000000)` 换为有界强类型 `chan dbKey`（默认 65536，1.6 GB/分片 → 约 1.5 MB/分片）；新增 `SendNoFlush`/`SendStringsNoFlush` 与每 128–256 key 批量 `Flush`；`ScanDumpParallel` 默认 4（`Advanced.ScanDumpParallel`）；队列容量 `Advanced.ScanQueueSize`。非 KSN 去重集合仅在 `RESTORE` 带 `REPLACE` 时移除（否则重复 key 会 `BUSYKEY → Panicf`）。`utils/UniqueQueue.go` 已删除 |
| **K3** | `log/func.go`、`log/init.go`、`writer/redis_standalone_writer.go`、`pkg/migration/worker.go`、`entry/entry.go` | 新增原子级 `IsDebugEnabled()`，热路径 `Debugf` 加守卫不再求值 `e.String()`；logger 改 `atomic.Pointer`；`commandPipeline` 在 `Filter.Function==""` 时跳过 `RunFunction` 与第二次 `Parse()`；`ParseWithoutSlots()` / `ComputeSlots()` 拆分，CRC16 仅在「原生 Cluster 目标 **或** 配置了 slot 过滤器 **或** 配置了 Lua function」时计算（设计原文的「仅原生 Cluster」会让 `filter_slot.go` 静默 fail-open，故修正） |
| **K4** | `client/proto/writer.go`、`entry/entry.go`、`client/redis.go`、`writer/redis_standalone_writer.go`、`config/config.go`、`pkg/migration/spec.go`、`pkg/migration/worker.go` | `proto.Writer.WriteStringSlice` / `AppendStringSlice` / `StringSliceSize`；`Entry.Serialize()` 改为单次精确分配、新增零分配 `Entry.WriteTo(*proto.Writer)` 并接入 writer 热路径（`client.ProtoWriter` 直写，线字节与 `Serialize` 一致）；客户端缓冲 `4KB/32KB → 256KB`（`SetRedisBufferSizes`，上限 1MiB，`LegacyRedisBufferSizes` 可恢复旧值；已接入 `Advanced.RedisClientBufferSize`，默认 262144） |
| **K5** | `writer/redis_standalone_writer.go`、`writer/shard_rate_limiter.go`（新）、`writer/file_writer.go`、`entry/entry.go`、`reader/sync_standalone_reader.go`、`pkg/migration/worker.go`、`pkg/migration/spec.go` | `WriterParallel`（默认 4，1..16，`Advanced.WriterParallel`）保序多连接写：单 key 按 `FNV-1a(key)%N` 固定车道；四类栅栏（无 key 全局命令 / 跨车道多 key / 每车道独立 `currentDB` / RDB→AOF 边界 `BarrierEntry`）；`BarrierEntry` 是控制标记：`commandPipeline` 对其**跳过命令过滤、Lua 转换与读写计数**，file writer 不导出，只有 Redis writer 用它排空车道（避免 `BlockCommand:["PING"]` 丢弃 / Lua 变成真 PING）。每目标分片**共享**一个限速器（不放大 `TargetRedisMaxQPS`，borrow batch 按 slot 间隔自适应，低 QPS 为 1）；智能 Flush（队列空 / 64KB / 256 条 + 1ms 兜底）与 `sync.Cond` 反压；keep-alive PING 带 `KeepAlive` 标记在车道上轮询（不触发全分片 drain）；`Close()` 关闭全部连接。**明确不使用 `CLIENT REPLY OFF`**，写错误上报与退出排空完整保留 |
| **K6** | `reader/sync_standalone_stream.go`（新）、`reader/sync_standalone_reader.go`、`config/config.go`、`pkg/migration/spec.go`、`pkg/migration/worker.go` | 可选 `StreamRDB`（`ModeRDB` 默认开、`ModeSync` 默认关可显式开）：有界内存管道（默认 64MiB）边收边喂 `rdb.NewLoader`，解析跟不上时自动回退磁盘溢出文件；新增状态字段 `rdb_streaming` / `rdb_stream_fallback`。已接入 `Advanced.StreamRDB`（`syncReaderOptions` → `SyncReaderOptions.StreamRDB`），模式默认值保持不变 |
| **M2 复审修复** | `entry/entry.go`、`writer/redis_standalone_writer.go`、`writer/file_writer.go`、`pkg/migration/spec.go` | ① 序列化字节数不再写回共享的 `Entry.SerializedSize`：改由 `writer.pendingReply{entry,size}` 随应答槽携带（无 key 命令会把**同一个** `*Entry` 广播给所有目标分片，写回会与各分片的写协程/应答协程竞争）；`SerializedSize` 仅由 `Serialize()`（单协程文件导出，JSON 输出含该字段）写入。② keep-alive PING 改为在车道上**轮询**（原先只走 `lanes[0]`，`lanes[1..]` 会被目标 `timeout`/空闲代理断开，下一次写入 `EOF → Panicf` 杀进程），仍不触发全分片 `drain()`。③ `file_writer.go` 取消后 `ctxDone = nil`，消除 `ctx.Done()` 空分支空转。④ `scan_dump_parallel` 与 `writer_parallel` 统一校验策略：`0` 取默认、`1..16` 合法、其余**报错拒绝**（原先 `scan_dump_parallel > 16` 被静默截断） |

## 迁移正确性改动

- `client/redis.go`、`utils/cluster_nodes.go` 选择在线副本、检查槽表并保留实际节点信息。`reader/scan_standalone_reader.go` 区分集群副本和普通副本，优先读取绝对过期时间。
- `reader/sync_standalone_reader.go`、`sync_standalone_stream.go`、`entry/`、`writer/` 和 `status/status.go` 配合实现事务、同步切库、字节预算、全分片确认屏障和实时统计。复制 ACK 只推进到已确认的完整命令位置。
- `commands/keys.go`、`filter/filter.go` 及 `pkg/migration/worker.go` 区分可裁剪的多键操作和过滤冲突，保留完整事务。
- `rdb/rdb.go`、`rdb/dump.go`、`rdb/structure/string.go`、`rdb/types/{interface,raw,stream}.go` 处理对象边界、CRC、绝对过期时间、Redis Stream 类型 26 和两套 Hash 字段过期编码。
- `log/init.go` 和 `utils/file_rotate/aof_writer.go` 收紧临时文件权限并支持日志轮转。集成层负责预检、暂存、停止确认和生命周期管理，详见[数据迁移说明](../../doc/data_migration_zh.md)。

## 升级上游时的流程

1. 按上表的 tag/提交重新拷贝 `internal/`（跳过 `*_test.go`）。
2. 批量改写 import path 前缀。
3. 重新应用集成改动、K1–K6 与迁移正确性改动。
4. 仅对改动过的文件执行 `gofmt`。
5. 逐文件复查差异，再跑 `go test ./pkg/migration ./pkg/shake/... ./cmd/shake ./pkg/topom`。
