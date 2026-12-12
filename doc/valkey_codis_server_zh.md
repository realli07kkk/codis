# Codis Server（内嵌 Valkey 9.2.1）

`make codis-server` 现在构建 **Valkey 9.2.1 + Codis 补丁** 的 `bin/codis-server`，它是 Codis 的后端 slot server：配置 `codis-enabled yes` 后进程进入 Codis 1024 slot 模式。本文是该引擎的行为与运维文档，描述配置面、slot 模型、tag 索引、25 条 `SLOTS*` 命令、同步/异步迁移、ACL、RDB HTTP 导出、线程约束、与 Redis 8 版本的差异以及运维提示。

来源：决策与不变量见 [Valkey 9.2 实施契约](valkey9_codis_server_contract_zh.md)（D1–D15、§4、§7、附录 A/B），实际落地与偏差见 [实施记录](valkey9_implementation_record_zh.md)。Redis 8 内嵌引擎已停用，原有实现见[历史文档](redis8_codis_server_zh.md)。

验证状态：**2026-12-04 已在 ENV-03 完成 Linux 真机 A0–A8 功能与集成验证**（A6 30 分钟长稳与性能基线延后，见[真机验证记录](validation/valkey9_codis_server_zh.md)与[真机验证索引](validation/README.md)）。macOS 上的构建、Tcl 级与 e2e 冒烟只作预检，不计入真机结论。

## 概览

| 项 | 值 |
|---|---|
| 内核 | Valkey tag `9.2.1` / `d1a551720f5feb1a2ff5b9a7b5e22520ae77eeef` |
| 源码 | `extern/valkey-9.2.1/`（`git archive 9.2.1` 导出，git-tracked，Codis 补丁直接改在树内） |
| 二进制 | `bin/codis-server`（上游 `valkey-server`），helper 为 `bin/valkey-cli`、`valkey-benchmark`、`valkey-sentinel`、`valkey-check-aof`、`valkey-check-rdb` |
| 随包配置 | `config/valkey.conf`（由 `extern/valkey-9.2.1/valkey.conf` 注入 `codis-enabled yes` 与两个空迁移认证项生成）、`config/sentinel.conf`（由上游 `sentinel.conf` 生成） |
| 引擎标识 | `INFO server` 的 `server_name:valkey`、`valkey_version:9.2.1`（`src/server.c:6558-6560`） |
| `redis_version` | 恒为 `7.2.4`（`src/version.h` 的兼容标识，永不超 7.2.x），**不能**当引擎版本使用 |
| RDB | 版本 81、魔数 `VALKEY`（`src/rdb.h`）；文件头 9 字节 `VALKEY081`；DUMP/RESTORE payload 版本 81 |
| 许可证 | `extern/valkey-9.2.1/COPYING`（BSD-3）与 `LICENSES/` 原样保留；Codis 自身 MIT |

