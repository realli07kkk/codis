# Valkey 9.2 Codis Server 引擎替换实施契约

本文是 codis-server 内核从 Redis 8.6.3 切换为 **Valkey 9.2.1** 的实施交接契约：锁定基线与范围、记录决策、给出补丁移植矩阵、proxy 新命令接入清单、实施顺序与验收表。实施 Agent 按本文执行；实施过程中产生的偏差与验收结果写入 [valkey9_implementation_record_zh.md](valkey9_implementation_record_zh.md)，真机验证状态写入 [validation/README.md](validation/README.md)。

> **2026-12-12 收尾完成。** 以下保留切换阶段的决策与历史路径。内嵌 Redis 8 已停用，现行构建与验证入口见[发布说明](valkey9_release_notes_zh.md)，命令与运行边界见 [Valkey Codis Server](valkey_codis_server_zh.md)。

## 0. 结论与范围

- 目标：`make codis-server` 产出 **Valkey 9.2.1 + Codis 补丁** 的 `bin/codis-server`；Codis 的 proxy / dashboard / fe / ha 对后端的使用方式不变；新集群直接以 Valkey 为后端建成。
- 新集群、纯引擎替换。**不做**与 Redis 8.6.3 的任何兼容：不做数据同步、不做互为主从、不保证跨引擎 slot 迁移 / RDB / DUMP 兼容、不在同一集群混用两种内核。原因见 §1.2 的版本墙事实。
- 不维护双引擎：Redis 8 树只作为移植期间的参考，验收通过后删除（D2）。
- 不做 Redis Cluster 模式，不引入 Valkey cluster-only 能力。
- Proxy 层本次只接入 §4 列出的 14 条 Valkey 新命令，并显式拒绝会错误路由的 `MSETEX`；其余未兼容项列入 §7，不在本次范围。

### 实施 Agent 的首项任务与通过条件

1. 按 §1.1 把 Valkey 9.2.1 源码 vendor 到 `extern/valkey-9.2.1/`，核对 Git 跟踪清单并处理 `.gitignore`，提交（纯导入，不含任何 Codis 改动，便于后续 diff）。
2. 切换 Makefile（§6，含 `codis-server-redis8` 解耦），在 macOS 本机 `make codis-server` 成功，`bin/codis-server --version` 含 `v=9.2.1`。
3. 按 §3 迁移 Codis 补丁，重新构建；`codis-enabled yes` 能启动，`codis-enabled yes` 与 `cluster-enabled yes` 同时出现时加载失败。
4. 本机冒烟：`SLOTSHASHKEY` 结果与 Go 侧 `pkg/proxy/mapper.go` 的 `Hash()` 对拍 1000 个 key 一致；`SLOTSINFO` / `SLOTSSCAN` / `SLOTSCHECK` 可用；`SWAPDB` 与全量同步后 `DEBUG CODIS-TAGINDEX-ASSERT` 通过。

以上四步在 macOS 的结果只记为预检；通过后才能开始 P2 的 Go 侧改动。

## 1. 基线与版本分界

### 1.1 基线

| 项 | 值 |
|---|---|
| 上游 | Valkey，本地源码 checkout（tag `9.2.1`，commit `d1a55172`） |
| tag / commit | `9.2.1` / `d1a551720f5feb1a2ff5b9a7b5e22520ae77eeef`（2026-11-26） |
| `src/version.h` | `VALKEY_VERSION "9.2.1"`、`VALKEY_RELEASE_STAGE "ga"`、`REDIS_VERSION "7.2.4"`（兼容标识，永不超 7.2.x） |
| vendor 位置 | `extern/valkey-9.2.1/`，`git archive 9.2.1` 导出，git-tracked，补丁直接改在树内（与 Redis 8 树同一原则，补丁在 `git status` 可见） |
| 导出时剔除 | `.github/`、`design-docs/`、`AGENTS.md`、`.cmake-format.yaml`、`codecov.yml`、`.git-blame-ignore-revs`、`.gitattributes`；其余（`src/`、`deps/`、`utils/`、`tests/`、`runtest*`、`valkey.conf`、`sentinel.conf`、`Makefile`、`CMakeLists.txt`、`cmake/`、`COPYING`、`LICENSES/`、`REUSE.toml`、`00-RELEASENOTES`）全部保留。剔除清单写进 `extern/README.md` |
| 不使用 | `unstable` 分支（已超出 9.2.1 约 330 个提交，属 9.3 dev） |
| 跟踪清单 | 纯导入后 `git ls-files extern/valkey-9.2.1` 必须与 `git ls-tree -r --name-only 9.2.1`（减去剔除项）一一对应。根 `.gitignore:17` 的 `makefile` 规则在 `core.ignorecase=true` 的 macOS 上会忽略 Valkey 的 17 个 `Makefile`（根、`src/`、`deps/*`、`tests/*`），P1 在根 `.gitignore` 追加 `!extern/valkey-9.2.1/**/Makefile`；Valkey 自带 `.gitignore` 若忽略了上游已跟踪的文件（如 `tests/tls/*`），用 `git add -f` 纳入。验证：`git check-ignore -v` 对 17 个 `Makefile` 零命中、清单 diff 为空 |

升级到 9.3 及以上是独立的"基线升级"变更，重新走契约；不在本契约内。

### 1.2 版本墙事实（解释为什么不兼容）

