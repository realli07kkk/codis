# Codis Proxy 命令镜像（Mirror）技术设计方案

> **文档状态**：设计方案已拍板定稿。**一期（`proxy.toml` 静态配置）已实施**：`pkg/proxy/mirror.go` + 接线（`router.go`/`session.go`/`request.go`/`proxy.go`/`metrics.go`）+ `mirror_test.go` / `mirror_session_test.go`，`go test -race ./pkg/proxy` 通过；二期（控制面动态下发）与三期未实施；一期已于 2026-12-04 在 ENV-03 通过 Linux 真机功能、故障隔离与 ACL 联动验证（详见 [validation/proxy_mirror_zh.md](validation/proxy_mirror_zh.md)），主路径延迟对比压测待性能专项窗口。运维使用手册见 [proxy_mirror_zh.md](proxy_mirror_zh.md)。本文基于当前仓库 `pkg/proxy`、`pkg/topom`、`pkg/utils/bufio2` 源码审计，并对照 Envoy Redis Proxy `request_mirror_policy` 实现，对初版提案进行评审与优化后形成。**总体策略**：第一版保持克制、不堆复杂度，核心目标是稳定、无损主路径地将流量转发至**另一台 Codis Proxy** 或 **普通单机 Redis / Valkey**；动态控制、采样、多目标、TLS 等留在后续分期。文中所有代码锚点均对应当前主线仓库；实施落地后已同步更新 [architecture_zh.md](architecture_zh.md)、[capability_boundaries_zh.md](capability_boundaries_zh.md) 与 [validation/README.md](validation/README.md)。
>
> **实施与设计稿的已知偏差**（一期）：
> 1. D5 的"定长数组 `[N]atomic.Pointer[mirrorConn]`"实现为构造时一次性分配的定长 slice（`BackendNumberDatabases` 是配置值，数组长度在编译期未知），语义与无锁 O(1) 寻址不变。
> 2. D5 的"round 退出时 `close(inflight)`"实现为"先 signal 再 drain"：pump 仍可能向 token channel 发送时直接 `close` 会 panic，drain 后的 `lost` 计数口径与设计稿等价。
> 3. D1 的"转发成功后标记 `r.mirrorEligible`"实现为 router 在 `dispatch*` 成功路径上写 `Request.mirrorRouted`（session goroutine 独占），`handleRequest` 据此挂钩；不读取 `r.Resp`（后端 reader 会并发写它，`-race` 下是真实竞态）。
> 4. D5 的握手明确拆成两条独立命令：`AUTH [user] pass` 与 `SELECT <db>` 各发一次（合并成一条 multi-bulk 是畸形 AUTH，真实服务端会返回 `wrong number of arguments`）。
> 5. D5 的 `FlushEncoder` 语义按 `MaxBuffered = mirror_max_pipeline/2` + `MaxInterval = 1ms`（`mirrorFlushInterval`）实现；写 deadline 只在真正落 socket 时设置（flush 与会触发内部 flush 的大写入），不再逐命令 `SetWriteDeadline`；不再使用 `redis.Conn`（其 8 KiB 编码缓冲在镜像路径完全闲置），改为 `net.Dialer.DialContext(m.ctx, ...)` + 独立 `bufio2.Writer` / `redis.Decoder`，`Close()` 可即时中断拨号。
> 6. D4 的小载荷预编码不经过 `redis.NewEncoder`（它会为每条命令分配并丢弃一个 8 KiB 缓冲），改为直接向预扩容 `[]byte` 追加 RESP。
> 7. D6 的"连续失败 ≥ 3 次排空陈旧队列"把"整轮连接一次应答都没有"也计入失败（close-on-accept、黑洞）：写入已关闭的 socket 在本地仍会成功，只有"收到过应答"才算进展，否则 pump 会以 50ms 下限热循环且永不排空。该类失败不计入 `connect_errors`，`last_error` 保留底层真实错误。

---

## 1. 结论与设计原则

**Proxy Mirror 是命令级、fire-and-forget 的影子流量/双写能力，不是复制。** 它移植 Envoy Redis Proxy（1.11.0 引入的 `RequestMirrorPolicy`）的核心语义，但不照搬其 C++ 实现中的缺陷（无界队列、分片碎片化、未知命令漏判、无独立统计）。

核心设计原则：

1. **主路径绝对隔离**：镜像入队只做非阻塞操作；镜像端不可达、慢响应、返回 RESP error、队列满、断线重连，**绝不阻塞客户端 session，绝不改变客户端响应内容，不放大主路径尾部延迟**。
2. **先校验、再镜像**：只镜像真正进入主路径转发（或主库执行成功）的业务命令，绝不把代理本地拒绝的命令（如错参、`XREADGROUP BLOCK`、未就绪 slot）或集群内部/诊断命令送往镜像端。
3. **内存与并发有界**：队列同时受条数与进程级字节预算双重约束，消除 `bufio2.sliceAlloc` 8 KiB slab 钉死堆内存的放大效应；连接读写协程双向取消，杜绝死锁与 goroutine 泄漏。
4. **安全边界显式可控**：凭据不入 etcd（沿用 ACL/QPS 惯例）；提供 `mirror_trigger`（`success` / `dispatch`）机制解决 `codis_acl_enabled` 场景下的 `NOPERM` 越权镜像隐患。
5. **渐进演进**：
   - **一期**：纯 proxy 进程内实现、默认关闭、`proxy.toml` 静态配置、完整可观测性（stats / metrics / `ResetStats`）与单测/Linux 验证脚本。
   - **二期**：沿用 `proxy_qps_limit` 范式，将 `enabled / addr / mode / trigger` 接入 coordinator 元数据（`/codis3/{product}/proxy_mirror`）、dashboard API、`reinitProxy` 重放与 FE 控制面，支持不停服开关与切换；凭据仍留在 `proxy.toml`。
   - **三期（按需）**：多镜像目标、采样率（`mirror_fraction`）、按 key 多连接并发（`mirror_parallel`）、TLS、Redis Cluster 目标路由。

---

## 2. 对初版方案的审视与关键优化项

初版方案的方向判断正确（定位为 fire-and-forget 而非复制、拒绝复用阻塞的 `BackendConn`、拒绝 Envoy 前置以避免多 DB `SELECT` 串台、保留多 key 原始命令、引入有界队列与独立可观测性）。但对照当前 `pkg/proxy` 源码逐项核查后，发现 **6 类必须修正的设计缺陷与盲区**，本方案已全部修正：

