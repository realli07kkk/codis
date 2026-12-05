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

## 进度总览与交接（闭环状态）

| 阶段 | 状态 | 提交 |
|---|---|---|
| P0 契约 | 完成 | `3f9318a4`（含负责人四处修正、D15） |
| P1 引擎：纯导入 / 构建切换 / 批次 1–5 | 完成（含各批审阅修正） | `3334c550` `4252699b` `fcf9c09e` `b4c8f06a` `caf70d0b` `249dc294` `07138c8d` `84e837d7` |
| P2 Go 侧与工具链 | 完成（含负责人四处修正） | `5fb7389e` `7e0d91fc` `f6d8e253` `2e15518b` `27692304` |
| P3 文档 | 完成 | `611ed50d`（`valkey_codis_server_zh.md` 及索引/教程/边界/构建/架构/unsupported/AGENTS.md）；`bb97e47c`（proxy stream 表删 `XCFGSET`/`XIDMPRECORD`） |
| **Linux 真机验证 A0–A8** | **功能与集成通过（2026-12-04，ENV-03）**；详见 [valkey9_codis_server_zh.md](validation/valkey9_codis_server_zh.md)（A6 30 分钟长稳与性能基线按要求延后） | 真机修复：`slots_async.c`（`alsoPropagate` 执行单元刷出）、`pkg/proxy/mapper.go`（`HELLO` 拒绝） |
| 验收后收尾 | 待负责人拍板是否立即删除 `extern/redis-8.6.3/` | — |

实施分支 `valkey9-codis-server` 自 `master`（停在导入提交 `3334c550`）切出；默认引擎切换随本分支整体合入主线。

### 未闭环事项

1. **Linux 真机验证 A0–A8（功能与集成已登记，ENV-03）**：2026-12-04 已在 Linux（Ubuntu 22.04.5 x86_64，Go 1.27.4，jemalloc-5.3.0）完成全量脚本回归（`valkey/run_valkey_engine.py` 10/10、全量功能套件 105 passed / 1 既有 Linux flaky `TestACLDBUnboundUserSelectTakesEffect`、FE 远端直连 10/10），详见 [valkey9_codis_server_zh.md](validation/valkey9_codis_server_zh.md)。验证期间发现并修复两处真实缺陷：`slots_async.c` 异步迁移完成回调缺少 `enterExecutionUnit/exitExecutionUnit` + `postExecutionUnitOperations()` 触发 `blocked.c:431` 断言中止；`pkg/proxy/mapper.go` 未禁止 `HELLO` 导致新版 SDK 透传 `HELLO 3` 污染 RESP2 后端连接。**仍未跑**：A6 30 分钟长稳压测与性能基线（本轮按要求跳过性能测试）、跨机网络布局、`linux/arm64`。
2. **验收后收尾（是否立即执行待负责人拍板）**：删除 `extern/redis-8.6.3/`、`make codis-server-redis8` 目标与 `config/redis8.conf`/`sentinel8.conf`、`--baseline redis8` gate 与 `scripts/redis8_local_validation.py`、`doc/redis8_codis_server_zh.md`/`redis8_validation_zh.md`；`third_party/rdb` 的 `REDIS` 魔数分支按契约保留与否再定；`ansible` role 目录/inventory 名与 `{{ workdir }}/redis_{{ port }}` pidfile 命名统一改 valkey。
3. **已知缺口（不阻塞验收）**：proxy 14 条命令的 `ForwardSync`/`ForwardSemiAsync` 两条迁移路径断言（A7 部分）；shake 的 sentinel/cluster 读取器、`PreferReplica`、diskless EOF 帧 sync（A8 部分）；standalone 守卫实际覆盖 22/25（`SLOTSHASHKEY`、`SLOTSRESTORE`、`SLOTSMGRT-EXEC-WRAPPER` 不报 `codis mode is disabled`，已在行为文档标注）；forkless 在 Codis 模式被拒（`bgiteration.c` 桶判定未修，不推荐）。
4. 沙箱限制备注：`make gotest` 在本机沙箱因禁止绑定 loopback 无法整套通过，各包测试已分别运行通过；真机以 `make gotest` 整套为准。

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
| **§3 批次 3：同步家族 11 条命令** | 完成，提交 `caf70d0b`（含审阅四处修正）+ 修复提交 `249dc294`（二审三处） | 见下节 |
| **§3 批次 4：异步迁移家族 14 条命令** | 完成，提交 `07138c8d`（含审阅五处修正） | 见下节 |
| **§3 批次 5：RDB HTTP 导出** | 完成，提交 `84e837d7`（含审阅四处修正）——**P1 代码面完成** | 见下节 |
| **P2 Go 侧与工具链** | 完成，提交 `5fb7389e`（proxy）/ `7e0d91fc`（topom + fe + rdb 解析器）/ `f6d8e253`（shake）/ `2e15518b`（validation）+ 文档提交（含审阅四处修正） | 见「P2」节 |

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

异步家族 14 条（`SLOTSMGRT*ONE-ASYNC`、`SLOTSMGRT*SLOT-ASYNC`、`SLOTSMGRT-ASYNC-*`、`SLOTSRESTORE-ASYNC*`）的 JSON 留给批次 4，避免 `commands.def` 引用未实现的函数。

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

### 批次 3 二审修正（负责人二次静态审阅，修复提交）

