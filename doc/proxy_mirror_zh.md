# Codis Proxy 命令镜像（Mirror）使用手册

> 本文是**运维使用手册**：怎么配、怎么观测、什么时候不能用。设计推导、Envoy 对照与分期规划见 [proxy_mirror_design_zh.md](proxy_mirror_design_zh.md)；能力边界见 [capability_boundaries_zh.md](capability_boundaries_zh.md) 的"命令镜像（Mirror）"一节。
>
> **实现状态**：一期（`proxy.toml` 静态配置）已实现并通过 `go test -race ./pkg/proxy` 与 **Linux 真机功能/故障隔离/ACL 联动验证**（2026-12-04，ENV-03，详见 [validation/proxy_mirror_zh.md](validation/proxy_mirror_zh.md)；主路径延迟对比压测待后续性能窗口）。二期（dashboard/coordinator/FE 动态控制）未实现。

## 1. 这是什么

命令镜像把**已经真正转发到后端**的客户端命令，按模式过滤后以 fire-and-forget 方式再投递一份到 `mirror_addr`（另一台 Codis Proxy，或单机 Valkey/Redis）。它用于影子流量、双写预热、迁移演练。

**它不是复制**：没有全量快照、没有 ACK、没有断点续传、不保证主库与镜像端最终一致，每条命令**至多投递一次**。镜像端不可达、慢、返回 RESP error、队列满、断连重连，都**不会改变客户端响应，也不会阻塞客户端 session**。

## 2. 配置

全部在 `proxy.toml`（`make codis-proxy` 会用 `DefaultConfig` 重新生成 `config/proxy.toml`，不要手改生成文件）。改动需**重启 proxy** 生效；一期没有 dashboard 动态开关。

```toml
mirror_enabled = false              # 默认关闭
mirror_addr = ""                    # host:port；另一台 Codis Proxy 或单机 Valkey/Redis
mirror_username = ""                # 可选；非空则必须同时给 mirror_password
mirror_password = ""                # 可选；username 为空时发单参数 AUTH
mirror_mode = "write"               # "write" | "all"
mirror_trigger = "success"          # "success"（默认）| "dispatch"
mirror_queue_size = 1024            # 每 DB 队列条数上限，[1, 65536]
mirror_queue_max_bytes = "64mb"     # 进程级全局字节上限（所有 DB 队列共享）
mirror_max_pipeline = 4096          # 每条镜像连接的最大在途命令数，[1, 65536]
mirror_dial_timeout = "2s"
mirror_io_timeout = "5s"            # 镜像连接读写 deadline
mirror_ping_period = "5s"           # 空闲 PING 保活，0 关闭
```

校验规则（`Config.Validate()`）：枚举与范围**即使 `mirror_enabled = false` 也会校验**，避免关闭态潜伏脏配置；只有"必须给出 `mirror_addr`"这一条依赖 `mirror_enabled`。`mirror_username` 非空而 `mirror_password` 为空会被拒绝。`mirror_password` 带 `json:"-"` 并在 `Redacted()` 中脱敏，**不会进入 coordinator**。

### 2.1 `mirror_trigger`

| 值 | 何时投递 | 适用 |
| --- | --- | --- |
| `success`（默认） | 主库返回**非 error** 响应、且已写回客户端之后 | 生产双写/预热：客户端零延迟增量；主库 `NOPERM`/`WRONGTYPE`/`OOM` 拒绝的命令不会被镜像 |
| `dispatch` | 命令转发到主库成功后立即投递（Envoy 语义） | 只读影子压测、需要严格到达序 |

**开启 `codis_acl_enabled` 时必须用 `success`**：`dispatch` 下主库因 `NOPERM` 拒绝的写请求仍可能以镜像连接账号在目标端执行（越权写）。proxy 在这种组合下启动时会打一条 `Warnf`。

### 2.2 `mirror_mode` 与过滤

- `write`（默认）：只镜像 `!OpFlag.IsReadOnly()`，覆盖已知写命令与未知命令（`FlagMayWrite`）。
- `all`：镜像全部已路由命令。
- 两种模式都叠加显式 denylist：`QUIT` `AUTH` `ACL` `SELECT` `CLIENT` `CLUSTER` `PING` `INFO` `ECHO` `COMMAND` `ROLE` `PUBSUB` `SLOTSMAPPING` `SLOTSINFO` `SLOTSSCAN` `SLOTSHASHKEY` `SLOTSRESTORE` `PFDEBUG` `PFSELFTEST` `BLMOVE` `BLMPOP` `BZPOPMIN` `BZPOPMAX` `BZMPOP` `WAIT` `WAITAOF`。
- **本地拒绝或本地应答的命令绝不镜像**：错参（`MSET k1`、0 参 `DEL`）、带 `BLOCK` 的 Stream 读、未就绪 slot、`SELECT`、`SLOTSMAPPING`、hot key cache 命中的 `GET`/`MGET`。
- 多 key 命令（`MSET`/`DEL`/`MGET`/`EXISTS`）按**原始 argv 镜像一次**，不按 slot 拆片。

