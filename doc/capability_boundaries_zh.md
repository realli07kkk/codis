# Codis 能力边界

Codis 的目标是让业务像用单机 Redis 一样使用可扩缩容的 Redis 集群：客户端只连 proxy，分片、迁移和高可用动作都收在服务侧。代价是每项能力都有明确范围——本文按能力域列出“支持什么”和“明确不做什么”，用于判断一个诉求该由 Codis 承担，还是应落到 Redis Server、外部监控或部署层。

## 分片与路由

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| 分片 | 固定 1024 slot，key 取第一个 `{...}` 作 hash tag 后按 CRC32 落到 slot | 不是 Redis Cluster：没有 cluster bus、gossip、`MOVED`/`ASK`、cluster failover；1024 与 16384 是两套独立 slot 空间 |
| 拓扑变更 | 经 dashboard/topom 增删 Codis Server、迁移 slot、重新均衡容量 | 直接访问 coordinator 的运维入口仅用于元数据导出、导入和锁恢复等场景，见 [架构总览](architecture_zh.md)；拓扑锁是持久锁，异常退出后需按 `--show-lock` 观察到的 revision 人工解锁 |
| 数据归属 | proxy 按 slot 转发，不在业务路径持久化数据；控制面元数据（拓扑、目标配置、拓扑锁、proxy 在线记录）存于外部 etcd 3.7.x，业务键存于 codis-server | 后端容量、持久化和资源隔离仍由 Redis 自身承担，Codis 不代为规划 |
| Coordinator 能力域 | 只支持外部部署的 etcd 3.7.x（`--etcd` / `--etcd-config`，可带 username/password 与 mTLS）；保存 `/codis3/{product}` 元数据、持久拓扑锁与 `/codis3/{product}/online-proxies/{token}` 在线记录 | 不支持 ZooKeeper、Consul、filesystem 等旧后端（最后支持基线 `c635ade0424a1448fb251f32b88d64ca7cf9a555`）；不做双写或回退开关，不做旧后端到 etcd 的存量元数据迁移，不提供 Jodis 注册协议，不把 etcd 当作 service registry 或健康检查来源 |

## 集群内 slot 迁移

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| Valkey 9.2 ↔ Valkey 9.2 | `SLOTSMGRTSLOT`/`SLOTSMGRTONE`/`SLOTSMGRTTAGSLOT`/`SLOTSMGRTTAGONE`、`-ASYNC` 系列，以及 `SLOTSRESTORE`/`SLOTSRESTORE-ASYNC` fragment restore | 同步与异步协议只在同一大版本内互通，不能跨版本假设可用 |
| 跨大版本 | 不提供兼容性承诺 | 只保证 Valkey 9.2 ↔ Valkey 9.2；不做与 Redis 8 的 fragment / RDB / DUMP 兼容（RDB v81 `VALKEY` 与 v13 `REDIS` 互拒），也不要依赖旧版本二进制或数据文件回滚 |

## 跨集群数据迁移

| 能力 | 支持 | 限制 |
| --- | --- | --- |
| 数据迁移控制台 | FE / Dashboard API 创建迁移任务，`codis-shake` 直连 standalone、Redis Cluster 或 Codis 静态分片，支持 `sync`、`scan` 和 `rdb` | Codis 拓扑采用创建时的快照。任务中断后需重新创建，目标数据校验和客户端切换由运维完成。详见 [数据迁移控制台](data_migration_zh.md) |

