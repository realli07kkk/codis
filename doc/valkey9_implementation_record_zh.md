# Valkey 9.2 Codis Server 实施记录

本文记录 [valkey9_codis_server_contract_zh.md](valkey9_codis_server_contract_zh.md) 的落地过程：每阶段的提交、验证命令与结果、与契约的偏差、验收表状态。只写事实；结论以执行时的 HEAD 为准。

## 基线

| 项 | 值 |
|---|---|
| 契约 | `doc/valkey9_codis_server_contract_zh.md`（2026-11-29，Q1–Q3 已确认，四处修正已并入） |
| 上游基线 | Valkey tag `9.2.1` / `d1a551720f5feb1a2ff5b9a7b5e22520ae77eeef` |
| 分支 | 实施分支 `valkey9-codis-server`（自 `master` 的导入提交切出）；默认引擎切换随 P1/P2 完整功能一起合入主线 |
| 提交 | `3334c550` extern: import Valkey 9.2.1 sources → `fcf9c09e` extern/valkey: port Codis config surface → `4252699b` build: switch codis-server to Valkey 9.2.1 |
| 期间参考 | `extern/redis-8.6.3/`（Codis 补丁来源，P3 删除） |

## P1 引擎

### 已完成

| 步骤 | 状态 | 证据 |
|---|---|---|
| 纯导入 `extern/valkey-9.2.1/` | 完成，提交 `3334c550` | `git archive 9.2.1` 剔除 `.github/ design-docs/ AGENTS.md .cmake-format.yaml codecov.yml .git-blame-ignore-revs .gitattributes`；负责人比对提交与上游 tag：2022 个路径与文件模式一致，**唯一 blob 差异是 `deps/lua/etc/luavs.bat` 由 CRLF 归一为 LF**（git 行尾归一，不影响构建），不重做导入 |
| `.gitignore` 处理 | 完成（随导入提交） | 根规则 `makefile` 在 macOS 上命中 17 个上游 `Makefile`，`*.rdb` 命中 13 个 `tests/assets/` 固件 → 追加 `!extern/valkey-9.2.1/**/Makefile`、`!extern/valkey-9.2.1/tests/assets/*.rdb`；上游自带 `.gitignore` 忽略的已跟踪文件 `runtest-sentinel`（`*-sentinel`）、`deps/jemalloc/{configure,VERSION}`、`tests/{,sentinel/}tmp/.gitignore` 用 `git add -f`；导入后 `git status --ignored` 对导入树为 0 |
| Makefile 切换 + 收口 | 完成，提交 `4252699b` | `VALKEY9_DIR`；`codis-server` 构建 Valkey 并断言 `--version` 含 `v=9.2.1`；`codis-server-redis8` 解耦为独立配方；配置生成抽成 `server-configs`；`check-server-toolchain`（g++ / autoconf / python3）同时挂在 `codis-server` 与 `build-platform-artifact`；`REDIS_BUILD_ENV` 统一 `PYTHON=python3`（上游 `ifndef PYTHON` 探测不到时整段跳过 `commands.def` 生成，`src/Makefile:71-72, 830-841`）；`config/redis.conf` 删除，随包 `config/valkey.conf` / `config/sentinel.conf` 重生成 |
| 构建产物调用方收口 | 完成，随 `4252699b` | `admin/codis-server-admin.sh:17` → `config/valkey.conf`；`run_build_contract.py` `binaries-version` 要求 `valkey-check-aof`/`valkey-cli` 并断言 `Valkey` + `v=9.2.1`；`pkg/topom/config.go:70` 默认与 `topom_pitr.go:235` 回退 → `bin/valkey-check-aof`（键名不变）；`config/dashboard.toml` 用 `--default-config` 重生成。验证：`go test ./pkg/topom/` ok；`binaries-version` 从 exit 1 → passed |
| macOS 预检构建 | 完成 | `make codis-server` exit 0；`bin/codis-server --version` → `Valkey server v=9.2.1 sha=<head>:1 malloc=libc bits=64`（`:1` 为 dirty 标记） |
| **§3 批次 1：配置与数据结构** | 完成，提交 `fcf9c09e` | `config.c` +22、`server.h` +9。六个 `codis-*` 配置按 Redis 8 名称/默认值/flags 注册；互斥与 export-auth 校验在 `loadServerConfigFromString()`（`config.c:674-686`），文案逐字相同；`valkeyServer` 的 Codis 字段块 |
| **§3 批次 2：slot 索引 D4 + tag 索引 D5** | 完成，提交 `b4c8f06a`（含审阅三处修正） | 见下节 |
| **§3 批次 3：同步家族 11 条命令** | 完成，提交 `caf70d0b`（含审阅四处修正） | 见下节 |