### 2.3 多 DB 与连接

每个 DB 一条独立流水线连接，连接建立时执行 `AUTH`（配置了才发）+ `SELECT <db>`（仅 `db > 0`），只使用 RESP2（不发 `HELLO`）。DB 绑定用户（ACL `ForcedDB`）的 `r.Database` 与主路径一致，因此镜像落在正确的 DB。

## 3. 观测

`/api/proxy/stats`、`/proxy/stats` 在镜像"可见"（已开启，或曾有 `commands`/`dropped`/`lost`/`connect_errors`）时输出 `mirror` 块；未开启且无历史活动时 JSON 形状不变。

```json
"mirror": {
  "enabled": true, "addr": "10.0.0.9:6379", "mode": "write", "trigger": "success",
  "queued": 0, "queued_bytes": 0, "inflight": 12,
  "commands": 123456, "written": 123450, "replies": 123438,
  "redis_errors": 3, "dropped": 6, "lost": 0,
  "connect_errors": 1, "reconnects": 1,
  "last_error": "dial tcp 10.0.0.9:6379: connection refused",
  "last_error_at": "2026-12-03T22:10:05+08:00",
  "conns": [{"db": 0, "state": "connected", "queued": 0, "inflight": 12}],
  "cmd": [{"opstr": "SET", "calls": 1000}]
}
```

口径：

- `commands` = `written` + 当前 `queued` + 断连/关闭排空丢弃（入队阶段就被拒绝的 `dropped` 不计入 `commands`）；`written` = `replies` + 当前 `inflight` + `lost`。
- `dropped`：超预算、队列满、关闭或长时断连排空；`lost`：连接异常时仍在途未应答的命令。
- `cmd` **只在请求带 `StatsCmds` 位时输出**（按 `opstr` 排序），1s 周期的 metrics 上报不含；per-op 槽位上限 256，超出归并到 `"<OTHER>"`。
- `last_error` 截断到 256 字节并带 RFC3339 时间戳，绝不记录密码。
- `PUT /api/proxy/stats/reset/{xauth}`（`Proxy.ResetStats()`）会清零累计计数与 `cmd`，但保留 `queued`/`queued_bytes`/`inflight` 与连接状态。
- InfluxDB / StatsD 在 `mirror` 可见时额外上报 `mirror_commands`、`mirror_written`、`mirror_replies`、`mirror_redis_errors`、`mirror_dropped`、`mirror_lost`、`mirror_connect_errors`、`mirror_reconnects`、`mirror_queued`、`mirror_queued_bytes`、`mirror_inflight`。

排障提示：

- 客户端无感但 `dropped` 增长 → 镜像端慢或不可达，检查 `mirror_queue_size` / `mirror_queue_max_bytes` 与目标容量。
- `connect_errors` 持续增长且 `dropped` 跟着涨 → 目标不可达；连续建连失败 ≥ 3 次后队列会被主动排空，**恢复后不会重放旧命令**。
- 目标"接受连接后立刻断开"或黑洞（接受字节但永不应答）时，该轮连接**一次应答都没有**，同样按失败计入退避与陈旧队列排空（不计入 `connect_errors`，`last_error` 保留底层真实错误如 read timeout / connection reset）。
- `mirror_ping_period = 0` 时空闲连接不会被探测：目标静默死亡要等到下一条命令才会被发现（写入后读超时或 EOF）。需要快速发现请保留默认的 `5s`。
- `redis_errors` 增长 → 镜像端拒绝了命令（常见：`EVALSHA` 的 `NOSCRIPT`、目标为 Redis Cluster 时的 `CROSSSLOT`）。

## 4. 使用禁忌