- 单引擎：`make codis-server` 只产出 Valkey 9.2.1 内核，不与 Redis 8 双跑。Redis 8.6.3 写 v13 / `REDIS0013`，Valkey 9.2 写 v81 / `VALKEY081`，DUMP payload 版本也互不相同，因此**跨引擎 slot 迁移、互为主从、RDB 互读均不可行**（契约 §1.2）。
- 准入：dashboard 的 `GroupAddServer` 同时校验 `server_name == valkey` 与 `SLOTSINFO` 能力，裸 Valkey 与旧 Redis 8 codis-server 都会被拒绝；slot 迁移发起前再校验一次（D12）。
- 行为契约不变：命令名、arity、flags、返回数组格式、1024 slot 模型、tag 索引语义、RDB 导出入口、线程约束保持 [附录 A](valkey9_codis_server_contract_zh.md#附录-a行为契约不变量切换后不得改变) 的不变量；变的是承载它们的 Valkey API（例如 `redisDb` → `serverDb`、`robj` 内嵌 key/expire、`ConnectionType` 出站连接）。

## 配置面

Codis 模式只有六个 `codis-*` 配置项，名称与语义与 Redis 8 期完全一致（`src/config.c:3525-3527`、`:3564-3566`、`:3714`）：

| 配置 | 类型 / flags | 默认 | 语义 |
|---|---|---|---|
| `codis-enabled` | bool，`IMMUTABLE_CONFIG` | `no` | 进入 Codis 1024 slot 模式；随包 `config/valkey.conf` 写为 `yes` |
| `codis-migration-auth-user` | string，`MODIFIABLE_CONFIG \| SENSITIVE_CONFIG`，`EMPTY_STRING_IS_NULL` | 空 | 迁移连接使用的 ACL 用户 |
| `codis-migration-auth-pass` | string，同上 | 空 | 迁移连接使用的密码；两项为空时回退到 `requirepass` |
| `codis-rdb-export-enabled` | bool，`IMMUTABLE_CONFIG` | `no` | 打开 RDB HTTP 导出入口 |
| `codis-rdb-export-auth` | string，`IMMUTABLE_CONFIG \| SENSITIVE_CONFIG`，`EMPTY_STRING_IS_NULL` | 空 | `X-Codis-RDB-Auth` 密钥；enabled 为 `yes` 而 auth 为空时启动失败 |
| `codis-rdb-export-rate-limit` | size_t，`MODIFIABLE_CONFIG`，`MEMORY_CONFIG`，0..`LONG_MAX` | `0` | 导出 body 全局限速，0 不限速；`applyCodisRdbExportRateLimit()`（`src/config.c:3468`）在 `CONFIG SET` 时重算令牌桶并恢复在途导出 |

- immutable / apply：`codis-enabled`、`codis-rdb-export-enabled`、`codis-rdb-export-auth` 是启动开关，`CONFIG SET` 报 `can't set immutable config`，改动需重启；`codis-migration-auth-*` 与 `codis-rdb-export-rate-limit` 可运行期调整，后者即时生效。
- 互斥与前置校验都在 `loadServerConfigFromString()`（`src/config.c:674-694`）：`codis-enabled yes` 与 `cluster-enabled yes` 同时出现报 `codis-enabled and cluster-enabled are mutually exclusive`；`codis-rdb-export-enabled yes` 而 auth 为空报 `codis-rdb-export-auth must be set when codis-rdb-export-enabled is yes`。
- **Codis 模式拒绝 forkless infrastructure**：`codis-enabled yes` 时设置 `forkless-infrastructure-enabled yes`（或 `forkless-policy prefer-forkless`）会以 `forkless-infrastructure-enabled is not supported when codis-enabled is yes` 在配置加载阶段 FATAL 退出（`src/config.c:694`）。原因是 `src/bgiteration.c:610` 的 `fullScanIteratorHasPassedItem` 只按 cluster slot 取桶，Codis 模式会把所有 key 当 0 号桶，并发写入时可能产出错误快照；修正该判定（`cluster_enabled || codis_enabled`）后才能放开。
- `CONFIG REWRITE` 与空认证项：非默认值（如 `codis-rdb-export-rate-limit`）会保留；`codis-migration-auth-user ""` / `-pass ""` 这类**空值行会被 rewrite 删除**——这是 `EMPTY_STRING_IS_NULL` 的既有语义，在 Redis 8.6.3 二进制上并排复现结果相同。验收口径是"非默认值保留、空认证值重载后语义一致"，不是"空值行仍在文件里"。
- `databases`：Codis 模式不把 DB 数量固定为 1，`SELECT <db>` 与多 DB 语义保持原样；所有按 DB 编号索引的缓存（迁移 client、围栏队列）都在 `initServer()` 里 `server.db` 分配之后按 `server.dbnum` 创建。

不做什么：

- 不启用 Valkey Cluster：没有 cluster bus、gossip、`MOVED`/`ASK`，不暴露 cluster-only 命令语义。
- 不改变持久化格式语义，也不把 Codis 变成通用代理；Codis 模式只影响 slot 维度、Codis 命令与其辅助索引。
- 不随包开启上游新增运维能力：`extended-redis-compatibility`、`repl-compression`、`repl-throttling-enabled`、`hotkeys-*`、`priority-*` 保持上游默认；随包 `valkey.conf` 使用 Valkey 原生配置名（`commandlog-*`、`primaryauth`/`primaryuser`），不写 Redis 别名（D11）。

## Slot 模型

Codis 模式固定 1024 slot，与 Valkey Cluster 的 CRC16/16384 是两套独立空间。

- 常量 `CODIS_SLOT_MASK_BITS`（10）、`CODIS_SLOTS`、`CODIS_SLOT_MASK`（`0x3ff`）与 `codisHashInfoForKey()` / `codisHashSlot()` 都在 `src/server.h:3885-3924`。
- slot → 桶下标集中在 `getKVStoreIndexForKey()`（`src/db.c:247`）与 `getKVStoreIndexUsingCachedSlot()`（`src/db.c:255`）：Codis 模式直接返回 CRC32 slot，cluster 模式仍走 `keyHashSlot()`；后者在 Codis 模式下没有"客户端缓存 slot"（`c->slot` 是 cluster-only 字段），每次按键计算。
- keyspace：`serverDb.keys` / `serverDb.expires` 是 `kvstore`，Codis 模式以 `slot_count_bits = 10` 加 `KVSTORE_FREE_EMPTY_HASHTABLES` 创建（`createDatabase()` `src/server.c:3053-3071`，tempDb 同样由此创建），per-slot dict 就是主 keyspace。不存在额外的 `hash_slots[1024]` 平行索引。
- 异步 flush 的复用点：`emptyDbAsync()`（`src/lazyfree.c:217-234`）用同样的 bits 建库并换入新索引；`dbExpandGeneric()` 在 Codis 模式按 `db_size / 1024` 扩容（`src/db.c:2349`），否则 RDB 加载会预分配 1024 个超大 hashtable。
- tag 规则：key 中第一个 `{...}` 子串是 hash tag，`{}` 空 tag 也算 tag，`{a` 这类不闭合的不算；对 tag 或整 key 做 IEEE CRC32 再 `& 0x3ff`。与 Go 侧 `pkg/proxy/mapper.go` 的 `Hash()`（`crc32.ChecksumIEEE(hashTagOrKey(key)) % 1024`）等价，CRC32 表在 `src/slots.c:30-60`（Valkey 无 `crc32.c`）。
- `SLOTSHASHKEY` ↔ Go `Hash()` 对拍 1000 个 key（plain / `{tag}:x` / `{}` / 多 tag / unicode / 长 key）在 macOS 预检与 ENV-03 Linux 真机均为 `mismatches=0`（真机证据见 [validation/valkey9_codis_server_zh.md](validation/valkey9_codis_server_zh.md)）。

| 模式 | `slot_count_bits` | slot 空间 | slot 计算 |
|---|---:|---:|---|
| standalone | 0 | 无 slot 分区 | 不适用 |
| `cluster-enabled yes` | 14 | 16384 | CRC16（Valkey Cluster） |
| `codis-enabled yes` | 10 | 1024 | CRC32 & 0x3ff |

## Tag 索引

`SLOTSMGRTTAGONE` / `SLOTSMGRTTAGSLOT`（及 `-ASYNC` 变体）要按 hash tag 找出同组 key，而 `kvstore` 只提供 slot 维度视图，因此 Codis 模式在 DB 上补了一个可丢弃的辅助索引。

- `serverDb.codis_tagged_keys`（`src/server.h:1028`）是 fbtree 支撑的 `OrderedIndex`，只记录带 `{...}` tag 的 key；score 是**完整 CRC32**（double 承载 32 位，精确），element 是索引自持的 key sds 副本。
- Valkey 9.2 已无 `zskiplist`（zset 也改为 `OrderedIndex`），因此 Redis 8 的 zskiplist 换成了 `OrderedIndex` + 新增的 `orderedIndexSeekToScoreAndElement()`（`src/ordered_index.c:682`）：同一个 tag 的所有 key 共享 score，按 (score, element) 一次下降精确定位（`codisTagIndexFind()` `src/slots.c:69`），避免 Redis 8 分数段 seek 后线性走同 tag 键。实测 20000 个同 tag 键的插入/删除从 0.695s/0.248s 降到 0.027s/0.021s。
- 挂点（都只经 helper，不直接操作结构）：`dbAddInternal()` 新增 key（`src/db.c:236`）、`dbAddRDBLoad`（RDB 载入单 key）、`dbGenericDeleteWithDictIndex()`（`src/db.c:514`，sync/async/expire/evict 全部经此）、`emptyData()` 同步分支 reset（`src/db.c:670`）、`emptyDbAsync()` 换入新索引并把旧索引交给 lazy-free BIO（`src/lazyfree.c:234`，释放见 `src/lazyfree.c:31`）、RDB 加载完成后 `codisTagIndexRebuild()`（`src/rdb.c:4252`，覆盖启动、`DEBUG RELOAD` 与复制 tempDb）。**覆盖写（`dbSetValue`）不挂点**：key 名不变，索引以 key 名为准。
- 索引随 keyspace 一起交换：全量同步先加载到 tempDb，在 `swapMainDbWithTempDb()`（`src/db.c:1898`）里与 `keys` / `expires` 一起字段级交换，tempDb 在交换前已重建；`SWAPDB` 走 `dbSwapDatabases()`（`src/db.c:1847`，`swapdbCommand()` `src/db.c:1953`），同样交换两个 DB 的 `codis_tagged_keys`。
- `discardTempDb()`（`src/db.c:749-758`）：先 `emptyDbStructure(async)` 让旧索引随旧 keyspace 交给 BIO，再释放新索引并置 NULL，覆盖"全量同步成功后丢弃旧 DB"与"加载失败销毁 tempDb"两条路径，无双重释放。
- 一致性检查：`SLOTSCHECK`（`src/slots.c:582`）同时校验 slot keyspace 与 tag 索引，违例时报 `codis tag index check failed: …`；`DEBUG CODIS-TAGINDEX-ASSERT`（`src/debug.c:894-906`）全量扫描当前 DB，通过时回 `OK keys=<N> tagged=<M> slots_used=<K>`，包含"每个 key 所在 dict index 等于其 Codis slot"的桶位校验。该 DEBUG 子命令需要 `enable-debug-command yes`（或 `local`）才能执行；非 Codis 模式返回 `ERR codis mode is not enabled`（`src/slots.c:150-153`）。

不做什么：

- 不重建 `hash_slots[1024]` 平行 slot 索引：主 keyspace 已按 slot 分区，再维护同维度索引会引入双写一致性负担。
- 不把 tag 索引做成持久化状态（不写 RDB/AOF），也不在增量 hook 上假设"会补齐"：全量重建是权威修复点。

## 命令

25 条 Codis 命令通过 command JSON 注册，源文件是 `extern/valkey-9.2.1/src/commands/slots*.json`（11 个同步 + 14 个异步）；`commands.def` 由 `python3 utils/generate-command-code.py` 在 `make codis-server` 时再生（`src/Makefile:833-835`），不手改。生成器强制 flag 与 ACL 类别一致（`WRITE`⇔`@write`、`READONLY`⇒`@read`、`FAST`⇔`@fast`，否则 `@slow`），所以 JSON 的 `acl_categories` 相对 Redis 8 补了 `READ`/`WRITE`/`FAST`/`SLOW`；名称、arity、flags、`key_specs`、reply schema 不变。

实现位置：同步家族在 `extern/valkey-9.2.1/src/slots.c`，异步家族在 `extern/valkey-9.2.1/src/slots_async.c`。

| 命令 | arity | 函数 | 家族 |
|---|---:|---|---|
| `SLOTSCHECK` | 1 | `slotscheckCommand`（`slots.c:582`） | 同步：一致性检查 |
| `SLOTSDEL` | -2 | `slotsdelCommand`（`slots.c:511`） | 同步：按 slot 删除 |
| `SLOTSHASHKEY` | -1 | `slotshashkeyCommand`（`slots.c:414`） | 同步：slot 查询 |
| `SLOTSINFO` | -1 | `slotsinfoCommand`（`slots.c:423`） | 同步：slot 查询 |
| `SLOTSSCAN` | -3 | `slotsscanCommand`（`slots.c:458`） | 同步：slot 查询 |
| `SLOTSMGRTONE` | 5 | `slotsmgrtoneCommand`（`slots.c:1124`） | 同步迁移 |
| `SLOTSMGRTSLOT` | 5 | `slotsmgrtslotCommand`（`slots.c:1119`） | 同步迁移 |
| `SLOTSMGRTTAGONE` | 5 | `slotsmgrttagoneCommand`（`slots.c:1134`） | 同步迁移 |
| `SLOTSMGRTTAGSLOT` | 5 | `slotsmgrttagslotCommand`（`slots.c:1129`） | 同步迁移 |
| `SLOTSMGRT-EXEC-WRAPPER` | -3 | `slotsmgrtExecWrapperCommand`（`slots.c:1300`） | 同步：迁移中写拦截 |
| `SLOTSRESTORE` | -4 | `slotsrestoreCommand`（`slots.c:1195`） | 同步：fragment restore |
| `SLOTSMGRTONE-ASYNC` | -7 | `slotsmgrtOneAsyncCommand`（`slots_async.c:1006`） | 异步迁移 |
| `SLOTSMGRTTAGONE-ASYNC` | -7 | `slotsmgrtTagOneAsyncCommand`（`slots_async.c:1011`） | 异步迁移 |
| `SLOTSMGRTSLOT-ASYNC` | 8 | `slotsmgrtSlotAsyncCommand`（`slots_async.c:996`） | 异步迁移 |
| `SLOTSMGRTTAGSLOT-ASYNC` | 8 | `slotsmgrtTagSlotAsyncCommand`（`slots_async.c:1001`） | 异步迁移 |
| `SLOTSMGRTONE-ASYNC-DUMP` | -4 | `slotsmgrtOneAsyncDumpCommand`（`slots_async.c:1059`） | 异步：离线报文 |
| `SLOTSMGRTTAGONE-ASYNC-DUMP` | -4 | `slotsmgrtTagOneAsyncDumpCommand`（`slots_async.c:1064`） | 异步：离线报文 |
| `SLOTSRESTORE-ASYNC` | -2 | `slotsrestoreAsyncCommand`（`slots_async.c:1356`） | 目标侧恢复 |
| `SLOTSRESTORE-ASYNC-AUTH` | 2 | `slotsrestoreAsyncAuthCommand`（`slots_async.c:1376`） | 目标侧握手 |
| `SLOTSRESTORE-ASYNC-AUTH2` | 3 | `slotsrestoreAsyncAuth2Command`（`slots_async.c:1390`） | 目标侧握手 |
| `SLOTSRESTORE-ASYNC-SELECT` | 2 | `slotsrestoreAsyncSelectCommand`（`slots_async.c:1400`） | 目标侧握手 |
| `SLOTSRESTORE-ASYNC-ACK` | 3 | `slotsrestoreAsyncAckCommand`（`slots_async.c:1509`） | 目标侧 ACK |
| `SLOTSMGRT-ASYNC-STATUS` | 1 | `slotsmgrtAsyncStatusCommand`（`slots_async.c:1098`） | 异步：观测 |
| `SLOTSMGRT-ASYNC-FENCE` | 1 | `slotsmgrtAsyncFenceCommand`（`slots_async.c:1070`） | 异步：批次边界 |
| `SLOTSMGRT-ASYNC-CANCEL` | 1 | `slotsmgrtAsyncCancelCommand`（`slots_async.c:1087`） | 异步：释放缓存的迁移连接 |

- **standalone（`codis-enabled no`）下的守卫**：22 条命令显式回 `ERR codis mode is disabled`——`SLOTSINFO`、`SLOTSSCAN`、`SLOTSDEL`、`SLOTSCHECK`，同步迁移 4 条（`SLOTSMGRTSLOT`/`TAGSLOT`/`ONE`/`TAGONE`），以及 14 条异步家族命令。守卫的作用是避免用 slot 号去索引 standalone 的单 hashtable。三个例外：`SLOTSHASHKEY` 始终可用（纯 CRC32 计算，不碰 per-slot dict）；`SLOTSRESTORE` 与 `SLOTSMGRT-EXEC-WRAPPER` 只用普通 KV API，在 standalone 下按普通读写执行（wrapper 的 status `1` 依赖迁移状态，standalone 恒为 0）。
- 错误一律 Redis error reply，不新增非标准 envelope；slot 命令作用于当前 `SELECT` 后的 DB；Go 侧（`pkg/utils/redis/client.go`、`pkg/topom/topom_slots.go`）按原格式逐字解析，因此返回数组形状保持 Redis 8 期不变。
- 服务端没有 `PHPATHEXPIRE`；Path Hash 的写入命令是 `PHSET key path FIELDS n f v …`（见"与 Redis 8 版本的差异"）。

## 同步迁移

```text
SLOTSHASHKEY key [key ...]                   -> array<int>，每项 0..1023
SLOTSINFO [start] [count]                    -> array<array<int,int>>，仅非空 slot 的 [slot, key_count]
SLOTSSCAN slot cursor [COUNT n]              -> [next_cursor, [key ...]]
SLOTSDEL slot [slot ...]                     -> array<array<int,int>>，删除后各 slot 的 [slot, key_count]
SLOTSCHECK                                  -> +OK，或一致性 error
SLOTSMGRTSLOT host port timeout slot         -> [migrated_count, remaining_count]
SLOTSMGRTTAGSLOT host port timeout slot      -> [migrated_count, remaining_count]
SLOTSMGRTONE host port timeout key           -> migrated_count（0 或 1）
SLOTSMGRTTAGONE host port timeout key        -> migrated_count（同 tag 组内迁移的 key 数）
SLOTSMGRT-EXEC-WRAPPER key command [arg ...] -> [status, <command 的原始回复>]
SLOTSRESTORE key ttlms serialized-value [...] -> +OK
```

- 一次一个 key：`SLOTSMGRTSLOT` 返回 `[本次迁移的 key 数, 该 slot 剩余 key 数]`，`SLOTSMGRTONE` 返回 0 或 1；proxy 反复调用 `SLOTSMGRTSLOT` 直到剩余数为 0。`SLOTSMGRTTAGONE` / `SLOTSMGRTTAGSLOT` 以第一个参数定位 hash tag，把同组 key 一起迁移（无 tag 时退化为单 key），整组是全有或全无。
- 出站连接按 `host:port` 缓存：`codisSlotsmgrtGetSocket()`（`src/slots.c:723`）经 `connBlockingConnect` / `connSyncWrite` / `connSyncReadLine`（`connection` API，D7），缓存 dict 与惰性 TTL 清理都在 `slots.c` 内，`slotsmgrt_cleanup()`（`src/slots.c:680`）由 `serverCron` 每秒调用；socket 记录 db 与 `authorized` 位，AUTH 在未认证时发送，认证凭据回退 `requirepass`。
- **握手分步**：`codisSlotsmgrt()`（`src/slots.c:826`）用 `codisSlotsmgrtRoundTrip()`（`src/slots.c:782`）先写 AUTH 并读回复、再写 SELECT 并读回复，两步都是 `+OK` 后才发 `SLOTSRESTORE` payload；`pfd->db` 只在 SELECT `+OK` 后记录。这样目标拒绝 SELECT 时不会把恢复落到旧 DB。
- **仅 `+OK` 后删源**：payload 的回复是 `+OK` 时才调用 `codisSlotsmgrtRemoveKeys()`，用 `dbSyncDelete` 删除并把删除传播为一条确定性 `DEL`（`alsoPropagate` + `preventCommandPropagation`，`src/slots.c:952-953`），副本与 AOF 都不会重放 `SLOTSMGRT*` 原命令。
- 错误文案：目标拒连或超时报 `-IOERR error or timeout writing to target` / `-IOERR error or timeout reading from target`（Valkey 的 `connBlockingConnect` 在首次写时才报错，与上游 `MIGRATE` 一致）；握手失败报 `error on slotsrestore, auth failed` / `select failed` / `migration failed`。任何失败都关闭对应缓存 socket 并返回错误，**不删源端数据**。
- 迁槽时空字符串 key 仍进入转发流程。半异步模式按整组 tag 判断归属，首个 key 缺失时还要检查源端同 tag 的现存 key 和待确认记录。已删除或已过期的待确认键也保留组归属。
- 目标切主后，如果源端要求重试原目标，Dashboard 持久化 `action.blocked`（槽号、DB、当前目标和错误）与 `action.original_target`，跳过该槽并继续调度其它槽。先核对两端数据、复制历史以及原地址对应的实例。只有安全恢复原目标后才允许继续重试，不能直接向新主补删。旧源端未返回原地址时，人工核对并恢复原目标后，通过 `--slot-action --disabled=1` 暂停、再以 `--slot-action --disabled=0` 启用，触发一次复查。源端保护仍然有效。
- `SLOTSMGRT-EXEC-WRAPPER` 返回 `[status, reply]`。`-1` 表示命令或权限检查失败，`0` 表示可转发给目标端，`1` 表示写入命中迁移围栏，`2` 表示已在源端执行。由内层命令决定传播内容，`SPOP` 和脚本产生的实际写入只传播一次。

### `SLOTSRESTORE` 的批量 TTL 与传播顺序

- 一条命令可带多个 `key ttl payload` 三元组；写入前**逐项**校验：TTL 非整数/负数报错，超过 `LLONG_MAX - now` 报 `invalid expire time in 'slotsrestore' command`（`src/slots.c:1224-1235`），payload 校验失败报 `dump payload version or checksum are wrong`——任何一项不合格都不会留下半批。
- 绝对过期时间在写入前算一次（`now + ttl`），已过期项不创建、其陈旧副本删除并传播 `DEL`；重复 key 先删后写。
- 传播顺序：`codisSlotsrestorePropagate()`（逐项 `codisSlotsrestorePropagateItem()`，`src/slots.c:1157`）先传播 `SLOTSRESTORE (ttl 0)`，再**同批按每个三元组的顺序**追加绝对 `PEXPIREAT`（已过期项按原位置传播 `DEL`）。这样副本与 AOF 重放不会把前一项的过期时间套到后一项写入的值上，也不会重启相对 TTL。
- payload 是单个对象的 RDB 序列化片段（与 `DUMP`/`RESTORE` 同编码，版本 81）；目标端按 payload 的实际类型反序列化，声明类型校验只存在于异步变体（`SLOTSRESTORE-ASYNC <type>`）。

## 异步迁移

```text
SLOTSMGRTSLOT-ASYNC host port timeout maxbulks maxbytes slot numkeys     -> [migrated_count, remaining_count]
SLOTSMGRTTAGSLOT-ASYNC host port timeout maxbulks maxbytes slot numkeys  -> [migrated_count, remaining_count]
SLOTSMGRTONE-ASYNC host port timeout maxbulks maxbytes key [key ...]     -> migrated_count
SLOTSMGRTTAGONE-ASYNC host port timeout maxbulks maxbytes key [key ...]  -> migrated_count
SLOTSMGRTONE-ASYNC-DUMP timeout maxbulks key [key ...]                   -> array<SLOTSRESTORE-ASYNC 命令>
SLOTSMGRTTAGONE-ASYNC-DUMP timeout maxbulks key [key ...]                -> array<SLOTSRESTORE-ASYNC 命令>
SLOTSMGRT-ASYNC-FENCE                                                    -> +OK
SLOTSMGRT-ASYNC-CANCEL                                                   -> 0 或 1（是否释放了缓存的迁移连接）
SLOTSMGRT-ASYNC-STATUS                                                   -> 18 元素 key/value 数组，或 null array
```

- 每个 DB 在 `server.slotsmgrt_cached_clients` 中保存一个连接状态。`connConnect` 异步建连，连接成功后创建专用 client 并开始握手。连接期间 `STATUS`、`FENCE`、超时与 `CANCEL` 都有效。
- **握手状态机 INIT → AUTH(/AUTH2) → SELECT → READY**（`slots_async.c:50-55`）：每一步只排队一条消息并等回复，READY 之后才允许批次字节，任何一步失败都在第一次 restore 之前中止。
- `slotsmgrtAsyncReadHandler()` 仅接受三元素 `SLOTSRESTORE-ASYNC-ACK` 数组、`+OK` 和错误行。跨多次读取保留未完成的帧，按读事件开始时的在途数量核对 ACK。最后一个 ACK 同一缓冲区中还有多余字节时中止批次。补发引发的惰性过期与本次事件的删除一起传播。
- 在线迁移对存在的键只发送 `object`，目标校验后覆盖旧值。离线 `-DUMP` 仍输出 `delete` + `object`。同一批次对每个 tag CRC32 只展开一次，跨事件遍历用安全迭代器。
- **确认与重试**。全部 ACK 到齐后源端才删除本批键并传播 `DEL`，随后更新等待者的复制偏移量，供 `WAIT` 使用。断连、超时、错误回复、取消或源端暂停复制时，源端保留数据并记录已发送但未完成交接的键。握手失败不产生恢复记录。
- **待确认的键仍由源端回答**。删除或过期后，wrapper 的 `GET` 返回 `[2, nil]`。向原 `host:port` 重试异步迁移时，按源端现状补发 `object` 或 `delete`，收到全部 ACK 后才清除记录。目标地址变化或对同一 slot 切换为同步迁移会报错。即使该 DB 已为空，`INFO keyspace` 也会保留 `keys=0` 的行，供 Dashboard 继续调度。
- **恢复与升级**。RDB 用 `codis-pending` AUX 字段保存待确认键。复制和 AOF 用仅供内部重放的 `SLOTSRESTORE-ASYNC pending` 更新记录。主从都升级后再开启迁移。回退旧版本前先完成重试并重写 AOF。源端在识别失败、持久化恢复记录前宕机，仍需核对两端数据。
- **写围栏**。路由键或内层命令声明的任一键命中本批键或同 tag CRC32 时，写命令及可能写入的 Lua 脚本返回 status `1`，只读命令及无关写入可以继续。`SWAPDB` 拒绝交换有在途批次或待确认记录的库。清库、切换主库、全量同步替换数据集时会断开旧连接，迟到的 ACK 无法删除新库数据。
- 四条在线 `SLOTSMGRT*-ASYNC` 和 `SLOTSMGRT-ASYNC-FENCE` 不能在 `MULTI` 中排队，也不能在禁止阻塞的执行环境中启动。
- **回包类型**：发起者（`CLIENT_SLOTSMGRT_ASYNC_INITIATOR`）收 `[migrated]` 或 `[migrated, remaining]`，`SLOTSMGRT-ASYNC-FENCE` 等待者收 `+OK`，已断开的等待者在 `freeClient()` 时先解链、不再回包（`notifySlotsmgrtAsyncClient()`）。
- **解阻塞语义**：`BLOCKED_SLOTSMGRT` 在 `unblockClient()`（`src/blocked.c`）里除了回包还必须退役 `pending_command`——Valkey 会在解阻塞时重执行阻塞 client 的待处理命令，遗漏会让每个围栏调用方多收一个 `:0` 并打乱 proxy 的回复配对。这是 Valkey 侧的关键适配。
- **TTL 规则**：恢复与 `expire` 在相加前按同步路径规则校验（非整数 `value is not an integer or out of range`、负数 `invalid ttl value, must be >= 0`、溢出 `invalid expire time in 'slotsrestore' command`），复用 `codisSlotsrestorePropagateItem()`：`expire > 0` 传播绝对 `PEXPIREAT`，`expire 0` 传播 `PERSIST`，已过期项按 `DEL` 传播；目标、副本、AOF 三处 `PTTL` 一致且重放不重置。
- **目标侧权限**：`SLOTSRESTORE-ASYNC-SELECT` 现在按调用者的 `select` 权限校验（`slots_async.c:1405-1420`），迁移用户只有在同一 selector 同时被允许该命令与 `select` 时才能切库；目标端还会拒绝"该 DB 自己正在迁出"时的 restore（`the specified DB is being migrated`）。
- `SLOTSRESTORE-ASYNC` 的 `<type>` 取 `object`（不限定类型）、`string`、`list`、`hash`、`dict`（即 set）、`zset`；声明类型与 payload 实际类型不符回 `wrong payload type (expect=..,got=..)`，不静默丢 key。
- `SLOTSMGRT-ASYNC-STATUS` 输出 `host`、`port`、`used`、`timeout`、`lastuse`、`since_lastuse`、`sending_msgs`、`blocked_clients` 与 `batched_iterator`（含 `keys`、`timeout`、`maxbulks`、`maxbytes`、`emitted_msgs`）；缓存 client 不存在时回 null array。
- 默认值与上限：`timeout` 0 取默认 30s，`maxbulks` 默认 200（`-DUMP` 1000）、上限 `512*1024`，`maxbytes` 默认 `512KB`、上限 `INT_MAX/2`；空闲 `slotsmgrtAsyncCleanup()` 由 `serverCron` 每秒驱动。

## ACL

Codis 模式补上了 Redis 8 期继承下来的 ACL 缺口（D15）：

- **wrapper 内层检查**：`SLOTSMGRT-EXEC-WRAPPER` 内层用 `ACLCheckAllPerm()` + `getAclErrorMessage()` + `addACLLogEntry()`，越权回 `[-1, NOPERM…]` 并记 ACL log；外层 `+@read -@write`、内层 `-set`、channel 规则（如 `resetchannels` 包裹 `SPUBLISH`）都照常生效。
- 检查顺序为路由键 ACL、内层命令 ACL、写围栏、路由键存在性及待确认状态，最后执行命令。同 tag 的新键在迁移期间也受写围栏保护。重试补删的键与其余迁移键一起校验权限。
- **批量命令单 selector 授权**：`codisAclCheckBulkCommand()`（`src/slots.c:356`）合成单 key spec 后调 `ACLCheckAllUserCommandPerm()`，要求**同一个 selector** 同时放行命令、DB 与全部受影响 key；同步批量命令（`SLOTSDEL`、按 slot/tag 的同步与异步迁移）全部改用该检查，`-DUMP` 变体只读，用 `RO|ACCESS`（`SLOTSMGRT_ASYNC_DUMP_PERM`）。
- 拒绝语义：任一 key 越权则整体拒绝且两端都不动（`NOPERM`），拒绝时 `master_repl_offset` 增量为 0，便于运维确认没有半写。
- 迁移凭据：`codis-migration-auth-user` / `-pass` 为空时回退 `requirepass`；配置命名用户后出站连接先发 `AUTH [user] pass`（`AUTH2` 语义）。目标端迁移用户需要 key 写/删权限与 `select` 权限。

## RDB HTTP 导出

RDB 导出复用普通客户端端口，默认关闭，只导出本机 `dbfilename` 对应的最新已完成 RDB：

```text
GET /codis/rdb/latest HTTP/1.1
X-Codis-RDB-Auth: <secret>

HTTP/1.1 200 OK
Content-Type: application/octet-stream
Content-Length: <bytes>
Content-Disposition: attachment; filename="dump.rdb"
X-Codis-RDB-Mtime: <unix seconds>
Connection: close
```

- 配置：`codis-rdb-export-enabled`（默认 `no`，immutable）、`codis-rdb-export-auth`（`X-Codis-RDB-Auth` 密钥，immutable 且 sensitive，enabled 时不得为空）、`codis-rdb-export-rate-limit`（默认 `0` 不限速，可 `CONFIG SET` 即时生效）。
- 识别：只接受精确的 `GET /codis/rdb/latest`（HTTP/1.0/1.1），头部 ≤ 8 KB 到 `\r\n\r\n`，头部不完整时跨读累积。**每个连接只判一次**：`client.codis_rdb_export_probe` 初始为 UNDETERMINED（fake/内部 client 直接 NOT_EXPORT），首个请求决定后不再变更；主线程入口与 IO 线程入口共用同一谓词 `codisRdbExportTryHandle()`（`src/codis_rdb_export.c:701`）。
- 文件头：完整校验 9 字节 `VALKEY` + 三位版本，即 `VALKEY081`（`src/codis_rdb_export.c:224-234`）；`VALKE`、截断、`VALKEY008`、`VALKEZ081`、`REDIS0011` 一律 404。
- 状态码：认证缺失或错误 403（不打开文件）；没有可用 RDB 404；头部超限 400；正常 200 后按 chunk 从 fd 流式写出，`Content-Length` 与文件字节一致。无快照时不会临时生成，**调用方负责先 `BGSAVE`**（dashboard 的远程拉取只下载已有快照，见 [RDB 分析](rdb_analysis_zh.md)）。
- 限速：进程级 token bucket，所有导出连接共享 body 预算，burst 最多 `min(rate_limit, NET_MAX_WRITES_PER_EVENT)`；额度不足时摘掉 writable handler 并用时间事件恢复；`CONFIG SET` 会重算并恢复在途导出。HTTP 头与错误响应不参与限速。
- 线程：导出 client 的读写都被 `clientMustStayOnMainThread()` 钉在主线程；IO 线程只做形态识别并置读结果交接位，不解析、不打开文件、不读 `server.rdb_filename`（D9）。
- 不做什么：不执行 `SAVE`/`BGSAVE`、不改 `lastsave`/dirty/AOF/复制状态；不接受客户端指定路径、DB、slot、key pattern，不支持 Range、断点续传、压缩、加密、独立端口。

Dashboard 侧配置键（`rdb_analysis_remote_fetch_enabled` / `_auth` / `_timeout` / `_max_concurrent`）语义不变，细节见 [rdb_analysis_zh.md](rdb_analysis_zh.md)。

## IO 线程与线程模型

- 命令执行、DB/复制/AOF 状态修改、`serverCron`、`beforeSleep` / `afterSleep` 仍只在主线程；IO 线程只做 socket 读写与 RESP 解析，读到完整命令后只标记并交回主线程执行。
- **`clientMustStayOnMainThread(c)`**（`src/io_threads.c:702`）是单一谓词，`trySendReadToIOThreads()`（`:712`）与 `trySendWriteToIOThreads()`（`:763`）都调用它。它覆盖：(a) 主线程持有的 RDB 导出状态；(b) 迁移相关 client（`c->slotsmgrt_flags != 0`）。
- HTTP 首包的两段式识别：新连接的首个读请求可能已被 IO 线程接管，IO 线程读完只做形态识别（连接尚无已解析命令且 querybuf 前缀是 HTTP 方法）→ 不解析、置候选标记（`READ_FLAGS_CODIS_RDB_EXPORT_CANDIDATE` 读结果交接位）并交回主线程；主线程在 `processClientIOReadsDone()` 里先把 client 钉在主线程再调 `codisRdbExportTryHandle()`，非 HTTP 则回退正常解析。RESP 消费的观测在 `parseInputBuffer()` 内推进 `qb_pos` 时完成（裁剪之前），因此被裁剪到只剩 bulk value 的缓冲区不会再被检查。
- 迁移 client 的结构性隔离：`processInputBuffer()` 拒收带 `slotsmgrt_flags` 的输入，`freeClient()` 在 `unblockClient()` 前解链，`closeClientOnOutputBufferLimitReached()` 对缓存 client 提前返回。
- per-DB 数组（迁移缓存 client、围栏队列）必须在 `initServer()` 中 `server.db` 分配之后按 `server.dbnum` 创建；`initServerConfig()` 只置 `NULL`。按默认 16 分配再 `SELECT 31` 索引就是堆越界。
- BIO `bio_lazy_free` 线程只释放主线程已摘除的资源：旧 keyspace 与旧 tag 索引（`codisTagIndexFree()`，`src/lazyfree.c:31`）随旧 DB 一起交给它，它不执行命令、不碰活跃 keyspace。
- forkless BGSAVE 在 Codis 模式不可用（配置层拒绝，见"配置面"），需要用 `fork` 或 diskless 复制路径。

## 与 Redis 8 版本的差异清单

以下差异来自[实施记录](valkey9_implementation_record_zh.md)的"偏差"与批次说明；行为契约不变，变的是错误文案、实现载体和 Valkey 特有的数据类型。

| 项 | Redis 8 基线 | Valkey 9.2.1 |
|---|---|---|
| `SLOTSCHECK` 分区违例文案 | `codis slot keyspace mismatch: …` | `codis tag index check failed: …`（复用 `codisTagIndexAssert()`；Go 侧不解析该文案，`+OK` 与 `codis mode is disabled` 一致） |
| 目标拒连错误 | 直接给出连接错误 | `-IOERR error or timeout writing to target` / `reading from target`（`connBlockingConnect` 在首次写时才报错，与上游 `MIGRATE` 一致） |
| tag 索引载体 | `zskiplist` | fbtree 支撑的 `OrderedIndex` + 新增 `orderedIndexSeekToScoreAndElement()`（同 tag 删除不再线性扫描） |
| CRC32 实现位置 | `crc32.c` | `src/slots.c` 内建 IEEE 表（Valkey 无 `crc32.c`） |
| standalone 守卫 | 无此概念 | 22 条命令报 `codis mode is disabled`（`SLOTSHASHKEY` 与 `SLOTSRESTORE`/`SLOTSMGRT-EXEC-WRAPPER` 例外，它们不碰 per-slot dict） |
| 异步在线批次 | 先发 `delete` 再发 `object` | 存在的键发 `object`，重试时已删除或过期的键单独发 `delete` |
| 异步入站帧 | 普通 client 分派 | 只接受 ACK 帧/`+OK`/`-<code>`，非法帧中止且不删源；ACK 可携带目标端 `errcode`/`message` |
| 围栏 | 按 DB 判定 | key-aware（key 属于在飞批次或共享 tag CRC 时为 1） |
| 解阻塞 | key 阻塞类命令置 `CLIENT_PENDING_COMMAND` | 必须显式退役 `pending_command`，否则 Valkey 会重执行待处理命令并多回一个 `:0` |
| 出站连接 | `anetTcpBlockingConnect` | 同步迁移用 `connBlockingConnect`，异步迁移用 `connConnect` |
| 同步 socket 缓存 | `server.slotsmgrt_cached_sockets` | `slots.c` 内的缓存 dict + 惰性 TTL 清理，`slotsmgrt_cleanup()` 由 `serverCron` 驱动（不再挂 `server` 全局） |
| argv key 对象 | 直接取指针 | 临时/argv key 必须用 `objectGetVal()`，用 `objectGetKey()` 会让 `SLOTSMGRTSLOT` 崩溃 |
| RDB 头 | `REDIS` + v13（`REDIS0013`） | `VALKEY` + v81（`VALKEY081`） |
| 数据类型 | 无 Path Hash | Path Hash（`PHSET key path FIELDS n f v …`，RDB 类型 23）、hash field TTL（`HASH_2`）、`btree` 编码的 zset 落盘仍为 `ZSET_2` |
| forkless | 可进入 Codis 模式 | 配置加载阶段拒绝（`forkless-infrastructure-enabled is not supported when codis-enabled is yes`） |
| 上游既有差异（非契约） | 含 NUL 的内联垃圾静默 | 回 `Protocol error: embedded NUL byte`（不影响导出契约） |

## 运维提示

- `repl-diskless-sync-delay`：随包 `valkey.conf` 保留上游默认 `5`，副本全量同步会延迟 5 秒启动，本地短时验证需设为 `0` 或等待 > 5 秒，否则会看到 `master_link_status` 短暂为 `down`。
- 随包配置注入：`config/valkey.conf` 由 `extern/valkey-9.2.1/valkey.conf` 在 `databases` 行后注入 `codis-enabled yes` 与两个空迁移认证项并 `grep` 校验；`config/sentinel.conf` 由上游 `sentinel.conf` 注释掉 `sentinel` 行生成。两份都是生成物，改模板请改 `extern/valkey-9.2.1` 下的原始文件。
- `CONFIG REWRITE` 会删掉空的 `codis-migration-auth-user ""` / `-pass ""` 行（`EMPTY_STRING_IS_NULL` 语义），非默认值保留；重启后语义一致。
- `DEBUG CODIS-TAGINDEX-ASSERT` 需要 `enable-debug-command yes`（或 `local`）；`SLOTSCHECK` 与它是全量扫描，适合诊断而非高负载巡检。
- `io-threads` 默认 1；Valkey 9 的 IO 线程按负载动态激活，迁移与导出 client 始终留在主线程。压测确认"IO 线程真的激活"要看 `INFO` 的 `io_threads_active` 等指标（A6）。
- 可选运维能力（`repl-compression`、priority clients、服务端热 key、`maxmemory-scripts`、`extended-redis-compatibility`）默认关闭、随包不开启；开启前需评估资源与兼容性代价。
- 迁移认证建议配置命名用户（`codis-migration-auth-user` / `-pass`），否则所有迁移连接共用 `requirepass`。
- RDB 导出默认关闭；开启后必须设置 auth，并依赖网络隔离、TLS 或外层访问控制，限速只是进程级 body 预算。
- 验证状态：**2026-12-04 已在 ENV-03 完成 Linux 真机 A0–A8 功能与集成验证**（见 [validation/valkey9_codis_server_zh.md](validation/valkey9_codis_server_zh.md) 与[真机验证索引](validation/README.md)）；A6 30 分钟长稳压测与性能基线按要求延后。

## 已知限制

- 迁移只保证 Valkey 9.2 ↔ Valkey 9.2；不做与 Redis 8 的 fragment / RDB / DUMP 兼容，也不混用两种内核。
- tag 索引是运行期辅助视图，不写 RDB/AOF；崩溃恢复或全量加载后依赖 `codisTagIndexRebuild` 重建，故障时只影响按 tag 迁移，不影响数据正确性。
- `SLOTSINFO` 只返回非空 slot，调用方不要假设返回长度等于请求区间。
- 迁移中的写请求会被拒绝（`SLOTSMGRT-EXEC-WRAPPER` 回 status 1），客户端需要依赖 proxy 的重试或等待策略。
- 同一 DB 同时只允许一个异步迁移；`SLOTSMGRT-ASYNC-STATUS` / `FENCE` / `CANCEL` 按当前 DB 隔离。
- Codis 模式不支持 forkless BGSAVE；`bgiteration.c` 的桶判定修正后才可能放开。
- RDB HTTP 导出默认关闭、只导出 `dbfilename`，不支持 Range、断点续传、压缩、加密，没有独立端口或 TLS 终止；限速不承诺多连接公平。
- `MSETEX`、`HGETDEL`、`DELEX` 与事务类/Cluster-only 命令不在本次支持范围，见 [unsupported_cmds.md](unsupported_cmds.md)。

## 真机验证脚本

- **脚本路径**：`scripts/validation/valkey/run_valkey_engine.py`（已接入 `suite/run_suite.py` 的 `valkey` 步骤；依赖官方 Python Redis SDK：`pip3 install -r scripts/validation/requirements.txt`）。
- **执行命令**：
  ```bash
  # 配合验证集群跑完整 A0–A8（功能与集成，不含性能与 30 分钟长稳）
  python3 scripts/validation/valkey/run_valkey_engine.py --cluster <cluster.json>
  # 仅跑单机引擎项（A0–A6，跳过依赖集群的 A7/A8）
  python3 scripts/validation/valkey/run_valkey_engine.py --standalone-only
  ```
- 当前 11 项用例包括 `valkey-a0-config-and-guards`、`valkey-a1-slot-hash-and-tagindex`、`valkey-a1-replication-swapdb`、`valkey-a2-sync-migration-wrapper`、`valkey-a3-async-migration-fence`、`valkey-a3-async-retry`、`valkey-a4-slotsrestore-types-ttl`、`valkey-a5-mixed-rdb-export-parse`、`valkey-a6-iothreads-coexistence`、`valkey-a7-proxy-valkey-commands`、`valkey-a8-node-admission`。

相关文档：[valkey9_codis_server_contract_zh.md](valkey9_codis_server_contract_zh.md)（契约与验收表）、[valkey9_implementation_record_zh.md](valkey9_implementation_record_zh.md)（实施记录与偏差）、[redis8_codis_server_zh.md](redis8_codis_server_zh.md)（已停用）、[rdb_analysis_zh.md](rdb_analysis_zh.md)（dashboard RDB 分析）、[unsupported_cmds.md](unsupported_cmds.md)（proxy 命令边界）、[tutorial_zh.md](tutorial_zh.md)（集群部署与运维）。