### 批次 1 验证（macOS 预检）

| 检查 | 结果 |
|---|---|
| `CONFIG GET codis-*` | 六项默认值正确 |
| `CONFIG SET codis-enabled no` | `can't set immutable config` |
| `CONFIG SET codis-rdb-export-rate-limit 1mb` / `CONFIG REWRITE` | OK → 1048576；非默认值全部保留。**空的 `codis-migration-auth-user ""` / `-pass ""` 行会被 rewrite 删掉**——`EMPTY_STRING_IS_NULL` 既有语义，在 Redis 8.6.3 二进制上并排复现相同行为；A0 以"非默认值保留、空认证值重载后语义一致"为准 |
| `+ cluster-enabled yes` | `codis-enabled and cluster-enabled are mutually exclusive`，exit 1 |
| `+ codis-rdb-export-enabled yes`（auth 空） | `codis-rdb-export-auth must be set when codis-rdb-export-enabled is yes`，exit 1 |

### 批次 2 改动（`git diff --numstat`，Valkey 树）

| 文件 | +/− | 内容 |
|---|---|---|
| `src/slots.c`（新） | 260 | IEEE CRC32 表（Valkey 无 `crc32.c`）+ `codisTagIndex{Create,Free,Reset,Add,Delete,Rebuild,Length,Assert}`；`codisTagIndexFind()` 经 `orderedIndexSeekToScoreAndElement()` 一次精确定位；不含 `SLOTS*` 命令（批次 3） |
| `src/ordered_index.c/.h` | +31/+8 | 新增 `orderedIndexSeekToScoreAndElement()`：复用 `fbtreeSeekToValue()` 在打包的 `[score][element]` 键上一次下降，O(log N) |
| `src/server.h` | +74 | `CODIS_SLOT_MASK_BITS/SLOTS/MASK`、`codisHashInfoForKey()` / `codisHashSlot()` inline、`serverDb.codis_tagged_keys`、helper 原型 |
| `src/db.c` | +33 | slot 计算（`getKVStoreIndexForKey` / `…UsingCachedSlot`）、add/delete/flush 挂点、`discardTempDb` 释放、两处交换、`dbExpandGeneric` codis 分支 |
| `src/config.c` | +10 | Codis 模式拒绝 `forkless-infrastructure-enabled yes`（置于上游 `forkless-policy` 检查之前） |
| `src/server.c` | +8 | `createDatabase()`：bits=10 + `KVSTORE_FREE_EMPTY_HASHTABLES` + 索引创建 |
| `src/lazyfree.c` | +12/−1 | `emptyDbAsync`：codis bits、索引换新、BIO 第 4 参数；`lazyfreeFreeDatabase` 在 lazy-free 线程释放旧索引 |
| `src/rdb.c` | +12 | 加载完成后对 `rdb_loading_ctx->dbarray` 逐 DB `codisTagIndexRebuild`（覆盖启动/`DEBUG RELOAD` 与复制 tempDb，tempDb 在 swap 前重建） |
| `src/debug.c` | +16 | `DEBUG CODIS-TAGINDEX-ASSERT`（含 help） |
| `src/Makefile` | +1 | `slots.o` 入 `ENGINE_SERVER_OBJS` |

挂点分析：