| 修正 | 实现 | 验证 |
|---|---|---|
| wrapper 在查 key 之后才授权，路由 key 存在性可被探测且路由 key 本身不受 ACL 约束 | 顺序改为：路由 key 作为 key access 经 `codisAclCheckBulkCommand()` 校验 → 内层 `ACLCheckAllPerm()` → 才 `lookupKeyWrite`（status 0）→ 围栏（status 1）→ 执行 | `denied:k` 存在与不存在均回 `[-1, NOPERM No permissions to access a key]`；`denied:k` + `PING` 同样 NOPERM；`allowed:k` 不存在回 `[0, …]`；`+@read -@write` 外层拒、`-set` 内层拒、`resetchannels` 包裹 `SPUBLISH` 拒（主代理复验前三项一致） |
| 逐 key `ACLUserCheckKeyPerm()` 可跨 selector 拼出许可 | 新 `codisAclCheckBulkCommand(c, keys, nkeys, flags, idxptr)`：合成单 key spec 后调 `ACLCheckAllUserCommandPerm()`，要求**同一 selector**同时放行命令、DB 与全部受影响 key；同步批量命令全部改用，导出供批次 4 复用 | 拼接用户 `(~a:* +@all)(~b:* +@read)`：混合 slot 的 `SLOTSDEL`/`SLOTSMGRTTAGONE`/`TAGSLOT` → NOPERM 且数据不动，纯 `a:*` slot 放行；`db=0` selector 在 db 1 → NOPERM（主代理复验混合 slot / 纯 slot / tag 组三项一致） |
| 重复 key 的 TTL 传播顺序：先写全部值再追加 `PEXPIREAT`，副本/重放会给永久值加过期 | `codisSlotsrestorePropagate()` 按批次顺序逐项传播"值 → 该项 `PEXPIREAT`"，仍在同一 MULTI/EXEC；已过期项的 `DEL` 也按原位置传播 | `SLOTSRESTORE k 60000 p1, k 0 p2` 与反序 `k2`：主库、副本、AOF 重放三处一致——`k` 为 p2 且 `PTTL -1`，`k2` 为 p1 且 `PTTL ≈60000`；`valkey-check-aof` valid（主代理复验主从两项一致） |

### 批次 4 改动（异步家族 14 条：`SLOTSMGRTONE-ASYNC` / `SLOTSMGRTTAGONE-ASYNC` / `SLOTSMGRTSLOT-ASYNC` / `SLOTSMGRTTAGSLOT-ASYNC` 及 ONE/TAGONE 的 `-DUMP` 变体、`SLOTSRESTORE-ASYNC` / `-AUTH` / `-AUTH2` / `-SELECT` / `-ACK`、`SLOTSMGRT-ASYNC-STATUS` / `-FENCE` / `-CANCEL`）

> 计数更正：Codis 命令 JSON 共 **25** 个（11 同步 + 14 异步），与文档"25 条 SLOTS* 命令"一致；契约此前写的"35 个"有误，已改。

| 文件 | +/− | 内容 |
|---|---|---|
| `src/slots_async.c`（新） | 1517 行 | Redis 8 `slots_async.c` 移植：批次化迭代器（`OrderedIndex` tag 遍历）、per-DB 缓存出站 client、14 个命令处理函数、围栏谓词、ACK 状态机、清理/解链钩子 |
| `src/commands/*async*.json`（新） | 14 | Redis 8 文件原样复制，仅 `acl_categories` 按生成器要求补 WRITE/READ/BLOCKING/FAST/SLOW |
| `src/commands.def` | +355 | 再生 |
| `src/server.h` | +74/−7 | `BLOCKED_SLOTSMGRT`；`CLIENT_SLOTSMGRT_ASYNC_*`；`batchedObjectIterator` / `slotsmgrtAsyncClient`；client 的 `slotsmgrt_flags` / `slotsmgrt_fenceq`；`server.slotsmgrt_cached_clients`（替换批次 3 的占位数组）；**key-aware** `codisAsyncMigrationInProgress(dbid, key)`；16 个原型 |
| `src/server.c` | +9/−4 | `initServer()` 在 `server.db` 之后分配 per-DB 数组；`serverCron()` 1 秒块调用 `slotsmgrt_cleanup()` + `slotsmgrtAsyncCleanup()` |
| `src/blocked.c` | +10 | `unblockClient()` 的 `BLOCKED_SLOTSMGRT` 分支 |
| `src/io_threads.c` | +15 | `clientMustStayOnMainThread(c)`（单一谓词，批次 5 可扩展；当前 `c->slotsmgrt_flags != 0`），`trySendReadToIOThreads()` 与 `trySendWriteToIOThreads()` 都调用 |
| `src/networking.c` | +24 | 三处必要钩子（与 Redis 8 相同）：client 初始化两个新字段；`freeClient()` 在 `unblockClient` 前解链；`closeClientOnOutputBufferLimitReached()` 对缓存 client 提前返回；`processInputBuffer()` 对带 `slotsmgrt_flags` 的 client 拒绝处理输入（结构性隔离） |
| `src/slots.c` | +44/−40 | wrapper status-1 围栏改为 `codisAsyncMigrationInProgress(dbid, route_key)`；导出 `codisCheckBulkPerm` / `codisReplyAclDenial`；`codisSlotsrestorePropagate` 拆出逐项的 `codisSlotsrestorePropagateItem()` 供异步恢复复用 |
| `src/Makefile` | +1 | `slots_async.o` |

设计要点：出站连接用 `connCreate(connTypeOfCluster())` + `connBlockingConnect()`（批次 3 模式），出站 client 是真实 client（`createClient(conn)`，`authenticated=1`，`user=NULL` 同 Redis 8）；目标对每条 `SLOTSRESTORE-ASYNC` 的回复即 ACK，驱动 `sending_msgs` 记账；**源 key 只在 `slotsmgrtAsyncComplete`（全部消息 ACK、`sending_msgs==0`）时删除**，经 `dbSyncDelete` + 一条 `DEL` alsoPropagate，再以 `[migrated]` / `[migrated, remaining]` 通知围栏 client；任一非 0 errcode 则解链不删（CANCEL 语义）。围栏：仅当 key 在本批 key 集合中，或与本批某个 key 共享 tag CRC 时为真。

### 批次 4 验证（macOS 预检，执行 agent 143 项检查 + 主代理独立复验）