| # | 严重度 | 初版问题（附源码锚点） | 本方案优化 |
|---|---|---|---|
| **R1** | **高（功能/稳定性/数据竞争）** | **挂钩点放在 `session.go:335` `switch` 之前**：① 本地拒绝的 `XREADGROUP BLOCK 0 ...`（`FlagWrite`，在 `stream_commands.go:193-198` 内拒绝）会被镜像并**卡死单条镜像连接**直到读超时断开；② `MSET k1` / 0 参 `DEL` 等错参命令和 `ErrSlotIsNotReady` 也会被误镜像；③ `INFO` 未进 denylist，且 `INFO <addr>` 在 `session.go:445-448` 原地改写 `r.Multi`，与异步镜像读取构成 **Go data race** | 挂钩点下沉至命令验证与转发路径之后（见 D1/D2），且小载荷入队前序列化为独立 `[]byte`（见 D4），彻底消除错参/阻塞命令误镜像与 `r.Multi` 竞态 |
| **R2** | **高（安全/正确性）** | **遗漏 Codis ACL `NOPERM` 越权写风险，且误判“无响应后钩子”**：`codis_acl_enabled=true` 时 `handleRequest`（`session.go:310-315`）只校验认证，命令/key 权限在后端 Valkey 执行；若在请求分发前用高权限镜像账号转发，受限用户被主库 `NOPERM` 拒绝的写操作会在镜像端成功执行。同时，Codis 在 `hot_key_cache.go:567-588` 已有 `Coalesce` 链，且 `session.go:255-263` `loopWriter` 在写回客户端后仍持有 `r` 与 `resp` | 引入 `mirror_trigger`：`success`（在 `loopWriter` 写回客户端后、仅主响应非 error 时镜像，**零客户端延迟**且彻底消除 ACL 越权写）与 `dispatch`（转发成功后立即镜像，对齐 Envoy 语义）；默认推荐 `success`，影子压测可切 `dispatch`（见 D2） |
| **R3** | **高（内存风险）** | **忽略 `bufio2.sliceAlloc` 的 8 KiB Slab 钉死效应**：`pkg/utils/bufio2/slice.go:14-20` 对 `< 512B` 的 bulk 从 8 KiB 块切分。初版直接缓存 `[]*Resp` 并按 `len(Resp.Value)` 记账，镜像端断连积压时，1,024 条 10B 小命令可钉死 **8 MB** 堆内存（放大可达数百倍），字节预算形同虚设 | **混合编码策略（D4）**：wire 估算 `<= 4 KiB` 的命令入队前一次编码为紧凑 `[]byte`（零 slab 钉死、精确字节记账、pump 直写）；`> 4 KiB` 的大命令其大块已被 `sliceAlloc` 独立分配，浅拷贝 slice 头并按真实估算记账，热路径零大块拷贝 |
| **R4** | **高（死锁/超时/口径冲突）** | ① 复用 `backend_recv_timeout`（30s）导致镜像黑洞 30s 才感知；② 复用 `backend_ping_period` 但未接 `Router.KeepAlive()`，且该值为 0 时保活失效；③ `BackendConn` 风格写 `tasks <-` 在 reader EOF 且 channel 满时会**永久死锁**；④ `mirror_queue_size` 配置注释写“进程级”、架构图画“每 DB”，口径矛盾；⑤ 断连期间无条件保留队列，长时故障恢复后会重放十几分钟前的陈旧写入覆盖新状态 | ① 独立 `mirror_dial_timeout`（2s）/`mirror_io_timeout`（5s）/`mirror_ping_period`（5s）；② `pump`/`reader` 双向 `readerDone`/`done` 取消并在 round 退出前 `Wait`，零死锁与泄漏；③ 明确为**每 DB 队列上限 `mirror_queue_size` + 进程级全局字节上限 `mirror_queue_max_bytes`**；④ 断连引入短暂保活窗口 + 连续失败排空陈旧队列策略（见 D5/D6） |
| **R5** | **中（命令过滤缺口）** | Denylist 漏掉 `INFO`、`SLOTSRESTORE`（`mapper.go:204` 带 `FlagWrite`）、`PFDEBUG`（`mapper.go:151` 带 `FlagWrite`）、`SLOTSHASHKEY`/`COMMAND`/`ROLE`/`PUBSUB`/`ECHO`/`PFSELFTEST` 以及未录入 `opTable` 的新版阻塞命令（`BLMOVE`/`BLMPOP`/`BZPOPMIN`/`BZPOPMAX`/`BZMPOP`）；未定义 `mode=all` 下 HotKeyCache 命中读的行为 | 补全显式 denylist，并显式规定 `mode=all` 下 HotKeyCache 命中读默认不镜像（仅镜像真实路由到后端的命令，避免与主后端流量口径背离） |
| **R6** | **中（观测/生命周期/安全）** | ① 漏接 `Proxy.ResetStats()`（`proxy.go:444-449`）；② `mirror.cmd` 未受 `StatsCmds` 门控且 `opmap` 无基数上限（随机未知命令名可打爆内存、且 1s metrics 上报膨胀）；③ `MirrorPassword` 漏标 `json:"-"`；④ `NewRouter` 立即建连会污染单测与未纳管 proxy；⑤ 自回环检测只查了 `fillSlot` backend，未查本 proxy 自身地址 | ① 接入 `ResetStats()`；② `mirror.cmd` 受 `StatsFlags(StatsCmds)` 门控并限 256 个 op 槽位（超出归入 `<OTHER>`）；③ 凭据同时加 `json:"-"` 与 `Redacted()`；④ 建连收口至 `Router.Start()`；⑤ `Validate`/启动期拦截自身 `proxy_addr` 并保留 `fillSlot` 告警 |

---

## 3. Envoy Redis Mirror 对照与 Codis 架构约束

### 3.1 Envoy 实现要点与 Codis 取舍