| 路径 | 处理 |
|---|---|
| `dbAddInternal` | 仅新 key 插入后 `codisTagIndexAdd`；update-if-existing 提前返回、key 名不变 |
| `dbGenericDeleteWithDictIndex` | `codisTagIndexDelete`；sync/async/expire/evict 全部经此 |
| `emptyDbStructure`（sync 分支） | `codisTagIndexReset`；async 分支由 `emptyDbAsync` 处理 |
| `emptyDbAsync` | 换入新索引，旧索引随旧 keyspace 交给 lazy-free BIO（与 Redis 8 同语义） |
| **`discardTempDb`**（负责人指出） | 先 `emptyDbStructure(async)` 让 `emptyDbAsync` 把旧索引交给 BIO，再释放 `emptyDbAsync` 新建的空索引并置 NULL；覆盖"全量同步成功后丢弃旧 DB"与"加载失败销毁 tempDb"两条路径，无双重释放 |
| **`swapMainDbWithTempDb` / `dbSwapDatabases`（SWAPDB）** | Valkey 为**字段级交换**（`serverDb aux` + 逐字段），两处均加入 `codis_tagged_keys` 字段交换 |
| `createDatabase` | tempDb 也由此创建（`disklessLoadInitTempDb` 只分配 NULL 指针），bits 一致 |
| `dbExpandGeneric` | `kvstoreExpand` 会遍历全部桶并按需分配，codis 模式必须 `db_size / 1024`，否则 RDB 加载会预分配 1024 个超大 hashtable（修复前 `DEBUG RELOAD` 2.78 MB → 56 MB，修复后 2.57 MB） |

### 批次 2 验证（macOS 预检，执行 agent 证据 + 主代理独立复验）

| 检查 | 结果 |
|---|---|
| `make codis-server` | exit 0；`git status` 仅 7 个允许文件 + 新 `slots.c` |
| 非 codis 模式（`codis-enabled no`） | `DEBUG CODIS-TAGINDEX-ASSERT` → `ERR codis mode is not enabled`；SET/GET/DEL/MSET/DBSIZE/SWAPDB/FLUSHDB/`DEBUG RELOAD` 正常，`db0:keys` 一致 |
| tag 规则 | 7 个 key（`{user:1}:a/b/c`、`{}`、`x{y}z`、`{a`、`plain`）→ `OK keys=7 tagged=5 slots_used=5`：空 `{}` 算 tag、`{a` 无 tag，与附录 A 一致 |
| 生命周期 | `DEL` → tagged 5→4；`RENAME` → 4；`EXPIRE`+等待 → 3（过期路径删索引）；`FLUSHDB` / `FLUSHDB ASYNC` → 0；`DEBUG RELOAD` → `OK keys=3 tagged=2`；DB1 独立 |
| 桶位校验（D4） | 300 key（200 tagged / 50 tag）→ `slots_used=142`，`db0:keys=300`；5300 key 重载亦通过；CRC32 与 `zlib.crc32`（= Go `crc32.ChecksumIEEE`）对拍：`{b}:1`→1017、`{a}:1`→579、`mt:48`→5 一致 |
| **SWAPDB** | 主代理复验（端口 16393）：交换前 `db0 OK keys=4 tagged=3` / `db1 OK keys=1 tagged=1`；交换后 db0 `{b}:1=B1`、`{a}:1=nil`、`OK keys=1 tagged=1`；db1 `{a}:1=A1`、`OK keys=4 tagged=3`。反向对照：注释掉两处交换挂点后断言报 `missing tagged key "{b}:1"` / `"{a}:1"` |
| `FLUSHDB ASYNC` / `DEBUG RELOAD` | 主代理复验：`OK keys=0 tagged=0`；重载后 `OK keys=1 tagged=1`，数据在 |
| **`repl-diskless-load swapdb` 全量同步** | master 2000 key（1600 tagged）/ replica 预置 `{old}:1..500`；同步后 `master_link_status:up`、`loading:0`、`DBSIZE 2000`、`{old}:1` 消失、`OK keys=2000 tagged=1600`。强制 3 次全量同步（`sync_full` 1→3）：`used_memory` 2,199,152 → 2,178,640 → 2,178,640，`lazyfree_pending_objects:0`——被丢弃 DB 的索引未泄漏。反向对照：无交换挂点时报 `missing tagged key "{mt:48}:k48"` |
| 其他路径 | MOVE、COPY、淘汰（`evicted_keys:2002` → tagged=0）、`DEBUG LOADAOF`、非 swapdb 的 `repl-diskless-load disabled` 全量同步均通过 |