- RDB：Valkey 9.2 写 **v81**、魔数 `VALKEY`（`src/rdb.h:76-98`）；Redis 8.6.3 写 v13、魔数 `REDIS`。Valkey 默认 `rdb-version-check strict`（`src/config.c:3570`），拒绝 12–79 的"foreign"版本。
- DUMP/RESTORE（Codis slot 迁移的底层）：Valkey `createDumpPayload` 写 2 字节版本 81（`src/cluster.c:143`），Redis 8.6.3 写 13，双向互拒。
- Redis 8.6 特有 RDB 类型（`HASH_LISTPACK_EX` / `HASH_METADATA` / `STREAM_LISTPACKS_4` / `RDB_OPCODE_KEY_META`）在 Valkey 没有加载器。
- 结论：跨引擎 slot 迁移、互为主从均不可行；本契约不投入任何工作在这上面。

## 2. 决策记录

| 编号 | 决策 | 理由 |
|---|---|---|
| D1 | 基线锁定 tag `9.2.1`，不跟 unstable | 正式版、有 release notes；内核 API 变化快，必须可复现 |
| D2 | 单引擎：`make codis-server` 只产出 Valkey 9.2.1 内核。P1 切换默认目标时先解除 `codis-server-redis8` 对 `codis-server` 的依赖（独立从 `extern/redis-8.6.3` 构建，直接生成 `config/redis8.conf` / `sentinel8.conf`），避免把 Valkey 复制成 Redis 8 基线产物；`config/redis.conf` 在 P1 删除（不再有目标生成它）；`extern/redis-8.6.3/`、`codis-server-redis8` 目标、`redis8.conf` / `sentinel8.conf` 在 Linux 真机 A0–A8 通过后于 P3 删除 | 用户决策：纯引擎替换；双引擎会双倍维护补丁 |
| D3 | 命名：主二进制仍为 `bin/codis-server`；配套工具改为 `bin/valkey-cli`、`valkey-benchmark`、`valkey-sentinel`、`valkey-check-aof`、`valkey-check-rdb`；随包配置 `config/valkey.conf`（由 `extern/valkey-9.2.1/valkey.conf` 注入 Codis 配置生成），`config/sentinel.conf` 由 `extern/valkey-9.2.1/sentinel.conf` 生成 | 上游二进制已改名；不保留 `redis-*` 旧名 |
| D4 | slot 索引：Codis 模式下改 `getKVStoreIndexForKey()` / `getKVStoreIndexUsingCachedSlot()` 返回 Codis CRC32 slot；`createDatabase()` 与 `emptyDbAsync()` 用 `slot_count_bits = 10` 并加 `KVSTORE_FREE_EMPTY_HASHTABLES`；`server.pubsubshard_channels` 保持 0 bits | 9.2 把"key → 桶下标"集中在 `src/db.c:243`，不再只靠 `kvstoreCreate` 的 bits 参数；Codis 不用 shard pubsub |
| D5 | tag 索引：`serverDb.codis_tagged_keys` 为有序索引（Valkey 9.2 已无 `zskiplist`，用 fbtree 支撑的 `OrderedIndex`；Redis 8 补丁为 zskiplist），元素是 **sds 副本**（score = 完整 CRC32）；挂点：`dbAddInternal` add、`dbAddRDBLoad` add、`dbGenericDeleteWithDictIndex` delete、`emptyData` reset、`emptyDbAsync` 交给 BIO 前 reset、RDB 加载完成后 `codisTagIndexRebuild`；覆盖写（`dbSetValue`）不挂点。**索引随 keyspace 一起交换**：全量同步先加载到 tempDb，在 `swapMainDbWithTempDb()`（`src/db.c:1876`）交换前对 tempDb 重建索引，交换时 `codis_tagged_keys` 与 `keys` / `expires` 一起交换；`SWAPDB`（`swapdbCommand()`，`src/db.c:1926`）同样交换两个 DB 的 `codis_tagged_keys` | 9.2 的 `robj` 已嵌入 key/expire，对象会在 `setExpire` / `dbSetValue` 中被重分配，索引只能以 key 名为准；覆盖写不改变 key 名；任何交换 keyspace 的路径漏掉索引都会让 `DEBUG CODIS-TAGINDEX-ASSERT` 报不一致 |
| D6 | 对象访问统一走 `objectGetVal()` / `objectGetType()` / `objectGetKey()`，禁止 `o->ptr` / `o->type` | `struct serverObject`（`src/server.h:901-910`）布局已变 |
| D7 | 异步迁移的出站连接改用 `connection` API（`connCreate(connTypeOfCluster())` + `connBlockingConnect` / `connConnect`），不再用 `anetTcpBlockingConnect`；缓存连接仍按 DB 分配，分配时机在 `initServer()` 内 `server.db` 之后 | `anetTcpBlockingConnect` 已删除；per-DB 分配时机约束沿用 Redis 8 文档 |
| D8 | 命令注册：25 个 Codis 命令 JSON（11 同步 + 14 异步） 原样迁移，`commands.def` 由 `python3 utils/generate-command-code.py` 生成，不手改；C 侧 `struct redisCommand` 改引用 `serverCommand`；`CMD_SKIP_SLOWLOG` 若用到改为 `CMD_SKIP_COMMANDLOG` | 9.2 的 `redisCommand` 已改名，`firstkey/lastkey/keystep` 被 `keySpec` 取代，但 JSON 形式不变 |
| D9 | 线程：新增 `clientMustStayOnMainThread(client *c)`，覆盖 RDB 导出客户端、迁移中客户端（`BLOCKED_SLOTSMGRT`）、Codis 迁移缓存连接；在 `trySendReadToIOThreads()` / `trySendWriteToIOThreads()` 的排除判定里调用；RDB 导出的写回注册放在 `beforeSleep()` 的 `IOThreadsBeforeSleep()` 之前（`src/server.c:2143`）。**HTTP 首包识别沿用 Redis 8 补丁的两段式**：新连接的首个读请求可能已被 IO 线程接管，IO 线程读完只做形态识别（连接尚无任何已解析命令且 querybuf 前缀为 HTTP 方法）→ 不解析、置候选标记并交回主线程（对应 Redis 8 的 `CLIENT_IO_PENDING_RDB_EXPORT`，`extern/redis-8.6.3/src/codis_rdb_export.c:47`、`iothread.c:612-623`）；主线程在 IO 完成处理（`processClientIOReadsDone()`）里先把客户端钉在主线程再调用 `codisRdbExportTryHandle()`，非 HTTP 则回退正常解析。候选标记放独立字段或未占用的 `ClientFlags` 位，不得挤占已有位 | 9.x IO 线程动态激活，pubsub / monitor / tracking 不再自动钉在主线程；`trySendReadToIOThreads` 对新连接默认 `canParseCommand()` 为真，IO 线程会把 `GET /codis/rdb/latest HTTP/1.1` 当内联命令解析 |
| D10 | RDB HTTP 导出：文件头魔数接受 `VALKEY`，不再接受 `REDIS`；其余（`GET /codis/rdb/latest`、403/404/400、TOCTOU 双重校验、进程级 token bucket 限速）不变 | 无兼容需求 |
| D11 | 配置：`codis-enabled`、`codis-migration-auth-user`、`codis-migration-auth-pass`、`codis-rdb-export-enabled`、`codis-rdb-export-auth`、`codis-rdb-export-rate-limit` 名称与语义不变；随包 `valkey.conf` 使用 Valkey 原生配置名（`commandlog-*`、`primaryauth` / `primaryuser`），不写别名；`extended-redis-compatibility`、`repl-compression`、`repl-throttling-enabled`、`hotkeys-*`、`priority-*` 保持上游默认，不随包开启 | Codis 侧 Go 代码与运维手顺依赖 `codis-*` 名；新运维能力作为可选项在 P3 文档化 |
| D12 | 节点准入与版本显示：`GroupAddServer` 同时校验引擎标识（`INFO server` 的 `server_name` 必须为 `valkey`）与 `SLOTSINFO` 能力，任一不满足即拒绝并返回明确原因，与 REST 路径一致；slot 迁移发起前重复同样的校验作为第二道防线；fe / dashboard 解析 `valkey_version` 与 `server_name`，缺失时回退 `redis_version` | 单引擎约束要在准入层落实：裸 Valkey 和旧 Redis 8 codis-server 都不能进集群，否则旧节点会在发起 slot 迁移前进入复制 / HA 流程；`redis_version` 永远是 7.2.4，不能作为引擎版本展示 |
| D13 | Proxy 命令表新增 §4 的 14 条命令；`MSETEX` 显式拒绝（§4）；`HGETDEL` / `DELEX` 与事务类扩展不接入 | 用户决策：先接入已确认的单 key 命令；`MSETEX` 的 `argv[1]` 是 `numkeys`，透传会路由到错误分片 |
| D14 | 许可证：删除 Redis 8 树后，仓库不再含 RSALv2 / SSPLv1 / AGPLv3 代码；`extern/valkey-9.2.1/COPYING`（BSD-3）与 `LICENSES/` 原样保留；Codis 自身 MIT 不变 | Redis 8.6.3 树默认编译进 RSALv2/SSPLv1 的 vector-sets 模块 |
| D15 | Codis 模式 ACL：`SLOTSMGRT-EXEC-WRAPPER` 内层命令/键/channel 走 `processCommand()` 同款 ACL 检查；`SLOTSDEL` 与按 slot/tag 的同步/异步迁移对受影响 key 逐个校验 key pattern，任一越权则整体拒绝 | Redis 8 的 wrapper 内层 `call()` 跳过 ACL，批量命令也不按 key 授权——属继承缺口，Valkey 侧补齐 | 批次 3 |