1. **禁止 A ↔ B 双向互配镜像**：单条写命令会在两集群间无限循环放大直到队列打满。proxy 启动时会拒绝 `mirror_addr` 指向自身地址；`fillSlot` 发现后端地址等于 `mirror_addr` 时打一次告警。
2. **非确定性命令天然漂移**：`XADD stream * ...`（自动 ID）、`SPOP`、脚本内的 `TIME`/随机数，两边结果必然不同；带具体 ID 的后续 `XACK`/`XDEL`/`XCLAIM` 在镜像端会失效或误操作。
3. **相对 TTL 会偏晚**：`EXPIRE`/`PEXPIRE`/`SET ... EX` 在积压或重连窗口内，镜像端过期时间晚于主库。
4. **`EVALSHA` 需要目标端预加载脚本**：proxy 拒绝 `SCRIPT LOAD`，未预加载时镜像端返回 `NOSCRIPT`（计入 `redis_errors`）。
5. **不要与 RedisShake 同目标混跑**：非幂等命令（`INCR`/`APPEND`/`LPUSH`/`ZINCRBY`）会被重放两次。迁移演练只适合幂等为主的负载，或采用"先 mirror 预热、再停 mirror 用 shake 全量覆盖"的明确步骤。
6. **跨 proxy 无序**：两台 proxy 并发写同一 key 时，主库与镜像端的落盘顺序可能相反并永久分歧。
7. **容量与明文**：镜像端需承接全部写流量（`all` 模式为全部读写流量）；一期不支持 TLS，跨网段依赖内网隔离或外部隧道。
8. **配置一致性**：一期是静态配置，同一集群内多台 proxy 必须由配置管理统一同步，单台漏配会造成镜像流量缺口。

## 5. 上线步骤建议

1. 目标端就绪（独立实例或另一套 Codis 集群的 proxy 地址），确认容量与网络可达。
2. 灰度：先在一台 proxy 上开 `mirror_enabled = true`、`mirror_mode = "write"`、`mirror_trigger = "success"`，重启。
3. 观察 `mirror` 统计：`dropped`/`lost`/`redis_errors` 为 0 或可解释，`commands` 与主库写量同量级；同时确认客户端 P99 无变化。
4. 全量推开后定期巡检；需要止血时把 `mirror_enabled` 改回 `false` 并滚动重启（一期不支持不停服开关）。

## 6. 验证状态

- 本地（macOS）：`go test -race ./pkg/proxy` 通过，覆盖 `mirror_test.go`（传输层：过滤、双预算、背压、断连排空、重连顺序、防死锁、统计与 `ResetStats`）与 `mirror_session_test.go`（接线层：本地拒绝不镜像、两种触发时机、多 key 单条镜像、多 DB 路由、hot key cache 命中不镜像、配置校验与脱敏、自回环拒绝）。
- **Linux 真机（2026-12-04，ENV-03）：功能、故障隔离与 ACL 联动已通过**（`scripts/validation/mirror/run_mirror.py` 6/6 全过，详见 [validation/proxy_mirror_zh.md](validation/proxy_mirror_zh.md)）。主路径 P50/P99 延迟对比压测本轮按要求跳过，待后续性能专项窗口补测。

## 7. 真机验证脚本

- **脚本路径**：`scripts/validation/mirror/run_mirror.py`（依赖官方 Python Redis SDK：`pip3 install -r scripts/validation/requirements.txt`）。
- **执行命令**：
  ```bash
  python3 scripts/validation/mirror/run_mirror.py --cluster <cluster.json>
  ```
- **覆盖 case（6 项，不含主路径延迟压测）**：
  1. `mirror-precheck`：未开启时 `/proxy/stats` 不输出 `mirror` 块；`mirror_addr == proxy_addr` 自回环启动拒绝；启用后 `/proxy` 配置响应不泄露 `mirror_password`。
  2. `mirror-baseline-write`：`mode=write` + `trigger=success` + `mirror_password` + DB 0/DB 2 多类型写入（含 Valkey `PHSET`/`INCREX`）与 `GET` 混跑，校验 `DBSIZE` 增量与值一致、`dropped == 0 && lost == 0`、`GET` 不镜像、`PUT /api/proxy/stats/reset/{xauth}` 清零累计计数。
  3. `mirror-filter-and-trigger`：本地错参/denylist 绝不镜像；`WRONGTYPE` 在 `trigger=success` 不镜像、在 `trigger=dispatch` 镜像且 `redis_errors > 0`；`mode=all` 下未缓存 `GET` 镜像、命中 `hot_key_cache` 的 `GET` 不镜像。
  4. `mirror-fault-kill-recover`：`SIGKILL` 镜像 Valkey 时客户端 0 失败、`connect_errors >= 3` 后排空陈旧队列、重启空镜像后 `reconnects >= 1` 且旧写入不重放、新写入恢复镜像。
  5. `mirror-fault-stop-backpressure`：`SIGSTOP` 冻结镜像 + 小队列触发 `dropped > 0` 与 `mirror_io_timeout`、客户端 0 失败、`SIGCONT` 后恢复。
  6. `mirror-acl-linkage`：`codis_acl_enabled=true` + `trigger=success` 下只读用户 `NOPERM` 不镜像（镜像端 `DBSIZE == 0`），`ForcedDB` 用户写流量落到绑定 DB。
