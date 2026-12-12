# Codis Proxy 命令镜像（Mirror）使用手册

> 本文是**运维使用手册**：怎么配、怎么观测、什么时候不能用。设计推导、Envoy 对照与分期规划见 [proxy_mirror_design_zh.md](proxy_mirror_design_zh.md)；能力边界见 [capability_boundaries_zh.md](capability_boundaries_zh.md) 的"命令镜像（Mirror）"一节。
>
> **实现状态**：一期使用 `proxy.toml` 静态配置。原一期版本已通过 **Linux 真机功能/故障隔离/ACL 联动验证**（2026-12-04，ENV-03，详见 [validation/proxy_mirror_zh.md](validation/proxy_mirror_zh.md)；主路径延迟对比压测待后续性能窗口）。二期（dashboard/coordinator/FE 动态控制）未实现。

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

枚举和范围在关闭镜像时也会校验。启用镜像需要有效目标地址，同时启用 Codis ACL 时必须使用 `success`。`mirror_username` 需要配套密码，密码只保存在本地配置中。

### 2.1 `mirror_trigger`

| 值 | 何时投递 | 适用 |
| --- | --- | --- |
| `success`（默认） | Proxy 按 session 请求顺序处理到主端非错误响应时投递，多 key 命令先合并结果 | 预热。跳过主端错误。随后客户端写出失败也可能已经投递 |
| `dispatch` | 完成主端转发后投递 | 未开启 Codis ACL 的影子压测，目标可能执行主端随后拒绝的命令 |

同时开启镜像和 `codis_acl_enabled` 时，`dispatch` 会导致启动校验失败。升级此类实例前请先将 `mirror_trigger` 改为 `success`。

### 2.2 `mirror_mode` 与过滤

- `write`（默认）：只镜像 `!OpFlag.IsReadOnly()`，覆盖已知写命令与未知命令（`FlagMayWrite`）。
- `all`：镜像全部已路由命令。
- 两种模式都叠加显式 denylist：`QUIT` `AUTH` `ACL` `SELECT` `RESET` `SSUBSCRIBE` `SUNSUBSCRIBE` `CLIENT` `CLUSTER` `PING` `INFO` `ECHO` `COMMAND` `ROLE` `PUBSUB` `SLOTSMAPPING` `SLOTSINFO` `SLOTSSCAN` `SLOTSHASHKEY` `SLOTSRESTORE` `PFDEBUG` `PFSELFTEST` `BLMOVE` `BLMPOP` `BZPOPMIN` `BZPOPMAX` `BZMPOP` `WAIT` `WAITAOF`。
- **本地拒绝或本地应答的命令绝不镜像**：错参（`MSET k1`、0 参 `DEL`）、带 `BLOCK` 的 Stream 读、未就绪 slot、`SELECT`、`SLOTSMAPPING`、hot key cache 命中的 `GET`/`MGET`。
- 多 key 命令（`MSET`/`DEL`/`MGET`/`EXISTS`）按**原始 argv 镜像一次**，不按 slot 拆片。
- `write` 模式下，原本符合 raw 直通条件的只读请求保留直通路径。

### 2.3 多 DB 与连接

每个源 DB 使用独立的 RESP2 连接。配置密码时先执行 `AUTH`，非零 DB 再执行 `SELECT`。**所有认证连接（含 DB 0）都执行 `CLIENT INFO` 核实实际 DB**。目标需支持并授权 `+client|info`，多 DB 镜像请使用未绑定 DB 的账号。检测到 DB 不匹配、子命令不受支持或权限不足时，该连接握手失败，业务写入不会发出。目标也是 Codis 时，先升级目标 Proxy。

验收时通过源 Proxy 在两个 DB 对同名测试 key 写入不同值，再分别连接目标 DB 读取并核对。源端使用绑定账号时，镜像遵循该账号的实际 DB。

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

- `commands` 统计成功入队。`written` 在取得在途名额并开始不可重试的写出尝试时增加，包含最终写失败的尝试。未跨统计重置且请求已静止时，`written = replies + lost`。活动期间各字段分别采样，重置前发出的请求可以在重置后完成。
- `dropped` 包括满队列、超字节预算、长故障期间拒绝入队，以及断连或关闭时排空的条目。`lost` 表示已经开始写出但未收到回复，目标是否执行未知。
- `cmd` **只在请求带 `StatsCmds` 位时输出**（按 `opstr` 排序），1s 周期的 metrics 上报不含；per-op 槽位上限 256，超出归并到 `"<OTHER>"`。
- `last_error` 截断到 256 字节并带 RFC3339 时间戳，绝不记录密码。
- `PUT /api/proxy/stats/reset/{xauth}`（`Proxy.ResetStats()`）会清零累计计数与 `cmd`，但保留 `queued`/`queued_bytes`/`inflight` 与连接状态。
- InfluxDB / StatsD 在 `mirror` 可见时额外上报 `mirror_commands`、`mirror_written`、`mirror_replies`、`mirror_redis_errors`、`mirror_dropped`、`mirror_lost`、`mirror_connect_errors`、`mirror_reconnects`、`mirror_queued`、`mirror_queued_bytes`、`mirror_inflight`。

排障提示：