## ACL 与认证

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| 统一 ACL 管理 | 默认关闭的 `codis_acl_enabled`：dashboard/topom 提交后端 Valkey ACL 用户、password hashes 与 rules，并按 revision 下发 proxy snapshot；客户端可用 `AUTH [username] password` 与 `ACL WHOAMI` | 只面向 Valkey 9.2 backend；不实现完整 Valkey Cluster ACL、RESP3/`HELLO` parity、Pub/Sub channel ACL、模块 key-spec 语义、跨 dashboard 原子事务或跨 proxy 强一致瞬时切换 |
| 客户端权限 | 普通命令走 user-bound backend connection，返回前对原始命令做 ACL 校验 | 普通客户端不能通过 proxy 执行 ACL 管理命令 |
| db 绑定 | ACL 用户可绑定固定 db，认证后 proxy 强制该 session 路由到绑定 db，优先级高于 `SELECT` | 只是 proxy 路由属性，不渲染进 `ACL SETUSER`、不放大权限；`default` 用户只能绑一个 db，同一用户无法按密码分流到不同 db |
| 凭据 | 明文 `new_password` 只作为提交时的短期输入 | 不写 coordinator、stats、API 响应或 FE 视图；backend service 密码与 session 密码仍属运行期凭据，需按配置与进程内存风险管理 |

## QPS 限流

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| proxy QPS limit | 默认关闭；dashboard/FE 读写 `proxy_qps_limit`，topom 写 coordinator 并下发 online proxy，proxy reinit 时重放；超限返回 `ERR proxy qps limit exceeded` 且不访问后端 Redis | 只表示单个 proxy 进程内所有 session 共享的普通请求上限，不是全局分布式限流 |
| 粒度 | 进程内 token bucket，默认 0 表示不限制 | 无 per-client、per-IP、per-user、per-command、per-DB、per-slot、per-key 或 per-backend group 粒度；token 状态不写 coordinator |
| 例外 | `AUTH` 与 `QUIT` 不被限流阻断 | 普通客户端不能通过 Redis 协议 `CONFIG` 管理该能力 |

## 防暴力破解

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| session_auth guard | 默认关闭。按来源 IP 统计单密码或 Codis ACL 的错误 `AUTH`，达到阈值后暂时拒绝该 IP 的认证请求 | 锁定在单 proxy 上生效。已有认证身份可继续使用，ACL 模式下锁定期间的重新 `AUTH` 会被拒绝 |
| 状态 | 进程内计数 | 不持久化到 coordinator、不跨 proxy 同步；不提供 dashboard 管理页、手动解锁 API、allowlist/denylist/CIDR 或 ACL username 维度 |
| 部署前提 | 同一 IP 下的客户端共享同一失败计数 | 不解析 Proxy Protocol 或 `X-Forwarded-For`；NAT、四层代理场景下多个真实客户端可能共用一个锁定维度 |

## 协议兼容

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| 普通 Redis 命令 | 常用命令按 key 所在 slot 路由，普通客户端无需改造 | 不保证支持所有 Redis 命令，边界以 [unsupported_cmds.md](unsupported_cmds.md) 和 proxy 命令处理逻辑为准 |
| `CLUSTER NODES` | 默认关闭；`cluster_nodes_compat = "self"` 只返回当前 proxy，`"all"` 从 etcd 的 `/codis3/{product}/online-proxies` 轮询已注册在线 proxy（需 `etcd_register_online = true`）并均分逻辑 slot `0-16383` | 只服务 cluster-mode SDK bootstrap；不实现真实 Redis Cluster 路由、重定向、failover 或 bus；不是 Jodis 协议，也不做 proxy 间探活；`CLUSTER SLOTS`、`CLUSTER INFO`、`CLUSTER KEYSLOT`、`CLUSTER SHARDS` 仍不支持；`0-16383` 不改变 1024 slot 的真实路由 |
| `CLIENT` 命令族 | 只支持 `CLIENT LIST`，返回当前 proxy 实例的活动客户端连接快照 | 不聚合多个 proxy、不下探后端 server、不承诺 Valkey 9.2 全字段；其余 `CLIENT` 子命令不支持 |
| Stream | 单 key Stream 命令、`XGROUP`/`XINFO` 容器命令、非阻塞 `XREAD`/`XREADGROUP`（所有 stream key 共享同一 hash tag 或同一个 key） | 不是完整 Stream 支持：`XGROUP HELP`/`XINFO HELP`、带 `BLOCK` 的读、跨 hash tag multi-stream、未知 subcommand 由 proxy 拒绝；不含 Vector Set、Hash field expiration 与 RedisJSON/RedisBloom/RedisTimeSeries/RediSearch 等模块能力 |