| 维度 | Envoy Redis Proxy 实现 | Codis Mirror 设计取舍 |
|---|---|---|
| 定位 | 1.11.0 引入的影子流量/双写，文档明确 Replication 为 *planned* | 同定位：命令级 fire-and-forget，不承诺复制与一致性 |
| 过滤 | 仅 `exclude_read_commands`（不在显式写列表即判读，**漏未知写命令**） | `mode=write` 基于 `!OpFlag.IsReadOnly()`（覆盖 `FlagWrite \| FlagMayWrite`），叠显式 denylist |
| 多 key 命令 | 在 command splitter 拆成 N 个单 key 片段分别镜像 | **保留原始 argv 镜像一次**（`MSET`/`DEL` 不拆碎），兼顾审计/回放语义与吞吐 |
| 背压 | 无界 `std::list` pending 队列，镜像慢即无限堆积 | **双预算有界队列**（每 DB 条数 + 进程级字节上限），满则非阻塞丢弃并计数 |
| 响应与超时 | 独立 `DoNothingPoolCallbacks` 解码丢弃；共用上游 `op_timeout` | 独立 reader 解码丢弃、统计 RESP error；使用**镜像专用短超时**，与主路径解耦 |
| 连接与多 DB | 每集群多路复用连接，从不发 `SELECT` | **每 DB 一条独立流水线连接**，按需创建，连接初始化执行 `AUTH` + `SELECT db` |
| 观测 | 无专用 `mirror.*` 指标，混入目标 cluster 指标 | 独立 `Stats().Mirror` 块 + `ResetStats()` + InfluxDB/StatsD 显式字段 |
| 事务/PubSub | 事务镜像直到 1.27.0 才修好 | Codis proxy 直接拒绝 `MULTI/EXEC/PUBLISH/SUBSCRIBE`，天然规避 |

### 3.2 Codis Proxy 主路径关键事实与约束

基于 `pkg/proxy` 源码核查：

- **解码与内存（`session.go:182-222`、`redis/decoder.go:162-183`、`bufio2/slice.go:10-23`）**：`loopReader` 解码 `r.Multi` 并写入 `r.Database = s.getDatabase()`。单个 bulk `< 512B` 来自 8 KiB `sliceAlloc` 块，`>= 512B` 独立分配。
- **鉴权与分流（`session.go:286-393`、`session_auth.go:110-130`）**：顺序为 `getOpInfo` → `IsNotAllowed` → `QUIT/AUTH` → 鉴权（含 ACL `ForcedDB` 已写入 `s.database`）→ `QPSLimiter.Allow` → `ACL` → `switch` 分发。注意：**ACL 命令级权限检查不在 `handleRequest`，而在后端连接或 `aclDryRun*` 中执行**。
- **转发与回写（`backend.go:103-122`、`session.go:228-284`、`hot_key_cache.go:567-589`）**：
  - `BackendConn.PushBack` 在 `input`（cap 1024）满时会阻塞 session goroutine，且强耦合 `Request.Batch` 与 `INFO` 恢复逻辑 → **不可复用为镜像传输层**。
  - `session.loopWriter` 按客户端请求原序消费 `tasks`，先 `handleResponse(r)`（等待 `Batch.Wait()` 并执行 `r.Coalesce()`），再 `p.Encode(resp)` / `p.Flush(fflush)` → **`loopWriter` 写回后是零延迟的天然响应后挂钩点**。
- **命令分类（`mapper.go:61-297`、`stream_commands.go:32-50`、`valkey_commands.go:10-40`）**：已知写命令标 `FlagWrite`，未知命令返 `FlagMayWrite`；`SLOTSRESTORE`（`:204`）与 `PFDEBUG`（`:151`）标 `FlagWrite` 但属内部/调试命令；新版阻塞命令（`BLMOVE`/`BZPOPMIN` 等）未入表而落入 `FlagMayWrite`。
- **运行期下发范式（`topom_qps_limit.go:36-195`、`topom_proxy.go:126-151`、`proxy_api.go:58,261`）**：coordinator 存目标 revision，dashboard fan-out 调 proxy admin API，`reinitProxy` 重放；明文凭据绝不写入 coordinator。

---

## 4. 优化后的架构与详细设计

### 4.1 整体架构与数据流

```mermaid
flowchart LR
  C[Client] --> LR[Session.loopReader]
  LR --> HR[Session.handleRequest<br/>鉴权 / QPS / 本地命令 / 参数与Stream校验]
  HR -->|本地响应或校验拒绝| ERR[直接设置 r.Resp<br/>不触发镜像]
  HR -->|主路径转发| D[Router.dispatch / MSet / Del / Stream<br/>→ Slot → BackendConn]
  D -->|trigger=dispatch<br/>转发成功即触发| SUB
  D --> LW[Session.loopWriter<br/>Batch.Wait → Encode & Flush 客户端]
  LW -->|trigger=success<br/>主响应非Error且已写回| SUB[mirrorSink.Submit<br/>mode & OpFlag & denylist<br/>全局字节预算 + 小载荷预编码]
  SUB -->|非阻塞入队<br/>满或超预算则 dropped++| Q0[[queue db=0<br/>cap=mirror_queue_size]]
  SUB -->|按需懒初始化 db>0| QN[[queue db=N<br/>cap=mirror_queue_size]]
  Q0 --> P0[mirrorConn db=0<br/>pump: dial→AUTH→FlushEncoder<br/>空闲 PING / 退避重连]
  QN --> PN[mirrorConn db=N<br/>pump: dial→AUTH→SELECT N]
  P0 -->|inflight chan| R0[reader: Decode 丢弃<br/>RESP error 计数]
  R0 -.->|readerDone 双向取消| P0
  P0 --> M[(镜像端<br/>Standalone Valkey / 另一 Codis Proxy)]
  PN --> M
```

### 4.2 关键设计决策（D1–D12）