| 检查 | 结果 |
|---|---|
| 注册 | `COMMAND COUNT` 285 → 299，恰好 +14；`COMMAND LIST` 中 async 命令 14 条 |
| ONE-ASYNC 全链路 | 4 key → `:4`，目标值一致，源仅在最终 ACK 后删除，源副本看到删除（主代理复验：源 201→197、目标 4、源副本 197，`SLOTSCHECK` 两端 OK） |
| **ACK 中途失败** | 250 key 迁移中目标 `CLIENT PAUSE`：中途 STATUS `sending_msgs=42, keys=100`；目标被杀 → `-ERR interrupted: connection closed`、STATUS 置空、**源 252 个 key 全在（副本同）**；重启目标重跑 → 250 全部迁走 |
| SLOT / TAG 变体 | TAGONE-ASYNC 组 3 个同批；SLOT-ASYNC `[5,15]`；TAGSLOT-ASYNC 排空 tag slot；`-DUMP` 变体不联网返回 delete+object 消息，payload 经 AUTH/SELECT 握手回灌（`[ACK,0,OK]`）后值与 TTL（≈5000 ms）一致；错 AUTH → `-1` 并断连；CANCEL 中途 → `1`、key 保留。主代理复验：SLOT-ASYNC（`from to` 区间）196 个迁走；TAGSLOT-ASYNC（`slot numkeys`）→ `[3,0]`；空闲 FENCE → `OK`、CANCEL → `1` |
| status-1 围栏 | 在飞批次含 `kA` 与 `{t}` tag：`kA` → `[1,…]`、同 tag `{t}:other` → `[1,…]`、同 DB 无关 key → `[2,OK]`；完成后全部 `[2,…]`（主代理复验无关 key 放行一致） |
| IO 线程（A3） | `io-threads 4` 下 `io_threads_active:1`，10k key slot 迁移结果一致、无崩溃、`SLOTSCHECK` OK |
| ACL | `~allowed:*` 用户：混合 ONE-ASYNC / 含越权 key 的 SLOT-ASYNC → NOPERM 不动；多 selector 拼接用户 TAGSLOT-ASYNC → NOPERM |
| 守卫 / 回归 | standalone 下 14 条异步命令均 `codis mode is disabled`（主代理复验 4 条一致）；批次 3 同步家族快速回归全绿 |

### 批次 4 审阅修正（负责人静态审阅意见，已并入同一提交）

| 修正 | 实现 | 验证 |
|---|---|---|
| 出站连接被包装成已认证、无 ACL 的普通 client，目标发来的数据进入通用命令分派 | 专用读处理器 `slotsmgrtAsyncReadHandler()` 只解析每条在途消息对应的一个 ACK 回复（`*3 SLOTSRESTORE-ASYNC-ACK errcode msg` / `+OK` / `-<code> msg`），非 ACK 数组、bulk/整数帧、垃圾、无在途消息时的多余字节均按非 0 errcode 语义中止（不删源、解链、释放连接）；`processInputBuffer()` 对带 `slotsmgrt_flags` 的 client 拒绝输入（即使处理器被换回）；回复行/bulk 上限 64 KB | 假目标回 `*3 SET foo bar` → 发起者收 `-ERR interrupted: illegal reply…`，源端 `foo` 未创建、key 全在、STATUS 置空、`CLIENT LIST` 无残留；**旧二进制会执行该帧（foo 被创建）**，新二进制拒绝；`+OK` 不足后断连 → 中止不删（主代理复验：源 3 key 原样、`foo`=0、连接释放） |
| 握手与首批数据一起入队，`SELECT` 被拒时恢复仍可能在旧 DB 执行 | `slotsmgrtAsyncHandshake` 状态机 INIT→AUTH(/AUTH2)→SELECT→READY，READY 后才排队批次字节；握手失败在任何 restore 之前中止 | 目标 ACL 用户 `+@all -select`、源 db1 迁移 → `select failed: NOPERM…`，源 key 在，目标 db0 旧值保持，MONITOR 仅有 AUTH2/SELECT、无 `SLOTSRESTORE-ASYNC`；带 select 权限的用户 db1→db1 正常 |
| 在线迁移在 restore 前先发独立 `delete`，连接中断或恢复失败时丢掉目标旧值 | 在线批次只发 `object`；`-DUMP` 变体保持 `delete`+`object` 输出 | 线上抓包 旧 `[SELECT, delete, object, …]` → 新 `[SELECT, object, …]`；`-DUMP` 输出结构不变；目标中途被杀后保留旧值、源 key 在 |
| 异步 TTL 未做上界检查，`expire` 传播相对 TTL | 恢复与 `expire` 在相加前按同步路径规则校验（非整数 / 负数 / 溢出三种文案），恢复复用 `codisSlotsrestorePropagateItem()`，`expire>0` 传播 `PEXPIREAT <绝对>`，`expire 0` 传播 `PERSIST` | 目标+副本+AOF：`PTTL` 一致且重放不重置，清除后 `PTTL -1` 两端一致并经重启保持；三种非法值拒绝且 key 不动 |
| 发起者先断开时队首 `FENCE` 等待者收到计数/数组 | 新 `CLIENT_SLOTSMGRT_ASYNC_INITIATOR` 位标记发起者；发起者收 `[migrated]` / `[migrated, remaining]`，`FENCE` 等待者收 `+OK`，已断开的等待者跳过 | 200 key 批次被 `CLIENT PAUSE 6000 WRITE` 卡住、发起者被 `CLIENT KILL` → FENCE 收 `+OK`；发起者在线 → `:200` 且 FENCE `+OK` |

审阅修正附带：① 目标侧 `SLOTSRESTORE-ASYNC-SELECT` 现在按调用者的 `select` 权限校验（之前任何已认证迁移用户都能切库，这是让"允许恢复但拒绝切库"场景可表达的必要条件）；② 修复了 `ACLCheckAllUserCommandPerm` 包装对 NULL `idxptr` 的崩溃（其内部无条件写 `*idxptr`）；③ 测试中发现并修复了状态机 READY 落回 INIT 重发 SELECT 的问题，保留为回归用例。

### 批次 5 改动（RDB HTTP 导出，`codis_rdb_export.c`）