## 热 key 缓存

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| Hot key cache | 默认关闭；按 `hot_key_cache_keys` allowlist 缓存 exact string key 的 `GET`/`MGET` bulk value，TTL、条目数与单 value 大小可配 | 只支持 exact key，不支持通配符、prefix 或正则；只缓存 string bulk value，其他类型与命令直通后端 |
| 一致性 | 同一 proxy 写入后本地失效；开启广播后 source proxy 经 dashboard/topom best-effort 通知其他 online proxy 删除 DB+key | 进程内短 TTL 弱一致缓存：广播队列满、管理面不可达、目标 proxy 超时或客户端直连后端写入都只能靠 TTL 收敛；不适合要求跨 proxy 强一致的 key |

## 命令镜像（Mirror）

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| 命令级镜像 | 默认关闭；`mirror_enabled = true` 时把**已真正转发到后端**的命令按 `mirror_mode` 过滤后 fire-and-forget 投递给 `mirror_addr`（另一台 Codis Proxy 或单机 Valkey/Redis），保留原始 argv（多 key 命令不拆片），每个 DB 一条独立流水线连接 | **不是复制**：无全量快照、无 ACK、无断点续传、不保证主/镜像最终一致；至多投递一次（at-most-once） |
| 触发时机 | `mirror_trigger = "success"`（默认）：主库返回非 error 并写回客户端后才镜像，客户端零延迟增量，且主库 `NOPERM`/`WRONGTYPE`/`OOM` 拒绝的命令不会被镜像；`"dispatch"`：转发成功即镜像（Envoy 语义），适合只读/压测影子流量 | `dispatch` 模式在 `codis_acl_enabled = true` 下有越权写风险：主库 `NOPERM` 拒绝的写请求仍可能以镜像连接账号在目标端执行，启用 Codis ACL 时应坚持默认的 `success` |
| 过滤 | `mirror_mode = "write"`（默认）镜像 `!OpFlag.IsReadOnly()`（含未知命令的 `FlagMayWrite`）；`"all"` 镜像全部已路由命令；两模式都叠加显式 denylist（会话/控制、Codis 专属、内部调试与未入 `opTable` 的阻塞命令） | 本地拒绝或本地应答的命令（错参、`XREADGROUP BLOCK`、未就绪 slot、`SELECT`、`SLOTSMAPPING`、hot key cache 命中读）**绝不镜像**；镜像端是原生 Redis Cluster 时不支持多 DB，跨 slot 多 key 命令会得到 `CROSSSLOT` |
| 背压与故障隔离 | 每 DB 队列上限 `mirror_queue_size` + 进程级全局字节预算 `mirror_queue_max_bytes` 双重有界，镜像入队全程非阻塞；镜像端不可达、慢响应、RESP error、队列满、断连重连都不改变客户端响应 | 超预算或队列满时**丢弃**命令（`dropped` / `lost` 可观测）；连续建连失败 ≥ 3 次后主动排空陈旧队列，长时故障恢复后不会重放旧写入 |
| 顺序与一致性 | 单 proxy 内同一 DB 严格 FIFO（单连接流水线） | **跨 proxy 无序**：两台 proxy 并发写同一 key 时主库与镜像端落盘顺序可能相反并永久分歧；`XADD *`、`SPOP`、脚本内 `TIME`/随机数等非确定性命令天然漂移；相对 TTL 在积压窗口内会晚于主库 |
| 运维与安全 | 一期为 `proxy.toml` 静态配置（重启生效），凭据只留在 `proxy.toml`（`json:"-"` + `Redacted()` 脱敏，不入 coordinator）；启动时拒绝 `mirror_addr` 指向自身 | 一期不做 dashboard/coordinator/FE 动态开关、多目标、采样、TLS、Redis Cluster 目标路由；集群内多台 proxy 须由配置管理统一同步，单台漏配会造成镜像流量缺口；禁止 A ↔ B 双向互配镜像；与 RedisShake 同目标混跑会让非幂等命令重放两次 |