| 编号 | 决策项 | 设计方案 | 关键理由 |
|---|---|---|---|
| **D1** | **挂钩点** | 不在 `switch` 前统一拦截，而是在 **真正完成参数校验并成功分发到后端的路径** 标记 `r.mirrorEligible`（或在 `dispatch` 成功后提交）：<br>• `trigger=dispatch`：在 `handleRequest` 的 `switch` 内各后端转发分支返回 `err == nil && r.Resp == nil` 后调用 `d.mirror.Submit(r)`；<br>• `trigger=success`：仅对标记 `r.mirrorEligible = true` 的请求，在 `loopWriter` 完成 `p.Flush` 且 `err == nil && resp != nil && !resp.IsError()` 后调用 `d.mirror.Submit(r)` | 彻底杜绝本地错参、`XREADGROUP BLOCK`、未就绪 slot、`INFO <addr>` 改写竞态被误镜像；`loopWriter` 在写回客户端之后执行 `Submit`，客户端侧延迟增量接近 0 |
| **D2** | **触发时机（`mirror_trigger`）** | 支持 `"success"`（**默认**）与 `"dispatch"` 两种模式：<br>• `success`：主后端返回非 Error 响应后镜像。单 session 内由 `loopWriter` 严格维持请求顺序；跨 session 维持因果序（客户端 B 收到 A 响应后发起 B，必在 A 之后镜像）；彻底消除 `codis_acl_enabled` 下的 `NOPERM` 越权写与 `WRONGTYPE`/`OOM` 脏写。<br>• `dispatch`：转发入队成功即镜像（Envoy 语义），不等待主库 RTT，也不受客户端提前断连中止 `loopWriter` 影响，适合只读/压测影子流量 | 兼顾“双写安全”与“Envoy 影子压测”两类核心诉求；单测验证两种模式，代码增量极小（同一 `Submit` 函数，仅调用点不同） |
| **D3** | **命令过滤与 Denylist** | 1. 过滤顺序：`isMirrorDenied(opstr)` → `mode` 判断（`write`: `!r.OpFlag.IsReadOnly()`；`all`: 放行全部已路由命令）。<br>2. 显式 Denylist（两模式均生效）：<br>• 会话/控制：`QUIT`、`AUTH`、`ACL`、`SELECT`、`CLIENT`、`CLUSTER`、`PING`、`INFO`、`ECHO`、`COMMAND`、`ROLE`、`PUBSUB`<br>• Codis 专属：`SLOTSMAPPING`、`SLOTSINFO`、`SLOTSSCAN`、`SLOTSHASHKEY`、`SLOTSRESTORE`（带 `FlagWrite`）<br>• 内部调试：`PFDEBUG`（带 `FlagWrite`）、`PFSELFTEST`<br>• 新版阻塞命令（防止 `opTable` 缺项穿透卡死镜像连接）：`BLMOVE`、`BLMPOP`、`BZPOPMIN`、`BZPOPMAX`、`BZMPOP`、`WAIT`、`WAITAOF`<br>3. `mode=all` 与 HotKeyCache：`GET`/`MGET` 命中本地热 key 缓存时未访问主后端，默认**不镜像**（如需镜像全量入口读可后续加选项，文档显式写明） | 堵死 `SLOTSRESTORE`/`INFO`/`PFDEBUG` 与未知阻塞命令穿透；避免 `mode=all` 镜像本机缓存命中导致镜像端读压高于主后端 |
| **D4** | **载荷封装与防 Slab 钉死** | 入队对象 `mirrorEntry{opstr string; raw []byte; multi []*redis.Resp; size int}`：<br>• 先计算估算字节数 `estBytes`（若已超全局剩余字节预算，**零分配直接丢弃**并 `dropped++`）；<br>• 若 `estBytes <= 4096`（覆盖绝大部分命令），入队前直接将 `r.Multi` 编码为紧凑 RESP `raw []byte`，`multi = nil`，精确记账 `size = len(raw)`；<br>• 若 `estBytes > 4096`（大 value 场景，大块已由 `sliceAlloc` 独立 `make`，无 8 KiB slab 放大），仅浅拷贝 `[]*redis.Resp` slice 头（隔离 `r.Multi` 切片结构）并按 `estBytes` 记账，由 pump 延迟编码 | 解决 `bufio2.sliceAlloc` 8 KiB slab 钉死堆内存问题，同时避免大 value（如 MB 级 `SET`）在 session 热路径同步拷贝 |
| **D5** | **传输层与防死锁连接模型** | 新建 `pkg/proxy/mirror.go`：`mirrorSink` 持有长度为 `BackendNumberDatabases` 的定长数组 `[N]atomic.Pointer[mirrorConn]`（热路径无锁 O(1) 寻址；`db > 0` 首次访问经 `initMu` 懒创建）。每条 `mirrorConn` 含 `pump` + `reader` 双协程：<br>• 握手：`redis.DialTimeout(addr, mirror_dial_timeout, ...)` → `AUTH [user] pass`（配置才发）→ `SELECT db`（`db > 0` 才发）；<br>• 流水线：`FlushEncoder`（`MaxInterval=1ms`，`MaxBuffered=mirror_max_pipeline/2`）；`raw != nil` 时直接写 `bufio2.Writer`，否则 `EncodeMultiBulk`；<br>• 有界 `inflight := make(chan struct{}, mirror_max_pipeline)`（默认 4096）传递待读应答数；<br>• **双向取消防死锁**：`reader` 退出时 `c.Close()` 并 `close(readerDone)`；`pump` 每次 `select`（读队列、写 `inflight`、空闲 PING）都监听 `<-readerDone` 与 `<-mc.done`；`pump` 退出 round 时先 `c.Close()`、`close(inflight)` 再 `readerWG.Wait()`，确保旧 reader 完全退出后才进入退避重连 | 彻底消除 `BackendConn` 风格写 `tasks <-` 在 reader 异常退出时的永久死锁隐患；保证 `Proxy.Close()` 有界退出、零 goroutine 泄漏 |
| **D6** | **超时、保活与断连队列策略** | • **专用超时**：`mirror_dial_timeout`（默认 `2s`）、`mirror_io_timeout`（默认 `5s`，作用于读写 deadline）、`mirror_ping_period`（默认 `5s`，在 `pump` 内部用 idle `Timer` 触发，**不依赖 `backend_ping_period`**，避免主路径关闭 ping 时镜像保活失效）。<br>• **重连退避**：`DelayExp2{50ms, 5s}`（支持 `mc.done` 立即中断，不拖慢 `Close()`）。<br>• **断连队列策略**：连接断开后的短退避窗口内（连续建连失败 `< 3` 次，约数百毫秒）保留队列以扛住瞬断与重启；一旦连续建连失败 `>= 3` 次进入长退避，主动排空当前队列中未发送条目（计入 `dropped`，释放全局字节预算），避免长时故障恢复后把十几分钟前的旧写入回放到镜像端覆盖新数据。<br>• **计数口径**：`commands`（成功入队）= `written`（写出到 wire）+ 当前 `queued` + 断连/关闭排空丢弃；`written` = `replies`（已读响应）+ 当前 `inflight` + `lost`（连接异常时仍在 `inflight` 未应答条目）。所有字节预算在出队/排空时严格 `Add(-entry.size)` 归还 | 解决 30s 主路径超时过慢、保活耦合以及长时断连后重放陈旧数据的工程隐患 |
| **D7** | **队列与字节预算口径** | • `mirror_queue_size`（默认 `1024`，范围 `[1, 65536]`）：**每条 DB 队列的条数上限**（即每个活跃 `mirrorConn` 的 channel 容量）。<br>• `mirror_queue_max_bytes`（默认 `64mb`）：**单个 proxy 进程内所有 DB 队列共享的全局字节上限**，由 `mirrorSink.queuedBytes`（`atomic.Int64`）无锁增减控制（CAS/Add 超限时立即回滚并 `dropped++`）。<br>• 单条命令本身大于 `mirror_queue_max_bytes` 时直接丢弃并计 `dropped` | 消除初版“进程级 vs 每 DB”的配置矛盾；即使 16 个 DB 同时积压，进程总内存仍严格封顶在 `mirror_queue_max_bytes` |
| **D8** | **ACL 与 DB 绑定交互** | • DB-bound ACL 用户在 `AUTH` 时已将 `s.database` 固定为 `*ForcedDB`（`session_auth.go:128-130`），后续 `SELECT` 直接返回 `OK` 不改 `s.database`，因此 `r.Database` 天然与主路径一致，镜像路由到正确的绑定 DB。<br>• 当 `codis_acl_enabled = true` 且 `mirror_trigger = "dispatch"` 时，启动日志打一次 `Warnf` 提示 `NOPERM` 命令可能被镜像，建议切换 `mirror_trigger = "success"` | 显式处理 Codis ACL 与 DB 绑定的真实运行态，防止安全隐患静默存在 |
| **D9** | **配置校验与凭据安全** | • `MirrorPassword` 同时标注 `toml:"mirror_password" json:"-"` 并在 `Config.Redacted()` 中脱敏。<br>• `Validate()` 校验（仅当 `mirror_enabled = true` 校验 `addr` 必填；无论开关均校验其余枚举/范围合法，避免关闭态潜伏脏配置）：<br>&nbsp;&nbsp;- `mirror_addr` 经 `net.SplitHostPort` 拆解且 `host != ""`、端口为 `1..65535`；<br>&nbsp;&nbsp;- `mirror_mode ∈ {"write", "all"}`；<br>&nbsp;&nbsp;- `mirror_trigger ∈ {"success", "dispatch"}`；<br>&nbsp;&nbsp;- `mirror_queue_size ∈ [1, 65536]`，`mirror_queue_max_bytes > 0`（且 `<= MaxInt`）；<br>&nbsp;&nbsp;- `mirror_max_pipeline ∈ [1, 65536]`；<br>&nbsp;&nbsp;- `mirror_dial_timeout > 0`、`mirror_io_timeout > 0`、`mirror_ping_period >= 0`；<br>&nbsp;&nbsp;- `mirror_username != ""` ⇒ `mirror_password != ""` | 遵循 `config.go` 的 `BackendAuthPassword` 与 `HotKeyCache*` 校验/脱敏惯例 |
| **D10** | **可观测性、`StatsFlags` 与 `ResetStats`** | • `Stats.Mirror *MirrorStats` 由 `Visible()` 门控（`Enabled \|\| Commands > 0 \|\| Dropped > 0 \|\| Lost > 0 \|\| ConnectErrors > 0`），未开启且无历史活动时 `omitempty` 不改变现有 JSON 输出。<br>• `MirrorStats.Cmd` **仅在 `flags.HasBit(StatsCmds)` 时填充**（与 `Stats.Ops.Cmd` 一致），避免 1s metrics 上报与 `StatsSimple()` 载荷膨胀；内部 `opmap` 上限 256 个不同 opstr，超出统一归并到 `"<OTHER>"` 防内存膨胀。<br>• `last_error` 截断至 256 字节并附 `last_error_at`（RFC3339），绝不记录密码。<br>• `Proxy.ResetStats()`（`proxy.go:444-449`）同步调用 `s.router.mirror.ResetStats()` 清零累计计数与 `opmap`（保留当前 `queued`/`inflight`/连接状态）。<br>• InfluxDB 与 StatsD（`metrics.go`）在 `stats.Mirror != nil` 时显式上报核心数值字段（`mirror_commands`、`mirror_written`、`mirror_replies`、`mirror_redis_errors`、`mirror_dropped`、`mirror_lost`、`mirror_connect_errors`、`mirror_reconnects`、`mirror_queued`、`mirror_queued_bytes`、`mirror_inflight`） | 与现有 `QPSLimit`/`HotKeyCache`/`Ops.Cmd` 观测体系完全对齐，杜绝监控基数爆炸与上报膨胀 |
| **D11** | **生命周期与防自回环** | • `NewRouter` 构造 `mirrorSink` 但**不建连**；`Router.Start()` 启动 `mirrorSink`（按需预连 db 0）；`Router.Close()` 优雅关闭所有 `mirrorConn`（关闭 `done`、关闭 socket、等待 pump/reader 退出，确保 `Proxy.Close()` 不挂起）。<br>• **防自回环**：<br>&nbsp;&nbsp;1. `Proxy.setup` 解析出实际监听/对外地址后，若 `mirror_addr` 与 `config.ProxyAddr`、`config.HostProxy` 或 `model.ProxyAddr` 相同，**启动直接报错拒绝**（防止单 proxy 无限自放大）；<br>&nbsp;&nbsp;2. `Router.fillSlot` 若发现 `mirror_addr` 等于任一 `BackendAddr`/`MigrateFrom`/`ReplicaGroups` 地址，按地址去重打一次 `Warnf` 告警；<br>&nbsp;&nbsp;3. 文档与运维手册明确禁止双集群 A ↔ B 互配镜像 | 避免单测污染、防止最危险的自身镜像放大环路 |
| **D12** | **二期动态控制（控制面契约）** | • Coordinator 路径：`/codis3/{product}/proxy_mirror`，模型 `models.ProxyMirror{Revision, Enabled, Addr, Mode, Trigger, UpdatedAt}`（**不含 username/password**）。<br>• Topom API：`GET/PUT /api/topom/proxy/mirror/{xauth}`，遵循 `topom_qps_limit.go` 的 `sync_status` 语义（并在 `PUT` 响应中如实反映部分失败，避免 `PUT` 固定返回 `"ready"` 的已知偏差）。<br>• Proxy Admin API：`PUT /api/proxy/mirror/{xauth}`；切换 `enabled`/`addr` 时原子替换活跃 `mirrorSink` 并异步关闭旧连接（排空旧队列），`reinitProxy`（`topom_proxy.go:126-151`）重放已有 revision。<br>• 明确限制：动态切换 `addr` 复用 `proxy.toml` 中的静态 `mirror_username`/`mirror_password`，更换不同凭据的目标仍需更新 `proxy.toml` 并滚动重启 | 兼顾不停服灰度/止血能力与凭据不落 etcd 的安全红线 |