## 3. 补丁移植矩阵

现有补丁规模按 `extern/redis-8.6.3/src` 统计；Valkey 行号基于 9.2.1 tag（与 unstable 的 `src/commands` 一致，其余文件以 tag 为准，实施时重新核对行号）。

| Codis 文件 / 挂点 | 规模 | 动作 | Valkey 9.2.1 关键差异 |
|---|---|---|---|
| `ordered_index.c/.h`（新增 `orderedIndexSeekToScoreAndElement`） | +39 | **批次 2 已落地**：按 (score, element) 精确定位，供 tag 索引使用；Valkey 9.2 无 zskiplist，分数段 seek 会在同分段线性走，同 tag 键删除会退化为 O(K) | 不涉及 Redis 8 补丁，属 Valkey 侧新适配 |
| `slots.c`（tag 索引 + 25 条命令中的查询/同步迁移/`SLOTSRESTORE`） | 916 行 | **批次 2 已落地 tag 索引部分**（`codisTagIndex*` + IEEE CRC32 表，Valkey 无 `crc32.c`），基于 `OrderedIndex`，`slots.o` 已入 `src/Makefile`；批次 3 迁移命令部分，按 D6 改对象访问 | `redisDb` → `serverDb`（`server.h:979`）；`dbFind(serverDb*, sds)`（`db.c:2338`）；kvstore 查找/插入带 `dict_index`；`createDumpPayload(rio*, robj*, robj *key, int dbid)`（`cluster.c:123`） |
| `slots_async.c`（异步迁移、restore async、fence/cancel/status） | 1007 行 | **批次 4 已落地**（Valkey 1151 行），按 D7 替换连接层 | `anetTcpBlockingConnect` 已删除；`migrateGetSocket`（`cluster.c:328-375`）不受 cluster 门控可参考；客户端 flag 改 `c->flag.x` |
| `codis_rdb_export.c`（HTTP RDB 导出） | 691 行 | 迁移，按 D9/D10 调整 | `ClientFlags` 为 128 位 bitfield（`server.h:1205-1296`，`static_assert` 预算 `:1292`）；导出客户端标记若超出预算则用独立字段 |
| `server.h`（`serverDb` 字段、client 状态、config 字段、CRC32 inline） | 41 处 | 对应迁移 | `struct serverObject`；`union { raw_flag1, raw_flag2; flag }`（`server.h:1471`） |
| `db.c`（`dbAddInternal` add、`dbGenericDelete` delete、`emptyDb` reset、slot 计算、kvstore bits） | 18 处 | 对应迁移；**新增** `swapMainDbWithTempDb()` / `swapdbCommand()` 交换索引（`db.c:1876`、`:1926`） | `emptyDb` → `emptyData(dbnum, flags, cb)`（`db.c:711`）；slot bits 移到 D4 的四个点 |
| `server.c`（`initServer` per-DB 数组、per-DB tag index） | 5 处 | 对应迁移 | `createDatabase()`（`server.c:3043`）；`migrate_cached_sockets` 在 `server.c:2486` 已无条件创建 |
| `lazyfree.c`（异步 emptyDb 的 tag index 生命周期、bits） | 9 处 | 对应迁移 | `flushdbAsync` → `emptyDbAsync(serverDb*)`（`lazyfree.c:214`） |
| `config.c`（5 个配置、互斥校验、apply 回调） | 14 处 | 原样迁移 | `create*Config` 签名不变（`config.c:1982-2145`） |
| `networking.c`（HTTP 拦截、client 初始化/清理） | 4 处 | 对应迁移 | 拦截点放在 read handler 入口 |
| `io_threads.c`（导出客户端钉主线程 + IO 线程侧 HTTP 首包形态识别） | 3 处 | 改为 D9 的统一判定与两段式识别 | `trySendReadToIOThreads`（`io_threads.c:688`）、`trySendWriteToIOThreads`（`:741`）；主线程 `processClientIOReadsDone()` 钉定后调 `codisRdbExportTryHandle()` |
| `rdb.c`（加载完成后 rebuild） | 2 处 | 对应迁移 | 在 `rdbLoadRio` 完成与 replica 全量同步 loading 结束路径调用；tempDb 路径在 swap 前重建 |
| `debug.c`（`DEBUG CODIS-TAGINDEX-ASSERT`） | 4 处 | 对应迁移 | `debugCommand()` 仍是 if/else 链（`debug.c:408`），argv 访问改 `objectGetVal(c->argv[1])` |
| `blocked.c`（`BLOCKED_SLOTSMGRT` 解阻塞分支） | 1 处 | 对应迁移 | block type 枚举按 9.2 位置追加 |
| `commands/slots*.json` + `commands.def` | 25 个 JSON（11 同步 + 14 异步） | 原样迁移，`commands.def` 生成 | `src/Makefile:838-841` 的生成规则；校验器要求 WRITE flag 与 WRITE 类别对应等 |