| 文件 | +/− | 内容 |
|---|---|---|
| `src/codis_rdb_export.c`（新） | 865 行 | Redis 8 `codis_rdb_export.c` 移植：请求形态识别、403/404/400 响应、TOCTOU 安全的文件打开、增量 fd 流式发送、令牌桶、限速暂停的时间事件恢复 |
| `src/server.h` | +46 | `client.codis_rdb_export_probe`（UNDETERMINED→EXPORT/NOT_EXPORT）、`client.codis_rdb_export_state`、`READ_FLAGS_CODIS_RDB_EXPORT_CANDIDATE` / `_NOT_EXPORT` 两个读结果交接位、`codis_rdb_export_rate_tokens/_last_ms`、`CODIS_RDB_EXPORT_*` 与 3 个原型 |
| `src/networking.c` | +79/−5 | client 初始化与 `freeClient` 清理；读路径钩子（`ioThreadReadQueryFromClient` / `processClientIOReadsDone` / `readQueryFromClient` / `parseInputBuffer` 内消费观测）；预取 slot 改用 `getKVStoreIndexForKey`（契约 §7 项） |
| `src/io_threads.c` | +8/−3 | `clientMustStayOnMainThread()` 扩展：仅按主线程持有的导出状态判定 |
| `src/server.c` | +3 | `initServer()` 令牌桶状态初始化 |
| `src/config.c` | +13/−2 | `applyCodisRdbExportRateLimit()` 接入注册表（替换批次 1 的 NULL + 注释） |
| `src/Makefile` | +1 | `codis_rdb_export.o` |

`rdb.c` / `debug.c` 未挂钩（Redis 8 亦未挂；D10 的魔数 `VALKEY` 校验在 `codis_rdb_export.c` 内）。

设计要点（D9/D10，审阅修正后）：**每个连接只判一次**——`client.codis_rdb_export_probe` 对真实连接初始化为 UNDETERMINED（fake/内部 client 直接 NOT_EXPORT），首个请求决定后不再变更；主线程入口与 IO 线程入口共用同一谓词 `codisRdbExportTryHandle()`（精确 `GET /codis/rdb/latest HTTP/1.0|1.1`，头部 ≤8 KB 到 `\r\n\r\n`，头部不完整时跨读累积）。RESP 消费在 `parseInputBuffer()` 内、`parseInlineBuffer/parseMultibulkBuffer` 推进 `qb_pos` 时即观测（在任何裁剪之前），一旦消费即判 NOT_EXPORT——因此被裁剪到只剩 bulk value 的后续缓冲区不会再被检查。IO worker 只置 `read_flags` 候选位，主线程在 read completion（`processClientIOReadsDone()`）消费后再设置导出状态；`clientMustStayOnMainThread()` 按主线程持有的导出状态钉住读写两条分派路径；导出 client 的回复 buffer 保持为空，不进入 `handleClientsWithPendingWrites`。流式输出字节与 Redis 8 一致（状态行、头部、`Content-Length`、`Connection: close`），`connWrite` 直写，按 `NET_MAX_WRITES_PER_EVENT` 分块，限速暂停用时间事件恢复；令牌桶公式与 Redis 8 相同（惰性补充），补充量先按桶内剩余容量饱和再做整数转换，`CONFIG SET` 重算并恢复在途导出。文件头按上游 9 字节布局完整校验（`VALKEY` + `%03d` 版本，即 `VALKEY081`；`VALKE`/截断/`VALKEY008`/`VALKEZ081`/`REDIS0011` 均 404；头合法但正文截断与 Redis 8 一样仍 200）。HTTP 导出发送的是磁盘上最新的 RDB 文件——无快照时 404。**dashboard 的远程拉取只下载已有快照；需要新快照时由调用方先执行 BGSAVE**（见 doc/rdb_analysis_zh.md）。

### 批次 5 验证（macOS 预检，执行 agent + 主代理独立复验）

| 检查 | 结果 |
|---|---|
| 基础导出 | 5000 key / 5 类型 / 带 TTL：`HTTP/1.1 200 OK` + `Content-Type/Length/Disposition/X-Codis-RDB-Mtime/Connection: close`，与 `codis-server-redis8` 的头部布局 diff 为空；`valkey-check-rdb` 通过；`cmp` 与 `BGSAVE` 产物逐字节一致，源/导出加载/BGSAVE 加载三处 `DEBUG DIGEST` 相同。主代理复验：无快照 → 404；BGSAVE 后 200、154985 字节、`cmp` IDENTICAL、check-rdb 通过；无/错认证 → 403；导出期间 RESP 正常 |
| 限速 | 10.6 MB：无限 0.03 s，`1mb` 10.44 s；下载中途 `CONFIG SET 1mb→10mb` → 吞吐 1.05 MB/s → 7.5 MB/s，总 4.0 s；各变体字节一致 |
| IO 线程（A6） | `io-threads 4` 下 `io_threads_active:1`、`io_threaded_reads_processed:580878`；导出 + RESP 流量（400 条，0 错）+ 异步迁移 `[2,0]` 并发 → 导出有效、`SLOTSCHECK` 两端 OK、无崩溃；`io-threads-always-active yes` 下导出仍完成且字节有效 |
| 连接语义 | 中途断开 → 其他 client 不受影响；`CLIENT KILL ID` → `1`；3 次中止导出内存 25.06→25.12 MB 稳定；`CLIENT LIST` 无残留 |
| 回归 | `codis-enabled no` + export no → 404 与 Redis 8 字节一致；`COMMAND COUNT` 299；批次 1–4 快速检查全绿 |

### 批次 5 审阅修正（负责人静态审阅意见，已并入同一提交）