---

### 4.3 配置草案（`pkg/proxy/config.go` & `config/proxy.toml`）

追加在 `hot_key_cache_*` 配置块之后、`metrics_*` 之前（`config/proxy.toml` 通过 `make codis-proxy` 生成，不手改）：

```toml
# Mirror (shadow) client commands to a secondary Redis-compatible endpoint, fire-and-forget,
# in the spirit of Envoy's Redis request_mirror_policy. Disabled by default.
# This is command-level dual write, NOT replication: replies are discarded, failures only
# increment stats and never affect the client reply; each client command is mirrored once
# (original argv) over one pipelined connection per database.
mirror_enabled = false
# host:port of the mirror target: standalone Valkey/Redis, or another Codis proxy.
mirror_addr = ""
# Optional credentials for AUTH on the mirror connection (password-only AUTH if username is empty).
mirror_username = ""
mirror_password = ""
# "write": mirror only commands that may write (OpFlag Write|MayWrite); "all": every routed command.
mirror_mode = "write"
# "success": mirror after primary returns a non-error reply (zero client latency, ACL-safe);
# "dispatch": mirror immediately when forwarded to primary (Envoy parity, strict arrival order).
mirror_trigger = "success"
# Bounded queue capacity per database and process-wide byte budget across all DB queues.
# Overflow is dropped without blocking clients and counted in stats.
mirror_queue_size = 1024
mirror_queue_max_bytes = "64mb"
# Max in-flight pipelined commands per mirror DB connection.
mirror_max_pipeline = 4096
# Dedicated mirror connection dial/IO timeouts and idle PING keepalive (0 disables idle PING).
mirror_dial_timeout = "2s"
mirror_io_timeout = "5s"
mirror_ping_period = "5s"
```