不在补丁内的 `expire.c` / 淘汰路径继续不改动：它们通过 D4 的 `getKVStoreIndexForKey()` 自然拿到 Codis slot。

## 4. Proxy 层：新命令接入（D13）

Proxy 规则回顾（`pkg/proxy/mapper.go`）：`opTable` 只有 `Name` 与 `Flag`；未知命令一律 `FlagMayWrite` 并按 argv[1] 路由（`getOpInfo` `:273-296`）；`FlagWrite` 使命令只走 master；`0` 表示只读。下表 14 条命令的 key 都在 argv[1]、单 key，`getHashKey` 默认 index 1 即可，**不需要**改 `getHashKey`。

| 命令 | Valkey since | arity | `OpInfo.Flag` | 说明 |
|---|---|---:|---|---|
| `INCREX` | 9.2.0 | -2 | `FlagWrite` | 自增并可选过期（`WRITE, DENYOOM, FAST`） |
| `DELIFEQ` | 9.0.0 | 3 | `FlagWrite` | 值匹配才删除（`WRITE, FAST`） |
| `PHSET` | 9.2.0 | -7 | `FlagWrite` | Path Hash 写入 |
| `PHMSET` | 9.2.0 | -7 | `FlagWrite` | Path Hash 多路径写入 |
| `PHDEL` | 9.2.0 | -3 | `FlagWrite` | Path Hash 删除字段/路径 |
| `PHPATHDEL` | 9.2.0 | -3 | `FlagWrite` | Path Hash 删除路径 |
| `PHGET` | 9.2.0 | -4 | `0` | 只读 |
| `PHMGET` | 9.2.0 | -6 | `0` | 只读 |
| `PHGETALL` | 9.2.0 | 3 | `0` | 只读 |
| `PHPATHCOUNT` | 9.2.0 | -2 | `0` | 只读 |
| `PHPATHEXISTS` | 9.2.0 | 3 | `0` | 只读 |
| `PHPATHSCAN` | 9.2.0 | -3 | `0` | 只读 |
| `PHPREFIXES` | 9.2.0 | -3 | `0` | 只读 |
| `PHSCAN` | 9.2.0 | -4 | `0` | 只读 |

实现方式：新增 `pkg/proxy/valkey_commands.go`，用 `registerValkeyCommandOps(opTable)` 注册（与 `stream_commands.go` 的 `registerStreamCommandOps` 同一模式），不直接往 `mapper.go` 的字面量表里塞。

`MSETEX` 本轮显式拒绝（`FlagNotAllow`）：其 `argv[1]` 是 `numkeys`（`keynum` 规格，`src/commands/msetex.json`），未知命令透传会按这个数字做哈希路由，可能把多 key 写到错误分片；支持（同 slot 校验或拆分）放 P4。通用规则：Valkey 新命令只要 `argv[1]` 不是 key，就必须显式处理，不能依赖未知命令透传。