| 修正 | 实现 | 验证 |
|---|---|---|
| HTTP 识别以 `qb_pos == 0` 为据，RESP 解析器裁掉已消费前缀后 bulk value 若形如 HTTP 会被导出处理器接管 | 连接级 probe 状态机 + 单一共享谓词；消费在解析循环内推进点观测（裁剪之前）；worker 侧仅置 `read_flags`，主线程在 read completion 应用 | 分片 HTTP（3 次写）→ 200 且正文一致；HTTP 形态的 RESP bulk value 单独到达 → `+OK`、`GET` 原样、导出计数不变；RESP 先于 HTTP 的连接按普通协议垃圾处理；**逐字节分片模糊测试 1186 用例/服务器（IO 线程关/开）0 失败**（主代理复验 bulk value 分片一致） |
| IO worker 直接写 `ClientFlags` 位域 | 改用 `READ_FLAGS_CODIS_RDB_EXPORT_CANDIDATE` 读结果交接；`ClientFlags.codis_rdb_export_pending` 删除 | grep 证明 worker 路径无 `c->flag.*` 写；`io-threads 4` 导出字节一致 |
| 文件头只比 5 字节 `VALKE` | 完整 9 字节 `VALKEY081`（`rdbWriteHeader()` 为 `%s%03d`，不是 `%04d`） | 合法头 200；`VALKE`/`VALKEY`/`VALKEY00`/`VALKEY008`/`VALKEY0081`/`VALKEZ081`/`REDIS0011`/`VALKEYXXXX`/`VALKEY080` 均 404 |
| 令牌补充以 `(long double)LLONG_MAX` 截断，转换后仍可能越界 | 补充量先按 `burst − tokens` 饱和，再做整数转换 | 限速 `LLONG_MAX`/`0`/`1mb` 各 3 次导出正常，内存稳定 |

### 偏差与备注

- 批次 5 偏差：① `time_independent_strcmp` 在 Valkey `acl.c` 中是 static（不在允许范围），在 `codis_rdb_export.c` 内复刻；② 魔数按 D10 接受 `VALKEY`；③ `aeTimeProc` 在 Valkey 返回 `long long`（Redis 8 为 `int`），签名适配；④ **测试中抓到并修复一个真实崩溃**：早退路径（`WAIT_MORE`/已处理）跳过了 `beforeNextClient()`，client 持有共享 query buffer 不放，下一个连接 `readToQueryBuf` 断言崩溃——由种子化的 HTTP 分片模糊测试发现，Redis 8 的 `goto done` 会经过该清理，移植后改为落到循环尾部；模糊测试保留为回归。⑤ 顺带观察到上游既有差异：含 NUL 的内联垃圾 Valkey 回 `Protocol error: embedded NUL byte`，Redis 8 静默，不属导出契约。
- dashboard 消费方 `pkg/topom/topom_rdb_analysis_remote_fetch.go` 无需改动：发送 `GET /codis/rdb/latest` + `X-Codis-RDB-Auth`，期待 200 + `Content-Length`/`Content-Disposition`，已验证字节兼容。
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

- 批次 3 审阅备注：① 相对 TTL 恒在未来，`checkAlreadyExpired` 分支在 SLOTSRESTORE 线格式下不可达（忠实镜像上游）；② 溢出仅在 `LLONG_MAX − now` 之外触发（上游规则）；③ ~~wrapper 路由 key 不受 ACL 强制~~ → 二审已修：路由 key 显式经 `codisAclCheckBulkCommand()` 校验；④ `SLOTSDEL` 现在先物化 slot 内全部 key 再全有或全无地删除，大 slot 可后续改两遍扫描。
- 批次 4 偏差：① `BLOCKED_SLOTSMGRT` 在 `unblockClient()` 中须退役 `pending_command`——Valkey 会在解阻塞时重执行阻塞 client 的待处理命令（Redis 8 只对 key 阻塞类命令置 `CLIENT_PENDING_COMMAND`），否则每个围栏调用方会多收到一个 `:0`、打乱 proxy 的回复配对，这是 Valkey 侧的关键适配；② 14 条异步命令补了 `codis mode is disabled` 守卫（Redis 8 无此概念）；③ Redis 8 恢复内部（`KeyMetaSpec`、`estoreAdd`、stream idmp）换成 Valkey 等价（`dbAdd`/`setExpire`，hash field TTL 由 `dbAdd` 自行跟踪）；④ 命令签名备忘：`SLOTSMGRTONE-ASYNC/TAGONE-ASYNC host port timeout maxbulks maxbytes key…`，`SLOTSMGRTSLOT-ASYNC/TAGSLOT-ASYNC host port timeout maxbulks maxbytes slot numkeys`，`SLOTSMGRT-ASYNC-STATUS/FENCE/CANCEL` 无参数。
- 测试备注：随包 `valkey.conf` 的 `repl-diskless-sync-delay 5`（上游默认）会让副本全量同步延迟 5 秒启动，本地短时测试需设为 0 或等待 >5 秒，否则 `master_link_status` 短暂为 `down`。
- 批次 3 偏差：⑤ `SLOTSCHECK` 分区违例文案为 `codis tag index check failed: …`（Redis 8 为 `codis slot keyspace mismatch: …`，Go 侧不解析）；⑥ 目标拒绝连接报 `-IOERR error or timeout writing to target`；⑦ 同步迁移 socket 缓存放在 `slots.c`（惰性 TTL 清理），导出 `slotsmgrt_cleanup()` 供批次 4 挂 `serverCron`；⑧ argv key 对象须用 `objectGetVal()` 而非 `objectGetKey()`。

### 下一步

P2 已完成（见下节与进度总览）；Linux 真机 A0–A8 已于 ENV-03（2026-12-04）完成功能与集成登记，剩余动作是验收后收尾（`extern/redis-8.6.3/` 遗留树的删除时点待负责人决策）。

## P2 Go 侧与工具链（已提交，见进度总览）

按文件集拆成四个互不相交的任务并行执行，合并态：`go build ./...` 通过；`go test ./pkg/proxy/ ./pkg/topom/ ./pkg/shake/` 全绿；`third_party/rdb`（嵌套模块，需在该目录内运行）5 个包通过。

### A. proxy（`pkg/proxy`）