### 审阅修正（负责人第 2 批审阅意见，已并入同一提交）

| 修正 | 实现 | 验证 |
|---|---|---|
| tag 索引删除退化为同 tag 逐个扫描 | 新增 `orderedIndexSeekToScoreAndElement()`（`fbtreeSeekToValue()` 一次下降），`codisTagIndexFind()` 不再扫分数段 | 20000 个 `{hot}:N` 同 tag 键 + 1000 无 tag 键，单连接 pipeline：插入 0.695s → 0.027s；删除 20000 键 0.248s → 0.021s（≈12×，扣除对照 ≈16×）；5000 同 tag 键 `EXPIRE 1` 过期后 `tagged=0`；主代理复验 5000 同 tag 删除 0.040s |
| forkless 可经配置进入 Codis 模式 | 配置加载时拒绝，文案 `forkless-infrastructure-enabled is not supported when codis-enabled is yes`，同时设 `forkless-policy prefer-forkless` 时仍以此文案为准 | Codis + forkless → FATAL CONFIG；vanilla + 两项 forkless 指令 → 正常启动且真实 forkless（日志 `Beginning forklessSaveToDisk`），`BGSAVE` 后 `rdb_last_bgsave_status:ok`；批次 1 两条拒绝用例不变 |
| 桶位断言只覆盖带 tag 键 | 比较移到 `has_tag` 分支之前，直接用 `info.slot` | 反向对照：把无 tag 键强制入 0 号桶后断言报 `key "plain1" found in dict index 0 but codis slot is 244`；恢复后 5200 tagged + 100 untagged `DEBUG RELOAD` → `OK keys=5300 tagged=5200 slots_used=101` |

### 批次 3 改动（同步家族 11 条：`SLOTSCHECK` / `SLOTSDEL` / `SLOTSHASHKEY` / `SLOTSINFO` / `SLOTSSCAN` / `SLOTSMGRTONE` / `SLOTSMGRTSLOT` / `SLOTSMGRTTAGONE` / `SLOTSMGRTTAGSLOT` / `SLOTSMGRT-EXEC-WRAPPER` / `SLOTSRESTORE`）

| 文件 | +/− | 内容 |
|---|---|---|
| `src/slots.c` | +1050 | 命令实现追加在 tag 索引之后（含审阅修正 +175）：slot/count 解析、per-slot 计数与 scan 回调、出站连接缓存（`connection` API，镜像 `migrateGetSocket()`：`connBlockingConnect` / `connSyncWrite` / `connSyncReadLine`，按 socket 记录 db/authorized，AUTH 回退 `requirepass`）、`codisSlotsmgrt()`（AUTH→SELECT→`SLOTSRESTORE` RESP + `createDumpPayload`）、`codisSlotsmgrtRemoveKeys()`（`dbSyncDelete` + `alsoPropagate(DEL)` + `preventCommandPropagation`）、单 key / tag / slot 迁移、`slotsrestoreCommand`、`slotsmgrtExecWrapperCommand`、`codisAsyncMigrationInProgress()` |
| `src/server.h` | +26 | `server.codis_async_migration_in_progress` 字段、`createDumpPayload`/`verifyDumpPayload` 原型（上游无头文件声明）、11 条命令原型、`slotsmgrt_cleanup()` |
| `src/server.c` | +4 | `initServer()` 在 `server.db`/`dbnum` 之后分配 per-DB fence 数组 |
| `src/commands.def` | +290 | 由 `make codis-server` 经 `generate-command-code.py` 再生，未手改 |
| `src/commands/slots*.json` | 11 个新文件 | 从 Redis 8 原样复制，**仅** `acl_categories` 补 `READ`/`WRITE` 与 `FAST`/`SLOW`（Valkey 生成器强制 `WRITE⇔@write`、`READONLY⇒@read`、`FAST⇔@fast` 否则 `@slow`）；名称/arity/flags/key_specs/reply schema 不变，`group` 仍为 `server` |

异步家族 24 条（`SLOTSMGRT*-ASYNC*`、`SLOTSRESTORE-ASYNC*`）的 JSON 留给批次 4，避免 `commands.def` 引用未实现的函数。