单测（`pkg/proxy`）：

- 每条命令 `getOpInfo` 返回上表 flag；大小写不敏感（`phset` 与 `PHSET` 同）。
- 路由：14 条命令分别以 `key-{tag}` 与 `plain` key 发出，命中的 backend 与 `Hash(key) % 1024` 一致。
- `MSETEX` 返回 `command 'MSETEX' is not allowed`，连接不中断。
- 迁移中沿用 `forward.go` 现有语义、不改转发逻辑：semi-async 模式下命中迁移条件的读写请求都经 `SLOTSMGRT-EXEC-WRAPPER` 发往源端（`forward.go:127-141`）；sync 模式先对源端发 `SLOTSMGRTTAGONE` 再转发（`forward.go:62-68`、`155-184`）。断言 14 条命令在两种模式下都走这条路径；非迁移状态按 flag 路由。
- `doc/unsupported_cmds.md` 的"支持的扩展"一节补上这 14 条，"不支持"一节补上 `MSETEX` 及原因。

## 5. Go 组件与工具链改动（P2）

| 项 | 位置 | 改动 |
|---|---|---|
| 版本显示 | `pkg/topom/topom_api.go:666,687` 解析处、`pkg/utils/redis/client.go:266-282` `Info()` | 解析 `valkey_version` / `server_name`；fe 显示 Valkey 版本；无 `valkey_version` 时回退 `redis_version` |
| 节点准入 | `pkg/topom/topom_group.go:104-148` `GroupAddServer`、`topom_api.go:497-505` | 同时校验 `INFO server` 的 `server_name == valkey` 与 `SLOTSINFO` 能力；任一失败拒绝加入并返回明确原因（裸 Valkey、旧 Redis 8 codis-server 都拒绝） |
| 迁移前第二道防线 | `pkg/topom/topom_slots.go` 发起迁移前 | 源/目标重复同样的准入校验；不通过则拒绝迁移 |
| PITR check-aof 二进制 | `pkg/topom/config.go:70` `DefaultConfig`、`pkg/topom/topom_pitr.go:235` 空值回退、`Makefile:153` / `:235` 复制 | 默认值与回退改为 `bin/valkey-check-aof`；配置键 `pitr_redis_check_aof_bin` 保留；用 `go run ./cmd/dashboard --default-config` 重新生成 `config/dashboard.toml`；错误文案改用解析后的二进制名 |
| RDB 分析解析器 | `third_party/rdb`（见其 README） | 接受魔数 `VALKEY` 与版本 81；`RDB_TYPE_HASH_2`（22）复用现有 hash field-TTL 解码；`RDB_TYPE_PATH_HASH` 按格式完整消费并计入 key 数（字段级分析可推迟）；`RDB_OPCODE_SLOT_IMPORT` / `RDB_OPCODE_UPDATE` 跳过；`btree` zset 的 RDB 表示按 zset 既有格式解析，验证统计一致 |
| RedisShake | `pkg/shake` | scan 模式对 Valkey 9.2 源/目标必须可用；sync 模式对 Valkey 9.2 源（RDB v81）作为验证项，失败则在文档标注"sync 源不支持 Valkey 9.2" |
| 构建契约脚本 | `scripts/validation/build/run_build_contract.py` | `codis-server --version` 断言改为含 `v=9.2.1` 与 `Valkey` |
| 二进制/配置名 | `scripts/validation/perf/run_benchmark.py`（14）、`vlib.py`（5）、`suite/run_suite.py`（4）、`env/setup_cluster.py`（3）、`pitr/run_pitr.py`（2）、`scripts/redis8_local_validation.py`（2，改名 `valkey9_local_validation.py`）、`browser/tests/helpers.js`（8）、`ansible/roles/*`、`ansible/site.yml`、`config/dashboard.toml`（2） | `redis-cli` → `valkey-cli`、`redis-benchmark` → `valkey-benchmark`、`redis-server` → `codis-server`/`valkey-server`、`config/redis.conf` → `config/valkey.conf`；gate 证据前缀 `redis8-gate-` → `valkey9-gate-` |
| `cmd/ha` | `pkg/utils/redis/client.go:332-360` `SetMaster` | 保持 `CONFIG SET masteruser/masterauth` + `SLAVEOF`（Valkey 保留别名）；A8 验证 |

## 6. 构建与发布约束

- `Makefile`：`VALKEY9_DIR ?= extern/valkey-9.2.1`；`codis-server` 目标执行 `make -j4 -C $(VALKEY9_DIR)/`，复制 `src/valkey-server` → `bin/codis-server`，`valkey-cli` / `valkey-benchmark` / `valkey-sentinel` / `valkey-check-aof` / `valkey-check-rdb` → `bin/`；`config/valkey.conf` 由 `extern/valkey-9.2.1/valkey.conf` 在 `databases` 行后注入 `codis-enabled yes`、`codis-migration-auth-user ""`、`codis-migration-auth-pass ""` 生成，并 `grep` 校验注入成功；`config/sentinel.conf` 沿用现有 sed 逻辑。`default-configs`、`build-platform-artifact`、`build-no-redis-platform` 同步改为 `$(VALKEY9_DIR)` 与 `config/valkey.conf`；`codis-server-redis8` 改为独立配方（自己 `make -C $(REDIS8_DIR)`，生成 `config/redis8.conf` / `sentinel8.conf`，不再依赖 `codis-server`）；`distclean` 对两个 extern 目录都执行；变量名 `REDIS_BUILD_ENV` / `TARGET_REDIS_MAKE_ARGS` 保持不变，以免破坏外部传入。
- 工具链检查新增 `python3`（`commands.def` 生成）；保留 `g++`（fast_float）与 `autoconf` / `automake` / `libtool`（jemalloc autogen）检查。依赖全部在 `deps/` 内（`lz4`、`libvalkey`、`fast_float`、`fpconv`、`jemalloc`、`lua`、`hdr_histogram`、`linenoise`），可离线构建。
- 分配器：Linux 默认 `MALLOC=jemalloc`，macOS 默认 `libc`（上游 `src/Makefile:76-79`）；`BUILD_TLS=yes|module` 路径不变；`make distclean` 清理。
- `make gotest` 不受 C 侧改动影响；P2 的 proxy 单测随 `make gotest` 跑。
- 发布产物不再含 RSALv2 / SSPLv1 / AGPLv3 代码（D14）；发布说明必须写明引擎、许可证、二进制与配置文件名变化。