- 新文件 `valkey_commands.go`（+47）按 `stream_commands.go` 模式注册契约 §4 的 14 条命令：`INCREX`、`DELIFEQ`、`PHSET`、`PHMSET`、`PHDEL`、`PHPATHDEL` 为写；`PHGET`、`PHMGET`、`PHGETALL`、`PHPATHCOUNT`、`PHPATHEXISTS`、`PHPATHSCAN`、`PHPREFIXES`、`PHSCAN` 为读。全部单 key、key 在 argv[1]，与 14 个 JSON 的 key_specs（`begin_search index pos 1` / `find_keys range lastkey 0`）一致，与 §4 表无出入；服务端没有 `PHPATHEXPIRE` 命令。`mapper.go` 只加一行 `registerValkeyCommandOps(opTable)`，`router.go` 无需改动（默认 hash 索引即 argv[1]）。
- `MSETEX` 显式 `FlagNotAllow`（argv[1] 是 `numkeys`），客户端收到标准 `command 'MSETEX' is not allowed`，不进入分派。
- 单测 `valkey_commands_test.go`（+249）：大小写、14 条唯一、hash key 取 argv[1]（路径 token 作为诱饵 slot 时计数为 1/0）、读走副本/写走主库（`PHPATHCOUNT`→replica，`DELIFEQ`→primary）、`MSETEX` 拒绝、未知命令仍走旧路径。
- 真机外活体验证：`INCREX stringk BYINT 5`→`[5,5]`、`DELIFEQ`→1、`PHSET/PHGET/PHMGET/PHSCAN` 正常，200 成员 zset `OBJECT ENCODING`→`btree`。
- 备注：`PHSCAN`/`PHPATHSCAN` 按契约 §4 标为可读副本，而现有 `HSCAN/SSCAN/ZSCAN` 是 `FlagMasterOnly`——若要沿用 scan 惯例需改两行；§4 要求的两条迁移路径（`ForwardSync`/`ForwardSemiAsync`）断言未在本批补齐（P3 测试/文档）。

### B. topom / fe / RDB 解析器 / shake

- **节点准入 + 迁移前校验（D12）**：`pkg/topom/topom_valkey_check.go`（新 +55）单一 helper `checkValkeyCodisServer(pool, addr)`：`INFO` 要求 `server_name == "valkey"`，再要求 `SLOTSINFO` 非错误。文案：`server %s is not a Valkey codis-server (server_name=%q)`、`server %s does not support SLOTSINFO: %v`（另有不可达/INFO 失败两条）。`GroupAddServer` 在提升检查之后、sentinel/ACL 副作用之前调用（副本同路径）；`checkSlotActionServers` 对源主与目标主各校验一次，包成 `slot-[%d] rejected: %v`，由 `SlotActionPrepareFilter` 在 `ActionPending` 每轮及恢复的 `ActionPrepared` 未准入时执行、在任何 store 写入之前。测试：裸 Redis/非 Valkey/`SLOTSINFO` 报错三种被拒，合法节点通过。
- **版本显示**：`topom_stats.go` 新增 `ValkeyVersion`（与 `RedisVersion` 并存），fe `dashboard-fe.js` 计算 `version = valkey_version || redis_version`、`engine`，`resource-detail.js` 显示引擎与版本；mock 同步。
- **`third_party/rdb`（A5）**：魔数接受 `VALKEY` + 三位版本，`maxVersionValkey 81`；新增 `typePathHash = 23`（`readPathHashMap`，model `PathHashObject`，memprofiler 计入）；`typeHash2 = 22` 复用现有 hash/field-TTL 解码；`RDB_OPCODE_UPDATE 242` 经 RESP 多 bulk 读取器跳过。`BTREE`/`LISTPACK2` 仅存在于内存编码，落盘分别为 `ZSET_2`/`LISTPACK`，无需新解码。夹具 `core/testdata/valkey92.rdb`（7170 B，`BGSAVE` 真实产物，经 `valkey-check-rdb` 校验）：14 个 key——string 3（含 1 个 EX）、list 2、zset 2（listpack / 130 成员→`btree`）、hash 3（listpack / 130 / `HPEXPIRE` 字段 TTL→`HASH_2`）、set 3、pathhash 1（2 条 path）；`TestParseValkey92RDB` 断言各类型计数、恰好 1 个过期 key、btree 编码、HFE 计数、path 内容。**夹具被根 `.gitignore` 的 `*.rdb` 忽略，提交时须 `git add -f`**（现有 `redis8.rdb` 同样强制跟踪）。
- **`pkg/shake`（A5/A8）**：shake 自带读取器（不用 `third_party/rdb`），新增 `rdb/types/pathhash.go`（+44）完整消费 path/field 并重写 `PHSET`；`shake_valkey_integration_test.go`（+388）对同一混合数据集：sync 模式的 RDB 加载→重放阶段 PASS（A8 仍为部分：未演练 PSYNC/全量编排），scan 模式 PASS；`bin/codis-server` 缺失时 `t.Skip`。
- 测试：`go test ./pkg/topom/` 16.7 s ok、`./pkg/shake/` ok、rdb 嵌套模块 5 包 ok、`go vet`/`gofmt` 干净。

### C. 脚本 / ansible / 文档改名（记录「P2 遗留」清单）

- `scripts/validation`：`vlib.py`（`redis_cli()` 原先调 `bin/redis-cli`，运行时必然失败；`pitr_redis_check_aof_bin` 默认值）、`env/collect_env.py`、`env/setup_cluster.py`、`pitr/run_pitr.py`、`perf/run_benchmark.py`（`valkey-benchmark`）、`suite/run_suite.py`、`browser/tests/helpers.js`（默认 CLI 路径）、`browser/README.md`、`README.md`。
- `ansible`：模板 `redis.conf`→`valkey.conf`、`redis-sentinel-admin.sh`→`valkey-sentinel-admin.sh`（`git mv`），`tasks/main.yml` 与 `codis-server-admin.sh` 模板同步；role 目录 `redis-sentinel`、inventory 组名、`redis_sentinel_*` 变量、`/data/redis-6379` 是 inventory/标识符名，不改。
- 文档（仅改名、不改语义）：`pitr_flashback_zh.md`、`architecture_zh.md`、`capability_boundaries_zh.md`、`build_and_release_zh.md`。
- 命中分类：修正 ~97 行（产物/配置名）；保留 legacy ~25 行（`redis8` 基线、`extern/redis-8.6.3`、`REDIS0013` 夹具来源）；保留散文/标识符 ~290 行（"Redis 8 Codis Server" 散文、`RedisError`/`redis_cli` 等标识符、Makefile 目标名 `build-no-redis-platform`）。`ansible-playbook --syntax-check` 本机未装未跑，PyYAML 载入全部 playbook/tasks 通过；`binaries-version` passed。

### D. 残留收口（会让 Linux 验证直接失败或显示错名的项）