### 批次 3 验证（macOS 预检，执行 agent 证据 + 主代理独立复验）

| 检查 | 结果 |
|---|---|
| 构建 / 注册 | `make codis-server` exit 0；`COMMAND COUNT` 恰好 +11；`COMMAND INFO slotsinfo` → `readonly fast @keyspace @read @fast`；`command list` 恰好 11 条 |
| `SLOTSHASHKEY` ↔ Go `Hash()` | 1000 key（plain / `{tag}:x` / `{}` / `a{b}c{d}e` / unicode+emoji / 512 与 4096 字节 / 带 tag 长 key）`go run` 调 `proxy.Hash(key) % 1024` 与 pipeline `SLOTSHASHKEY` 对拍：`mismatches=0`。主代理：`{a}:1` → 579 与 `zlib.crc32(b"a")%1024` 一致，`plain` → 719 一致 |
| `SLOTSINFO` | 只返回非空 slot；500 key：`sum(slotsinfo)=500=DBSIZE`；窗口 `SLOTSINFO 100 10` → `[100,101,102]`，`1020 10` 截到 1023，越界报 `invalid slot number = -1 / 1024`、`invalid slot count = -1` |
| `SLOTSSCAN` | 10k 同 tag 键 98 次调用遍历 10000 个、无重复；回复形态 `[cursor, [keys...]]` |
| `SLOTSCHECK` | 插入/删除/`FLUSHDB` 后 `+OK`；codis 关闭 → `ERR codis mode is disabled` |
| `SLOTSDEL` | `[[slot, deleted]…]`；带副本时副本 `DBSIZE` 100→80→0（传播正确）；之后 `SLOTSCHECK` OK |
| 同步迁移 | `SLOTSMGRTSLOT` 循环 50 次迁 50 key 至 remaining 0；`SLOTSMGRTONE` 1→0；`SLOTSMGRTTAGONE` 组内 3 个、无 tag 退化为 1；副本看到 DEL。主代理：目标 `requirepass secret` + 源 `codis-migration-auth-pass secret` 下 `SLOTSMGRTTAGSLOT 127.0.0.1 16411 1000 579` → `[3, 0]`，目标拿到 `{a}:1..3`，源端只剩无关键；无认证 → `error on slotsrestore, select failed`，错密码 → `error on slotsrestore, auth failed` |
| `SLOTSRESTORE` | 7 种 payload（string / list / hash+field TTL / set / 1200 成员 `btree` zset / Path Hash / 带 TTL）一次调用全部类型一致；重复 key 替换；损坏 payload → `ERR dump payload version or checksum are wrong` 且服务存活。主代理 RESP 级复验：list / hash(field TTL) / btree zset / Path Hash（`PHSET key path FIELDS n f v`）/ plain / 带 tag 键经 `DUMP` → `SLOTSRESTORE` 后目标端回读一致，`HTTL` 保留，`SLOTSCHECK` OK |
| `SLOTSMGRT-EXEC-WRAPPER` | `-1` 未知命令 / arity 错（附 error）、`0` key 不存在、`2` 包裹 GET/SET/STRLEN 原回复完整且 SET 已写入并复制到副本；`1` 依赖批次 4 的异步迁移状态，本批次仅确认谓词恒为 0 |

### 批次 3 审阅修正（负责人静态审阅意见，已并入同一提交）