## 7. 未兼容清单（本次不做，列入后续流程）

| 项 | 现状 / 原因 | 后续 |
|---|---|---|
| `MSETEX`（多 key 共享过期） | `argv[1]` 是 `numkeys`，透传会按数字路由到错误分片 | **P2 先显式拒绝**（§4）；P4 评估同 slot 校验或拆分后支持 |
| `HGETDEL` / `DELEX` | Redis 8 期 Codis 也未接入 | P4：按需接入 |
| `EXEC IFEQ/IFNE/NX/XX` | proxy 拒绝 `MULTI` / `EXEC` / `WATCH` / `DISCARD` | 不做 |
| `CLUSTER MIGRATESLOTS` / `GETSLOTMIGRATIONS` / `CANCELSLOTMIGRATIONS` / `FLUSHSLOT` / `CLUSTERSCAN` | cluster-only | 不做 |
| `CONFIG INFO`、`ACL SETROLE`/`DELROLE`/`GETROLE`/`ROLES`、`ACL DIGEST`、数据库级 ACL | 运维/ACL 模型变化 | P4：评估 dashboard ACL 下发改角色模型 |
| Redis 8 独有命令：`SFLUSH`、`TRIMSLOTS`、`CLUSTER MIGRATION`、`DIGEST`、`HOTKEYS START/STOP`、`XCFGSET`、`XIDMPRECORD` | Valkey 无；Go 侧未用；proxy stream 表有 `XCFGSET` / `XIDMPRECORD` 条目 | P3：从 `stream_commands.go` 删除两条 |
| `repl-compression`、priority clients、服务端热 key、`maxmemory-scripts` | 运维能力，默认关闭 | P3：在 Valkey 版 server 文档"运维选项"一节写清收益与代价（forkless immutable、+4 bytes/key） |
| `extended-redis-compatibility` | 无兼容需求 | 不启用 |
| RDB 分析解析 Path Hash 字段级结构 | 完整消费即可满足统计 | P4 |
| RedisShake sync 源对 Valkey 9.2 | 待验证 | A8（唯一允许"部分通过"的项） |
| forkless BGSAVE | **Codis 模式下在配置加载时拒绝**（`forkless-infrastructure-enabled is not supported when codis-enabled is yes`，批次 2 已落地）：`bgiteration.c:598` `fullScanIteratorHasPassedItem` 按 cluster slot 取桶，Codis 模式会把所有 key 当 0 号桶，并发写入时可能生成错误快照 | 支持后置：修正该函数的桶判定（`cluster_enabled || codis_enabled`）后再放开，并补真机验证 |
| 命令预取的 slot 计算 | `networking.c:4632` 用 `keyHashSlot` 预取，codis 模式只预取 0 号桶；仅性能提示，无正确性影响 | 批次 5（`networking.c` 在其范围内）改为 `getKVStoreIndexForKey` |

## 8. 实施顺序

| 阶段 | 内容 | 产出与 gate |
|---|---|---|
| P0 契约 | 本文 | 索引更新 |
| P1 引擎 | vendor 9.2.1（纯导入一次提交，含 `.gitignore` 修正）→ Makefile 切换与 `codis-server-redis8` 解耦 / 配置生成 → §3 补丁移植 → macOS 本机编译与冒烟（仅预检） | A0（本机部分）、A1 本机对拍 |
| P2 Go / 工具链 | §4 proxy 14 条 + `MSETEX` 拒绝 + 单测；§5 版本显示、节点准入、迁移前校验、PITR check-aof、rdb 解析器、shake 验证、构建契约脚本、脚本改名 | A5（解析器）、A7、`make gotest` |
| P3 文档与收尾 | 改写 `redis8_codis_server_zh.md` → `valkey9_codis_server_zh.md`；`build_and_release_zh.md`；`unsupported_cmds.md`；`AGENTS.md` 硬约束；`extern/README.md`；删除 Redis 8 树与 `codis-server-redis8` 目标 / `redis*.conf`；实施记录；发布说明 | A9 |
| 真机验证 | Linux 真机跑 `scripts/validation` 套件，记录到 `doc/validation/valkey9_codis_server_zh.md` 与索引 | A0–A8 正式通过 |

依赖：P1 与 P2 的 proxy 部分（§4）可并行；rdb 解析器与 shake 验证依赖 P1 产出的 RDB 样本；P3 的文档改写依赖 P1/P2 的最终实现；删除 Redis 8 树必须在 A0–A8 真机通过之后。

文档交付清单（按 [doc/README.md](README.md) 分层）：

- P0：本文。
- P1/P2：`doc/validation/valkey9_codis_server_zh.md`（真机验证记录，复制 `redis8_validation_zh.md` 的"必须记录的环境字段 / 必跑命令"要求），`doc/validation/README.md` 进度总表新增"Valkey 9.2 codis-server"一行。
- P3：`doc/valkey9_implementation_record_zh.md`（实施记录：决策落地、偏差、A0–A9 状态）、`doc/valkey9_release_notes_zh.md`（版本分界、不兼容变更、升级须知）、`doc/valkey9_codis_server_zh.md`（替代 `redis8_codis_server_zh.md`，函数名/行号以 9.2.1 为准）、`redis8_validation_zh.md` 标注为历史模板、`doc/README.md` 索引同步。