- `security/run_dependency_audit.py`：`codis-server --version` 断言从 `8.6` 改为 `Valkey` + `v=9.2.1`（与 `run_build_contract.py` 同法）；无 legacy 分支。
- `rdb/run_rdb_analysis.py`：body 魔数改为 `VALKEY\d{3}` 全匹配（9 字节），脚本无法指向旧基线故不再接受 `REDIS`。
- `pkg/topom` PITR 错误/日志与注释、`topom_pitr_test.go` 期望、`cmd/fe/assets/pitr.js:216`：字面 `redis-check-aof` → 解析后的二进制路径或 `valkey-check-aof`；永久缺失的夹具路径保持。
- `admin/codis-server-admin.sh:12,14` → `/tmp/valkey_6379.pid|.log`（ansible 模板对应行是 `{{ workdir }}/redis_{{ port }}`，与 `valkey.conf` 的 pidfile/logfile 联动，留 P3 一并改）。
- `build_and_release_zh.md:27,48-50,128`、`architecture_zh.md:92`：默认树/版本断言改为 Valkey 9.2.1，注明 `make codis-server-redis8` 仍可用。
- 仍过时的字面量（P3）：`doc/tutorial_zh.md:151`、`doc/tutorial_en.md:103`、`scripts/validation/fixtures/sample.rdb`（`REDIS0013`）。

### P2 审阅修正（负责人静态审阅意见，已并入对应提交）

| 修正 | 实现 | 验证 |
|---|---|---|
| Shake 命令表缺 `PHSET` 等，生产 worker 得到空 key 列表 → 绕过 key 过滤并触发静态分片 writer 广播 | `pkg/shake/commands/table.go` 新增 `INCREX`、`DELIFEQ` 与 `PATHHASH` 组 12 条（均 `index:1` + `range 0,1,0`，与 JSON key_specs 一致）；`receiveAOF` 在 ctx 取消后安静返回（否则 sync 模式测试/worker 关闭会 `os.Exit(1)`） | `pkg/migration/worker_valkey_integration_test.go`（生产路径 `migration.Run`，ModeSync，3 个活实例、两个分片按 slot 579 切分、`block_key_prefix=["{z}"]`）：左右分片各 `phset=1`/`restore=1`，`PHGET` 只在归属分片返回，过滤 key 两端 `EXISTS=0`，PHSET 总数 2 而非 3；反向对照（改坏表项）报"written to the wrong shard"。新增 `TestShakeSyncStandaloneReaderIncremental`：真实 `SyncStandaloneReader` PSYNC 全量 + 增量（`SET` 与 `PHSET /api/v2`）四项均到达目标；**A8 仍为部分**：sentinel/cluster 读取器、`PreferReplica`、diskless EOF 帧未验证 |
| 默认验证套件进入 Redis 8 gate（子脚本要求已移除的 `bin/redis-cli`）；Ansible 模板缺 `codis-enabled yes`，部署后会被 `SLOTSINFO` 准入拒绝 | `run_suite.py` 新 `--gate {valkey,redis8}`（默认 valkey）与 `--baseline redis8` 别名、`--list` 计划打印；gate 为产物表（valkey：`bin/codis-server`/`bin/valkey-cli`/`bin/valkey-benchmark`/`config/valkey.conf`；redis8：`bin/codis-server-redis8`/`bin/redis-cli-redis8`/`bin/redis-benchmark-redis8`/`config/redis8.conf`）；`run_functional_gate.py` 与 `scripts/redis8_local_validation.py` 按 gate 取产物，场景配置以随包 gate 配置为基底；Ansible `valkey.conf` 在 `databases 16` 后加 `codis-enabled yes` + 两个迁移认证空默认值 | `--list` 默认计划零 legacy 产物、`--baseline redis8` 零 valkey 产物；真实 e2e 两个 gate 均 passed（valkey：`Valkey server v=9.2.1`；redis8：`Redis server v=8.6.3`）；Jinja2 渲染后 `codis-enabled yes`、`cluster-enabled` 为注释，用渲染配置真实启动 → `CONFIG GET codis-enabled=yes`、`cluster-enabled=no`、`SLOTSINFO` 正常 |
| 已持久化为 `ActionMigrating` 的任务绕过准入；helper 用裸 `Do("SLOTSINFO")`，REST 入口重复探测 | helper 改用 `SlotsInfo()`（校验回复形状）；REST `GroupAddServer` 去掉重复探测，`Topom.GroupAddServer` 为唯一入口；`newSlotActionExecutor` 的 `ActionMigrating` 分支在任何 `SLOTSMGRT*` 之前复检源/目标，失败回 `slot-[%d] rejected: %v` | `TestSlotActionMigratingRechecksAdmissionAfterRestart`：共享 store 关闭再重开（Dashboard 重启），源 `server_name=redis` → 两端均无 `SLOTSMGRT*`、计数器 0；目标失败 → 源通过但无迁移命令；正向恢复用例通过；`GroupAddServer` 新增"valkey 但 `SLOTSINFO` 形状错"拒绝用例 |
| Path Hash 按文件声明计数预分配 map；`UPDATE` 跳过逻辑按声明长度分配整个 bulk；样本缺 Stream | Path Hash 无预分配，声明计数只作循环上界、按实际读取增长；`RDB_OPCODE_UPDATE` 改为明确拒绝：`rdb: opcode UPDATE (dataset mutation) is not supported by static analysis`；样本加入 Stream（Valkey 9.2 落盘为 `STREAM_LISTPACKS_3`，解码器已支持） | `core/corrupt_test.go`：截断 Path Hash、声明 `2^40` 计数 + 极少数据（快速失败，<2 s）、截断 stream 均报错；夹具重生成（15 key：+1 stream，`XADD MAXLEN 3`，解码 Length=3）；`valkey-check-rdb` OK |
| `PHSCAN`/`PHPATHSCAN` 可读副本 | 改 `FlagMasterOnly`，与 `HSCAN` 一致 | 读副本测试改为 primary=3/replica=1，并断言 `IsMasterOnly()` |