## RDB 分析与导出

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| RDB Analysis | dashboard 进程内异步分析 RDB，输出进度、summary、big/hot keys、prefix 与 flamegraph | 只分析已有 RDB 文件；不是在线 keyspace 订阅，不替代 `INFO`/stats，不自动生成 RDB；结果可能含 key 名，只经 dashboard `xauth` API 暴露，dashboard 重启后任务消失；只保留摘要与 top N |
| Remote fetch | dashboard 从当前 product 内 codis-server 的固定 export 拉取已有 `dbfilename` 文件后建分析任务，export auth 取自 dashboard 本地持久化配置 | 只接受当前 product model 中精确匹配的 `server_addr`，不接受任意 URL、path、query 或跨 product server；不支持远端主动上传、tus、Range、断点续传或从 replication stream 抓 RDB |
| RDB HTTP export | codis-server（Valkey 9.2.1）默认关闭；复用监听端口，只接受 `GET /codis/rdb/latest` 与 `X-Codis-RDB-Auth`，只导出 `VALKEY081` 文件头的最新 RDB | 只导出本机当前 `dbfilename` 的已有 RDB，不触发 `SAVE`/`BGSAVE`（需要新快照时由调用方先 `BGSAVE`）、不扫描其他 RDB；不支持客户端指定路径、Range、压缩、加密或独立端口；不替代网络隔离、TLS 与外层访问控制；`codis-rdb-export-enabled` 与 `codis-rdb-export-auth` 需重启生效 |
| 导出限速 | `codis-rdb-export-rate-limit` 可运行期调整，0 表示不限速 | 只限制成功响应 body 的写出，多个 export 连接共享同一预算，不承诺 per-client fairness 或并发连接上限；不影响普通 Redis 命令执行线程模型，也不限制普通 reply |

## PITR 与高可用

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| PITR / 数据闪回 | 默认关闭；对当前 product 内单台 codis-server（Valkey 9.2.1）做 AOF 时间点截断恢复，复用 `aof-timestamp-enabled` 与 `valkey-check-aof --truncate-to-timestamp`，不修改 Valkey C 源码 | 不做跨 group 全局一致性恢复、不做指定 key 子集恢复；不自动开启 AOF 或 `aof-timestamp-enabled`；不做 AOF 保留策略、轮转、备份管理或跨机文件操作；不编排 proxy 只读切换；不在业务协议路径暴露命令；job 不进 coordinator；精度为秒级 |
| PITR 运行前提 | dashboard 可直访目标 server 的 AOF 目录（同机或共享存储），`valkey-check-aof` 可执行，由外部进程管理器拉起 server（dashboard 绝不 fork `valkey-server`） | 不幂等：per-server lock 持续到人工显式 Remove；`SHUTDOWN` 后必须 fresh probe 确认已停才继续；truncate 失败不自动重启（AOF 可能已损坏，down 加告警优于 up 后悄悄出错） |
| HA | `codis-ha` 周期巡检与 promote，降低 proxy 与 Codis Server 故障影响 | 不能替代监控、备份和故障演练 |

## 构建与发布