## 9. 交付验收表

| 编号 | 验收项 | 通过条件 | 环境 |
|---|---|---|---|
| A0 | 构建与版本 | `make codis-server` 成功；`bin/codis-server --version` 含 `v=9.2.1`；`codis-enabled yes` 启动；与 `cluster-enabled yes` 互斥报错；`CONFIG GET codis-*` 可见；`CONFIG REWRITE` 保留 Codis 配置 | Linux 真机（macOS 仅预检） |
| A1 | slot 模型与 tag 索引 | `SLOTSHASHKEY` 与 Go 侧 `Hash()` 对拍 1000 key 一致（含 `{}` 空 tag、多个 `{}`）；`databases 16` 下 `SELECT 15` 后 `SLOTSINFO` / `SLOTSSCAN` / `SLOTSCHECK` / `DEBUG CODIS-TAGINDEX-ASSERT` 正确；RDB 重载、全量同步（tempDb 交换）与 `SWAPDB` 之后 `DEBUG CODIS-TAGINDEX-ASSERT` 仍通过 | 本机预检 + 真机 |
| A2 | 同步迁移 | `SLOTSMGRTSLOT` / `SLOTSMGRTTAGSLOT` / `SLOTSMGRTONE` / `SLOTSMGRTTAGONE` 返回格式不变；`SLOTSMGRT-EXEC-WRAPPER` 四种 status（-1/0/1/2）与 Redis 8 文档一致 | 真机 |
| A3 | 异步迁移 | `SLOTSMGRT*-ASYNC` 全家族；ACK 流控（目标端错误 errcode 非 0 时源端中止且数据保持）；`-DUMP` 变体；`FENCE` / `CANCEL` / `STATUS`；`io-threads 4` 下迁移客户端不被 IO 线程接管 | 真机 |
| A4 | `SLOTSRESTORE` | string / list / hash / set / zset 以及 Path Hash、hash field TTL、`btree` zset 都能经 slot 迁移落到目标并类型一致；重复 key 先删后写；声明类型不符显式失败 | 真机 |
| A5 | RDB 导出与分析（硬验收） | 文件头 `VALKEY`；200 / 403 / 404 / 400；限速生效；dashboard 远程拉取并完成 RDB 分析。解析器：`RDB_TYPE_HASH_2`（type 22，每条 `field` / `value` / 8 字节 ms 过期的三元组，`src/rdb.c:2375-2600`）复用现有 hash field-TTL 解码并验证 field 数与过期数；`RDB_TYPE_PATH_HASH`（`path_count` + 每路径 `path` / `field_count` / field-value 对，`src/rdb.c:2607+`）即使推迟字段级分析也必须按格式完整消费并计入 key 数；`RDB_OPCODE_SLOT_IMPORT` / `RDB_OPCODE_UPDATE` 跳过。用含 string / list / hash / hash-with-field-TTL / set / zset(btree) / stream / Path Hash 的混合 v81 样本校验，key 数与各类型计数与 `INFO keyspace` / `SLOTSINFO` 一致 | 真机 |
| A6 | 线程与稳定性 | `io-threads 4` 且 IO 线程**实际激活**（压测使 `active_io_threads_num > 1`，记录 `INFO` 中的线程指标）下：HTTP 首包被 IO 线程接管的导出连接仍能被主线程识别并完成导出；迁移客户端不被 IO 线程接管；导出 + 迁移 + 压测 30 分钟无 crash / 无 assert；pubsub 客户端与导出共存 | 真机 |
| A7 | Proxy | §4 单测全过（含 `MSETEX` 拒绝）；经 proxy 读写 Path Hash / `INCREX` / `DELIFEQ` 落到正确 slot；迁移中 semi-async 走 `SLOTSMGRT-EXEC-WRAPPER`、sync 走 `SLOTSMGRTTAGONE`，与现有语义一致；只读命令 flag 正确 | 本机 `make gotest` + 真机 e2e |
| A8 | Go 组件集成 | 建群、添加 server（裸 Valkey 与旧 Redis 8 codis-server 都被准入拒绝，且不会进入复制 / HA 流程）、slot 迁移（迁移前校验）、HA 主从切换、PITR（`valkey-check-aof`）、ACL 同步、数据迁移控制台 scan 模式全流程通过；RedisShake sync 模式对 Valkey 源是唯一允许"部分通过"的项，结果如实记录 | 真机 |
| A9 | 文档与清理 | 文档改写/改名与索引完成；实施记录与发布说明就位；删除 Redis 8 树；非历史文档中 `grep -r "redis-8.6.3\|codis-server-redis8\|redis8.conf"` 零引用 | 本机 |

> **执行状态（2026-12-04）**：A0–A8 的功能与集成面已在 ENV-03 完成 Linux 真机登记（记录见 [validation/valkey9_codis_server_zh.md](validation/valkey9_codis_server_zh.md)，索引见 [validation/README.md](validation/README.md)）；A6 的 30 分钟长稳压测与性能基线延后。A9 中的引擎清理条件已满足，后续执行情况见[实施记录](valkey9_implementation_record_zh.md)。

## 10. 风险