---

### 4.4 统计草案（`/api/proxy/stats` & `/proxy/stats`）

```json
"mirror": {
  "enabled": true,
  "addr": "10.0.0.9:6379",
  "mode": "write",
  "trigger": "success",
  "queued": 0,
  "queued_bytes": 0,
  "inflight": 12,
  "commands": 123456,
  "written": 123450,
  "replies": 123438,
  "redis_errors": 3,
  "dropped": 6,
  "lost": 0,
  "connect_errors": 1,
  "reconnects": 1,
  "last_error": "dial tcp 10.0.0.9:6379: connection refused",
  "last_error_at": "2026-12-03T22:10:05+08:00",
  "conns": [
    {"db": 0, "state": "connected", "queued": 0, "inflight": 12}
  ],
  "cmd": [
    {"opstr": "SET", "calls": 1000},
    {"opstr": "INCR", "calls": 234}
  ]
}
```

> 说明：`cmd` 仅当请求带 `StatsCmds` 位（如 `/proxy`、`/proxy/stats`、`/api/proxy/stats/{xauth}/{flags}` 含 `StatsCmds`）时输出，并按 `opstr` 字典序排序（与 `stats.go:254` `sortOpStats` 一致）；1s 周期的 `Stats(StatsRuntime)` 上报不含 `cmd`。

---

### 4.5 改动范围（分期）

**一期（不改动 `forward.go`、`backend.go`、`slots.go`、`pkg/models`、`pkg/topom`、`cmd/fe`）**

| 文件 | 改动内容 |
|---|---|
| `pkg/proxy/mirror.go`（新增） | `mirrorSink`、`mirrorConn`、`MirrorStats`、`MirrorConnStats`、`MirrorOpStats`；`Submit`、混合编码、全局字节预算、`pump`/`reader` 双向取消、空闲 PING、断连排空、限速日志、`Stats(includeCmds)`、`ResetStats()`、`Close()` |
| `pkg/proxy/mirror_test.go`（新增） | 见 §7.1 单测矩阵 |
| `pkg/proxy/config.go` | `Mirror*` 字段（`MirrorPassword` 带 `json:"-"`）、`DefaultConfig`、`Validate()`、`Redacted()` |
| `pkg/proxy/request.go` | `Request` 增加 `mirrorEligible bool`（供 `trigger=success` 在 `loopWriter` 使用） |
| `pkg/proxy/router.go` | `Router` 增加 `mirror *mirrorSink`；`NewRouter` 构造、`Start` 启动、`Close` 关闭；`fillSlot` 检测并限次告警 `mirror_addr == backend` |
| `pkg/proxy/session.go` | `handleRequest` 转发成功路径调用（`dispatch` 模式）或标记 `r.mirrorEligible`（`success` 模式）；`loopWriter` 在 `Flush` 且 `!resp.IsError()` 后调用 `Submit` |
| `pkg/proxy/proxy.go` | `setup` 拦截 `mirror_addr == 自身 proxy 地址`；`Stats(flags)` 装配 `Mirror`；`ResetStats()` 联动清零 |
| `pkg/proxy/metrics.go` | InfluxDB 与 StatsD 条件写入 `mirror_*` 字段 |
| `config/proxy.toml` | 由 `make codis-proxy` 自动刷新 |
| 文档（实施完成后更新） | 新建 `doc/proxy_mirror_zh.md`（运维使用手册）；更新 `doc/README.md`、`doc/architecture_zh.md`、`doc/capability_boundaries_zh.md`、`doc/validation/README.md`、`scripts/validation/README.md` |

**二期（动态控制面）**：`pkg/models/proxy_mirror.go`、`pkg/models/store.go`（`ProxyMirrorPath`）、`pkg/topom/topom_proxy_mirror.go`、`pkg/topom/topom_proxy.go`（`reinitProxy` 重放）、`pkg/topom/topom_api.go`、`pkg/proxy/proxy_api.go`（`PUT /api/proxy/mirror/{xauth}` + 路由契约测试）、`cmd/fe/assets/mirror.js`（仿 `qps-limit.js`）、可选 `cmd/admin/proxy.go`。

---

## 5. 能力边界、一致性语义与风险（供合入 `capability_boundaries_zh.md`）

### 5.1 承诺与不承诺

| 明确支持 / 承诺 | 明确不支持 / 不承诺 |
|---|---|
| 通过校验并进入主路径（或主库成功返回）的命令按模式过滤后**最多投递一次**（at-most-once）到镜像端，保留原始 argv | **不是复制**：无全量快照、无 ACK 确认、无断点续传、不保证主/镜像最终一致 |
| 镜像故障、慢响应、队列满、断连**不改变客户端响应**，不阻塞客户端 session | 镜像端故障或超预算时会丢弃命令（`dropped`/`lost` 可观测） |
| 单 proxy 内同一 DB 的镜像命令保持严格顺序（单连接 FIFO） | **跨 proxy 写顺序**：两台 proxy 并发写同一 key 时，主库与镜像端落盘顺序可能相反导致永久分歧 |
| 支持 standalone Valkey/Redis 及另一套 Codis 集群（经其 proxy）作为镜像目标 | 镜像目标为原生 Redis Cluster 时，不支持多 DB，且跨 slot 多 key 命令（如 `MSET`/`DEL` 多 key）会被目标 Cluster 返回 `CROSSSLOT` 错误 |