说明：`ActionMigrating` 复检失败时 `models` 无持久化"失败"状态，槽位停留在 `ActionMigrating` 且不发出迁移命令；`make gotest` 在沙箱因禁止绑定 loopback 无法整套通过，各包测试已分别运行。

## P3 文档（文档提交）

- 新增 `doc/valkey_codis_server_zh.md`（当前引擎的行为/运维文档：配置面、slot 模型、tag 索引、25 条命令真实签名、同步/异步迁移语义、ACL、RDB HTTP 导出、IO 线程钉定、与 Redis 8 的差异清单、运维提示、已知限制），`doc/README.md` 索引切换并把 `redis8_codis_server_zh.md` 标为切换期基线；后者仅加一行表头注记。
- `AGENTS.md`：内嵌引擎改为 Valkey 9.2.1（`extern/valkey-9.2.1/`），构建增加 `python3` 要求，Redis 8 树与 `make codis-server-redis8` 标注为 Linux 验收前保留的 legacy 基线。
- `doc/unsupported_cmds.md`（14 条新命令已支持、`MSETEX` 显式拒绝、`HGETDEL`/`DELEX` 仍不支持）、`tutorial_zh/en.md`（产物名）、`capability_boundaries_zh.md`（Valkey 9.2.1；P3 当时只写 macOS 预检，ENV-03 后已更新为 Linux 真机结果；列出已知缺口）、`build_and_release_zh.md`（工具链含 python3、两个构建目标、默认 gate）、`architecture_zh.md`（代码地图指向 Valkey 树与 Codis 源文件）、`doc/validation/README.md`（Valkey 引擎行：P3 当时为 macOS 预检、A0–A8 待登记，ENV-03 后已回填真机结果）、`codis_acl_zh.md`（配置文件名一行）。
- 顺带按契约 §7 从 proxy stream 表删除 `XCFGSET`、`XIDMPRECORD`（Valkey 9.2.1 无此命令；`XACKDEL`/`XDELEX` 仍存在，保留）。
- 文档与代码的差异以代码为准并已标注：standalone 守卫实际覆盖 22/25（`SLOTSHASHKEY`、`SLOTSRESTORE`、`SLOTSMGRT-EXEC-WRAPPER` 不报 `codis mode is disabled`）；`PHSCAN`/`PHPATHSCAN` 为 `FlagMasterOnly`。

## 验收表状态

| 编号 | 状态 | 说明 |
|---|---|---|
| A0 | **Linux 通过（ENV-03）** | Linux 原生 `make build-all`（`Valkey server v=9.2.1 malloc=jemalloc-5.3.0`、工作树零污染）、`valkey-a0-config-and-guards` 通过（6 项默认值、immutable 拒绝、`CONFIG REWRITE` 重启重载、3 项互斥守卫） |
| A1 | **Linux 通过（ENV-03）** | `valkey-a1-slot-hash-and-tagindex`（1000-key 对拍 `mismatches=0`、DB 15、`SWAPDB`/`RELOAD`/`FLUSHDB ASYNC`）与 `valkey-a1-replication-swapdb`（`repl-diskless-load swapdb` 全量同步后 `OK keys=700 tagged=600`）全过 |
| A2 | **Linux 通过（ENV-03）** | `valkey-a2-sync-migration-wrapper`（同步迁移全家族、目标 AUTH/SELECT 失败保源、wrapper -1/0/2）与 `e2e-local` sync 路径通过 |
| A3 | **Linux 通过（ENV-03）** | `valkey-a3-async-migration-fence`（全家族、`-DUMP`、key-aware 围栏 `1/1/2`、目标 `SIGKILL` 中断保源 60/60）与 `cluster` 32-slot 带负载迁移全绿；修复 `slots_async.c` 传播队列刷新后 0 崩溃 |
| A4 | **Linux 通过（ENV-03）** | `valkey-a4-slotsrestore-types-ttl`（7 种对象含 HFE/`btree` zset/Path Hash、重复 key 覆盖、损坏 payload 报错存活、AOF 重放前后 `PEXPIRETIME` 差值为 0）通过 |
| A5 | **Linux 通过（ENV-03）** | `valkey-a5-mixed-rdb-export-parse`（`VALKEY081`、1.57MB sha256 一致、`valkey-check-rdb`、限速 `0.007s→2.026s`、混合 v81 样本 `objects_read=14`）与 `rdb/run_rdb_analysis.py` 7/7 通过 |
| A6 | **Linux 部分通过（ENV-03）** | `valkey-a6-iothreads-coexistence`：`io-threads 4`、`io_threads_active=1` 下并发 HTTP 导出 + RESP 读写 + 400 key 异步迁移 + PubSub 收发 0 错、`SLOTSCHECK` OK；30 分钟长稳压测本轮按要求跳过 |
| A7 | **Linux 通过（ENV-03）** | `valkey-a7-proxy-valkey-commands`（14 条新命令路由与 slot 迁移回读、`MSETEX` 拒绝）通过；真机补充 `HELLO` 拒绝防止新版 SDK 污染 RESP2 后端连接；`ForwardSync`/`ForwardSemiAsync` 单测断言仍待补 |
| A8 | **Linux 通过（功能，ENV-03）** | `valkey-a8-node-admission`（裸 Valkey 准入拒绝、`valkey_version=9.2.1`）与全量套件 `cluster`/`proxy`/`acl`/`qps`/`pitr`(`valkey-check-aof`)/`rdb`/`migration`(scan/rdb/sync)/`ha` + FE 远端直连全绿；shake sentinel/cluster 读取器、`PreferReplica`、diskless EOF 帧未验证 |
| A9 | 进行中 | 文档索引与 Linux 验收记录 [valkey9_codis_server_zh.md](validation/valkey9_codis_server_zh.md) 已落盘；删除 `extern/redis-8.6.3/` 遗留树待负责人确认后执行 |
| A0–A8 真机 | **功能与集成已登记（ENV-03）** | 详见 [valkey9_codis_server_zh.md](validation/valkey9_codis_server_zh.md)；A6 30 分钟长稳压测、性能基线、`linux/arm64` 与多机跨网段待后续专项窗口 |