| 修正 | 实现 | 验证 |
|---|---|---|
| 非 Codis 模式按 slot 迁移越界访问桶 | 四条 `SLOTSMGRT*` 入口加 `codis mode is disabled` 守卫；审计其余逐桶访问（scan/del/info/check）均已在守卫之后 | standalone 下四条命令均报错、`PING` 存活（主代理复验一致）；valgrind 本机不可用未跑 |
| AUTH/SELECT/`SLOTSRESTORE` 一起发送，`SELECT` 被拒时目标可能在旧 DB 执行恢复 | 新 `codisSlotsmgrtRoundTrip()`：AUTH→读回复，SELECT→读回复，再发 payload；仅 `+OK` 才删源 key；`pfd->db` 只在 `+OK` 时记录 | 目标 `databases 1` / 源 `databases 2`：db1 迁移 → `select failed`，源 key 在、目标 db0 无；同一缓存 socket 切 db0 迁移成功；MONITOR 证实同 db 不重发 SELECT（主代理复验一致） |
| wrapper 内层 `call()` 跳过 ACL；`SLOTSDEL`/按 slot、tag 迁移可越过 key pattern | 内层用 `ACLCheckAllPerm()` + `getAclErrorMessage()` + `addACLLogEntry()`，拒绝回 `[-1, NOPERM…]`；批量命令先收集全部 key 逐个 `ACLUserCheckKeyPerm(…, CMD_KEY_RW|ACCESS|DELETE)`，任一拒绝则整体不动 | `~allowed:*` 用户：wrapper 内层 SET 越权 key → NOPERM 且未写；`MSET` 含越权 key → 整体拒；`SLOTSDEL` 混合 slot → NOPERM、DBSIZE 不变；`SLOTSMGRTTAGSLOT/SLOT` 含越权成员 → NOPERM、两端不动；`+@read -@write` 在外层拒；`-set` 在内层拒；`resetchannels` 用户包裹 `SPUBLISH` → NOPERM；拒绝时 `master_repl_offset` 增量为 0（主代理复验混合 slot / tag 组 / wrapper 三项一致） |
| `SLOTSRESTORE` 传播相对 TTL，AOF 重放重新起算 | `codisSlotsrestorePropagate()`：`preventCommandPropagation()` 后传播 `SLOTSRESTORE (ttl 0)` + 逐 key `PEXPIREAT <绝对>`（上游 RESTORE 的 ABSTTL 等价）；批量写入前逐项按上游规则校验 TTL | `appendonly yes`：重放后 `PEXPIRETIME k1` 与重启前相同（delta 0），1 s 的 k2 重放后 `EXISTS`=0；`9223372036854775807` → `invalid expire time in 'slotsrestore' command` 且同批其他 key 未写；同步迁移目标端 `PTTL` 为剩余时间而非重置 |

### 偏差与备注

- **D5 实现载体偏差**：Valkey 9.2.1 已无 `zskiplist`（zset 改为 fbtree 支撑的 `OrderedIndex`），tag 索引改用 `OrderedIndex`（score = 完整 CRC32 的 double，32 位精确；元素为自持 sds 副本），add/delete/rebuild/assert 语义与 Redis 8 相同；契约 D5 已同步措辞。
- CRC32 表放在 `slots.c`（Valkey 无 `crc32.c`），IEEE 实现，与 Go 侧 `crc32.ChecksumIEEE` 等价。
- `codis-rdb-export-rate-limit` 的 apply 回调留批次 5（依赖 `codis_rdb_export.c`）。
- `admin/codis-server-admin.sh:12,14` 的 `/tmp/redis_6379.pid|.log` 是本机运行期文件名，留 P3。
- macOS 结果按契约只记为预检，不计入 A0/A1。

### 新发现的后续项（已入契约 §7）

- forkless：Codis 模式已在配置层拒绝（见审阅修正）；若后续支持，需修正 `bgiteration.c:598` `fullScanIteratorHasPassedItem` 的桶判定并补真机验证。
- 批次 3 偏差：① `SLOTSCHECK` 复用 `codisTagIndexAssert()`，分区违例时报 `codis tag index check failed: key … found in dict index N …` 而非 Redis 8 的 `codis slot keyspace mismatch: …`（Go 侧不解析该文案；`+OK` 与 `codis mode is disabled` 一致）；② 目标拒绝连接时报 `-IOERR error or timeout writing to target`（Valkey `connBlockingConnect` 在首次写时才报错，与上游 `MIGRATE` 一致）；③ 同步迁移的 socket 缓存放在 `slots.c` 文件内（惰性 TTL 清理），导出 `slotsmgrt_cleanup()` 供批次 4 挂 `serverCron`；④ 临时/argv key 对象须用 `objectGetVal()` 而非 `objectGetKey()`，否则 `SLOTSMGRTSLOT` 崩溃——测试中发现并修复。
- `networking.c:4632` 预取用 `keyHashSlot`，codis 模式只预取 0 号桶；仅性能提示，批次 5 改为 `getKVStoreIndexForKey`。