### 5.2 关键业务风险与使用禁忌

1. **非确定性命令天然漂移**：
   - `XADD stream * ...`（自动生成 ID）：主库与镜像端生成的 Stream ID 不同，后续带具体 ID 的 `XACK`/`XDEL`/`XCLAIM` 在镜像端将失效或误操作。
   - `SPOP`、`EVAL` 内调用 `TIME`/`math.random` 等随机/时间相关命令：两边结果必然分歧。
   - 相对 TTL（`EXPIRE`、`PEXPIRE`、`SET ... EX`）：在队列积压或重连窗口内，镜像端过期时间会晚于主库。
2. **`EVALSHA` 脚本缺失**：Codis proxy 拒绝 `SCRIPT LOAD`，若未带外向镜像端预加载脚本，镜像端 `EVALSHA` 会返回 `NOSCRIPT`（计入 `redis_errors`）。
3. **与 RedisShake 双写冲突**：`mirror` 与 RedisShake `sync` 同时指向同一目标时，非幂等命令（`INCR`/`APPEND`/`LPUSH`/`ZINCRBY` 等）会被重放两次。用于迁移演练时仅适合幂等为主的负载，或采用「先 mirror 预热、再停 mirror 用 shake 全量覆盖」的明确步骤，切勿长期混跑。
4. **ACL 越权风险（仅 `mirror_trigger = "dispatch"`）**：开启 `codis_acl_enabled` 且使用 `dispatch` 触发时，主库因 `NOPERM` 拒绝的写请求仍可能以镜像连接账号在目标端执行；启用 Codis ACL 时应坚持默认 `mirror_trigger = "success"`。
5. **双向镜像无限回环**：禁止将集群 A 镜像到集群 B 的同时把集群 B 镜像回集群 A（单条写命令将在两集群间无限循环放大直至队列打满）。
6. **明文流量与目标容量**：镜像端需具备承接全部写流量（`all` 模式为全部读写流量）的容量；当前一期不支持 TLS，跨网段需依赖内网隔离或外部隧道。
7. **一期运维一致性**：一期为 `proxy.toml` 静态配置，同一集群内多台 proxy 须由配置管理统一同步，单台漏配会导致镜像流量缺口（二期由 dashboard 统一托管解决）。

---

## 6. 备选方案对比

| 方案 | 评估结论 |
|---|---|
| **Envoy 前置**（Client → Envoy Redis Proxy → Codis Proxy） | 零代码可原型验证，但增加一跳延迟；Envoy 上游复用连接且不感知/隔离下游 `SELECT db`，**多 DB 场景直接串台**；且继承无界队列与无专用 mirror 指标的缺陷。**不推荐** |
| **Envoy 夹在 Proxy 与 Codis Server 之间** | 破坏 `SLOTSMGRT*` 直连迁移与 `INFO` keepalive 状态机。**不可行** |
| **只用内嵌 RedisShake（`data_migration`）** | 基于 PSYNC 的真复制、有序、零 proxy 路径开销，适合正式全量+增量迁移；但需直连 server、静态拓扑快照、不能做命令级影子压测或经 proxy 写入异构拓扑。与 Mirror **互补而非替代** |
| **在 `forward.go` 按 slot 片段镜像** | 多 key 命令碎片化、遇迁移 `SLOTSMGRT-EXEC-WRAPPER` 逻辑复杂、需克隆 `Request`。**不采用** |
| **复用 `BackendConn`** | `PushBack` 队列满会阻塞主路径 session，且耦合 `Request/Batch` 与 `INFO` 恢复语义。**不可行** |

---

## 7. 测试与真机验证方案

### 7.1 单元测试矩阵（`pkg/proxy/mirror_test.go`）

复用 `pkg/proxy/redis/redistest/server.go`，所有用例必须通过 `go test -race ./pkg/proxy`：

1. **命令模式与过滤**：
   - `mode=write`：`SET`/`DEL`/`INCR`/`APPEND`/`EVALSHA`/`SORT`/`XADD`/`PHSET`/`DELIFEQ`/未知命令（`FlagMayWrite`）被镜像；`GET`/`MGET`/`EXISTS`/`HGETALL`/`PHGET` 不镜像。
   - `mode=all`：常规读写命令均镜像；HotKeyCache 命中的 `GET` 默认不镜像。
   - Denylist（两种模式均不镜像）：`QUIT`/`AUTH`/`ACL`/`SELECT`/`CLIENT LIST`/`CLUSTER NODES`/`SLOTSMAPPING`/`PING`/`INFO`/`INFO <addr>`/`SLOTSINFO`/`SLOTSSCAN`/`SLOTSHASHKEY`/`SLOTSRESTORE`/`PFDEBUG`/`BLMOVE`/`BZPOPMIN`。
2. **本地拒绝不镜像（回归 R1）**：
   - `XREADGROUP BLOCK 0 ...`、`XREAD BLOCK 1000 ...`、跨 slot `XREADGROUP`、`MSET k1`（奇数参数）、0 参 `DEL`、`MULTI`/`SCAN` 均绝不送达镜像端，且不阻塞后续合法命令镜像。
3. **触发时机与 ACL 安全（回归 R2）**：
   - `trigger=success`：主库返回 `ERR`/`WRONGTYPE`/`NOPERM` 时不镜像；主库返回 `OK`/整数/bulk 时镜像，且客户端先收到响应。
   - `trigger=dispatch`：主库返回 `ERR` 仍镜像；验证请求到达顺序一致。
   - DB-bound ACL 用户（`ForcedDB=2`）：客户端发 `SELECT 0` 后 `SET k v`，镜像端收到 `SELECT 2` 与 `SET k v`。
4. **多 key 与多 DB**：
   - `MSET k1 v1 k2 v2`、`DEL k1 k2` 镜像端仅收到 1 条原始多 key 命令。
   - `SELECT 1` 后 `SET`：镜像端收到 `SELECT 1` + `SET`；db 0 连接不发多余 `SELECT 0`。