- 内核 API 持续漂移（unstable 已 +330 提交）：锁 tag；每次基线升级重做 §3 对照。
- `ClientFlags` 128 位硬预算、IO 线程动态激活导致空闲/负载下行为不同：A3 / A6 专门覆盖。
- 第三方工具（shake、rdb 解析器）对 v81 的支持不确定：A5 保持硬验收，A8 的 shake sync 源允许"部分通过"并如实记录。
- macOS 无法验证 jemalloc 与 TLS 路径：以真机 gate 为准。
- 删除 Redis 8 树后历史文档链接失效：P3 用 grep 清理，历史文档允许保留文字描述但不保留链接。

## 11. 已确认事项（2026-11-29）

- Q1 `config/redis.conf` 改名为 `config/valkey.conf`：随包配置、平台打包、Ansible、验证脚本同步切换；P2 同时更新 PITR 的 `DefaultConfig` 与空值回退（§5），保留 `pitr_redis_check_aof_bin` 配置键，按仓库规定用 `go run ./cmd/dashboard --default-config` 重新生成 `config/dashboard.toml`。
- Q2 `extern/redis-8.6.3/` 的删除放在 Linux 真机 A0–A8 通过后的 P3；P1 切换默认目标时先解除 `codis-server-redis8` 对 `codis-server` 的依赖（§6）；macOS 结果只记为预检。
- Q3 vendored 树保留上游 `tests/` 与 `runtest*`；纯导入提交核对 Git 跟踪清单并处理根 `.gitignore` 的 `makefile` 规则（§1.1）。
- 契约修正四项已并入：D5 的 `SWAPDB` / 全量同步临时 DB 交换；D9 的 HTTP 首包在 IO 线程侧的形态识别；§4 的 `MSETEX` 拒绝与迁移断言语义；D12 / A8 的节点准入；A5 保持硬验收。

## 附录 A：行为契约不变量（切换后不得改变）

- 命令名、arity、flags、返回数组格式以 [redis8_codis_server_zh.md](redis8_codis_server_zh.md) 命令表为准；错误一律 Redis error reply；slot 命令作用于当前 `SELECT` 后的 DB。
- slot 计算：key 中第一个 `{...}` 子串为 tag（`{}` 空 tag 也算 tag），对 tag 或整 key 做 CRC32 再 `& 0x3ff`；与 `pkg/proxy/mapper.go` 的 `Hash()` 等价。
- `SLOTSINFO` 只返回非空 slot；`SLOTSCHECK` 同时校验 keyspace 与 tag 索引。
- 同步迁移一次一个 key，proxy 反复调用直到剩余为 0；`-ASYNC` 变体同一 DB 同时只允许一个；ACK 非 0 中止；`-DUMP` 不建连。
- 迁移中 key 的写命令由 `SLOTSMGRT-EXEC-WRAPPER` 拦截返回 1。
- `SLOTSRESTORE` payload 为 DUMP/RESTORE 同编码的单对象片段；目标端类型校验失败必须显式报错。
- RDB HTTP 导出只服务 `GET /codis/rdb/latest`，只导出 `dbfilename` 对应的最新 RDB，不执行 `SAVE` / `BGSAVE`。
- 线程：命令执行、DB/复制/AOF 状态修改只在主线程；IO 线程只做 socket 读写与 RESP 解析。

## 附录 B：Valkey 9.2.1 代码锚点（实施时核对）

| 用途 | 位置 |
|---|---|
| slot → 桶下标 | `src/db.c:243` `getKVStoreIndexForKey`、`:249` `getKVStoreIndexUsingCachedSlot`、`:257` `getCachedKeySlot`；`src/cluster.c:58` `keyHashSlot`（硬编码 `& 0x3FFF`） |
| keyspace 创建 | `src/server.c:3043` `createDatabase`（bits 在 `:3046-3052`）、`src/lazyfree.c:214` `emptyDbAsync` |
| DB 增删与交换 | `src/db.c:212` `dbAddInternal`、`:238` `dbAdd`、`:296` `dbAddRDBLoad`、`:337` `dbSetValue`、`:436` `setKey`、`:495` `dbGenericDeleteWithDictIndex`、`:543` `dbGenericDelete`、`:711` `emptyData`、`:1828`（`emptyData` 内对 `swapMainDbWithTempDb` 的同步注释）、`:1876` `swapMainDbWithTempDb`、`:1926` `swapdbCommand`、`:2338` `dbFind`、`:2349` `dbFindExpires` |
| 对象 | `src/server.h:901-910` `serverObject`、`:3426-3432` 访问器 |
| 客户端 flag | `src/server.h:1205-1296` `ClientFlags`、`:1292` 静态断言、`:1471` flags union |
| 命令表 | `src/server.h:2896` `serverCommand`、`:2640` `keySpec`；`src/commands.h:27-65` `CMD_*`；`src/Makefile:838-841` `commands.def` 规则 |
| 出站连接 | `src/cluster.c:328-375` `migrateGetSocket`；`src/connection.h:239,254` `connConnect` / `connBlockingConnect` |
| IO 线程 | `src/io_threads.c:688` `trySendReadToIOThreads`、`:741` `trySendWriteToIOThreads`、`:590` 创建循环；`src/server.c:1946` `beforeSleep`（`:2143` `IOThreadsBeforeSleep`）、`:2160` `afterSleep` |
| 配置 | `src/config.c:1982-2145` `create*Config`、`:3570` `rdb-version-check`、`:3580` `io-threads` |
| RDB | `src/rdb.h:76` `RDB_VERSION 81`、`src/rdb.c:118` `rdbIsVersionAccepted`、`:783-797` 类型选择、`:2375-2600` `HASH` / `HASH_2` 加载、`:2607+` `PATH_HASH` 加载；`src/cluster.c:123` `createDumpPayload` |
| 构建 | `src/Makefile:503` `ENGINE_NAME`、`:712` `ALL_BUILD_PREREQUISITES`、`:76-79` `MALLOC` 默认；`utils/generate-command-code.py` |