- 客户端无感但 `dropped` 增长 → 镜像端慢或不可达，检查 `mirror_queue_size` / `mirror_queue_max_bytes` 与目标容量。
- 连续三轮拨号、握手失败或连接中断且没有业务应答时，该 DB 排空旧队列并拒绝新镜像。重连握手和恢复探测 `PING` 均成功后重新接收新命令。镜像账号需要 `+ping`。
- 握手和空闲保活不重置业务失败计数。拨号和握手（含恢复探测）失败计入 `connect_errors`，已建立连接后的 I/O 异常可查看 `last_error` 和 `lost`。
- `mirror_ping_period = 0` 时空闲连接不会被探测：目标静默死亡要等到下一条命令才会被发现（写入后读超时或 EOF）。需要快速发现请保留默认的 `5s`。
- `redis_errors` 增长 → 镜像端拒绝了命令（常见：`EVALSHA` 的 `NOSCRIPT`、目标为 Redis Cluster 时的 `CROSSSLOT`）。

## 4. 使用禁忌

1. **目标必须属于独立集群。** 启动时检查监听地址、主机别名与通配监听。工作连接在发送凭据前核对实际 TCP 对端与源 Proxy、主库、迁移源及副本地址，源连接仍在使用的旧 IP 也受保护。确认冲突会立即排空并暂停该 DB 的镜像。拓扑变化会关闭可能冲突的连接并重新核对，主路由照常工作。运维仍需避免 A ↔ B 双向配置，以及负载均衡器或 NAT 间接指回源集群。
2. **非确定性命令天然漂移**：`XADD stream * ...`（自动 ID）、`SPOP`、脚本内的 `TIME`/随机数，两边结果必然不同；带具体 ID 的后续 `XACK`/`XDEL`/`XCLAIM` 在镜像端会失效或误操作。
3. **相对 TTL 会偏晚**：`EXPIRE`/`PEXPIRE`/`SET ... EX` 在积压或重连窗口内，镜像端过期时间晚于主库。
4. **`EVALSHA` 需要目标端预加载脚本**：proxy 拒绝 `SCRIPT LOAD`，未预加载时镜像端返回 `NOSCRIPT`（计入 `redis_errors`）。
5. **不要与 RedisShake 同目标混跑**：非幂等命令（`INCR`/`APPEND`/`LPUSH`/`ZINCRBY`）会被重放两次。迁移演练只适合幂等为主的负载，或采用"先 mirror 预热、再停 mirror 用 shake 全量覆盖"的明确步骤。
6. **顺序保证限于每个 DB 的镜像入队顺序。** 同一 Proxy 内多个客户端并发写同一 key，或多个 Proxy 并发写入时，源端和目标端的执行顺序都可能不同。条件写在数据基线不同的两端也可能产生不同结果。
7. **容量与明文**：镜像端需承接全部写流量（`all` 模式为全部读写流量）。回复按帧流式消费。字节预算覆盖排队及编码中的请求载荷，进程还需要连接缓冲和 Go 对象内存。一期不支持 TLS，跨网段依赖内网隔离或外部隧道。
8. **配置一致性**：一期是静态配置，同一集群内多台 proxy 必须由配置管理统一同步，单台漏配会造成镜像流量缺口。

## 5. 上线步骤建议

1. 目标端就绪（独立实例或另一套 Codis 集群的 proxy 地址），确认容量与网络可达。
2. 灰度：先在一台 proxy 上开 `mirror_enabled = true`、`mirror_mode = "write"`、`mirror_trigger = "success"`，重启。
3. 观察 `mirror` 统计：`dropped`/`lost`/`redis_errors` 为 0 或可解释，`commands` 与主库写量同量级；同时确认客户端 P99 无变化。
4. 全量推开后定期巡检；需要止血时把 `mirror_enabled` 改回 `false` 并滚动重启（一期不支持不停服开关）。

## 6. 验证状态

当前修订的本地回归覆盖队列满载零分配、在途名额与清零、无业务进展的重连、客户端回写阻塞、保护地址变化、Proxy 目标的 DB 核验，以及大响应流式读取。

macOS/arm64 的实际链路测试使用两台本地 Proxy 进程和两个独立的 Valkey 9.2.1 实例。通过源 Proxy 在 DB 0 和 DB 2 写入同名 key，随后从目标 Valkey 的两个库分别读回预期值。两次业务写均收到镜像回复，`dropped`、`lost`、`redis_errors` 均为 0。

同机 GET 对照使用 4,096 个已填充的 32 B 值、16 条连接、pipeline 8。关闭镜像与开启 `write` 镜像各预热 10 万次，交替测量，各取四轮、每轮 100 万次请求的中位数。关闭时为 59.31 万请求/秒、P99 0.287 ms，开启时为 58.67 万请求/秒、P99 0.295 ms。GET 未产生镜像投递。写密集负载及 Linux 生产容量需单独测量。

- 本地（macOS）：`go test -race ./pkg/proxy` 通过，覆盖 `mirror_test.go`（传输层：过滤、双预算、背压、断连排空、重连顺序、防死锁、统计与 `ResetStats`）与 `mirror_session_test.go`（接线层：本地拒绝不镜像、两种触发时机、多 key 单条镜像、多 DB 路由、hot key cache 命中不镜像、配置校验与脱敏、自回环拒绝）。
- **Linux 真机（2026-12-04，ENV-03）：功能、故障隔离与 ACL 联动已通过**（`scripts/validation/mirror/run_mirror.py` 6/6 全过，详见 [validation/proxy_mirror_zh.md](validation/proxy_mirror_zh.md)）。该记录对应原一期版本。本次安全和传输修订的 Linux 真机回归与 P50/P99 对照待补。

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