5. **故障隔离与防死锁（回归 R4）**：
   - 镜像端不可达 / 建连后立即断连 / 响应返回 RESP error：客户端响应完全不受影响，`connect_errors`/`lost`/`redis_errors`/`last_error` 准确计数。
   - 镜像端停止读取导致 `inflight` 满时远程断开（EOF）：验证 `pump` 立即感知 `readerDone` 退出并重连，**无死锁**。
   - 镜像端黑洞（接受 TCP 但永不回包）：验证按 `mirror_io_timeout` 超时断开，且调用 `Proxy.Close()` 能在短时间内干净返回，无 goroutine 泄漏。
6. **背压、字节预算与 Slab 隔离（回归 R3/R4）**：
   - `mirror_queue_size=1` + 镜像端暂停读：连发 100 条，客户端全部即时返回，`dropped == 99`。
   - `mirror_queue_max_bytes=1024`：大载荷超预算直接丢弃；正常消费后 `queued_bytes` 精确归零。
   - 连续断连超过阈值后验证陈旧队列被排空并计入 `dropped`，恢复后不重放旧命令。
7. **重连与顺序**：
   - 瞬断（< 排空阈值）重连后，队列内未发送命令继续发出；100 条 `INCR k` 在镜像端严格保序。
8. **配置、观测、安全与自回环（回归 R6）**：
   - `Config.Validate()` 全分支（含空 host、非法端口、`username` 无 `password`、非法 `mode`/`trigger`）。
   - `Config.Redacted()` 与 JSON 序列化均不泄露 `mirror_password`。
   - `Stats(0)` 不输出 `mirror.cmd`，`Stats(StatsCmds)` 输出排序后的 `mirror.cmd`；未知命令超过 256 种归并 `<OTHER>`。
   - `Proxy.ResetStats()` 清零累计计数；`Proxy.setup` 拒绝 `mirror_addr == proxy_addr`；`fillSlot` 同地址告警。
   - `INFO <addr>` 在 `mode=all` 下并发压测通过 `-race`（无 `r.Multi` 竞态）。

### 7.2 Linux 真机验证计划（实施后执行并登记）

按 [validation/README.md](validation/README.md) 约定，本地 macOS 测试仅作回归，不计入真机结论；正式结论需在 Linux 环境执行 `scripts/validation/mirror/run_mirror.py` 并落盘 evidence JSON 后登记：

1. **正确性与零丢失基线**：2 group（Valkey 9.2.1）+ 1 standalone Valkey 作镜像端，开启 `mirror_mode=write`、`mirror_trigger=success`，经 proxy 压测 `valkey-benchmark -t set,get,incr -n 200000`；校验各主 `DBSIZE` 之和 == 镜像端 `DBSIZE`，抽样比对 key 值，断言 `dropped == 0 && lost == 0`。
2. **主路径延迟影响**：同一集群分别测 `mirror_enabled=false` 与 `mirror_enabled=true`（`success` / `dispatch`）的 P50/P99 延迟与吞吐基线。
3. **故障注入与恢复**：压测进行中 `SIGKILL` 镜像 Valkey → 断言客户端 0 失败、延迟无抖动、`connect_errors`/`dropped` 增长 → 重启镜像 Valkey → 断言 `reconnects` 增长且新写入恢复镜像；测试 `SIGSTOP` 暂停镜像进程触发 `mirror_io_timeout` 与背压丢弃。
4. **ACL 联动场景**：开启 `codis_acl_enabled`，以只读用户发起写请求，断言主库返回 `NOPERM` 且 `trigger=success` 下镜像端 `DBSIZE == 0`、`commands == 0`。

---

## 8. 分期规划与已确认决策

### 8.1 分期与工作量估算

| 阶段 | 交付范围 | 预估工作量 |
|---|---|---|
| **一期（第一版）** | `pkg/proxy/mirror.go` + 接线 + 静态配置/统计/metrics/`ResetStats` + `-race` 单测 + 文档 + Linux 真机脚本（面向另一台 Codis Proxy 或单机 Redis/Valkey，保持极简） | ~800–1,100 行 Go（含测试），约 3–5 人日（含 Linux 验证） |
| **二期（后续演进）** | `/codis3/{product}/proxy_mirror` 模型 + topom API/fan-out + `reinitProxy` 重放 + proxy `PUT /api/proxy/mirror/{xauth}` + FE 面板 + `codis-admin` | ~2–3 人日 |
| **三期（按需）** | 多镜像目标、`mirror_fraction` 采样、`mirror_parallel` 按 key 并行连接、TLS、Redis Cluster 目标路由 | 按需立项 |

### 8.2 已确认决策（第一版定稿）

以下 5 项设计决策已拍板确认，第一版严格按此口径收敛，不额外扩散范围：

| # | 决策项 | 定稿结论 | 边界说明 |
|---|---|---|---|
| **1** | **默认触发时机（`mirror_trigger`）** | 默认 `"success"`（主库返回非 error 后在 `loopWriter` 写回客户端后触发），同时保留 `"dispatch"` 可选 | 客户端零延迟增量，天然规避 `codis_acl_enabled` 下的 `NOPERM` 越权写与 `WRONGTYPE`/`OOM` 脏写；影子压测场景可显式配 `"dispatch"` |
| **2** | **默认镜像模式（`mirror_mode`）** | 默认 `"write"`（`!OpFlag.IsReadOnly()`，覆盖已知与未知写命令），同时支持 `"all"` | 默认仅镜像写流量以降低镜像端负载；全流量影子测试时配 `"all"` |
| **3** | **配置方式与首发范围** | 第一版仅做 **`proxy.toml` 静态配置**（重启生效），不包含 dashboard/coordinator/FE 动态控制 | 保持第一版足够简单、不碰控制面与 coordinator 模型；不停服开关与切换留到二期 |
| **4** | **长时断连队列策略** | 瞬断（连续建连失败 `< 3` 次）保留队列；连续建连失败 `>= 3` 次进入长退避时**主动排空旧队列**并计入 `dropped` | 扛住短网络抖动/目标重启，同时防止长时故障恢复后把陈旧写入回放到镜像端覆盖新状态 |
| **5** | **目标形态与安全边界** | 第一版只支持**单个目标**（**另一台 Codis Proxy** 或 **单机 Redis / Valkey**），明文 TCP，凭据留 `proxy.toml`（不入 etcd） | 第一版不做多目标、不做百分比采样、不做 TLS、不做 Redis Cluster 路由（`MOVED`/`ASK`）；与目标建连仅做标准 RESP2 `AUTH` + `SELECT` |