### P2 遗留（本轮刻意不动，负责人已确认）

- `pitr_redis_check_aof_bin` 其他出现点：`scripts/validation/vlib.py:1581`、`env/collect_env.py:30`、`env/setup_cluster.py:32`、`pitr/run_pitr.py:583`、`browser/README.md:42`、`scripts/validation/README.md:83`。
- `ansible/roles/codis-server/templates/redis.conf:681` 及 `ansible/roles/*` 仍引用 `redis-*` / `redis.conf`。
- 用户可见文案中的字面 `redis-check-aof`：`pkg/topom/topom_pitr.go:292,296`（错误文本）及 `:68,264,284`、`topom_pitr_disk.go:24`、`topom_pitr_run.go:176-481`、`topom_pitr_test.go:441,484,908-913`、`cmd/fe/assets/pitr.js:216`、`doc/pitr_flashback_zh.md`、`doc/architecture_zh.md`、`doc/capability_boundaries_zh.md`、`doc/build_and_release_zh.md`。

- 批次 3 审阅备注：① 相对 TTL 恒在未来，`checkAlreadyExpired` 分支在 SLOTSRESTORE 线格式下不可达（忠实镜像上游）；② 溢出仅在 `LLONG_MAX − now` 之外触发（上游规则）；③ wrapper 自身声明的路由 key 在本构建中不受 ACL 强制（`SLOTSMGRT-EXEC-WRAPPER denied:k PING` → `[2, PONG]`，VARIABLE_FLAGS key spec），越权由内层检查兜住；④ `SLOTSDEL` 现在先物化 slot 内全部 key 再全有或全无地删除，大 slot 可后续改两遍扫描。
- 批次 3 偏差：⑤ `SLOTSCHECK` 分区违例文案为 `codis tag index check failed: …`（Redis 8 为 `codis slot keyspace mismatch: …`，Go 侧不解析）；⑥ 目标拒绝连接报 `-IOERR error or timeout writing to target`；⑦ 同步迁移 socket 缓存放在 `slots.c`（惰性 TTL 清理），导出 `slotsmgrt_cleanup()` 供批次 4 挂 `serverCron`；⑧ argv key 对象须用 `objectGetVal()` 而非 `objectGetKey()`。

### 下一步（§3 批次 4：异步迁移家族）

`slots_async.c`（Redis 8 1007 行）+ 24 条异步 JSON + `commands.def` 再生；出站连接按 D7 用 `connection` API；`BLOCKED_SLOTSMGRT` 的 `blocked.c` 分支；`codisAsyncMigrationInProgress()` 的 setter；`slotsmgrt_cleanup()` 挂 `serverCron`；验收：`SLOTSMGRT*-ASYNC` 全家族、ACK 流控（errcode 非 0 中止且数据保持）、`-DUMP` 变体、`FENCE`/`CANCEL`/`STATUS`、`EXEC-WRAPPER` status 1、`io-threads 4` 下迁移客户端不被 IO 线程接管（A3）。

## 验收表状态

| 编号 | 状态 | 说明 |
|---|---|---|
| A0 | 预检部分通过 | macOS：构建、版本断言、`codis-enabled yes` 启动、互斥报错、`CONFIG GET/SET/REWRITE`；Linux 真机待验证 |
| A1 | 预检部分通过 | 桶位校验 + tag 索引生命周期（含 SWAPDB / 全量同步 tempDb 交换 / discardTempDb）在 macOS 通过；`SLOTSHASHKEY`↔Go `Hash()` 1000 key 对拍（批次 3）macOS 预检通过；Linux 真机待验证 |
| A2 | 预检部分通过 | 同步迁移四命令 + `EXEC-WRAPPER` 的 -1/0/2 在 macOS 通过；status 1 待批次 4；Linux 真机待验证 |
| A4 | 预检部分通过 | 7 种类型 `SLOTSRESTORE`（含 field TTL / btree zset / Path Hash）在 macOS 通过；Linux 真机待验证 |
| A3、A5–A9 | 未开始 | 依赖批次 4–5 与 P2/P3 |