| 能力 | 支持 | 明确不支持或限制 |
| --- | --- | --- |
| 默认构建 | `make` / `make build-all` 产出当前机器可运行的根 `bin/` 产物；`codis-server` 默认内嵌 Valkey 9.2.1 并启用 `codis-enabled yes`；`make codis-server-redis8` 只作为遗留基线 | 不承诺 Linux 性能基线、fork/RDB、复制、部署包装与最终生产切换结论；不承诺跨大版本 RDB/AOF 兼容；Codis 模式不支持 forkless BGSAVE |
| 平台矩阵 | 发布入口按 `darwin/arm64`、`linux/amd64`、`linux/arm64` 等目标生成独立目录，每个目录是一个平台的完整产物集合 | 不保证在任意 host 上交叉构建任意 target，完整产物仍依赖目标平台环境或配置好的 C/cgo toolchain；不是纯 Go cross build，proxy 与 Codis Server 仍含 C/cgo 边界 |
| 构建边界 | 构建前检查目标平台与必要工具链，条件不满足直接报错 | 不改变运行期协议、proxy 路由、dashboard 行为或 Valkey 数据格式；不负责 CI 发布流水线、release 包上传或生产部署编排 |

## 内嵌引擎与验证状态

| 项 | 现状 |
| --- | --- |
| 引擎 | Valkey 9.2.1（`extern/valkey-9.2.1/`）：`server_name=valkey`、`valkey_version=9.2.1`，`redis_version` 恒为兼容标识 7.2.4，RDB 文件头 `VALKEY081` |
| 验证状态 | **2026-12-04 已在 ENV-03 完成 Linux 真机 A0–A8 功能与集成验证**（详见 [valkey9_codis_server_zh.md](validation/valkey9_codis_server_zh.md) 与 [真机验证索引](validation/README.md)）；A6 30 分钟长稳压测与性能基线按要求延后 |
| 已知缺口 | 异步迁移的 RedisShake 侧 sentinel / cluster 读取器、`PreferReplica` 与 diskless EOF 帧未验证；14 条 Valkey 命令在 proxy 两条迁移路径（`ForwardSync` / `ForwardSemiAsync`）下的断言待补；Codis 模式不支持 forkless BGSAVE；Path Hash 的字段级 RDB 分析推迟到 P4 |
| 遗留基线 | `extern/redis-8.6.3/` 与 `make codis-server-redis8` 只是切换期行为基准；A0–A8 已于 ENV-03 登记完成，是否连同 `config/redis8.conf`、`config/sentinel8.conf` 一起删除待负责人决策 |

## 相关文档

- [architecture_zh.md](architecture_zh.md)：组件职责、状态归属与模块位置。
- [codis_acl_zh.md](codis_acl_zh.md)：统一 ACL、多账号认证与 db 绑定。
- [pitr_flashback_zh.md](pitr_flashback_zh.md)：PITR 状态机与安全边界。
- [proxy_protocol_extensions_zh.md](proxy_protocol_extensions_zh.md)：proxy 的本地命令与协议扩展。
- [proxy_hot_key_cache_zh.md](proxy_hot_key_cache_zh.md)、[proxy_qps_rate_limit_zh.md](proxy_qps_rate_limit_zh.md)、[proxy_session_auth_bruteforce_zh.md](proxy_session_auth_bruteforce_zh.md)：proxy 缓存、限流与防暴破配置。
- [proxy_mirror_zh.md](proxy_mirror_zh.md)：命令镜像（Mirror）的配置、观测与运维须知；设计稿见 [proxy_mirror_design_zh.md](proxy_mirror_design_zh.md)。
- [rdb_analysis_zh.md](rdb_analysis_zh.md)：RDB Analysis 使用方式与边界。
- [valkey_codis_server_zh.md](valkey_codis_server_zh.md)：当前引擎（Valkey 9.2.1 Codis Server）的配置面、slot 模型与迁移命令。
- [redis8_codis_server_zh.md](redis8_codis_server_zh.md)：遗留基线（`make codis-server-redis8` 产出的 Redis 8 Codis Server）；A0–A8 已于 ENV-03 登记，删除时点待负责人决策。
- [build_and_release_zh.md](build_and_release_zh.md)：构建、平台矩阵与发布产物。
- [etcd_3_7_release_notes_zh.md](etcd_3_7_release_notes_zh.md)：新线首个采用 etcd 3.7 的版本说明（版本分界、不兼容变更、未适配项）。
