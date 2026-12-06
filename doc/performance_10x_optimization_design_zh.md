# Codis 全组件（除 Codis Server）10x 性能优化技术方案

> **文档状态**：v10（**M1–M4 全部阶段任务已按最终签字口径实施完成并通过本地验收**，2026-12-06；**Linux 真机验收（V0-Pre–V8）统一后置**，尚未执行；本文其余设计口径与不变量不变。实施记录见 [§8 M1 第一批/第二批](#m1-第一批实施记录2026-12-05)、[M1 决策点结论](#m1-决策点结论2026-12-06)、[M2](#m2-实施记录2026-12-06)、[M3](#m3-实施记录2026-12-06)、[M4](#m4-实施记录2026-12-06)）。本文覆盖当前仓库除内嵌 `codis-server`（Valkey 9.2.1）外的全部 Go 组件：`codis-proxy`、`codis-dashboard`、`codis-shake`、`codis-fe`、`codis-ha`、`codis-admin` 及共享基础包（`pkg/models`、`pkg/models/etcd`、`pkg/utils/{rpc,httpx,redis,bufio2,unsafe2}`）与构建/运行时层。所有瓶颈与代码锚点均来自仓库源码逐行审计；实施不触碰 `extern/valkey-9.2.1/` 与 `extern/redis-8.6.3/`，并严格遵守 [能力边界](capability_boundaries_zh.md) 与 [架构总览](architecture_zh.md) 的协议、安全与状态不变量。性能验收严格以 Linux 真机 Valkey 9.2.1 基线与端到端压测为准（遵循 [真机验证进度索引](validation/README.md) 口径）。

---

## 1. 目标、现状基线与 10x 达成路径

### 1.1 现状基线与口径纠正

- **历史参考数字（注意：非 Valkey 9.2.1 基线）**：仓库中仅有的 Linux 吞吐记录来自 [真机回归手册 §6.5](validation/functional_regression_zh.md#L324)（2026-11-28，**Redis 8.6.3** 切换期，4C/8G loopback，`-n 100000 -c 50 -P 16`）：
  - 直连 Group 1 master：GET `1,428,571 rps`（P99 `1.079 ms`），SET `552,486 rps`（P99 `2.079 ms`）
  - 经单 `codis-proxy`：GET `699,301 rps`（P99 `2.383 ms`，为单 master 直连的 49%），SET `421,941 rps`（P99 `3.463 ms`，为单 master 直连的 76%）
- **必须先补齐的基线前提**：
  1. **Valkey 9.2.1 的 Linux 真机性能基线尚未建立**（见 [真机验证索引](validation/README.md)），以上数字只能作为历史参考，不能直接作为 Valkey 9.2.1 的 10x 验收分母。
  2. 现有脚本 [run_benchmark.py](scripts/validation/perf/run_benchmark.py#L143-L150) 的 `direct` 用例只打 `groups[0].servers[0]`（单分片 master），无法代表多分片集群的后端总容量；在评估 `codis-proxy` 自身极限吞吐时，后端分片数必须充足（避免后端 Valkey 先打满而误判 Proxy 上限）。
  3. **严格区分“局部操作提速”与“端到端吞吐提速”**：减少 RPC 次数、消除堆分配、缩短单阶段耗时不会自动线性等价于端到端 10x，所有倍数目标在未获 Linux 真机同条件实测前均标为**目标区间 / 待验证假设**。

### 1.2 分组件量化目标矩阵

| 组件 / 子系统 | 关键瓶颈摘要 | 现状特征（源码锚点 / 局部验证） | 目标口径（以 Linux 实测为准） | 核心手段 |
| :--- | :--- | :--- | :--- | :--- |
| **`codis-proxy`（单 key 常规路径）** | 每请求 4 锁 + 4 协程切换 + ~12 次堆分配 + 全量 RESP AST 编解码 + `metrics` 定时 STW | 历史 4C ~70w GET/s；每请求高频分配与锁争用 | **M3（热路径重写）目标 3x–5x**（≤1 alloc/op，P99 显著下降）；**M4（Sharded Reactor）作为 10x 候选路径**，由 M3 Linux profile 决定是否投入 | 无锁热路径 + 零拷贝帧直通 + 对象池 +（按需）Sharded Reactor + PGO |
| **`codis-proxy`（多 key / 热 key / 元数据查询）** | `MGET`/`MSET`/`DEL` 拆成 N 个子请求；热 key 缓存全局锁+整包拷贝；`CLUSTER NODES`/`SLOTSMAPPING` 每次全量拷贝格式化 | 100 key `MGET` 拆 100 子请求；32 节点 `CLUSTER NODES` 每次 ~269 allocs；`SLOTSMAPPING` 每次 9,119 allocs（仅复用 AST 降为 52µs/4.7x）；`FillSlots` 触发 1024 次全表热 key 扫描 | **特定负载 10x+**：多 key 同分片/按分片聚合（首版默认关闭灰度）、热 key 零拷贝直写、`CLUSTER NODES`/`SLOTSMAPPING` 预编码**完整 RESP 字节**缓存、`FillSlots` 单次批量失效 | 按 Backend 聚合 + 预编码完整 RESP 字节快照 + 分片无锁缓存 + 批量失效 |
| **`codis-dashboard`（RDB 分析）** | 每 128 key 全量排序 `prefixStats` + 递归深拷贝 `flameRoot`（$O(N^2 \log N)$）；每 key 6 次格式化+整表排序；上传 `ParseMultipartForm` 落临时文件 | 本地 16,384 小 key 对照：仅去 128-key 快照，高基数已 **18.7x**（637ms→34ms），低基数 22.3ms→21.6ms | **高基数大 RDB 目标 50x–500x+**（随 key 数平方级放大）；低基数靠最小堆+推迟格式化+后续独立 4MB 缓冲/树结构优化提速 | D1a 进度/快照解耦 + 保序最小堆 TopN（保留精确前缀统计）；D1b 流式上传/拉取；D1c 4MB 缓冲与分字段精确合并 |
| **`codis-dashboard`（etcd 拓扑 & 槽位）** | `SlotMappings()` 1024 次串行 Get；批量创建 action 重复 1024×1024 扫最大序号；1024 次串行 Put 后立刻 1024 次回读 | 1024 次串行 etcd RTT；本地原型 1024 槽序号计算 ~500µs → 1.95µs（**256x**） | **单 product etcd 读 50x–500x**（1024 Get → 1 RTT），**序号计算 ~256x**，etcd 批写按 128 ops & `<=1MiB` 分批；端到端与 etcd 耗时分开度量 | `ReadPrefix` + `UpdateBatch`（含部分失败回读恢复）+ 序号单次计算 + 写穿缓存 |
| **`codis-dashboard`（Slot 迁移 / ACL / PITR）** | 迁移每批次持 `Topom.mu` 发 4×RPC 准入检查；ACL 发布按 Redis×User×Proxy 三层串行；PITR 停机窗口整文件复制最后 AOF 分段 | 迁移频繁阻塞全局锁；大集群 ACL 发布数百–数千串行 RTT；PITR 停机时间受大 AOF 拷贝拖长 | **迁移调度 10x+ / ACL 发布 10x–100x / PITR 快照阶段（reflink FS）100x+** | 准入缓存与长连接去锁 + ACL 有界并发+per-server pipeline + PITR `FICLONE`/reflink（带拷贝回退） |
| **`codis-shake`（跨集群迁移）** | `SCAN COUNT 1`；`UniqueQueue` 预分配 **1.6 GB/分片**空 channel；全局单 `chan func()` 闭包统计；`Debugf` 无条件 `e.String()`；重复 `Parse()`；每命令装箱 | `SCAN` 每游标 1 key；16 分片启动即吃 ~25.6 GB 堆；全分片争抢单统计协程 | **SCAN 模式目标 50x–200x**；**每分片队列内存缩减 >100x**；**SYNC/RDB 目标多倍至 10x（待 Linux 实测定标）** | `COUNT=2000` + 有界类型队列 + 批量 `DUMP` pipeline + 无锁分片统计 + 零拷贝直写 + 保序多连接写 |
| **`codis-fe`** | `GetNames()` 持锁扫 etcd 阻塞全部 `GetProxy()`；Transport 默认每 host 仅保留 2 条空闲连接；`/api/` 请求先打盘 `os.Open` | 高并发下代理转发排队、连接短命重建 | **高并发吞吐与尾延迟 10x+** | 异步刷新 + `atomic.Pointer` 无锁路由 + 专用 etcd 批量发现 + Transport 调优 + API 免探盘 + 内存静态资源 |
| **`codis-ha`** | 故障从库 `SHUTDOWN` 超时 30m 卡死循环；每轮只修 1 节点即 `return`；拉取全量 `Stats()`；受 Dashboard 1s 刷新周期制约 | 单故障 2.6–3.6s，多故障串行，黑洞 IP 假死 30 分钟 | **消除 30m 假死 + 多故障并发恢复 + 联合 Dashboard 探测优化实现亚秒级切换** | 2s 短超时异步清理 + 多组并发维护 + 轻量健康端点 + Dashboard 可配快速探活/按需复检 |
| **`codis-admin`** | `--config-dump`/`--config-restore` 1024 次串行 etcd 读写；CLI 冗余 `XPing` + 拉取全量 `Overview()` 过滤 | 导出/导入数秒–数十秒 | **元数据导入导出 50x–100x** | 复用 etcd 批量读/写原语 + 轻量列表接口 + 精简冗余握手 |

### 1.3 整体优化架构图

```mermaid
flowchart TB
  subgraph Shared["共享基础设施层 (S1–S5)"]
    S1["etcd 批量原语<br/>ReadPrefix + ReadBatch(Txn OpGet) + UpdateBatch(128 ops / <=1MiB)"]
    S2["rpc / httpx / redis 优化<br/>紧凑JSON + Gzip sync.Pool + 64 idle conn/host + INFO pipeline"]
    S3["Go 运行时优化<br/>runtime/metrics(去STW) + GOMEMLIMIT + PGO"]
  end

  subgraph Proxy["codis-proxy 数据面 (P1–P9)"]
    P1["无锁热路径 + 预编码快照<br/>Session 原子化 + 1ms fastClock + Slot Striped-RCU<br/>CLUSTER NODES / SLOTSMAPPING 预编码缓存"]
    P2["多 Key 聚合 + 能力无锁化<br/>稳定槽位同后端聚合 + FillSlots 批量失效<br/>HotKeyCache/QPS(带generation)/ACL/Mirror 无锁化"]
    P3["Raw RESP 帧直通 + 显式生命周期对象池<br/>绕过 AST 构造与二次序列化"]
    P4["Sharded Reactor (M4，由 M3 Linux Profile 门控)<br/>Per-Core epoll + 核内独占后端池 + FIFO重排 + 慢客户端背压"]
    P1 --> P2 --> P3 --> P4
  end

  subgraph Dashboard["codis-dashboard 控制面 (D1–D7)"]
    D1["RDB 分析重构<br/>D1a 进度/快照解耦 + 保序最小堆(保留精确前缀)<br/>D1b/c 流式上传 + 独立4MB缓冲/树合并"]
    D2["Topom 读/写隔离<br/>COW 无锁读 + topoWriteMu + (Epoch, Seq) 下发版本防护 + 序号 O(1)"]
    D3["Slot 迁移去锁 + ACL 并发 Pipeline + PITR Reflink 快照"]
  end

  subgraph Shake["codis-shake 迁移引擎 (K1–K6)"]
    K1["无锁分片统计 + 有界类型队列(省 1.6GB/分片)"]
    K2["SCAN COUNT=2000 + 批量 DUMP Flush + 去 Debugf/重复Parse + 零拷贝直写"]
    K3["保序多连接写(含跨key/DB/RDB→AOF栅栏+分片总限速) + 可选流式 RDB"]
    K1 --> K2 --> K3
  end

  subgraph Ops["运维组件 (O1–O3)"]
    O1["codis-fe: 异步发现(批量Txn) + 无锁路由 + Transport 调优 + 内存静态资源"]
    O2["codis-ha: 2s异步清理 + 并发多组修复 + 联动 Dashboard 快速健康探活"]
    O3["codis-admin: 批量 etcd 导入导出 + 轻量列表查询"]
  end

  Shared --> Proxy
  Shared --> Dashboard
  Shared --> Ops
```

---

## 2. 设计原则与不可破坏的不变量

所有性能优化必须守住以下底线，任何破坏以下契约的改动均视为缺陷：

1. **客户端协议与结果精确性**：
   - `codis-proxy` 保持 RESP2、固定 1024 slot、第一个 `{...}` hash tag + IEEE CRC32 路由，不改变错误前缀（`NOAUTH`、`ERR proxy qps limit exceeded`、`CROSSSLOT`）及多 DB / `ForcedDB` 语义。
   - 单客户端连接内请求响应**严格 FIFO 保序**；`codis-shake` 写端并行化时必须守住**单 key 顺序、跨 key/全局命令栅栏、DB 切换以及 RDB → AOF 阶段边界顺序**。
   - RDB 分析默认结果与当前实现保持**数值与同分排序完全一致**（`Size`/`Frequency` 相等时按 `Key` 字典序、再相等（跨不同 DB 同名 key）按**输入到达序号 `seq`** 稳定保序）；会改变精确结果的近似剪枝（如 `<others>` 桶）必须作为**显式 opt-in 开关**，默认关闭。
2. **管理面 HTTP 与元数据契约不变**：
   - 保留 `/api/topom/*` 与 `/api/proxy/*` 现有路径、`xauth` 鉴权、legacy `800` 错误状态码及已有 JSON 字段名；紧凑 JSON（去缩进空格）在 RFC 8259 下与现有解析器等价。
   - Coordinator 仅支持 etcd 3.7.x，`/codis3/{product}/*` key 布局、持久拓扑锁（`create_revision`）与 `/codis3/{product}/online-proxies/{token}` 30s lease 语义不变。
   - ACL 发布严格保持 **后端全部 Redis 应用 → 持久化 etcd revision → 下发 Proxy** 的三阶段顺序。
3. **并发安全与故障语义**：
   - 所有 Go 包必须通过 `go test -race ./cmd/... ./pkg/...`。
   - `Slot.blockAndWait()` 必须严格等待**所有已拿到旧路由快照的在途请求全部完成**，不允许任何旧路由请求在解锁后逃逸。
   - 任何写入到目标 Redis 的优化**不得丢弃写入错误反馈或跳过退出排空**（因此本方案明确**不采用** `CLIENT REPLY OFF`）。
   - 高风险重构（Raw Frame Passthrough、Multi-Key Aggregation、Sharded Reactor、流式 RDB）必须保留开关与旧路径回退能力。

---

## 3. 共享基础设施与构建/运行时层优化（S1–S5）

### S1. `pkg/models` 与 `pkg/models/etcd` 批量原语（含多批失败恢复契约）

- **现状锚点**：
  - `pkg/models/store.go:455-469`：`SlotMappings()` 循环 1024 次串行 `LoadSlotMapping`。
  - `pkg/models/store.go:487-545`：`ListGroup()` / `ListProxy()` 先 `List` 再 N 次串行 `Read`。
  - `pkg/models/etcd/client.go:339-407`：仅暴露单 key `Read`/`Update` 与仅返回 key 的 `List`。
- **设计方案**：
  1. 在 `pkg/models/client.go` 新增向后兼容、**读写解耦**的可选接口（批读接口独立于批写能力，避免 S1a 强绑定批写实现）：
     ```go
     // PrefixReader 单次前缀扫描返回 prefix 下的直接子 key -> value 映射（S1a 首批独立交付，适用于 slots/group/proxy）
     type PrefixReader interface {
         ReadPrefix(prefix string) (map[string][]byte, error)
     }

     // BatchReader 使用 etcd Txn(OpGet...) 一次批量读取指定的一组精确 key（适用于 FE/Admin 批量读各 product 的 /topom）
     type BatchReader interface {
         ReadBatch(paths []string) (map[string][]byte, error)
     }

     // BatchWriter 按 ops 上限与字节上限分批提交 etcd Txn(OpPut...)（S1b 独立交付）
     type BatchWriter interface {
         UpdateBatch(kvs map[string][]byte) error
     }
     ```
  2. `pkg/models/etcd/client.go` 分别实现 `PrefixReader`（S1a）与 `BatchReader` / `BatchWriter`（S1b）：
     - **`ReadPrefix(prefix)`**：单次 `Get(ctx, dir+"/", clientv3.WithPrefix())`，按 `directChildren`（[etcd/client.go](pkg/models/etcd/client.go#L409-L435)）语义识别直接子路径并提取直接子键的 `Value`；**若遇到仅存在深层嵌套键而直接子键本身不存在的情况**（例如仅存在 `group/group-0001/legacy` 而无 `group/group-0001`），必须显式保留该目录项缺失信号（例如在结果中标记 `nil` 或指示存在嵌套结构），绝不可静默滤掉把目录读成空；若底层 etcd 返回错误则直接向上透传。
     - **`ReadBatch(paths)`**：按确定性顺序切分（每批 `<= maxTxnOps` 默认 `128`，可配），每批一个只读 `Txn().Then(OpGet(p1), OpGet(p2), ...).Commit()`。用于 `codis-fe` / `codis-admin --dashboard-list` 批量读取多个 product 的 `/topom`：配合 `List("/codis3")` 整体 RTT 为 **`1 + ceil(产品数 / maxTxnOps)`**，消除逐产品串行 Read 且不拉取任何 slot 的 **value**（注：`List("/codis3")` 的 `WithKeysOnly()` 仍会扫描 `/codis3/` 下所有后代键名含 slot 键名并在客户端去重；若未来单 etcd 内 product 极多，可单独引入轻量产品索引前缀）。
     - **`UpdateBatch(kvs)`**：按 key 排序分批，同时受**双上限约束**：每批 op 数 `<= maxTxnOps`（默认 `128`，兼容小配置环境可下调）**且**单批序列化字节总和 `<= maxTxnBytes`（默认 `1 MiB`，在 etcd 默认 `--max-request-bytes=1.5 MiB` 下留足 protobuf/gRPC 头部余量）。
     - **多批提交的失败与应答丢失契约**：
       - 明确声明：超过单批上限的 `UpdateBatch`（如 1024 slot 切 8 批）在 etcd 侧**不是跨批次单事务**（与现有 1024 次逐条 `Put` 一样，本身即非跨 1024 槽单事务）。
       - 一旦第 $k$ 批失败或返回未知结果（超时/断连）：立即中止后续批次并返回明确错误；**调用方禁止写穿更新本地缓存，必须对本操作涉及的全部 key 标脏（或触发 `ReadPrefix` 线性一致回读）**，确保缓存与 etcd 真实已提交状态一致；幂等重试安全（`OpPut` 覆盖语义）。
  3. `pkg/models/store.go` 升级与严格兼容约束：
     - **`SlotMappings()`（S1a）**：优先走 `PrefixReader.ReadPrefix(s.SlotDir())`（1 RTT），**严格按原路径 `s.SlotPath(i)`（`0..MaxSlotNum-1`）查找并解码**，缺失槽位补齐 `&SlotMapping{Id: i}`（完全兼容稀疏槽位与无关键忽略语义）；任一已存在槽位 JSON 解码失败即刻返回错误；非 `PrefixReader` 实现回退旧循环。
     - **`ListGroup()` / `ListProxy()`（S1a）**：优先走 `PrefixReader.ReadPrefix`，**完整保留现有解码错误与必读语义**（空/损坏 JSON 均报错中止，目录为空返回空 map，etcd 错误直接透传）；**若 `ReadPrefix` 发现嵌套结构（存在深层键但直接子键缺失，如仅有 `group/group-0001/legacy`），立即回退旧 `List` + `Read(..., true)` 路径**，确保精确复现原有的 `ErrNotExist` 必读报错。
     - **验收对照**：使用同一份存量数据对照批读与旧读法，覆盖**稀疏槽位、嵌套深层键（如仅有 `group/group-0001/legacy`）、坏 JSON 与 etcd 错误**四种边界。
     - 新增 `Store.UpdateSlotMappings(slots []*SlotMapping) error` 走 `BatchWriter.UpdateBatch`（S1b）；将 `ValidateProduct`（`store.go:584`）的 `regexp.MustCompile` 提升为包级预编译变量。
  4. `pkg/models/modelstest` 同步实现 `PrefixReader`（S1a）与 `BatchReader` / `BatchWriter`（S1b，含中途失败注入用例）。
- **落地顺序**：**S1a 先独立交付只读 `PrefixReader`；S1b 再交付 `BatchReader` 与带完整失败回读测试的 `BatchWriter`**。

### S2. `pkg/utils/rpc/api.go` 序列化与 HTTP 连接池优化

- **现状锚点**：
  - `pkg/utils/rpc/api.go:191-193`：`apiMarshalJson` 使用 `json.MarshalIndent(v, "", "    ")`。
  - `pkg/utils/rpc/api.go:41-55`：`&http.Transport{}` 使用默认 `MaxIdleConnsPerHost = 2`（仅保留 2 条每 host 空闲复用连接，并发 >2 时多余连接用完即关闭并在下一轮重建 TCP），且每 60s 全量 `CloseIdleConnections()`。
  - `pkg/utils/rpc/api.go:285-294`：`ApiPutJsonWithTimeout` 每次调用新建 `&http.Client{}`。
- **设计方案**：
  1. `apiMarshalJson` 改为紧凑 `json.Marshal(v)`（终端可读缩进留在 `cmd/admin` 输出层）。
  2. 调优全局 `http.Transport`：`MaxIdleConns: 512`、`MaxIdleConnsPerHost: 64`、`IdleConnTimeout: 90 * time.Second`、`ReadBufferSize: 64KB`、`WriteBufferSize: 64KB`；移除每分钟全清协程，保留 `CloseDefaultClient()` 供退出清理。
  3. `ApiPutJsonWithTimeout` 复用全局 `client` + `context.WithTimeout` 替代每次分配 `http.Client`。

### S3. `pkg/utils/httpx/httpx.go` Gzip 池化

- **现状锚点**：`pkg/utils/httpx/httpx.go:97-124` 每次请求 `gzip.NewWriter(w)`（分配 ~800KB 压缩器状态）。
- **设计方案**：使用包级 `sync.Pool` 复用 `gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)`（`Reset(w)` / `Close()` / `Reset(io.Discard)`）；极短响应（如 `"OK"`）避免无意义压缩分配。

### S4. `pkg/utils/redis/client.go` 控制面 Redis 连接池优化

- **现状锚点**：`client.go:306-330` `InfoFull()` 串行发 `INFO` + `CONFIG GET maxmemory`（2 RTT）；`Pool.PutClient`（`L574-587`）无每地址最大空闲上限。
- **设计方案**：
  - `InfoFull()` 改为单次 pipeline 发送 `INFO` + `CONFIG GET maxmemory`（2 RTT → 1 RTT），同时提供纯 `InfoOnly()` 供低频 `maxmemory` 策略使用。
  - `Pool` 增加每地址空闲上限（默认 16），超出直接关闭。

### S5. 构建与 Go 运行时优化（跨组件生效）

- **去 STW 内存统计**：替换 `pkg/proxy/proxy.go:998` 的 `runtime.ReadMemStats(&r)` 为无 STW 的 `runtime/metrics.Read`（消除 `metrics.go` 每秒上报 JSON/InfluxDB/StatsD 以及 `/proxy` / `/proxy/stats` 接口触发的周期性 STW 尾延迟尖刺）。
- **现代 GC 治理**：保留 `proxy_heap_placeholder` 向后兼容，新增可选 `proxy_memory_limit` 接入 `debug.SetMemoryLimit`，配合 `GOGC` 调优替代旧版占位切片。
- **Go 1.26 PGO**：`Makefile` 支持检测/传入 `PGO_PROFILE`（如 `cmd/proxy/default.pgo`、`cmd/shake/default.pgo`），结合 Linux 压测 `cpu.pprof` 产出 PGO 收益（通常 8%–15% CPU 提升）。

---

## 4. `codis-proxy` 性能优化详细设计（P1–P9）

### 4.1 现状单请求开销剖析

单条常规 `GET k` 当前路径经历：
1. `redis/conn.go:95` `SetReadDeadline(time.Now().Add(...))` + `decoder.go:252-285` 分配 `[]*Resp` + 2×`*Resp` + 2×`[]byte`；
2. `session.go:206-214, 299, 321, 735-772` 调 `time.Now()` + 分配 `requestAlloc` + **4 次 `Session.mu` 锁**；
3. `forward.go:46, 74` + `backend.go:107-118`：`Slot.lock.RLock()` + `s.refs.Add(1)` + **`bc.sendMu.Lock()`** + `bc.senders.Add/Done` + `bc.input` channel 锁；
4. `request.go:154-202`：`RequestChan.lock` 加锁 4 次 + `sync.Cond.Signal()`；
5. `backend.go:522-533` + `conn.go:127,141`：协程切换 + 逐字段 RESP 编码 + `SetWriteDeadline(time.Now())` + `LastWrite=time.Now()` + `tasks` channel 锁；
6. `backend.go:454-473` + `session.go:246-273, 792`：协程切换 + 解码回包 AST + 编码回写 + `SetWriteDeadline` + `time.Now()` + 无复用对象进 GC。

### 4.2 关键设计决策（P1–P9）

#### P1. 热路径去锁与粗粒度时钟（`pkg/proxy/clock.go`、`session.go`、`redis/conn.go`）
1. **全局 1ms 粗粒度时钟**：单一后台 ticker 每 1ms 更新 `atomic.Int64`（`nowUnixNano`/`nowUnix`），随 `Proxy` 生命周期启停（`sharedWorker`）。`LastOpUnix`、`FlushEncoder.NeedFlush()` 读原子时钟；请求耗时按采样（如每 64 条采一次真实纳秒差）或 1ms 粗粒度统计，消除每请求 2–3 次 `time.Now()`。
2. **惰性 Deadline 刷新**：`connReader`/`connWriter` 记录上次设置 deadline 的秒级时间戳 `lastDeadlineSec`，仅当跨越 1 秒边界时才调 `Sock.SetReadDeadline/SetWriteDeadline`，减少 99.9%+ deadline 维护开销。
3. **`Session` 字段无锁化**：`Ops`、`LastOpUnix`、`database`、`authorized`、`lastOpStr`（存命令 ID `atomic.Uint16` 或只读字符串指针 `atomic.Pointer[string]`）改由 `loopReader` 单写、原子读，消灭每请求 4 次 `Session.mu`。

#### P2. 路由层 Striped-RCU 快照（修正旧版 `drain=nil` 竞态缺陷）
- **关键正确性约束**：不能使用“稳态 `drain=nil`、切换时发布新 `WaitGroup`”的方案，因为已经拿到旧路由指针但尚未 `PushBack` 的协程不会被新 `WaitGroup` 追踪，导致 `blockAndWait()` 提前放行并释放/关闭旧后端连接！
- **正确设计（Per-Stripe Atomic In-Flight Counter + COW Snapshot）**：
  ```go
  const slotStripeCount = 64 // 2的幂次，覆盖主流多核机器

  type slotStripe struct {
      inflight atomic.Int64
      _        [56]byte // 独立 64B cache line，消除伪共享
  }

  type slotState struct {
      id            int
      locked        bool
      switched      bool
      backendID     int
      backendBC     *sharedBackendConn
      migrateID     int
      migrateBC     *sharedBackendConn
      replicaGroups [][]*sharedBackendConn
      method        forwardMethod
  }

  type Slot struct {
      router  *Router
      id      int
      state   atomic.Pointer[slotState]
      stripes [slotStripeCount]slotStripe
      lockMu  sync.Mutex    // 仅冷路径 fillSlot 写者与 locked 阻塞等待使用
      unlockC atomic.Pointer[chan struct{}] // locked 时阻塞等待信号
  }
  ```
  - **热路径（完全无互斥锁、无跨核 cache line 争用）**：
    1. 选定本 session 固定条带 `stripe := &s.stripes[r.SessionID & (slotStripeCount-1)]`；
    2. **先递增条带计数** `stripe.inflight.Add(1)`（写屏障保证可见性）；
    3. 再读取 `st := s.state.Load()`；
    4. 若 `st.locked`：立即 `stripe.inflight.Add(-1)` 并走冷路径等待 `unlockC` 后重试；
    5. 否则将 `r.SlotStripe = stripe` 挂到 `Request` 上并转发；待后端回包 `setResponse` 时统一 `r.SlotStripe.inflight.Add(-1)`。
  - **冷路径 `blockAndWait()`（100% 强一致栅栏）**：
    1. 持有 `Router.mu` / `s.lockMu`，发布 `locked = true` 的新 `slotState` 到 `s.state.Store(...)`；
    2. 自旋 + 短退避等待 **全部 64 个条带的 `inflight.Load()` 总和归零**（顺序保证：任何在 Store 之前 `Load` 到旧 `state` 的读者必然已经先执行了 `inflight.Add(1)`；任何在 Store 之后进入的读者必然看到 `locked == true` 并立刻回退 `-1`！）；
    3. 总和归零后，没有任何协程持有旧路由在途请求，可安全释放旧 `sharedBackendConn` 并发布新快照。

#### P3. 队列、按 DB 懒建连与监听扩展（`pkg/proxy/request.go`、`backend.go`、`cmd/proxy/main.go`）
1. **SPSC 无锁环形队列替代 `RequestChan`**：单生产者（`loopReader`）+ 单消费者（`loopWriter`），cache-line 隔离 `head`/`tail`，仅空→非空时通过 1-buffered channel 唤醒，支持 `PopBatch` 批量取出，消灭每请求 4 次 `RequestChan.lock`。
2. **`BackendConn` 去 `sendMu` + 批量出队**：用无锁/分片 MPSC 环形队列 + 原子 `closed` 状态机替代 `sendMu + senders WaitGroup + input chan`；`loopWriter` 每次醒来批量出队最多 64–256 条请求一次编码写出并 `Flush()`。
3. **按 DB 懒建连（最高 16x 连接与 goroutine 缩减）**：
   - 现状 `backend.go:563-570` 对每个后端预建 `backend_number_databases (16) × parallel` 条连接与 32+ goroutine；在仅用 DB 0 的常见场景下 15/16 完全闲置。
   - 改为 `conns [MaxDB]atomic.Pointer[[]*BackendConn]`，仅首次访问某 DB 时通过 `initMu` 懒创建；`KeepAlive()` 仅巡检已创建的活跃 DB 连接。
4. **并行度与默认核数**：`backend_primary_parallel` 建议调优（并支持按 session/slot 亲和固定连接减少乱序与争用）；`cmd/proxy/main.go:124` 默认 `ncpu` 改为 `runtime.NumCPU()`（与 `--help` 一致），Linux 支持 `SO_REUSEPORT`。

#### P4. 多 key 命令按 Backend 分片聚合（`pkg/proxy/session.go`、`hot_key_cache.go`）
- **收益来源说明**：现有 `BackendConn` 已通过 `FlushEncoder` 走后端流水线，因此聚合收益主要来自将 N 个子请求压为 ≤M 个分片命令，大幅减少 `SubRequest` 分配、N 次编解码、N 次 `PushBack` 调度以及后端 N 次命令分发开销。
- **v1 兼容性边界与约束（严格修正）**：
  1. **适用前提**：仅对**稳定槽位（非迁移中、未锁定）**上、解析到**同一实际 `*BackendConn`** 的 key 进行合并；迁移中槽位上的 key 仍逐 key 走 `slotsmgrt` / `slotsmgrtExecWrapper`。
  2. **顺序与重复 key 语义**：记录每个聚合子命令中各槽位对应的原始位置 `origIdx`；对 `MGET k1 k1`、`EXISTS k1 k1`、`DEL k1 k1` 保留原始重复 key 列表传给单后端，与原生 Redis/Valkey 语义及现有拆分行为一致；`DEL`/`EXISTS` 聚合求和改用 `redis.Btoi64`（修复现有 `len(resp.Value) == 1` 单字符假设）。
  3. **错误形态与 ACL 原子性边界**：
     - 单后端合并后的 `MSET` 具有单分片原生原子性；在 `codis_acl_enabled = true` 下，若部分 key 触发 `NOPERM`，合并后的单条 `MSET` 会整条拒绝（避免半写副作用），错误文本直接透传后端原生 RESP error（与当前 `nkeys == 1` 分支行为一致）。
     - `MGET` / `DEL` / `EXISTS` 同样保留后端原生错误语义；由于同后端原生 `MSET` 改变了 ACL 拒绝时的返回值形态与半写行为，**首版提供配置开关 `proxy_multikey_aggregate` 且默认关闭（`false`）**，灰度回归需同时核对返回值、实际写入、迁移中路由栅栏与 Mirror 行为后再评估默认开启。
  4. **单分片零拆分快速路径**：若全部 key 落同一稳定 `*BackendConn` 且未命中热 key 缓存，直接原样转发父请求（0 子请求、0 `Coalesce`）。Mirror 仍保持原始 argv 仅镜像一次。

#### P5. 可选能力全链路无锁化（含降额失效与 `FillSlots` 批量失效）
1. **Hot Key Cache（`pkg/proxy/hot_key_cache.go` + `proxy.go:536`）**：
   - 改为 **64 分片表** + 每分片 `sync.RWMutex` + Clock 近似 LRU（命中仅原子置位 `accessed = 1`，**无需写锁移动链表**）。
   - 直接缓存**不可变预编码 RESP 字节**及只读 `*redis.Resp`，命中零拷贝返回（去掉 `append([]byte(nil), e.value...)`）。
   - **新增：`FillSlots` 批量失效**：当前 `proxy.go:536-548` 全量下发 1024 slot 时，每填 1 个 slot 就锁住整个 `HotKeyCache` 遍历全部条目（1024 次全表扫描！）。改为 `FillSlots` 收集本批受影响 slot 位图 `[16]uint64`（或缓存内按 slot 维护索引桶），**整批只执行 1 次失效扫描**，消除拓扑下发期间的读尾延迟毛刺。
2. **QPS Limiter（`pkg/proxy/qps_limiter.go`，含降额即时失效）**：
   - `limit` 较小（如 `< 1024`）时直接走单全局 CAS 精确扣减（100% 满足 `limit=5` 等边界精度）；
   - 高限额场景采用 64 个 cache-line 隔离分片子桶向全局主桶批量预借（32–64 token/次）；
   - **降额旧 token 即时失效**：全局维护单调递增 `gen atomic.Uint64`，每次 `SetLimit` 递增 `gen`；分片子桶持有 `localGen`，每次扣减前核对 `localGen == globalGen.Load()`，不等则立刻丢弃本地残余 token 并按新限额重借，彻底避免调低/关闭限流后旧 token 漏放。
3. **ACL 热路径（`pkg/proxy/session_auth.go`、`router.go`）**：
   - `SessionACLIdentity` 设为不可变结构体（`Stale` 抽为独立 `atomic.Bool`），`getACLIdentity()` 直接返回只读指针，消灭每命令 2 次 `Password` 切片拷贝与 `s.mu.RLock()`。
   - `Router.acl.snapshot` 与 `Router.userPools` 均改为 COW `atomic.Pointer`，热路径无锁 O(1) 查找。
4. **Mirror（`pkg/proxy/mirror.go`、`mapper.go`）**：
   - `OpFlag` 新增 `FlagMirrorDeny` 位，已知命令 O(1) 位判；`opmap` 改为已知命令固定原子数组 + 未知命令慢路径（去掉每命令 `opMu.Lock()`）；连接缓冲提至 128KB，reader 改用 P1 惰性 deadline。

#### P6. Raw RESP Frame Passthrough（零拷贝协议直通）
- 90%+ 常规单 key 命令在流式帧扫描器 `FrameScanner` 上直接提取 `(opID, opFlag, hashKeySlice, rawFrameBytes)`，非迁移、非本地、非改写路径跳过 `[]*redis.Resp` AST 构造，直接写出 `rawFrameBytes` 到后端；后端回包经 `RespFrameScanner` 校验帧边界与首字节错误标记（识别 `MASTERDOWN`/`LOADING`）后，直接将 `rawRespBytes` 写回客户端。
- 复杂命令（`MGET`/`MSET`/`DEL`/本地命令/迁移封装/HotKeyCache 回填）平滑走轻量 AST 路径。提供开关 `proxy_raw_passthrough`（默认开启，可回退）。

#### P7. 对象池化与明确的缓冲区生命周期 / 归还契约
- **明确所有权与释放时机（杜绝异步悬垂引用 / Use-After-Free）**：
  1. **`Request` 生命周期**：由 `session.loopReader` 从 per-session 自由链表/`sync.Pool` 借出 → 经 `BackendConn` 写回响应并唤醒 `session.loopWriter` → **`session.loopWriter` 必须在完成 `p.Encode`/`p.Flush`、`incrOpStats` 以及 `mirrorResponded` 全部步骤之后**，才清零指针字段并将 `Request` 归还池中（确保 `BackendConn` 与 `Session` 不再持有任何引用）。
  2. **`RawReq` 缓冲生命周期**：
     - 由 `session.loopReader` 从带引用计数 `refcnt atomic.Int32` 的 pooled slab/buffer 切分（初始 `refcnt = 1` 归 `Request` 持有，在 `BackendConn.loopWriter` 写出到 socket 后减 1 归还；若开启 Mirror，提交到 `mirrorSink` 前根据 `<=4KB` 紧凑拷贝或对 `>4KB` 大块执行 `refcnt.Add(1)`，由 `mirrorConn.pump` 写出/丢弃时执行 `Release()` 减 1，归零回池）。
  3. **`RawResp` 缓冲生命周期**：
     - 由 `BackendConn.loopReader` 从 pooled buffer 分配并移交所有权给 `Request`；若触发 `HotKeyCache` 回填，先拷出独立不可变缓存切片再由 `session.loopWriter` 在 `Flush` 到客户端后立即归还回池。
  4. **移除 `cgo_slice` Finalizer**：`unsafe2` 缓冲在 `Conn.Close()` 时显式 `Release()`，移除 `runtime.SetFinalizer` 开销。

#### P8. Sharded Event-Loop / Reactor 引擎（M4，由 M3 Linux Profile 门控）
- **投入门控**：先完成 M3 并在 Linux 真机（Valkey 9.2.1 多分片不打满后端条件）做全量压测与 `pprof`；若 Proxy CPU 调度/netpoller 仍为主要瓶颈且距离 10x 目标仍有缺口，则启动 M4。
- **架构核心设计（补齐跨后端重排与慢客户端背压）**：
  1. **引擎抽象与回退**：配置 `proxy_engine = "legacy" | "reactor"`，100% 复用 `Router`/Striped-RCU `Slot`/ACL/QPS/HotKeyCache/Mirror；非 Linux 平台自动回退 `legacy`。
  2. **Per-Core Share-Nothing 事件循环**：启动 `N = GOMAXPROCS` 个绑核 epoll Reactor，通过 `SO_REUSEPORT` 均分客户端 fd；每个 Reactor 持有**核内独占的非阻塞后端连接池**，单协程内完成 `read → FrameScanner → 无锁路由 → 批量 writev 后端 → 回包路由 → 批量 writev 客户端`。
  3. **跨后端响应 FIFO 重排（补齐关键机制）**：
     - 每个客户端连接维护固定上限（`session_max_pipeline`）的 **FIFO 在途环形槽位 `pendingRing`**；
     - 客户端发起请求时在 `pendingRing` 尾部占槽 `slotIdx`，将该 `(clientFD, slotIdx)` 压入目标核内后端连接的待回包队列；
     - 后端 A/B 乱序回包时各自将 `RawResp` 写入对应 `pendingRing[slotIdx]` 并标记 `ready = true`；
     - 仅当 `pendingRing` 头部连续槽位均为 `ready == true` 时，才按严格 FIFO 顺序摘出并追加到客户端写缓冲，保证跨多后端 pipeline 的严格客户端顺序。
  4. **慢客户端背压与隔离（补齐关键机制）**：
     - 当单个客户端的 `pendingRing` 达到高水位（如 `session_max_pipeline`）或其待写缓冲达到高水位（如 `max(session_send_bufsize*2, 256KB)`）时，Reactor 立即 `EPOLL_CTL_MOD` **摘除该 client fd 的 `EPOLLIN`**（停止继续读入新命令，只保留 `EPOLLOUT` 排空）；待水位降至低水位（50%）后恢复 `EPOLLIN`。
     - 若客户端持续写阻塞超过 `session_send_timeout`，Reactor 主动关闭该慢连接并回收其未写出缓冲，**绝不阻塞同核内其他客户端连接与共享后端连接**。
  5. **慢路径卸载**：同步迁移 `SLOTSMGRT`、防暴破 `AUTH`、`ACL DRYRUN` 等阻塞操作暂停该 client `EPOLLIN` 后投递到辅助 goroutine 池，完成后经 `eventfd` 通知原 Reactor 恢复写回。

#### P9. `CLUSTER NODES` 与 `SLOTSMAPPING` 预编码响应缓存（评审新增，含防旧回填与完整 RESP 字节缓存）
- **现状锚点与原型数据**：
  - `pkg/proxy/cluster_nodes.go:127-147, 358-379`：后台定时刷新拓扑，但每次 `CLUSTER NODES` 仍拷贝 `nodes` 切片并逐行 `fmt.Fprintf` + `net.SplitHostPort` + `strconv.Atoi`（32 节点原型每次约 **269 次分配**）。
  - `pkg/proxy/session.go:684-729`：每次 `SLOTSMAPPING`（无参）锁 `Router.mu.RLock` 拷贝全部 1024 slot 并构造数千个 `*redis.Resp`（每次 **9,119 次分配**，连同 RESP 编码 ~245µs；仅复用 `*redis.Resp` 树时降至 ~52µs / 4.7x，瓶颈转为编码器遍历数千节点）。
- **设计方案**：
  - **`CLUSTER NODES`（M1-4 / P9a 独立交付）**：在 `clusterNodesProvider.setNodes()` 刷新时一次性构建不可变 bulk 响应 `*redis.Resp` 存入 `atomic.Pointer`；请求到达时继续走现有鉴权、参数校验和现有编码器，直接复用只读响应对象（首版即交付 269 → 极低分配的已验证收益；完整 RESP 字节直写留给 `SLOTSMAPPING` 单独验收）。验收必须覆盖：`self` 模式、`all` 模式、刷新失败保留旧结果以及空结果回退到 `self` 节点。
  - **`SLOTSMAPPING`（防旧结果回填 + 完整 RESP 字节缓存）**：
    1. **严格防止懒重建旧结果回填（ABA / Stale Backfill）**：`Router` 维护单调版本号 `topoVersion atomic.Uint64`，每次 `fillSlot`（包含 `FillSlots` 批量下发**中途部分失败**前已生效的槽位）及 `SwitchMasters` 均在 `Router.mu` 内递增 `topoVersion` 并将缓存置 `nil`。缓存条目为 `slotsMappingCacheEntry{version uint64, resp *redis.Resp, rawBytes []byte}`；**首版让懒重建与失效共用 `Router.mu`（或在锁外构建后仅在 `Router.mu` / CAS 二次核对 `s.topoVersion.Load() == buildVersion` 时才发布）**，杜绝旧读线程在拓扑更新后把过时结果写回缓存。
    2. **缓存完整预编码 RESP 字节以争取 ≥10x 延迟收益**：不仅复用 `*redis.Resp` 树，更同步预编码全量 1024 槽的完整 RESP2 字节切片 `rawBytes []byte`（及按 slot 的偏移或轻量单槽构造），在 `session.loopWriter` 写出时支持 `rawBytes` 直写 `bufio2.Writer`，跳过 4000+ 节点的递归编码遍历。

---

## 5. `codis-dashboard` 10x–1000x 优化详细设计（D1–D7）

### D1. RDB 分析引擎重构（`topom_rdb_analysis.go`、`topom_rdb_analysis_api.go`、`topom_rdb_analysis_remote_fetch.go`）
- **根因锚点与实测佐证**：
  - `topom_rdb_analysis.go:41, 519-521`：`rdbAnalysisSnapshotInterval = 128`，每 128 key 全量排序 `prefixStats` + 递归深拷贝/排序整棵 `flameRoot`（$O(N^2 \log N)$）。本地 16,384 小 key 对照验证：仅将快照改为结束时导出，高基数样本即从 `637 ms → 34 ms`（**18.7x**），大样本随 key 数呈平方级进一步放大。
  - `topom_rdb_analysis.go:601,610,629,683,690-716`：每 key 4–6 次 `HumanString()` + 整表 `slices.SortStableFunc` + 两次 `splitAnalysisKey`。
  - `topom_rdb_analysis_api.go:46`：`req.ParseMultipartForm(rdbAnalysisMultipartMemoryMax)` 在超过 32MB 时**先落 OS 临时文件**，再由 `StartUpload` 拷贝第二遍到 `uploads/`，再由 `parseJob` 读第三遍！
- **详细方案（拆分为 D1a 首批收窄 + D1b 流式上传 + D1c 缓冲与树结构合并）**：
  1. **D1a（M1-1 首批定稿）：进度与全量快照解耦 + 带 `seq` 的稳定最小堆 TopN（保留现有精确前缀统计）**：
     - **进度与快照解耦**：运行中仅更新轻量进度 `BytesRead`/`ObjectsRead`/`TotalSize`（节流更新）；`TypeSummary`/`DBSummary`/`TopBigKeys`/`TopHotKeys`/`PrefixSummary`/`FlameGraph` 仅在任务完成时导出（可选按 ≥5s 节流提供运行中预览）。
     - **严格保序的最小堆 TopN（覆盖跨 DB 同名 key 的输入序号 tie-break）**：`topBigKeys` / `topHotKeys` 用容量 `TopN` 的 `container/heap` 最小堆，每条记录额外保存递增的输入到达序号 `seq int64`。比较器**严格保留原 `slices.SortStableFunc` 的三层顺序**：先比 `Size`/`Frequency`（小者优先淘汰）→ 相等比 `Key` 字典序（大者优先淘汰）→ **再相等（例如不同 DB 存在同名 key）比 `seq`（后到达者即 `seq` 大者优先淘汰）**，最终输出与原实现 **100% bit-for-bit 一致**；先与堆顶 O(1) 比较剪枝，移除循环内 `HumanString()` 推迟至导出时计算。
     - **保留现有 `prefixStats` 与分隔符归一化语义**：已通过源码与反例核实——当 `foo` 为 10 B、`foo:bar` 为 20 B 时，`analysisPrefixes`（`topom_rdb_analysis.go:720`）因 `len(parts) <= 1` 跳过 `foo`，使 `db0:foo:*` 为 **20 B、1 个 key**，而 `flameRoot`（`L757`）的 `foo` 节点计入自身加后代为 **30 B**。因此 D1a **明确不做前缀统计与火焰图合并，保留现有 `prefixStats` 聚合与分隔符归一化逻辑**，确保零语义漂移。
  2. **D1b（M1 第二批）：真流式上传与远程拉取**：
     - **上传入口协同改造**：实测现有 FE 代码 [rdb-analysis.js](cmd/fe/assets/rdb-analysis.js#L912-L913) 先 `append('file')` 后 `append('options')`。需双侧协同：① 调整 `rdb-analysis.js` 改为先 `append('options')` 后 `append('file')`；② 服务端 `RDBAnalysisUpload`（`topom_rdb_analysis_api.go:35-68`）改用 `req.MultipartReader()` 逐 part 消费——当 `options` 先于 `file` 到达时直接流式解析（零落盘）；当旧客户端/脚本仍先发 `file` 后发 `options` 时，仅落**一次**受控临时文件至 `uploads/`（仍消除 `ParseMultipartForm` + `StartUpload` 的双重落盘拷贝）待 `options` 读毕再解析。
     - **Remote Fetch 流式解析**：支持从 `rsp.Body` + `io.LimitedReader` + `bufio.Reader` 直接流式喂给 RDB decoder，零中间落盘。
  3. **D1c（后续独立优化，按实测收益推进）**：
     - **4 MB 读取缓冲**：`bufio.NewReaderSize(file, 4<<20)` 单独对照度量 I/O 收益。
     - **精确的前缀/火焰图树合并与单次分隔符扫描**：若后续合并 `prefixStats` 与 `flameRoot`，每个树节点必须**分别保存 `selfSize`/`selfCount` 与 `descendantSize`/`descendantCount`**（火焰图导出 `selfSize + descendantSize`，而 `dbN:prefix:*` 前缀统计仅导出 `descendantSize`/`descendantCount`），保证上述 `foo` + `foo:bar` 场景仍 100% 精确一致。
     - **高基数剪枝作为显式 Opt-In**：新增可选参数 `max_children_per_node`（默认 `0` 表示精确统计不改变结果；运维分析超高基数 UUID key 防止 OOM 时可显式开启 `<others>` 归并）。

### D2. Coordinator 批量读写、序号 $O(1)$ 与写穿缓存（`topom_slots.go`、`topom_cache.go`、`context.go`）
1. **接入 S1 批量读写**：`refillCacheSlots`/`Group`/`Proxy` 走 `ReadPrefix`（1 RTT）；`SlotsAssignGroup` / `SlotsAssignOffline` / `SlotsRebalance` / `SlotCreateActionSome` / `SlotCreateActionRange` 收集变更槽位后走 `UpdateSlotMappings`（分批 Txn）。
2. **修复 `maxSlotActionIndex()` $O(N^2)$ 反复扫描（M1-3 / D2a 独立交付）**：
   - 锚点：`topom_slots.go:85-160, 746` + `context.go:56-63`。批量创建 1024 个槽位计划时，原代码每建 1 个就重扫 1024 槽（~105 万次遍历）。
   - 优化：**只把最大序号 `nextIndex := ctx.maxSlotActionIndex()` 移到循环前计算一次**，循环内直接递增；**完整保留原遍历顺序、etcd 写入顺序与失败行为**。约 **256x**（~500µs → 1.95µs）为本地原型中仅计序号计算阶段的收益，端到端耗时在验收中单独记录。
3. **写穿与失败回读**：`UpdateSlotMappings` 全部批次成功后写穿更新 `s.cache.slots`；任一批次失败/未知时对涉及槽位标脏，触发下次 `ReadPrefix` 线性一致回读。

### D3. Slot 迁移执行器去锁与吞吐提升（`topom_action.go`、`topom_slots.go`、`topom_valkey_check.go`）
- **根因锚点**：`topom_action.go:78-84` 每批次调用 `newSlotActionExecutor(sid)` → 持 `Topom.mu.Lock()` → `checkSlotActionServers` 串行发 4 次网络 RPC（2×`INFO` + 2×`SLOTSINFO`）。
- **详细方案**：
  1. `serverAdmissionCache`（独立锁，记录 `addr -> {verifiedAt, runID}`，TTL 60s）：`GroupAddServer` 与 `SlotActionPrepare` 首次进入强制实时校验（守住 D12 防线），迁移循环内命中缓存不再发 4×RPC；节点重启/断连立即失效重检；所有校验网络 I/O 移出 `Topom.mu`。
  2. `processSlotAction` 进入 `ActionMigrating` 后在循环外持有复用连接与 `currentDB`，循环内仅原子检查 `action.disabled` 与 `topoVersion`，**完全不抢 `Topom.mu`**。
  3. 调优默认异步迁移批次参数（`migration_async_maxbulks: 200→500`、`migration_async_numkeys: 500→2000`，保持可配置）。

### D4. `Topom` 读写分离与 Proxy 侧下发版本防护（Proxy 级任期拦截 + Per-Slot 序号 + 受控恢复）
- **为什么不能用 slot KV 的 `ModRevision` / `Header.Revision`（评审关键反例）**：
  1. **迁移先下发、失败再回滚无新 etcd 提交**：`SlotActionPrepare`（[topom_slots.go](pkg/topom/topom_slots.go#L263-L279)）先将 `Prepared` 下发给 Proxy，成功后才写 etcd；若下发超时，它会立刻再发一条 `Preparing` 回滚。两条下发的路由负载不同（前者指向目标且锁定，后者指向源端且未锁定），但中间**没有任何新的 etcd 提交**——若用 slot KV revision 且仅做 `<` 判定，迟到的 `Prepared` 会因同版本覆盖已生效的 `Preparing` 回滚！
  2. **仅 Group 变化（`GroupPromote`）时 slot KV 原地不变**：[topom_group.go](pkg/topom/topom_group.go#L257-L275) 仅修改 group 并触发 `resyncSlotMappings`，slot KV 本身并未写入，其 `ModRevision` 完全不变。
- **正确设计（无锁读 + 串行拓扑写 + Proxy 级任期拦截 + Per-Slot 序号）**：
  1. **只读 API 100% 无锁**：维护不可变拓扑快照 `topoSnapshot` 存放在 `atomic.Pointer[topoSnapshot]`；`Stats()`、`Slots()`、`Overview()`、`GetACL()`、`hotKeyCacheFanoutTargets()`、`codisTopologySnapshot()` 直接无锁读取快照，彻底消除慢写操作对监控、FE、HA、热 key 广播的阻塞。
  2. **拓扑写操作按域串行化**：slot / group / proxy / sentinel 拓扑写经 `topoWriteMu` 串行推进；耗时非拓扑操作（RDB 分析、PITR、数据迁移、Stats 采集、Slot 搬迁循环）彻底移出 `topoWriteMu`。
  3. **Proxy 侧 `(DispatchEpoch, DispatchSeq)` 下发版本防护（首版严格限定于 Dashboard 发出的 `FillSlots`）**：
     - **适用范围与 Sentinel 边界**：
       - 本版本协议**首版严格限定于 Dashboard 经 HTTP API 发出的 `FillSlots`**；
       - `SwitchMasters` 由各 Proxy 的本地 Sentinel watcher 触发（[proxy.go](pkg/proxy/proxy.go#L664-L680)），无法领取 Dashboard 的下发序号，因此**不纳入 `(DispatchEpoch, DispatchSeq)` 校验，也不改动 Proxy/Slot 版本水位**；Sentinel 与 Dashboard 之间的路由优先级与协调语义单独定义，保持现有 Sentinel 故障切换行为不变。
     - **版本定义**：在 `models.Slot` 新增可选下发版本字段 `DispatchEpoch int64`（`json:"dispatch_epoch,omitempty"`）与 `DispatchSeq int64`（`json:"dispatch_seq,omitempty"`）：
       - **`DispatchEpoch`（Dashboard 持锁代次）**：直接取现有 `/topom` 持久锁的 `LockOwnership.CreateRevision`（[store.go](pkg/models/store.go#L130-L137)），不同任期 Dashboard 的代次天然严格区分；
       - **`DispatchSeq`（下发序号）**：Dashboard 进程内单调递增计数器，**每次产生新的 `FillSlots` 下发意图均递增**（包含 `Prepared`、超时后的 `Preparing` 回滚、`Migrating`、`Finished`、`GroupPromote` 仅 Group 变化下发等）。
     - **两级校验规则（Dashboard 任期按 Proxy 拦截，同任期序号按 Slot 比较）**：
       - **第 1 级：Proxy（`Router`）级任期拦截 `proxyMaxEpoch`**：一旦新 Dashboard 对任意槽位（如 slot 1）生效，Proxy 级 `proxyMaxEpoch` 立即推进到新 `DispatchEpoch`；此后旧 Dashboard 对**任意其他槽位（如尚未更新过的 slot 2）**发来的迟到 `FillSlots` 因 `m.DispatchEpoch < proxyMaxEpoch` 直接被拒绝（`stale_epoch`），杜绝跨任期残留槽位被旧 Dashboard 覆写。
       - **第 2 级：同任期 Per-Slot `(lastEpoch, lastSeq)` 校验**：当 `m.DispatchEpoch >= proxyMaxEpoch` 时，对批内每个槽位独立比较：
         - `m.DispatchEpoch > slot.lastEpoch` → 接受并更新该槽位 `(lastEpoch, lastSeq)`；
         - `m.DispatchEpoch == slot.lastEpoch` 且 `m.DispatchSeq < slot.lastSeq` → 拒绝该槽位过期下发（`stale_seq`），不影响同批/异批其它槽位；
         - `m.DispatchEpoch == slot.lastEpoch` 且 `m.DispatchSeq == slot.lastSeq` → 比较规范化路由负载（忽略版本字段）：**同内容幂等重放返回成功，不同内容返回冲突错误**；
         - `m.DispatchEpoch == slot.lastEpoch` 且 `m.DispatchSeq > slot.lastSeq` → 接受并推进该槽位 `lastSeq`。
     - **兼容入口、防绕过与恢复手顺（D4 首版移出在线 `--force` 改路由，绝不降低或归零水位）**：
       - **本地启动 `--fillslots` 与滚动升级前旧 Dashboard**：在 Proxy 尚未建立任期水位（`proxyMaxEpoch == 0`）时，允许无版本请求（`Epoch == 0 && Seq == 0`）生效，保证平滑启动与升级兼容；
       - **防无版本 HTTP 请求绕过（D4 首版不提供在线 `--force` 改路由）**：一旦 `proxyMaxEpoch > 0`，**拒绝所有无版本 HTTP `FillSlots` 请求**（包括在线 `codis-admin --proxy=... --fillslots=...`），**首版移出在线 `--force` 直接改路由入口**（因为保留水位如 `(100,10)` 仍可能被先前已发出的 `(100,11)` 覆盖，而降低水位又会放行旧高版本请求）；所有在线路由变更统一经当前持锁 Dashboard 下发；
       - **标准协议级恢复路径（etcd 快照恢复 / revision 回退）**：① **先隔离旧发送方**（停止/摘除旧 Dashboard）；② **建立严格高于旧方所有已签发任期的新任期**——通过 etcd 快照恢复时的 `--bump-revision` 使新 `/topom` 锁的 `CreateRevision` 严格高于旧任期上限；③ 由新任期 Dashboard 执行全量 `FillSlots` 同步。该路径在**协议层**严格保证「旧任期迟到请求即使在恢复后到达也会被 `stale_epoch` 拒绝」；
       - **受控重启 Proxy 手顺（独立运维兜底，保证前提不同）**：若运维未做 `--bump-revision` 而选择重启 Proxy 接受较低的恢复任期（如旧任期 100 → 恢复任期 80），重启后的 Proxy 不再记忆旧任期 100，**该手顺的安全性完全依赖“旧发送方及其全部在途请求已彻底隔离并排空”的运维前提**，与上述提高任期的协议级保证严格区分、单独记录。
  4. **强制验收路径（独立留在第二批，与第一批解耦定稿）**：至少覆盖 ① **`SlotActionPrepare` 先下发 `Prepared` → 超时 → `Preparing` 回滚 → 迟到 `Prepared` 被拒绝**；② **仅 Group 变化（`GroupPromote`）时 slot KV 不变但路由凭新 `(Epoch, Seq)` 正确更新且拒绝迟到旧下发**；③ **Proxy 级任期拦截**：新 Dashboard 仅更新 slot 1 后，旧 Dashboard 对 slot 2 的迟到下发被拒绝；④ 同版本同内容幂等 / 同版本异内容报冲突；⑤ 无版本 HTTP 防绕过（`proxyMaxEpoch > 0` 后拒绝无版本 `FillSlots`）；⑥ **提高任期恢复验收**：**通过 `--bump-revision` 建立高于旧方全部已签发任期的新任期完成全量同步后，旧高版本请求到达并被拒绝**；⑦ Sentinel 本地 `SwitchMasters` 不受 Dashboard 版本校验阻断。

### D5. Stats 刷新减负（修正 `StatsSimple` 事实偏差）
- **现状核正**：`topom_stats.go:133` 的 `RefreshProxyStats` **已经在使用 `StatsSimple()`**（`flags=0`，不触发 `StatsRuntime` 和 `StatsCmds`）。
- **真正需要优化的点**：
  1. `RefreshRedisStats`（`topom_stats.go:77`）调用 `InfoFull()` 每秒向每台 Redis 发 2 次串行 RTT（`INFO` + `CONFIG GET maxmemory`）→ 改为走 S4 的 pipeline 或把 `CONFIG GET maxmemory` 降频至 30s 采集一次（每秒仅 1 次 `INFO`）。
  2. `newRedisStats` / `newProxyStats`（`topom_stats.go:33-56, 128-150`）目前超时的 goroutine 没有传 `context.WithTimeout` 取消底层请求，慢节点会泄漏/堆积 goroutine → 传入带超时的 `ctx` 及时终止挂起调用。
  3. 支持可配 `stats_refresh_period`（默认 `1s`，HA 快速切换场景可下调至 `200ms–500ms`，见 O2）。

### D6. Dashboard ACL 并发 + Pipeline 发布（评审新增）
- **现状锚点**：`pkg/topom/topom_acl.go:302-365, 413-434` 存在**三层全串行**：逐 Redis 节点串行 → 每节点内新建连接并逐 ACL 用户串行 `ACL SETUSER`/`DELUSER` → 逐 Proxy 串行 `SetACL`。64 节点 × 50 用户 × 20 Proxy ≈ 3,284 次串行 RTT！
- **设计方案**：
  - 严格守住三阶段顺序：**Stage 1 全部 Redis 节点成功 → Stage 2 持久化 etcd revision → Stage 3 全部 Proxy 下发**。
  - **Stage 1 优化**：复用 `redis.Pool`（免除每次建连 `PING`），对所有目标 Redis 节点做**有界并发 fan-out**（默认并发 16）；单节点内将 `ensureBackendServiceUser` + 全部 `ACL SETUSER` + `ACL DELUSER` 合并为一个 **pipeline**（单节点 N+1 RTT → **1 RTT**），逐条校验每条命令回包，任一失败立即中止并返回精确错误。
  - **Stage 3 优化**：对所有目标 Proxy 做并发 fan-out（对齐 `resyncSlotMappings` 模式），汇总全部失败 token 到 `sync_status` 保持幂等重试语义。
- **预期收益**：大集群 ACL 发布从数百/数千串行 RTT 降至 **~2–4 并行 RTT（10x–100x+）**。

### D7. PITR 停机窗口内 AOF Reflink / COW 快照（评审新增）
- **现状锚点**：`pkg/topom/topom_pitr_run.go:384-415`，`stepSnapshot` 在 `SHUTDOWN` 停机窗口内对 `job.LastSegmentFile` 执行完整字节流 `copyFile`，大 AOF 分段会显著拉长业务不可用时间。
- **设计方案**：
  - 由于 `snapshotDir` 与 `AofDir` 已设计在同一文件系统（父目录同级），封装 `cloneOrCopyFile(src, dst)`：
    - **Linux**：优先调用 `unix.IoctlFileClone(dstFd, srcFd)`（`FICLONE`，XFS/Btrfs/支持 reflink 的文件系统下 $O(1)$ 毫秒级完成）；
    - **macOS**：优先尝试 `clonefile`（APFS 下 $O(1)$ 完成）；
    - **透明回退**：遇到 `EOPNOTSUPP`/`EXDEV`/`EINVAL` 等不支持场景，自动回退到带大缓冲（4MB）的 `copy_file_range` / `io.CopyBuffer` 完整复制，**不改变任何安全边界与漂移检测语义**。

---

## 6. `codis-shake` 性能优化详细设计（K1–K6）

> 注：`pkg/shake` 源自 RedisShake v4.8.0，本节全部改动同步登记到 [pkg/shake/README.md](../pkg/shake/README.md)。

### K1. 无锁分片统计替换全局 `chan func()`（`pkg/shake/status/status.go`）
- **现状锚点**：`status.go:25-54` 每条命令读、写各分配 1 个闭包塞进全局唯一 `ch = make(chan func(), 1000)`，由单个 goroutine 串行操作 map，彻底锁死多核多 shard 扩展性。
- **设计方案**：废除热路径 `chan func()`；将常见 128 个 Redis 命令映射为固定下标 `[128]atomic.Uint64`（其余归入 `sync.Map`），零闭包分配、零跨协程串行点，1s 定时器原子聚合计算 OPS。

### K2. SCAN 模式批处理 + 消除 1.6 GB/分片空队列（`scan_standalone_reader.go`、`UniqueQueue.go`、`client/redis.go`、`migration/spec.go`）
- **现状锚点**：
  1. `scan_standalone_reader.go:34` + `worker.go:248`：`Count` 默认 `1`，游标链每次 RTT 仅扫 1 个 key。
  2. `scan_standalone_reader.go:80` + `UniqueQueue.go:17`：**预分配容量 1 亿的 `chan interface{}` = 1.6 GB/分片**（16 分片 Codis 源端瞬间吃掉 **25.6 GB 内存**！），外加每 key 两次 `mc.lock`、装箱与桥接协程。
  3. `scan_standalone_reader.go:268-269` + `client/redis.go:196-206`：虽然 `dump()` 和 `restore()` 已由两个 goroutine 通过 `needRestoreChan(1024)` 重叠收发，但 `Send()` 每次强制 `Flush()` 仍产生每 key 2 次独立 `write()` syscall。
- **设计方案**：
  1. **有界类型队列替代 `NewUniqueQueue(100000000)`**：
     - 容量改为可配默认 **`65536`**（每分片仅 ~1–2 MB，内存直接缩减 **>800x**），且改为强类型 `dbKey` 队列消除 `interface{}` 装箱；
     - 在非 `KSN` 模式（纯 `ModeScan`）下无需维护无界去重 `set map`（`RESTORE REPLACE` 幂等，且省掉 2 次 mutex + 中间协程）；`KSN` 开启时使用有界去重队列。
  2. **提高 `SCAN COUNT` + 批量 `DUMP/PTTL` Flush**：
     - `ScanReaderOptions.Count` 默认升至 **`2000`**（并在 `Spec.Advanced` 暴露 `ScanCount`）；
     - `client.Redis` 增加 `SendNoFlush` / `SendStringsNoFlush`，`dump()` 每攒批 128–256 个 key 或队列为空时统一 `Flush()` 一次；
     - 支持 `ScanDumpParallel`（默认 `4`）多连接并行消费 `needDumpQueue`。

### K3. 消除热路径无条件 `e.String()` 与重复 `e.Parse()`（`redis_standalone_writer.go`、`worker.go`）
- **现状锚点**：
  - `redis_standalone_writer.go:141, 160`：`log.Debugf(..., e.String())` 在 `INFO` 级别下仍先执行 `strings.Join(e.Argv, " ")` 拼接大 `RESTORE` 二进制载荷**两次/命令**。
  - `worker.go:118, 130`：无 Lua function 时仍执行 2 次 `e.Parse()` 并计算 Codis 不使用的 CRC16 `CalcSlots`。
- **设计方案**：
  - `pkg/shake/log` 暴露原子级 `IsDebugEnabled()`，全部热路径 `Debugf` 加守卫跳过 `e.String()`；
  - `config.Opt.Filter.Function == ""` 时跳过 `luaRuntime.RunFunction(e)` 与第二次 `e.Parse()`；
  - 仅目标为原生 Redis Cluster 时计算 CRC16 `CalcSlots`。**（实施期修正，见下）**

### K4. 零拷贝 RESP 直写与大 I/O 缓冲（`entry/entry.go`、`client/redis.go`）
- 为 `proto.Writer` 增加 `WriteStringSlice(argv []string) (int64, error)` 直接写入 `bufio.Writer`，彻底消除 `Entry.Serialize()` 的 `bytes.Buffer` + `proto.Writer` + `[]interface{}` 三次堆分配；
- `client.NewRedisClient` 的 `bufio.Reader`/`bufio.Writer` 缓冲从 `4KB`/`32KB` 统一提升至 **`256KB`**（可配至 1MB）。

### K5. 保序多连接写端 + 智能 Flush + 共享分片限速（明确弃用 `OffReply`）
- **现状锚点**：每目标分片 1 条连接；靠 10ms ticker Flush（`L101`）；`UnansweredBytes` 反压用 `time.Sleep(1ms)`（`L130`）；固定走 `ratelimit.Take()`（`L140`）。
- **设计方案（严格保序与零错误丢失）**：
  1. **明确不使用 `CLIENT REPLY OFF`**：`OffReply` 会丢失目标端写入错误，且现有 `Close()`（`redis_standalone_writer.go:69`）在 `offReply=true` 时直接跳过排空等待。本方案全程保留完整回复校验与优雅排空。
  2. **同目标分片多连接保序写（`WriterParallel`，默认 `4`，可配 `1..16`）**：
     - 单 key 命令按 `hash(key) % WriterParallel` 路由到固定写车道（**同 key 严格 FIFO 保序**）；
     - **显式栅栏（Barrier）机制**：遇到以下四类边界时，先等待本目标分片全部 `WriterParallel` 车道排空（`Flush` + 全部 inflight 应答收完），再执行边界命令：
       1. 无 key 全局命令（`FLUSHALL`/`FLUSHDB`/`SWAPDB`/`SCRIPT` 等）；
       2. 跨多 key 且落入不同车道的命令（如 `MSET`/`DEL`/`RENAME`）；
       3. DB 切换边界（或每车道独立维护各自 `currentDB`，单车道内独立 `SELECT`，无需全局栅栏！）；
       4. **RDB → AOF 切换边界**（Reader 在 RDB 结束时发出显式 `BarrierEntry`，确保全部全量 `RESTORE` 落盘后再回放增量 AOF，杜绝旧 RDB 覆盖新 AOF！）。
  3. **每目标分片总限速守恒**：`TargetRedisMaxQPS` 若配置为正数，由该目标分片的 `WriterParallel` 条车道**共享同一个限速器**（按小批量借用降低锁竞争），不把用户配置的 QPS 上限放大 N 倍；若 `TargetRedisMaxQPS == 0`（不限速）则跳过 limiter。
  4. **智能 Flush 与条件变量反压**：队列空或累计 64KB/256 条立即 `Flush()`（配 1ms 兜底）；用 `sync.Cond` 替代 `time.Sleep(1ms)`。

### K6. 可选 RDB 流式解析（`sync_standalone_reader.go`）
- `ModeRDB` 与（可选）`ModeSync` 支持 `StreamRDB` 开关（默认在 `ModeRDB` 下开启，大集群 `ModeSync` 保守默认关闭、可显式开启）：通过有界内存管道（如 64MB 环）边收网络 RDB 边送 `rdb.NewLoader` 解析，省去整份 RDB 先写盘再重读盘的双倍磁盘 I/O；反压超时风险高时随时切回落盘模式。

---

## 7. `codis-fe` / `codis-ha` / `codis-admin` 优化详细设计（O1–O3）

### O1. `codis-fe`（`cmd/fe/main.go`）
1. **无锁路由表 + 异步发现 + 专用批量 etcd 查询**：
   - `ReverseProxy` 改为后台 5s 定时刷新 + `atomic.Pointer` 无锁发布 `routes` 与 `names`，`GetProxy()` 与 `GetNames()` 完全无锁，etcd 抖动零影响。
   - `DynamicLoader.Reload()` 采用 **`List("/codis3")`（1 RTT 拿 product 列表，注：仍拉取键名去重）+ S1 `ReadBatch([]string{LockPath(p)...})`（`ceil(M / maxTxnOps)` 次 RTT 批量拉取各 product 的 `/topom`）**，总计 `1 + ceil(M / maxTxnOps)` 次 RTT，消除逐产品串行 Read 与任何 slot value 传输。
2. **反向代理 `Transport` 调优**：`MaxIdleConns: 512`、`MaxIdleConnsPerHost: 128`、`IdleConnTimeout: 90s`，移除每分钟 `CloseIdleConnections()` 协程。
3. **API 免探盘 + 静态资源内存缓存**：
   - `ServeHTTP` 对 `/list` 及带 `?forward=` 的代理请求直接路由，**不再先执行失败的 `os.Open()` 磁盘 syscall**；
   - 启动时将静态资源载入只读内存缓存（含预压缩 gzip 字节 + `ETag`/`Cache-Control`）。

### O2. `codis-ha`（`cmd/ha/main.go` + `pkg/topom` 联动）
1. **消除 30 分钟黑洞卡死**：`cmd/ha/main.go:305` 下线异常从库后尝试 `SHUTDOWN` 改为 **`2s` 短超时 + 异步 goroutine 执行**，绝不阻塞 HA 主循环。
2. **多故障并发修复**：`Maintains()` 不再修复单个 proxy/slave 后提前 `return`，对独立故障 proxy 与不同 group 的 slave/master 恢复并发推进。
3. **联动 Dashboard 实现真正亚秒级故障切换**：
   - 仅改 HA 轮询间隔无法突破亚秒限制，因为 Dashboard 的 `RefreshRedisStats`（`pkg/topom/topom.go:284`）固定每秒刷新一次；
   - 因此采取**双侧联动**：
     1. Dashboard 新增轻量健康端点 `GET /api/topom/health/{xauth}`（只返回 proxy 在线状态与各 server 的 `role`/`master_addr`/`master_link_status`/`master_link_down_since_seconds`/`error`/`timeout`，体积缩小 95%+）；
     2. Dashboard 支持配置 `stats_refresh_period`（可调至 `250ms–500ms`），并支持可选查询参数 `?probe=1` 在 HA 首次观测到疑似异常时触发 Dashboard 对目标 group 的**即时定向探活复检**（200ms 超时），确认宕机后立即 promote，真正把端到端故障恢复压到 **<1s**。

### O3. `codis-admin`（`cmd/admin/admin.go`、`dashboard.go`）
1. `--config-dump`、`--config-restore`、`--dashboard-list` 全面接入 S1 的 `ReadPrefix` / `ReadBatch` / `UpdateBatch`，大集群导出导入耗时从数秒降至 **<50ms**。
2. 精简 `newTopomClient()` 的冗余 `XPing()` 握手（减少 1 次串行 RTT）；`--list-group` / `--list-proxy` 优先走轻量端点而非拉取全量 `Overview()`。

---

## 8. 调整后的分期实施路线（按 ROI 与证据驱动排序）

吸纳评审建议，将**确定性最高、改动面小、收益立即可量化**的项前置至 M1，并为高投入的 M4（Proxy Reactor）设置明确的 **Linux Profile 决策门禁**：

### Milestone 1（M1）：高确定性速胜包（分两批独立交付、逐项验收）
- **M1 第一批（4 个独立小变更，评审签字通过，逐个实施与验收）**：
  1. **M1-1（D1a）**：Dashboard RDB 分析进度与全量快照解耦 + 带 `seq` 的稳定最小堆 TopN + 推迟 `HumanString()`（**保留现有精确前缀统计与分隔符归一化**，前缀/火焰图合并与 4MB 缓冲拆出首批）
  2. **M1-2（S1a）**：独立只读接口 `PrefixReader` 单 product etcd 批读（`SlotMappings()` 按原路径补齐缺失槽位、`ListGroup()`/`ListProxy()` 保留解码错误与必读语义；遇到嵌套深层键如仅有 `group/group-0001/legacy` 时回退旧读法；同存量数据对照稀疏槽位/嵌套键/坏 JSON/etcd 错误）
  3. **M1-3（D2a）**：批量创建槽位迁移计划仅将 `maxSlotActionIndex` 移至循环前计算一次，保留原遍历/写入/失败顺序（序号计算原型 ~256x，端到端单独记录）
  4. **M1-4（P9a）**：Proxy `CLUSTER NODES` 刷新时构建不可变 bulk `*redis.Resp` 缓存，请求保留现有鉴权/参数校验/编码器（覆盖 `self`、`all`、刷新失败保留旧结果、空结果回退）
- **M1 第二批（控制面深度治理与剩余速胜项，D4 已按最终口径定稿）**：
  5. **P9b + P5（批量失效）+ S5（去 STW）**：`SLOTSMAPPING` 版本防旧回填 + 完整预编码 RESP 字节缓存（单独验收能否突破 ≥10x）、`FillSlots` 热 key 缓存单次位图失效、`runtime/metrics` 替换 `ReadMemStats`
  6. **D1b + D1c**：RDB 上传流式化（协同 `cmd/fe/assets/rdb-analysis.js` 调整 `options` 先于 `file` + 服务端 `MultipartReader` 兼旧顺序单次落盘）+ Remote Fetch 流式解析；4MB 缓冲单独度量，后续按需推进分字段精确合并 `prefixStats`/`flameRoot`
  7. **S1b + D2b + O3**：独立 `BatchReader` / `BatchWriter`（`UpdateBatch` 双上限 + 中途失败回读恢复）+ Admin 导入导出提速
  8. **D3 + D4 + D5 + D6 + D7**：Slot 迁移去锁与准入缓存、`Topom` 无锁读 + `topoWriteMu` + Proxy 级 `maxEpoch` 任期拦截 & per-slot `DispatchSeq` 防护（限定 Dashboard `FillSlots`、首版移出在线 `--force`、提高任期恢复并单列受控重启手顺）、ACL 并发+Pipeline 发布、PITR Reflink 快照
  9. **S2 + S3 + S4 + O1 + O2**：`rpc` 紧凑 JSON + Transport 调优、`httpx` Gzip 池、FE 异步无锁路由 + API 免探盘、HA 修复 30m 超时 + 并发修复 + 联动 Dashboard 快速健康端点

#### M1 第一批实施记录（2026-12-05）

> 状态：**4 项全部实施完成并通过本地验收**（改动保留在工作树，未提交）。所有倍数均为 macOS/arm64（Apple M2 Pro）本地实测，**不构成 Linux 真机验收结论**；正式倍数仍以 V0-Pre–V8 矩阵在 Linux 真机 Valkey 9.2.1 上的对照数据为准。

| 项 | 实施内容（文件） | 本地实测 | 验收方式 |
| :--- | :--- | :--- | :--- |
| **M1-1（D1a）** | `pkg/topom/topom_rdb_analysis.go`：运行中仅 `updateProgress`（`BytesRead`/`ObjectsRead`/`TotalSize`/`DBCount`，仍按 128 节流），`TypeSummary`/`DBSummary`/`TopBigKeys`/`TopHotKeys`/`PrefixSummary`/`FlameGraph` 改为 `parseJob` 结束时一次性导出；TopN 改为容量 `TopN` 的 `container/heap` 最小堆 + 递增 `seq`，比较器严格复现原三层顺序（指标 → `Key` → `seq`）；`HumanString()` 全部移出每 key 热循环。**`prefixStats` 与 `flameRoot` 未合并**（保留分隔符归一化与精确前缀统计） | 16,384 小 key 基准：`36.3 ms → 15.6 ms`（≈**2.3x**），`625,915 → 395,184 allocs/op`（−37%） | 与旧稳定排序逐条对拍（含 TopN 边界、`Size`/`Frequency` 平局、**跨 DB 同名 key 的 `seq` tie-break**、随机对拍）；`foo`(10B)+`foo:bar`(20B) 仍为 `db0:foo:*`=20B/1key、火焰节点=30B |
| **M1-2（S1a）** | `pkg/models/client.go` 新增只读可选接口 `PrefixReader`；`pkg/models/etcd/client.go` 实现单次 `Get(dir+"/", WithPrefix())`，对「直接子键缺失但存在深层嵌套键」显式保留 `nil` 标记；`pkg/models/store.go` 的 `SlotMappings()` 走 1 RTT 且**仍严格按 `SlotPath(i)` 解码、缺失补 `&SlotMapping{Id:i}`**，`ListGroup()`/`ListProxy()` 命中前缀读、遇 `nil` 标记**立即回退旧 `List`+`Read(...,true)`** 以复现 `ErrNotExist`；`ValidateProduct` 正则提升为包级；`modelstest` 同步实现 | 1024 槽 `SlotMappings()`：1024 次串行 Get → **1 次前缀扫描** | 同一存量数据新旧路径对照：**稀疏槽位 / 嵌套深层键（仅 `group/group-0001/legacy`）/ 坏 JSON / etcd 错误** 四类边界全部一致，并断言非 `PrefixReader` 客户端回退 |
| **M1-3（D2a）** | `pkg/topom/topom_slots.go`：`SlotCreateActionSome` / `SlotCreateActionRange` / `SlotsRebalance` 三处批量循环的 `maxSlotActionIndex()` 移至循环前计算一次后递增；遍历顺序、etcd 写入顺序与失败行为不变 | 1024 槽序号计算阶段：`941 µs → 2.2 µs`（≈**421x**，超过 ≥100x 判据）；端到端耗时未单独度量 | 与「逐次重算最大值」的旧算法对拍（`SlotCreateActionRange` + `SlotsRebalance` 真实路径），并断言索引在升序槽位上严格递增 |
| **M1-4（P9a）** | `pkg/proxy/cluster_nodes.go`：`setNodes()` 刷新时一次性构建不可变 bulk `*redis.Resp` 并以 `atomic.Pointer[clusterNodesState]` 发布（节点切片 + 响应对象同批替换）；请求路径**保留现有鉴权、参数校验与编码器**；完整 RESP 字节直写按设计留给 P9b | 32 节点 `CLUSTER NODES`：`267 allocs / 11.5 µs` → **`0 allocs / 12.2 ns`** | 与冻结的旧格式化逻辑逐字节比对，覆盖 **`self` / `all` / 刷新失败保留旧结果 / 空结果回退 `self`**；并发刷新 `-race` 通过 |

**验收命令与结论**：`gofmt -l pkg cmd` 无输出；`go vet ./pkg/models/... ./pkg/topom/... ./pkg/proxy/...` 通过；`go build ./cmd/... ./pkg/...` 通过；`go test -race -count=1 ./cmd/... ./pkg/...` 中**本次改动涉及的 `pkg/models`、`pkg/models/etcd`、`pkg/models/modelstest`、`pkg/proxy`、`pkg/topom` 及全部 `cmd/*` 全部 ok、0 data race**。

**偏差与遗留（必须知悉）**：
1. **D1a 的 18.7x 原型数字未在本机复现**：文档中 `637 ms → 34 ms` 来自另一份样本与口径；本机 16,384 小 key 基准为 `36.3 ms → 15.6 ms`（2.3x）。高基数大样本的平方级放大仍需按 V4 在 Linux 真机复测。
2. **行为变化（设计内）**：RDB 分析任务**运行中不再导出部分摘要**（仅进度字段按原节流更新），摘要类字段在任务完成前为空；FE 运行中预览需据此适配。
3. **既有竞态阻塞 V0 判据（与本次改动无关）**：`go test -race` 全量运行时 `pkg/shake`（`TestShakeSyncStandaloneReaderIncremental`）与 `pkg/migration`（`TestRunPathHashRoutesPerShard`）报 DATA RACE，根因同一处——`pkg/shake/reader/sync_standalone_reader.go` 中 `sendReplconfAck`（L622）与 `receiveAOF`（L530）并发读写同一字段。已在 `git archive HEAD` 解出的干净副本（补 `bin/codis-server` 使集成用例不被跳过）上复现，确认**先于本次改动存在**；该用例仅在 `bin/codis-server` 已构建时执行。修复属 `pkg/shake` 范畴（K 项在 M2），**在修复前 V0「100% 通过、0 data race」无法达成**。
4. **S1a 的 `nil` 标记语义**：etcd 将「空存储值」同样编码为 nil `Value`，因此 `nil` 标记同时覆盖「仅嵌套深层键」与「存在的空值子键」两种情形；两者都触发 `List`+`Read(...,true)` 回退，行为与旧路径一致（已在 `pkg/models/client.go` 与 `store.go` 注释中固化该契约）。
5. **未纳入本批（按设计留在后续）**：`prefixStats`/`flameRoot` 分字段精确合并、4MB 读取缓冲（D1c）、`max_children_per_node` opt-in（D1c）、`SLOTSMAPPING` 预编码（P9b）、`BatchReader`/`BatchWriter`（S1b）。

#### M1 第二批实施记录（2026-12-05）

> 状态：**除 D3 外全部实施完成并通过本地验收**（改动保留在工作树，未提交）。所有倍数均为 macOS/arm64（Apple M2 Pro）本地实测，**不构成 Linux 真机验收结论**；正式倍数仍以 V0-Pre–V8 矩阵在 Linux 真机 Valkey 9.2.1 上的对照数据为准。凡未达文档目标者均如实标注。

| 项 | 实施内容（主要文件） | 本地实测 | 备注 |
| :--- | :--- | :--- | :--- |
| **P9b** | `pkg/proxy/router.go` + `session.go`：`Router.topoVersion` 在 `fillSlot`（含 `FillSlots` 中途失败前已生效槽位）与 `SwitchMasters` 持写锁递增并置空缓存；`slotsMappingCacheEntry{version, resp, rawBytes}`；懒重建在 `Router.mu` 下二次核对版本后才发布（杜绝旧回填）；`rawBytes` 直写客户端 | 1024 槽全量：`466,587 ns/op / 17,315 allocs` → **`1,108 ns/op / 0 allocs`**（相对本机旧路径 ≈421x；相对文档 245µs 原型基线 ≈221x，**≥10x 达标**） | 直写前强制 `Flush(true)` 以保序；与旧编码逐字节比对 + 真实管道测试 |
| **P5-1** | `pkg/proxy/hot_key_cache.go` + `proxy.go`：64 分片 + 每分片 `RWMutex` + Clock 近似 LRU（命中仅原子置 `accessed`）；缓存不可变预编码 RESP，命中零拷贝；`FillSlots` 以 `[16]uint64` 位图**整批只做 1 次失效扫描** | 命中 64B：`56ns/1 alloc` → `36.5ns/0 alloc`；命中 64KB：`6.45µs` → `47.6ns`（≈135x）；`FillSlots` 1024 槽 + 失效：`6.25ms`（1024 次全表扫描）→ **`68.5µs`（1 次）**（≈91x，**≥10x 达标**） | 小 value 命中延迟仅 1.5x（收益是消除分配与全局写锁）；淘汰victim 身份由精确 LRU 变为 Clock 近似（设计要求） |
| **P5-2** | `pkg/proxy/qps_limiter.go`：小限额（`<1024`）单全局 CAS 精确扣减；高限额 64 条 cache-line 隔离分片批量预借；`gen` 单调递增 + 分片 `localGen` 校验，**降额/关闭后旧 token 即时作废** | 小限额 `20.3ns → 13.2ns`（1.5x）；高限额并行 `131.8ns → 70.8ns`（1.86x） | **未达 ≥10x**：进程级精确预算的下限是单次共享 cache-line CAS（≈75M ops/s，已远超 Proxy 需求）；与旧浮点桶做 5000 次决策 × 6 限额差分对拍一致 |
| **P5-3** | `pkg/proxy/session_auth.go` + `router.go`：`SessionACLIdentity` 不可变化（`Stale` 抽为 `atomic.Bool`），`getACLIdentity()` 无锁返回只读指针；`Router.acl.snapshot` 与 `userPools` 改 COW `atomic.Pointer` | 每命令身份读取：`38.4ns / 2 allocs / 88B` → **`0.33ns / 0 allocs / 0B`**（≈118x，**≥10x 达标**） | 明文口令缓冲不再就地清零（不可变身份可能仍被在途请求引用）；并发 `SetACL` 由互斥串行改为原子交换线性化 |
| **P5-4** | `pkg/proxy/mapper.go` + `mirror.go`：新增 `FlagMirrorDeny` 位（已知命令 O(1) 位判）；`opmap` 改已知命令固定原子数组 + 未知命令慢路径；连接缓冲 8KB → 128KB | 命令查找 `27.5ns → 9.8ns`（2.8x）；未知命令冷路径 `29.8ns → 37.1ns`（**0.8x 回归**） | 未知命令回归是为保持「按命令名精确判定」语义；全量 230 条已知命令与旧实现逐一比对一致 |
| **S5** | `pkg/proxy/proxy.go`：`runtime.ReadMemStats`（STW）→ `runtime/metrics.Read`；新增可选 `proxy_memory_limit` → `debug.SetMemoryLimit`（`proxy_heap_placeholder` 与 `GOGC` 不变）；`Makefile` 增加 `PGO_PROFILE` / `check-pgo` / `pgo-info` | —（STW 消除为尾延迟性质，Linux 真机验证） | `general.lookups` 无 `runtime/metrics` 等价项，恒为 0；`gc.total_pausems` 由直方图桶中点推导（偏差 0.09%）；`gc.cpu_fraction` 口径改为含暂停；`config/proxy.toml` 已按 `--default-config` 重新生成 |
| **D1b** | `cmd/fe/assets/rdb-analysis.js`（`options` 先于 `file`）+ `topom_rdb_analysis_api.go`（`MultipartReader` 逐 part 消费；options 先到 → 零落盘流式解析；旧顺序 → 仅落**一次**受控临时文件）+ `topom_rdb_analysis_remote_fetch.go`（`rsp.Body` + `LimitedReader` + `bufio` 直喂 decoder） | 39.2MB 上传：旧路径 **2 文件 / 78.4MB** → options 先到 **0 文件**、旧顺序 **1 文件 / 39.2MB**；远程拉取零中间落盘 | **行为变化**：options 先到时上传请求时长包含解析；远程拉取在无 `Content-Length` 时超限由同步 `800` 变为任务错误（同文案）；`rdbAnalysisMultipartMemoryMax` 已不再使用 |
| **D1c** | `topom_rdb_analysis.go`：`bufio.NewReaderSize(source, 4<<20)` | 16K key（≈1.3MB）本地文件：`15.78ms → 16.03ms`，**无可测收益**，且 `+4.19MB/op` | 结论：本样本下 4MB 缓冲**无收益**；大样本/网络流仍需按 V4 复测。是否保留请运维确认 |
| **S1b + D2b** | `pkg/models/client.go` 新增 `BatchReader`/`BatchWriter`；`etcd/client.go` 实现 `ReadBatch`（≤`maxTxnOps` 分批只读 Txn）与 `UpdateBatch`（**op 数 ≤128 且序列化字节 ≤1MiB 双上限**、失败即中止后续批次并返回显式错误）；`store.go` 新增 `UpdateSlotMappings` + 脏项 `*Into` 回填；`topom_cache.go`/`topom_slots.go` 接入并**仅在全部批次成功后写穿**，失败则整操作标脏 + 线性一致 `ReadPrefix` 回读 | 按 250µs/RTT 模型（内存 client，**非真实 etcd**）：`SlotMappings` 读 1024→1 RTT（端到端 ≈284x）；1024 槽写 1024→8 txn（≈95x）；本地 CPU 反而 +1.15–1.21x（构建 map/排序/编码），收益全部来自 RTT | **两处错误文案变更**（多键事务无法归因到单键）：`restore slots failed`、`store: update slots failed`；逐键回退路径仍输出原文案 |
| **O3** | `cmd/admin/admin.go` + `dashboard.go`：`--config-dump` 走 3 次前缀扫描、`--config-restore` 走批量写、`--dashboard-list` 走 `List` + `ReadBatch`；去掉 `newTopomClient()` 冗余 `XPing`；`--list-group`/`--list-proxy` 改用 `Stats()` 而非全量 `Overview()` | `--config-dump` ≈186x、`--config-restore` ≈59x（同一 RTT 模型） | CLI 输出仍为缩进 JSON，逐字节比对一致 |
| **S2** | `pkg/utils/rpc/api.go`：`apiMarshalJson` 改紧凑 `json.Marshal`；Transport `MaxIdleConns 512 / PerHost 64 / Idle 90s / 读写缓冲 64KB`；移除每分钟全清协程（保留 `CloseDefaultClient()`）；`ApiPutJsonWithTimeout` 复用全局 client + `context.WithTimeout` | 代表性 proxy-stats 载荷 `387B → 184B`（−52.5%） | 已核实无调用方依赖缩进形式；`/api/*` 路径、`xauth`、`800`、字段名不变 |
| **S3** | `pkg/utils/httpx/httpx.go`：包级 `sync.Pool` 复用 `gzip.NewWriterLevel(io.Discard, BestSpeed)`（`Reset`/`Close`/`Reset(io.Discard)`） | 单响应 `67–74µs / 1.08MB` → **`4.7–4.9µs / 4.5KB`**（≈15x，分配字节 ≈240x 下降） | **偏差**：设计要求「极短响应避免无意义压缩分配」，实现以池化 + 惰性获取消除分配，**未跳过 gzip**（跳过会改变 `Content-Encoding` 线上行为）；需确认口径 |
| **S4** | `pkg/utils/redis/client.go`：`InfoFull()` 改单次 pipeline（`INFO` + `CONFIG GET maxmemory`，2 RTT → 1 RTT）并提供纯 `InfoOnly()`；`Pool` 增加每地址空闲上限（默认 16） | 往返数 2 → 1（管道探针证明） | 结果与旧串行计算 `reflect.DeepEqual` |
| **D5** | `pkg/topom/topom_stats.go` + `topom.go` + `config.go`：每秒仅 `InfoOnly()`，`CONFIG GET maxmemory` 降频至 30s 并缓存合并；`newRedisStats`/`newProxyStats` 传 `context.WithTimeout` 真正取消挂起调用；每地址至多一个在途采集（不再堆叠 goroutine）；新增 `stats_refresh_period`（默认 1s，下限 100ms） | 字段与 `InfoFull()` 结果 `reflect.DeepEqual` | `maxmemory` 最长 30s 陈旧（设计内）；采集路径每 server 保留一条受预算约束的连接 |
| **O2（HA）** | `cmd/ha/main.go`：故障从库 `SHUTDOWN` 由 30m 同步改为 **2s 短超时 + 异步 goroutine**；`Maintains()` 不再修单个即 `return`，独立故障 proxy 与不同 group 的 slave/master **并发修复**；疑似故障先经 `?probe=1` 定向复检再 promote | 黑洞 IP 下 `Maintains` `709.6µs`（旧为同步 30m 超时）；真实 `SHUTDOWN` 实测 `2.0019s`；多故障（3 故障 + 2 promote）单轮 `103.2ms`（旧串行约 25s） | 保留不重复 promote、不 promote 不健康节点、`Promoting.State` 守卫；HA 稳态仍拉全量 `Stats()`（改用 `/health` 需轻量拓扑源，列为后续）；`cmd/ha` 新用例在全量并发跑中偶发失败 1 次（单独跑稳定），需复测 |
| **O2（Dashboard 侧）** | `pkg/topom/topom_api.go`：新增 `GET /api/topom/health/{xauth}`（仅 proxy 在线状态 + 各 server `role`/`master_addr`/`master_link_status`/`master_link_down_since_seconds`/`error`/`timeout`），支持 `gid=` 与 `?probe=1`（200ms 定向即时复检） | health 载荷 `379B` vs `Stats()` `39,469B`（≈104x 更小）；`?probe=1` 往返 `201.8ms` | 端到端切换估算：轮询 ≤250ms + 探活 200ms + promote RPC ≈ <450ms（**未在真机集群实测**）；`?probe=1` 对 >200ms 慢节点偏激进，仅在缓存已判故障后触发 |
| **D6** | `pkg/topom/topom_acl.go`：Stage 1 复用 `redis.Pool` + **有界并发 16** fan-out，单节点合并 service user + 全部 `ACL SETUSER` + `ACL DELUSER` 为**一条 pipeline**（N+1 RTT → 1 RTT），逐条校验回包；Stage 3 并发 fan-out 并汇总全部失败 token；**三阶段顺序严格不变** | 16 节点 × 20 用户 × 8 Proxy：Stage 1 `336 → 16` RTT、`109.5ms → 2.46ms`（≈44x）；Stage 3 `8 → 1` RTT、`19.6ms → 2.63ms`（≈7.4x）；端到端 `130.6ms → 5.1ms`（≈25x） | 单节点内「首错即停」粒度变化：整批已发出，后续命令可能已生效（pipeline 固有）；错误文案在原前缀后追加 `: <命令>: <redis 错误>` |
| **D7** | `pkg/topom/topom_pitr_clone.go` + `clone_linux.go`（`FICLONE`）/ `clone_darwin.go`（`clonefile`）/ `clone_other.go`（透明回退 4MB 缓冲复制） | 128MB 末段：clone `0.31–0.56ms` vs 旧流式复制 `60–110ms`；强制回退 `102–213ms`（字节一致） | 本机 APFS **支持 reflink**；非 reflink 文件系统上回退路径与旧实现同量级（设计内）。`golang.org/x/sys` 已在 `go.mod`，未新增依赖、未跑 `go mod tidy` |
| **O1** | `cmd/fe/main.go` + `assets.go`（新）：后台 5s 刷新 + `atomic.Pointer` 无锁发布 routes/names；发现走 `List("/codis3")` + `ReadBatch`（`1 + ceil(M/maxTxnOps)` RTT，无 slot value）；Transport `512/128/90s` 并移除每分钟清连接；`/list` 与 `?forward=` 免探盘；静态资源启动时载入只读内存缓存（含预压缩 gzip + `ETag`/`Cache-Control`） | 6 并发、注入 etcd 延迟：0ms 抖动 `1084 → 1095 rps`（≈1.0x）；250ms 抖动 `809 → 1095 rps`（≈1.34x，p99 `17.6ms → 9.3ms`）；1s 抖动 `11 → 1095 rps`（≈100x，p99 `5.01s → 7.2ms`）；FE→dashboard 建连 `3058 → 5` | **≥10x 仅在 1s 抖动场景达成**；健康 etcd 下吞吐持平，收益体现在「etcd 抖动零阻塞」与连接复用；权威 ≥10x 结论仍需 Linux 真机 `wrk`/`hey`。内存代价：83MB 资源树常驻（gzip 双份，RSS≈193MB，启动 +1.9s）；首个快照改为异步发布，首个刷新周期内可能返回空表 |
| **D4 前半** | `pkg/topom/topom_snapshot.go`（新）+ `topom.go`/`topom_cache.go` 等：不可变 `topoSnapshot` 存 `atomic.Pointer`，`Stats()`/`Slots()`/`Overview()`/`GetACL()`/`hotKeyCacheFanoutTargets()`/`codisTopologySnapshot()` **100% 无锁**；slot/group/proxy/sentinel 拓扑写经 `topoWriteMu` 串行，RDB 分析 / PITR / 数据迁移 / Stats 采集 / 槽位搬迁循环**均在 `topoWriteMu` 之外**；锁序 `topoWriteMu → mu → context.hosts` | 700ms 慢写进行中：旧路径 `Health` 阻塞 `701ms` → `Stats()` `331ns`、`Overview()` `1.28µs`、`GetACL()` `113ns`、`Slots()` `49.1µs`、`/api/topom/stats` `0.40ms`（V6 判据 <50ms 达标） | `Health` / QPS-limit 等仍持锁（未在要求列表内）；每次已提交写操作会深拷贝 1024 槽发布快照（写路径数十 µs，不在读路径） |
| **D4 后半** | `pkg/models/slots.go`（`DispatchEpoch`/`DispatchSeq`）+ `pkg/proxy/{slots,router,proxy}.go`（`proxyMaxEpoch` 任期拦截 + 每槽 `(lastEpoch,lastSeq)` 校验 + 幂等/冲突判定）+ `pkg/topom/{topom,topom_proxy}.go`（`CreateRevision` 为 epoch、进程内单调 `dispatchSeq`，每次 `FillSlots` 意图递增）+ `cmd/admin`（在线 `--force` 改路由入口移出） | **7 条强制验收路径全部通过**（`Prepared`→超时→`Preparing` 回滚→迟到 `Prepared` 被拒；仅 Group 变化；Proxy 级任期拦截；同版本幂等/异内容冲突；无版本防绕过；提高任期恢复后旧高版本被拒；Sentinel `SwitchMasters` 不受阻断）+ `blockAndWait` 栅栏用例 | **运维可见变更**：① `proxyMaxEpoch > 0` 后拒绝一切无版本 HTTP `FillSlots`；② 在线 `--force` 改路由入口移出（本树 proxy 模式本就未允许，已固化为契约测试）；③ 新错误 token `stale_epoch` / `stale_seq` / `dispatch_conflict`；④ 恢复路径：协议级 `--bump-revision` 提高任期 + 全量同步，与「受控重启 Proxy」运维兜底严格区分（后者安全性依赖旧发送方已彻底隔离排空） |
| **D3** | `pkg/topom/topom_admission.go`（新）+ `topom_valkey_check.go` + `topom_action.go` + `topom_slots.go` + `topom_group.go`：独立锁的 `serverAdmissionCache`（`addr -> {verifiedAt, runID}`，TTL 60s），`GroupAddServer` / `SlotActionPrepare` **首次进入仍强制实时校验（D12 防线）**，迁移循环命中缓存**零 RPC**；重启（`run_id` 变化）/断连（stats 报 error/timeout 或批次失败）**立即失效重检**；全部校验网络 I/O 移出 `Topom.mu`；`processSlotAction` 循环内仅原子检查 `action.disabled` 与拓扑快照指针，**完全不抢 `Topom.mu`**；默认 `migration_async_maxbulks 200→500`、`migration_async_numkeys 500→2000`（仍可配） | 每批准入 RPC `4 → 0`（热态）；单批耗时冷态 `≈105µs` → 热态 `≈20–28µs`（≈4.2–5.4x）；迁移进行中 `/api/topom/stats` 最坏 `1.49–2.29ms`（`-race` 下 `18.4ms`），**V6 判据 <50ms 达标** | 真实 keys/s **未测**（无 Linux 真机与真实 Valkey 后端，伪造数字无意义，须按 V6 在 Linux Valkey 9.2 复测）；准入缓存为**进程级**（按后端地址键控，进程重启即空）；`Preparing` 入口的准入校验提前到 resync 之前（更严格，双失败路径下准入错误优先）；`config/dashboard.toml` 已按 `--default-config` 重新生成 |

**验收命令与结论**：`gofmt -l pkg cmd` 无输出；`go vet` 各包通过；`go build ./cmd/... ./pkg/...` 通过；`go test -race -count=1 ./cmd/... ./pkg/...` 中本次改动涉及的 `pkg/models`、`pkg/models/etcd`、`pkg/models/modelstest`、`pkg/proxy`、`pkg/proxy/etcdonline`、`pkg/proxy/redis`、`pkg/topom`、`pkg/utils/*` 与全部 `cmd/*` 均 `ok`、0 data race（`pkg/proxy`、`pkg/topom` 已连续 3–4 轮复跑）。

**既有阻塞项已解除（2026-12-06）**：`pkg/shake`（`TestShakeSyncStandaloneReaderIncremental`）与 `pkg/migration`（`TestRunPathHashRoutesPerShard`）的 DATA RACE 已修复，**全量 `go test -race ./cmd/... ./pkg/...` 现已 100% 通过、0 data race，V0 判据达成**。根因与修法见 [§8 M1 决策点结论](#m1-决策点结论2026-12-06) 第 1 项：读者侧 `stat` 结构加 `statMu` + 整体快照（保持状态端口 JSON 逐字节不变），写者侧数值计数改 `sync/atomic` 快照读取，cluster writer 的可变 `stat` 切片改为每次新建；测试侧改为每协程独占一个 `*redis.Client`（`pkg/utils/redis.Client` 仍为单协程契约，未改）。

#### M1 决策点结论（2026-12-06）

> M1 实施完成后共暴露 6 个需决策点，其中第 1 项为**既有缺陷**（与本次改动无关），其余 5 项为设计口径与实现取舍。结论如下，**真机（Linux）验收统一推迟到 M1–M4 全部阶段任务跑完之后**。

| # | 决策点 | 结论 | 依据 |
| :--- | :--- | :--- | :--- |
| 1 | `pkg/shake` / `pkg/migration` 既有 DATA RACE 阻塞 V0「0 data race」 | **立即修复**（2026-12-06，M2 之前先行落地） | 根因：`sync_standalone_reader.go` 的 `stat` 字段被 `receiveAOF`（写）/ `sendReplconfAck`（读）/ `status` 1s ticker（`StatusString`/`StatusConsistent` 读）跨协程无锁访问；测试侧另有单 `*redis.Client` 被多协程共享（`Client.Do` 写 `c.LastUse`）。先于本次全部改动存在，已在干净 HEAD 副本复现 |
| 2 | S3「极短响应避免无意义压缩分配」是否跳过 gzip | **保留现状：始终 gzip，以 `sync.Pool` 池化 + 惰性获取消除分配** | 跳过压缩会改变 `Content-Encoding` 线上行为，违反本文「不得改变 wire 可见行为」不变量；设计原意（消除分配）已达成（单响应 `1.08MB → 4.5KB`） |
| 3 | D1c 4MB 读取缓冲实测无收益且 `+4.19MB/op` | **保留** | 成本为每 parse 任务一次 4MB 分配（有并发上限）；本地 16K 小 key 样本无收益属预期，大 RDB / 远程流场景收益须由 V4 实测裁定，保留不改变任何语义 |
| 4 | D1b 行为变化（options 先到时上传请求含解析；远程拉取无 `Content-Length` 时超限改为任务错误） | **接受** | 零落盘流式是设计明确要求；旧客户端顺序仍走单次受控落盘兼容路径，错误文案不变 |
| 5 | D4 运维可见变更（`proxyMaxEpoch > 0` 后拒绝无版本 `FillSlots`、移出在线 `--force`、新增 `stale_epoch`/`stale_seq`/`dispatch_conflict`） | **接受** | 设计最终签字口径；恢复手顺已在 `pkg/proxy/router.go` 注释与本节固化：协议级 `--bump-revision` 提高任期 + 全量同步，与「受控重启 Proxy」运维兜底严格区分 |
| 6 | 两处错误文案变更（`restore slots failed`、`store: update slots failed`） | **接受** | 多键事务无法归因到单键；逐键回退路径（无 `BatchWriter` 的客户端）仍输出原逐槽文案 |

### Milestone 2（M2）：`codis-shake` 全量提速包
- **优先落地序列**：
  1. **K2（SCAN 批处理 + 有界类型队列）**：`SCAN COUNT=2000` + `UniqueQueue` 从 1.6GB/分片缩至有界队列 + `DUMP/PTTL` 批量 Flush + 多连接并行 dump
  2. **K1 + K3 + K4**：无锁分片统计替换 `chan func()` + `IsDebugEnabled()` 守卫消灭 `e.String()` + 去重 `Parse()` + 零拷贝直写序列化 + 256KB 缓冲
  3. **K5 + K6**：保序多连接写（含跨 key/全局/RDB→AOF 栅栏 + 分片共享限速，不含 `OffReply`）+ 可选流式 RDB

#### M2 实施记录（2026-12-06）

> 状态：**K1–K6 全部实施完成并通过本地验收**（改动保留在工作树，未提交）。所有倍数均为 macOS/arm64（Apple M2 Pro）本地实测，**不构成 Linux 真机验收结论**；正式倍数仍以 V7 在 Linux 真机 Valkey 9.2.1 上的对照数据为准。凡未达文档目标或与设计字面不一致者均如实标注。

| 项 | 实施内容（主要文件） | 本地实测 | 备注 |
| :--- | :--- | :--- | :--- |
| **K1** | `pkg/shake/status/status.go` + `handler.go`：废除全局单消费者 `chan func()`；常见 128 条命令映射为 `[128]atomic.Uint64` 固定槽，其余走 `sync.Map`；热路径零闭包、零跨协程串行点；1s ticker 原子聚合 OPS | `AddReadCount`/`AddWriteCount`：`84.9–87.6 ns / 1 alloc` → **`8.2–9.3 ns / 0 alloc`**（≈10x）；12 协程并行 `288 ns → 5.6 ns`（聚合 ≈**50x**） | 状态 JSON 逐字节不变（含未知命令）；**移除**了原先仅因串行消费者才可能触发的 3s `408` 分支；每命令 `read_ops`/`write_ops` 仍恒为 0（沿用旧实现的 map 值拷贝缺陷，为保持 JSON 一致未改） |
| **K2** | `scan_standalone_reader.go` + `client/redis.go` + `pkg/migration/spec.go`：`COUNT` 默认 `1 → 2000`（`Spec.Advanced.ScanCount` 可配）；`NewUniqueQueue(100000000)` 换为有界强类型 `chan dbKey`（默认 **65536**）；`SendNoFlush`/`SendStringsNoFlush` + 每 128–256 key 统一 `Flush`；`ScanDumpParallel` 默认 4；KSN 去重改为**有界** | 每分片队列内存 **`1.49 GiB → 1.50 MiB`（1017x，>100x 达标）**；2 万 key×256B：SCAN 往返 `20000 → 10`、写 syscall `60000 → 79`、loopback `713ms → 118ms`（6.1x）；**1ms 游标 RTT 下 `6.31s → 24ms`（260x，≥50x 达标）**；真实 `codis-server` 2 万 key×1KiB：`253ms → 36ms`（7x），端到端迁移 `75.6ms`、`DBSIZE=20000`、TTL 与值逐字节一致 | **与设计字面不一致（数据一致性优先）**：设计要求「非 KSN 模式不维护去重集合」，实现仅在 `RESTORE` 带 `REPLACE` 时移除；`restore_behavior=panic|skip` 下重复 key 会变 `BUSYKEY → Panicf`，故保留（现已受队列容量约束）。dashboard 默认 `rewrite`，主路径仍享全部收益。`pkg/shake/utils/UniqueQueue.go` 现已无人使用（未删除） |
| **K3** | `pkg/shake/log`（原子 `IsDebugEnabled()` + `atomic.Pointer` logger）+ `writer/redis_standalone_writer.go`（热路径 `Debugf` 守卫）+ `pkg/migration/worker.go`（`commandPipeline`：`Filter.Function==""` 时跳过 `RunFunction` 与第二次 `Parse()`）+ `pkg/shake/entry`（`ParseWithoutSlots()` / `ComputeSlots()`） | worker 每命令（1KiB RESTORE、Codis/standalone 目标）：`265.9 ns / 88B / 8 allocs` → **`83.2 ns / 40B / 3 allocs`**（≈3.2x）；原生 Cluster 目标 `1.84x`；`Debugf` 守卫：`400–423 ns / 2592B / 8 allocs` → **`2.7–2.9 ns / 0 / 0`** | **设计修正（重要）**：设计原文「仅目标为原生 Redis Cluster 时计算 CRC16 `CalcSlots`」**不可按字面实施**——`filter_slot.go` 在 `e.Slots` 为空时 `filtered==0` 会**静默 fail-open**（`block_slot` 失效），Lua `SLOTS` 全局也会变空。**已实施规则**：目标为原生 Cluster **或** 配置了 `allow_slot`/`block_slot` **或** 配置了 Lua function 时才计算。当前 `Spec.Filter` 尚不能表达后两者，生产上等价于「仅原生 Cluster」；后续暴露配置后自动生效 |
| **K4** | `client/proto/writer.go`（`WriteStringSlice` / `AppendStringSlice` / `StringSliceSize`）+ `entry/entry.go`（`Serialize()` 单次精确分配、`WriteTo(*proto.Writer)` 零分配）+ `client/redis.go`（缓冲 `4KB/32KB → 256KB`，可配至 1MB） | `Serialize` `18 allocs → 1`；`WriteTo` **0 allocs**；1KiB 载荷 `593–668 ns → 148–179 ns`；256KiB 载荷 `41.8–44.6µs → 4.29–4.41µs`（≈10x） | 线字节与旧序列化逐字节一致（含空 argv、CRLF、二进制、512KiB RESTORE、2000 参数）；缓冲配置目前是**编程接口**（`SetRedisBufferSizes`），**未接入 TOML/spec 字段**；`Entry.WriteTo` 尚未被 writer 调用（K5 未用），当前收益来自 `Serialize` |
| **K5** | `writer/redis_standalone_writer.go`（`WriterParallel` 默认 4、可配 1..16；单 key 按 `FNV-1a(key)%N` 固定车道；四类栅栏；每车道独立 `currentDB`；智能 Flush + `sync.Cond` 反压）+ `writer/shard_rate_limiter.go`（新，每目标分片**共享**限速器，小批量借用）+ `entry.Barrier`（`json:"-"`）+ `reader/sync_standalone_reader.go`（RDB→AOF 边界发 `BarrierEntry`）+ `spec.go`（`writer_parallel`） | 4KiB 载荷（≈RESTORE 尺寸）目标写吞吐 **+24%**、syscall 数不变；64B 小值**无收益**（受单生产者与 loopback 限制，且队列空即 Flush 使 syscall 增多）；**QPS 上限守恒已验证**（cap 1000/s、4 车道实测 959/s；30 万 QPS 默认档 4 车道 297k/s，未被放大 4 倍） | **九项对抗性顺序测试全通过**（同 key FIFO、全局命令栅栏、跨车道多 key、DB 切换、RDB→AOF 边界、限速守恒、写错误仍上报、优雅排空、智能 Flush）+ 2000 步随机模型对拍 + **变异测试**（去掉栅栏即失败）。**明确不使用 `CLIENT REPLY OFF`**。风险：每分片连接数 ×4（`4·S`）；`BarrierEntry` 携带 `PING` argv，若配置了 `block_command=PING` 等会被过滤掉（顺序仍由车道亲和与跨车道栅栏保证）；无 key 命令会串行排空；`go.uber.org/ratelimit` 已不再被该包使用（未跑 `go mod tidy`） |
| **K6** | `reader/sync_standalone_stream.go`（新）+ `sync_standalone_reader.go` + `config/config.go`：`StreamRDB` 开关（**`ModeRDB` 默认开、`ModeSync` 默认关可显式开**）；有界内存管道（默认 64MiB）边收边喂 `rdb.NewLoader`；解析跟不上时**自动回退**到磁盘溢出文件 | 128MiB RDB：磁盘模式 `649ms` / 峰值堆 `156.5MiB` / 落盘 `134MB`；流式（64MiB 管道）`571ms` / `352.2MiB` / **落盘 0**；8MiB 管道 `544ms` / `228.9MiB` / **落盘 0** | loopback+APFS 下页缓存掩盖了磁盘收益，墙钟仅 1.14–1.19x；真实磁盘/受限网络收益未测。**缺失管道**：`pkg/migration/spec.go` 无 `stream_rdb` 字段、worker 未透传 ⇒ dashboard 无法切换（`ModeRDB` 仍自动开启）。因 `rdb.NewLoader` 只接受路径，实现经 `/dev/fd/<n>` 喂解析器（无 `/dev/fd` 平台自动回退磁盘）。新增状态字段 `rdb_streaming` / `rdb_stream_fallback`（FE 未展示） |

**验收命令与结论**：`gofmt -l pkg cmd` 无输出；`go vet ./cmd/... ./pkg/...` 通过；`go build ./cmd/... ./pkg/...` 通过；**`go test -race -count=1 ./cmd/... ./pkg/...` 全量 38 个包全部 `ok`、0 data race**（`pkg/shake/...`、`pkg/migration` 已连续 3–4 轮复跑）。所有 K5 顺序测试另做变异验证（移除栅栏即失败）。

**遗留项**：① K6 的 `stream_rdb` 未接入 `spec.go`/dashboard；② K4 的缓冲大小与 K2/K5 的 `scan_count`/`scan_dump_parallel`/`scan_queue_size`/`writer_parallel` 已进 `Spec.Advanced`，但 FE/dashboard API 尚未暴露；③ `pkg/shake/utils/UniqueQueue.go` 已无人使用待清理；④ K3 的 `allow_slot`/`block_slot`/`function` 尚无法由 `Spec.Filter` 表达；⑤ `doc/data_migration_zh.md` 未登记新增 Advanced 字段。

### Milestone 3（M3）：`codis-proxy` 热路径重构与零拷贝直通
- **落地内容**：P1（无锁 Session + 1ms 时钟 + 惰性 Deadline）、P2（Striped-RCU 强一致路由栅栏）、P3（SPSC RequestChan + MPSC 批量 BackendConn + 按 DB 懒建连 + 默认 `ncpu=NumCPU()`）、P4（稳定槽位同后端多 key 聚合，带兼容开关）、P5（HotKeyCache 分片无锁 + QPS generation 降额失效 + ACL/Mirror 无锁化）、P6（Raw RESP 帧直通）、P7（显式生命周期/refcount 对象池）、PGO。
- **M3 → M4 决策门禁（Go/No-Go Gate）**：完成 M3 后必须在 Linux 真机（Valkey 9.2.1 多分片集群）跑完 V0-Pre 对标压测并采集 `cpu.pprof` / `allocs.pprof`；根据实测瓶颈分布决定是否启动 M4。

#### M3 实施记录（2026-12-06）

> 状态：**P1 / P2 / P3 / P4 / P6 / P7 全部实施完成并通过本地验收**（P5 已在 M1 第二批完成；PGO 管道已在 S5 就绪，真实 profile 需 Linux 真机）。改动保留在工作树，未提交。所有倍数均为 macOS/arm64（Apple M2 Pro）本地实测，**不构成 Linux 真机验收结论**；正式倍数以 V2/V3 在 Linux 真机 Valkey 9.2.1 多分片集群上的对照数据为准。

| 项 | 实施内容（主要文件） | 本地实测 | 备注 |
| :--- | :--- | :--- | :--- |
| **P1** | `pkg/proxy/clock.go`（新）+ `redis/conn.go` + `session.go` + `client_list.go` + `proxy.go`（一行）：全局 1ms 粗粒度原子时钟（随 Proxy 生命周期启停）；`connReader`/`connWriter` 惰性 Deadline（仅跨秒边界才 `SetDeadline`）；`Session` 的 `Ops`/`LastOpUnix`/`database`/`authorized`/`lastOpStr` 改单写者 + 原子读，**消除每请求 4 次 `Session.mu`** | Session 每请求状态：`118 ns → 7.5 ns`（≈16x）；连接写 `74 ns + 1.0 setwrite/op` → **`6.4 ns + 0 setwrite/op`**；时钟读 `33 ns → 1.85 ns` | **超时语义**：`timeout ≥ 2s` 走惰性路径，有效界为 `timeout−1s < 实际 ≤ timeout`（实测 2.001s），**绝不晚于标称超时**；`timeout < 2s` 保持逐次刷新（实测 501ms）；`timeout == 0` 仍为无 deadline。`client_list.go` 因字段类型变更被适配（围栏外必要改动）。请求耗时统计改为 1ms 量化（无偏但单样本噪声大）；QPS 限流改用粗粒度时钟（≤1ms 陈旧，GCRA 保守处理） |
| **P2** | `pkg/proxy/slots.go`（重写）+ `forward.go` + `request.go` + `backend.go` + `router.go` + `acl_backend.go` + `hot_key_cache.go`：**Per-Stripe Atomic In-Flight Counter + COW Snapshot**（`slotStripeCount=64`，每条带独占 64B cache line）；热路径「先 `inflight.Add(1)` → 再 `state.Load()` → locked 则立即回退」；`blockAndWait()` 发布 `locked` 快照后等待**全部 64 条带 inflight 总和归零**才释放旧 `sharedBackendConn` | 路由临界区：串行 `19.0 ns → 9.5 ns`（≈2x）；**12 核并行同槽 `235 ns → 3.2 ns`（≈70x）** | 栅栏不逃逸已用**确定性测试**证明（请求停在快照加载后、`PushBack` 前，`FillSlot` 必须等待）；计数在成功/后端错误/取消/后端关闭/会话关闭/路由中止/内联迁移应答 7 条路径均精确归零。代价：`Slot` 增至 4160 B，`Router` ≈4.27 MB（+4.1 MB/进程）。`forwardSemiAsync` 重试循环期间持有快照（`fillSlot` 需等整个重试结束）。`acl_backend.go` 因字段移除被适配 |
| **P3** | `request.go`（SPSC 无锁环 + `PopBatch`）+ `backend.go`（Vyukov MPSC 环 + 原子 `closed` 状态机，`loopWriter` 每次批量出队 ≤256 一次编码写出；**按 DB 懒建连** `conns [MaxDB]atomic.Pointer[[]*BackendConn]`）+ `session.go` + `cmd/proxy/main.go`（默认 `ncpu = runtime.NumCPU()`） | `RequestChan` push+pop `99 ns → 41 ns`（0 alloc）；后端写 **1 flush/req → 0.0039（512 请求 2 次 flush）**；仅用 DB0 时连接 **`16×parallel=32` → `2`** | 显式 `closed` 状态机 + `entrants` 屏障保证关闭时不丢请求；P2 条带计数在新队列下仍精确一次。**行为变化（设计内）**：客户端 `SELECT n` 不再立即让后端收到 `SELECT n`，直到真正有命令路由到该 DB。`backend_primary_parallel` 默认仍为 1（调优留给运维）；session/slot 连接亲和未实现（`parallel=1` 下无意义）。`SO_REUSEPORT` 因监听点在 `proxy.go`（当时围栏外）被阻塞，已在 P4 任务中补齐 |
| **P6** | `pkg/proxy/redis/frame.go`（新：`FrameScanner` / `RespFrameScanner` / `FrameDecoder` / `RawBuffer`）+ `redis/encoder.go`（`EncodeRaw` / `WriteRaw`）+ `session.go` + `backend.go` + `config.go`（`proxy_raw_passthrough`，**默认 true**）：单 key 常规命令跳过 `[]*redis.Resp` AST，直接把 `rawFrameBytes` 写后端；回包经帧边界与首字节错误标记校验（识别 `MASTERDOWN`/`LOADING`）后直写客户端 | 单 key 透传 **`0.00 allocs/op`（V2 判据 ≤1 达成并超越）**；微基准 `158 ns / 159 B / 3 allocs` → **`129 ns / 0 B / 0 allocs`**；端到端每请求 `15 → 11 allocs`、`−232 B` | 22 项命令矩阵 + `MASTERDOWN`/`LOADING` + 200 命令管道与 AST 路径**逐字节一致**；混合 raw/AST 管道 FIFO 保序；`proxy_raw_passthrough=false` 逐字恢复旧路径。**有意收窄**：启用 Mirror 或热 key 缓存时**不走 raw 路径**（二者需要 P6 刻意不构造的 argv/回包 AST），因此 P7 第 6/7 项（mirror 引用计数、缓存回填拷贝）在结构上不可达、**未接线**（`RawBuffer.Retain/Release` 已实现并单测，后续接线是小改动） |
| **P7** | `request.go`（`Request`+`WaitGroup` 合并池化，`releaseRequest` 在 `Encode/Flush`+`incrOpStats`+`mirrorResponded` **全部完成后**才清零归还）+ `backend.go` + `session.go`（放弃路径）+ `redis/conn.go`（`Begin/Release` 显式释放）+ `pkg/utils/unsafe2/cgo_slice.go`（**移除 `runtime.SetFinalizer`**） | 引用计数在 8 条生命周期路径（正常/后端错误/解码错误/取消/后端关闭/会话关闭/Proxy 关闭/Mirror 开关与丢弃）均精确归零；`Conn.Close()` 显式释放后 off-heap 字节回到基线（**无需 GC**） | `RawReq` 由「后端写出后 / `setResponse` / 会话放弃」三者之一 `Swap(nil)` 赢得释放权；`RawResp` 由写客户端或放弃路径释放；`Release()` 负计数有保护。**`unsafe2` 语义变更**：现在任何使用方都必须显式释放（审计确认当前仅 `pkg/proxy/redis/conn.go` 使用） |
| **P4** | `config.go`（`proxy_multikey_aggregate`，**默认 false**）+ `forward.go`（`aggregateTarget` / `multiKeyPlan`，按**实际 `*BackendConn` 指针**分组）+ `session.go`（`resolveMultiKey` / `forwardParentAsOneShard` / `dispatchMGetAggregated` / `dispatchSumPlan`）+ `request.go`（`aggFences`）+ `backend.go` + `hot_key_cache.go` + `reuseport_linux.go`/`reuseport_other.go`（新，`proxy.go` 监听点改用 `listenProxy`） | 100 key `MGET`：单分片 `238 µs → 57 µs`（≈4.2x）、allocs `1604 → 534`；4 分片 `267 µs → 89 µs`（≈3.0x）；**后端命令数 `100 → 1`（单分片）/ `4`（4 分片）** | 仅稳定槽位且同一实际 `*BackendConn` 才合并；迁移中槽位**整条命令回退**逐 key `slotsmgrt`；`origIdx` 保留重复 key 原样下发（`MGET k k` → `*2`、`EXISTS k k` → `:2`、`DEL k k` → `:1`）；`DEL`/`EXISTS` 求和改用 `redis.Btoi64`（顺带修复旧的单字符假设）；ACL 下合并 `MSET` 整条拒绝、零半写、透传后端原生 `NOPERM`；单分片零拆分快速路径 0 子请求、Mirror 仍只镜像原始 argv 一次。`SO_REUSEPORT` 仅 Linux 生效（已交叉编译验证，darwin 走 `net.Listen` 回退） |

**验收命令与结论**：`gofmt -l pkg cmd` 无输出；`go vet ./cmd/... ./pkg/...` 通过；`go build ./cmd/... ./pkg/...` 通过（含 `GOOS=linux`/`GOOS=darwin` 交叉编译）；**`go test -race -count=1 ./cmd/... ./pkg/...` 全量 36 个包全部 `ok`、0 data race**（`pkg/proxy` 已连续 5 轮复跑）。

**遗留项**：① P6/P7 在 Mirror 与热 key 缓存同时启用时不生效（设计上的 raw 路径与二者互斥），需后续里程碑决定是否接线；② P4 开关默认关闭，灰度前须核对合并组的错误文案变化（原生错误 vs 旧 `bad mset/del/mget resp`）与 MSET 单分片原子性；③ P1 的 1ms 量化使单样本耗时统计噪声变大；④ PGO 仍缺 Linux `cpu.pprof`；⑤ M3→M4 的 Linux Profile 门禁因真机验收后置而**尚未执行**。

### Milestone 4（M4，由 M3 Profile 门控）：`codis-proxy` Sharded Reactor 引擎
- **落地内容**：P8（`proxy_engine = "reactor"`，Per-Core epoll + 核内独占后端池 + `pendingRing` 跨后端 FIFO 重排 + 慢客户端 `EPOLLIN` 背压与超时隔离 + 慢路径卸载）。

#### M4 实施记录（2026-12-06）

> 状态：**P8 全部实施完成并通过本地验收**（`proxy_engine` **默认仍为 `legacy`**，非 Linux 自动回退）。改动保留在工作树，未提交。
> **重要**：M4 的 Linux epoll 轮询器**未在本机执行**（无 Linux 主机），仅交叉编译 + vet 通过；引擎主体通过可移植的 `probePoller` 在 darwin 上完整测试。**M3→M4 的 Linux Profile 门禁因真机验收后置而尚未执行**，因此 M4 以「默认关闭 + 可回退」方式交付。

| 项 | 实施内容（主要文件） | 本地实测 | 备注 |
| :--- | :--- | :--- | :--- |
| **P8** | 新增约 2.9k 行：`pkg/proxy/reactor.go`（引擎/生命周期/清扫/客户端环）、`reactor_client.go`（读→扫描→无锁路由→批量写）、`reactor_backend.go`（核内独占非阻塞后端连接、批量 `write(2)`、FIFO 回包队列）、`reactor_slow.go`（慢路径卸载池）、`reactor_frame.go`（零分配帧扫描器）、`reactor_io*.go` / `reactor_poll.go` / `epoll_linux.go` / `reactor_poller_other.go`（I/O 与就绪抽象）、`reactor_engine_linux.go` / `_other.go`（平台门控与绑核）；`config.go` 新增 `proxy_engine`（**默认 `legacy`**，非法值拒绝）；`proxy.go` 接入引擎选择与非 Linux 回退；`config/proxy.toml` 按 `--default-config` 重新生成（此前自 P4/P6 起已陈旧） | 64 客户端资源占用：legacy `+128 goroutine / +128 fd`（2/客户端）→ **reactor `+1 goroutine / +130 fd`（0/客户端）**；命令帧扫描 `38.7 ns/op、801 MB/s、0 alloc`；回包帧扫描 `12.0 ns/op、11.3 GB/s、0 alloc` | **未测**：Linux + 真实 Valkey 集群的端到端吞吐/P99（本机无 Linux、无 Valkey）。darwin 上引擎受 200µs 采样轮询器限制，流水线数字（legacy 252k req/s vs reactor 56k req/s @depth32）**反映的是轮询器而非引擎**，不构成回归结论。**10x 未被证明**：快路径刻意收窄（启用热 key 缓存 / ACL 身份的会话、迁移中或半异步槽位、多 key、流命令全部走卸载路径），需真实负载先测卸载比例 |

**架构要点**：
- **引擎选择**：`legacy`（默认）完全走 M4 之前的代码路径；`reactor` 仅在 Linux 构造，否则记录日志并回退 `legacy`；reactor 启动失败时回退到同一监听上的 legacy accept 循环（reactor 不关闭 `s.lproxy`）。
- **Per-core share-nothing**：`N = GOMAXPROCS` 个 reactor，各 `LockOSThread` + 尽力绑核，一个 epoll fd + eventfd；客户端表、核内后端表、环槽、缓冲区、清扫全部只由该协程触碰；跨协程只走 `post()` 收件箱 + `Notify()`。
- **`pendingRing` 跨后端 FIFO 重排**：每客户端一条容量 `session_max_pipeline` 的在途环（从 32 按需增长）；请求占尾槽 `slotIdx`，`(clientFD, slotIdx)` 压入目标后端 FIFO 队列；回包写入**自己的槽**并置 `ready`，仅当头部连续 `ready` 才按严格 FIFO 摘出 → 跨任意多后端、跨快/慢路径混合都严格保序（已用 depth 2/3/8/32 与反序释放闸门验证）。
- **背压与隔离**：`pendingRing` 达高水位或待写缓冲达 `max(256KB, session_send_bufsize*2)` 时立即 `EPOLL_CTL_MOD` 摘除该 fd 的 `EPOLLIN`（保留 `EPOLLOUT`），降至 50% 才恢复；写阻塞超过 `session_send_timeout` 主动关闭并回收缓冲，**同核其他客户端与共享后端不受阻塞**。
- **慢路径卸载**：`SLOTSMGRT`、防暴破 `AUTH`、`ACL DRYRUN` 等阻塞操作暂停该客户端 `EPOLLIN` 后投递辅助协程池（`max(4, GOMAXPROCS)`），完成后经 eventfd 通知**原 reactor** 恢复写回。
- **路由复用**：快路径调用真实 `slot.acquireRoutingSnapshot` 并保留 `slotStripe`，回包走真实 `BackendConn.setResponse`/`setRawResponse` 释放 → `blockAndWait` 栅栏对 reactor 流量同样成立；其余路径在卸载池中运行**未修改**的 `Session` 逻辑，故字节与 legacy 一致。

**验收命令与结论**：`gofmt -l pkg cmd` 无输出；`go vet ./cmd/... ./pkg/...` 通过（含 `GOOS=linux` vet）；`go build` 通过（含 `GOOS=linux`/`GOOS=darwin` 交叉编译与 `GOOS=linux go test -c`）；**`go test -race -count=1 ./cmd/... ./pkg/...` 全量 36 包 `ok`、0 data race**（`pkg/proxy` 连续 6 轮）。九项验收（跨后端 FIFO / 高水位 / 慢客户端隔离 / 背压恢复 / 慢路径卸载 / 栅栏集成 / 引擎开关与非 Linux 回退 / 协议等价 32 命令矩阵含 ACL·QPS·热 key·Mirror·多 DB / 泄漏检查 2560 请求后 fd 与 goroutine 回到基线）全部通过。

#### M4 暴露并修复的 legacy 既有数据竞争（2026-12-06）

M4 的 QPS 协议等价测试暴露了 **legacy 引擎的一处既有数据竞争**（先于 M1–M4 全部改动存在，上游自带）：

- **根因**：`Session.stats.opmap`（`map[string]*opStats`）被同一 session 的两个协程并发读写 —— `loopReader` 侧的 `incrOpFails`（`getOpStats` 读 + 首次插入）与 `loopWriter` 侧的 `incrOpStats` / `flushOpStats`（读 + 插入 + **遍历**）。M3-P1 移除 `Session.mu` 时未覆盖该 map。
- **修法**（`pkg/proxy/stats.go` + `session.go`）：已知命令走 `opTable` 派生的**固定槽位表** `sessionOpTable{ slots []atomic.Pointer[opStats] }`（与 `pkg/shake/status` K1 同构），稳态热路径为「数组下标 + 原子读」，**无 map 写、无锁、无分配**；`opTable` 之外的命令名（模块命令、空名）走 `s.stats.mu` 保护的 `otherOpStats`，与 mirror 的未知命令计数同构；`flush.n/nano` 一并改原子。**未重新引入 `Session.mu`**。
- **语义保持**：`/api/proxy/stats` 的 `GetOpStatsAll()` JSON 形状、字段名、排序与 `usecs_percall` 推导均未变；新测试把同一命令序列分别喂给新实现与**冻结的 legacy map 实现**，比对 `GetOpStatsAll()` 序列化 JSON、`OpFails()`、`OpTotal()` **逐字节一致**。
- **验证**：先把 `session.go`+`stats.go` 回退为 legacy 实现跑新测试 → `--- FAIL` + **18 次 `WARNING: DATA RACE`** + `fatal error: concurrent map read and map write`；恢复修复后 `pkg/proxy` 连续 5 轮 `-race` 全绿、全量 36 包 `ok`。
- **代价**：已知命令热路径 `9.4 → 11.6 ns/op`（+~2 ns），失败路径 +~0.8 ns，未知命令名 +~11 ns（改为持每 session 互斥）；全部 0 alloc。每 session 固定表 1832 B（`len(opTable)=229`），`proxy_max_clients=1000` 时合计约 1.8 MB。
- **顺带审计**：逐项检查了 `loopReader`/`loopWriter`/admin 可达的共享可变结构（`Ops`/`LastOpUnix`/`lastOp`/`database`/`authorized`/`seedSeq`/`broken` 原子安全；`quit` 单主；`aclIdentity` 原子指针；`authBruteforce` 自带锁；`frameDecoder`/`replyDecoder` 单协程；`stats.total`/`fails` 原子；Proxy 级 `cmdstats`/`clientSessions`/`lastSysUsage`/`rawStats`/`opStatsReporter`/qps 限流均安全），锁序仅 `Session.stats.mu → cmdstats`，无反转。

#### 独立审计缺陷修复记录（2026-12-06）

> 以 v6 定稿（commit `21f0b174`）为基线的全量只读审计发现 **40 项缺陷**（P0 15 项 / P1 17 项 / P2 8 项）。全部已修复并补齐回归测试，改动保留在工作树、未提交。**验收**：`gofmt -l pkg cmd` 无输出、`go vet` 通过、`go build` 通过（含 `GOOS=linux`/`darwin` 交叉编译）、**`go test -race -count=1 ./cmd/... ./pkg/...` 36 包全 `ok`、0 data race**。

**P0（15 项）**

| # | 缺陷 | 修复 |
| :--- | :--- | :--- |
| 1 | **P4 聚合自死锁**：`aggregateTarget` 调用阻塞式 `acquireRoutingSnapshot`，同槽多 key（`MGET {tag}:1 {tag}:2`）+ 并发 `FillSlot` 永久互锁并锁死 `Router.mu`；跨槽为 AB-BA 死锁 | 新增非阻塞 `tryAcquireRoutingSnapshot`（`forward.go`），锁定即**整条命令回退逐 key 拆分**；`multiKeyPlan.dispatch` 改两阶段（先推合并组、再交阻塞路径），任何协程都不在持有 inflight 时等待槽位。回归测试用 10s 超时跑 200 轮，旧代码 `panic: test timed out` |
| 2 | **P4 `backend_primary_parallel > 1` 聚合失效**：`MakeSubRequest` 用 `r.seed+i`，分组与派发解析到不同 `*BackendConn` | 抽出单一 `pickBackend`，整个 plan 用同一 seed，分组与派发为同一决策（已测 `parallel=2` 可合并） |
| 3 | **P7 堆外 UAF**：`Session.Start` 把 `BeginWriter/BeginReader` 放在 `go func()` 内，一侧提前退出触发 `Conn.Close()` 后另一侧写入已 `cgo_free` 的 C 内存 | 改为**启动协程前**调用（对齐 `backend.go:517-518`）；回归测试证明旧代码会释放未启动侧的 196608 字节 |
| 4 | **Reactor `growRing` 破坏全部在途槽位** + `ringMax=SessionMaxPipeline`（默认 10000，非 2 的幂）导致掩码越界覆写 | 槽位改为**绝对单调索引**，`growRing` 按绝对索引拷贝、不改 `head/tail`、无需修正 `be.pending[].slot`/`slowJob.idx`；容量取 `nextPowerOfTwo(...)`；`reserveSlot`/`growRing`/`deliverSlot` 加不变量断言 |
| 5 | **Reactor 原始回包零拷贝 100% 失效**：`deliverReply` 未设 `rb.Canonical/rb.Type` | 补齐赋值；实测 canonical 回包 `raw=2, decoded=0`（旧代码 `raw=0, decoded=1`），单回包 `1689 ns/8655 B/5 allocs` → `53.5 ns/144 B/1 alloc` |
| 6 | **Reactor 关停顺序 panic**：`Close()` 先关 `slow` 再停 reactor → `send on closed channel`；且 `p.ch` 满时阻塞事件循环线程 | 两阶段关停（`beginDrain` → `slow.Close()` → `stop()`）；`submit` 改非阻塞 + 有界队列 + `closed` 保护；满队列改为回错误并关闭该客户端 |
| 7 | **Reactor 事件循环自死锁**：`reactorForward` 在单线程循环上阻塞等待槽位，无法读回包释放 inflight | 改用非阻塞 try-acquire，锁定则转慢路径协程；并把 `router.isOnline()` 移到 acceptor 协程（否则新连接会经 `Router.mu` 死锁） |
| 8 | **Reactor `r.RawKey` 别名 `c.in`**：`compactClientInput` 覆写后慢路径/Mirror 读到脏字节 | 改为拷贝（与 `RawReq` 一致） |
| 9 | **Reactor 后端批量写 >256 滞留** | 写后若 `be.sent < be.outstanding()` 则 `markBackendDirty`，同轮继续编码。**（二轮复核补充）**：仅在 `!wantWrite`（未等待可写）时才重新标记，且**仅当 `be.out` 无未写字节时**才编码下一批（≤256 帧），否则对端不排空时 `be.out` 会无界膨胀——实测峰值 `16,428,000 B → 2,102,784 B`（恰好一个写批次） |
| 10 | **Reactor 建连失败永久泄漏 `SlotStripe.inflight`** | dial/注册失败即 `failBackendRequests` 释放 inflight 并回错误；`sweep` 对 `conn == nil` 的后端不再静默跳过：**拓扑中已无任何快照引用的地址直接回收**（不再每 5s 无限重连），**退避窗口内的排队请求立即失败**（释放 inflight，最多等一个 100ms 清扫周期而不是下一次建连的 5s），只有到达重试时刻才重新建连 |
| 11 | **K5 `BarrierEntry` 被过滤/变成真 PING**：`BlockCommand:["PING"]`/`AllowCommand`/`BlockCommandGroup`/`AllowDB` 会静默丢弃 RDB→AOF 栅栏，Lua 会重建 `Barrier:false` 的真 PING，并污染计数；`fileWriter` 会写入导出文件 | `commandPipeline.process` 在 parse/filter/Lua/计数**之前**直通栅栏；`file_writer` 跳过栅栏；6 种过滤组合 + 真实 4 车道写端回归测试 |
| 12 | **P6 长行退化**：`RespFrameScanner` 用 `ReadSlice('\n')`，超缓冲的单行报 `ErrBufferFull`（旧 `Decoder` 用 `ReadBytes`） | 新增 `readTextLine`：快路径仍 `ReadSlice` 零拷贝，仅 `ErrBufferFull` 时累积；**header 行仍用 `ReadSlice`** 以保持与 `Decoder.decodeInt` 一致的拒绝语义 |
| 13 | **P6 512MB 预分配 DoS**：读到 `$len` 即 `grow(m+2)` | 新增 `rawBuilder.readBulk` 按实际到达字节分块增长（首块 4KB 池化 slab，上限 1MiB）；伪造 `$536870912` 的峰值分配 **`536,888,584 B → 12,024 B`** |
| 14–15 | Reactor `incrOpTotal` 从未调用 / 慢路径 `incrOpStats` 双计 | 统一到 `dispatchCommand` 单点计数；移除 worker 侧重复调用；测试断言 `OpTotal` 与 per-op `calls` 精确 |

**P1（17 项）**

| 缺陷 | 修复 |
| :--- | :--- |
| S5 `gcPauseSeconds` 首桶 `lo == -Inf` 时产出 `-Inf` 污染 `GC.TotalPauseMs` | 无界桶改用其**有限**边界估算（underflow 用 `hi`、overflow 用 `lo`、双侧无界跳过）；测试断言 `TotalPauseMs == 21` |
| HA 把「未采集到 stats」误判为 `CodeSyncReady` | `ServerHealth.Missing`；`newServerHealth(nil)` 标记 Missing；HA 映射为 `CodeMissing`，绝不 promote |
| HA 主循环仍拉全量 `Stats()` | 改用 `/api/topom/health`（新增紧凑 `groups`/`proxies`），`?probe=1` 仅用于故障后复检；载荷 **`39,469 B → 589 B`（67x）**；全部既有 HA 决策测试不变 |
| `Topom.Health()` 未无锁化（`probe==false` 也两次加锁） | 改读 `readTopoSnapshot`+`readStatsView`；慢写期间实测 **`19.4 µs`**（旧为阻塞至写结束） |
| D4 混合 Epoch 批次绕过任期拦截 | Level-1 改为**逐槽**对照实时 `proxyMaxEpoch`；`[slot0(e=10), slot1(e=5)]` 现在拒绝 slot1；7 条既有验收路径不变 |
| 其它读入口仍持 `s.mu` | `GetProxyQPSLimit` / `verifyRDBAnalysisRemoteFetchServer` / `topomPitrDeps` 全部改读快照（测试：持 `s.mu` 时 2s 内返回） |
| K4 零拷贝未接入写端、`SetRedisBufferSizes` 不可达 | 写端改用 `e.WriteTo(l.client.ProtoWriter())`（线字节一致）；缓冲大小经 `config`+`spec`+`worker` 贯通（默认 256KiB，上限 1MiB）；热路径 `227 ns/1152 B/1 alloc → 117 ns/0 B/0 alloc` |
| K5 限速器低 QPS 过睡（硬编码 batch=16） | `limiterBatchSize(interval)`：间隔大时批量为 1；cap 10/s 实测 **10.5/s**（旧 3.8/s），cap 20000/s 实测 19851/s 不超限 |
| K5 `ctx.Done()` 空 case 导致 4–16 车道 100% CPU 空转 | 取消后置 `ctxDone = nil` 并阻塞至 `Close`；16 车道 400ms 实测 **0.000 s CPU** |
| `TargetRedisMaxQPS == 0` 经 spec.json 不可达 | `Advanced` 改为**存在性敏感** JSON：显式 `0`/`"unlimited"` 关闭限速，缺省仍 300000；新增 `TargetRedisMaxQPSUnlimited` |
| writer `Close()` 未关 client；每秒无 key PING 触发全分片 `drain()` | `Close()` 关闭各车道 client；新增 `KeepAlive` 标记路由到 `lanes[0]` 且不触发栅栏 |
| K6 `StreamRDB` 未接线 | `Spec.Advanced.StreamRDB *bool` + worker 透传（ModeRDB 默认开、ModeSync 默认关不变）；topom 侧字段已由另一路补齐 |
| 新增 `Spec.Advanced` 字段未暴露 | `DataMigrationCreateRequest` 新增 `scan_count`/`scan_dump_parallel`/`scan_queue_size`/`writer_parallel`/`stream_rdb` 并贯通到 spec |
| Reactor `slowJob` panic 后 `slowInFlight` 永为 true | panic 路径 post 回 reactor 清标志并关闭该客户端 |
| Reactor `failBackendRequest` 漏 `SessionBreakOnFailure` | 补 `incrOpFails` + `closing` 置位 |
| `epollPoller` 的 `wake`/`epfd` 非原子、`Del` 未忽略 `ENOENT` | 改 `atomic.Int32`，`Close` 交换为 −1；`Del`/零掩码更新容忍 `ENOENT`+`EBADF`（Linux 测试已写，仅交叉编译+vet） |
| Reactor 未设防误启用 | 新增 `proxy_engine_experimental`（默认 false）：`proxy_engine = "reactor"` **必须同时**置该开关，否则 `Validate` 拒绝；启动打印显著「未在 Linux 验证」警告 |

**P2（8 项）**：Mirror 改用共享惰性 deadline 状态机（20 回复 `40 → 2` 次 syscall，静默目标 2.007s 仍不超标称）；热 key 缓存改存**不可变预编码 RESP 字节**（命中零拷贝、0 alloc，字节与旧输出一致）并改用粗粒度时钟（每次查找 −31 ns）；槽位失效位图覆盖 `Proxy.FillSlots`/`Proxy.FillSlot`/`Router.FillSlots`/`Router.FillSlot`/`SwitchMasters`/`Close`（每次路由变更恰好 1 次扫描）；`backendQueue` 生产/消费计数补 cache-line 隔离；O3 `--config-restore` 的 Group/Proxy 改批写（273 键 `273 puts → 5 txn`）；O3 `--list-group`/`--list-proxy` 改用新增 `GET /api/topom/topology/{xauth}`（载荷 `37,744 B → 745 B`，**渲染输出逐字节一致**）；删除死代码 `UniqueQueue.go` 与 `rdbAnalysisMultipartMemoryMax`；`doc/data_migration_zh.md` 全文同步（每条断言附 file:line 证据）。

**仓库卫生**：删除根目录未跟踪构建产物 `ha`（13 MB）、`proxy`（34 MB）、`proxy.test`（35 MB）；修正 `pkg/shake/README.md` 中「仅 3 个文件与上游不同、其余 64 个逐字节一致」的失效表述。

**审计确认合规的项**：`extern/` 100% 未触碰；`config/dashboard.toml` 与 `config/proxy.toml` 均与 `--default-config` 逐字节一致；K3 的三条件 CRC16 规则经复核为**必要纠偏**（v6 字面规则会让 `filter_slot.go` 静默 fail-open）。

**仍未闭环**：① Reactor 的 epoll 路径仍**从未在 Linux 实跑**（已加双开关防护）；② M3→M4 的 Linux Profile 门禁因真机验收后置仍未执行；③ P6/P7 在 **Mirror** 启用时仍走 AST 路径（Mirror 需要 argv AST，已评估并接受）；④ 热 key 缓存启用时**请求侧** raw 路径仍被整体关闭（命中侧已零拷贝；放宽到「仅对已配置热 key 关闭」是安全的后续项）；⑤ `go.mod` 仍列 `go.uber.org/ratelimit` 为 indirect（已无 Go 文件引用，未跑 `go mod tidy`）。

---

## 9. 性能基准与验证验收矩阵（V0-Pre – V8）

所有正式倍数结论必须基于 **同一台 Linux 真机、固定 CPU 核数、固定 Valkey 9.2.1 后端分片数、固定 payload/pipeline 与 0 错误率** 的对照数据，并登记至 [validation/README.md](validation/README.md)。

| 编号 | 验收项 | 工具 / 方法 | 通过判据 |
| :--- | :--- | :--- | :--- |
| **V0-Pre** | **建立 Valkey 9.2.1 Linux 性能基线** | 扩展 `scripts/validation/perf/run_benchmark.py`（支持多分片直连与单/多 Proxy 独立容量模式，记录 `cpu.pprof`/`allocs.pprof`） | 产出改动前 Valkey 9.2.1 正式基线（区分 Proxy 自身极限吞吐与集群端到端吞吐） |
| **V0** | 全量单测与竞态检测 | `make gotest` + `go test -race ./cmd/... ./pkg/...` | 100% 通过，0 data race（覆盖 D4 Proxy 级任期拦截/超时回滚迟到/仅 Group 变化/同版本冲突/无版本防绕过/提高任期恢复后旧高版本请求被拒绝/Sentinel `SwitchMasters` 独立性、P2 RCU 并发迁移、P5 QPS 降额、S1 批读对照含嵌套键与 Txn 部分失败、K5 多连接顺序栅栏） |
| **V1** | 全量功能回归套件 | `scripts/validation/suite/run_suite.py`（Linux 真机） | Valkey A0–A8、Cluster、Proxy、ACL、QPS、Mirror、PITR、RDB、Migration、HA 全绿 |
| **V2** | Proxy 微基准（分配与热点局部） | `go test -bench=. -benchmem ./pkg/proxy/...` | 单 key 透传 `allocs/op ≤ 1`；`CLUSTER NODES`（覆盖 `self`/`all`/失败保留/空回退）消除每次格式化拷贝分配；`SLOTSMAPPING` 完整预编码 RESP 字节缓存单独验证能否突破 ≥10x（相对 245µs 基线）；HotKeyCache / QPS / ACL 并发 benchmark ≥10x；`FillSlots` + HotKeyCache 失效耗时 ≥10x |
| **V3** | Proxy Linux 真机吞吐与尾延迟 | `valkey-benchmark` / `memtier_benchmark`（单 key GET/SET + 100-key MGET/MSET + HotKeyCache + ACL/QPS/Mirror） | 对照 V0-Pre 基线：M3 常规 ≥3x–5x、多 key（核对返回值/实际写入/迁移栅栏/Mirror）/热 key ≥10x、P99 显著下降；M4（若启动）单进程多核向 10x 推进且 30m 长稳零泄漏 |
| **V4** | Dashboard RDB 分析基准 | 100w / 1000w key Valkey v81 RDB（高基数 + 低基数，本地 + 上传 + remote fetch） | 高基数大样本显著数量级提速（50x–500x+），低基数有明确正向收益；TopN（含跨 DB 同名 key 顺序）、**前缀统计（含 `foo` + `foo:bar` 边界）**、火焰图与摘要与基线 100% 精确一致 |
| **V5** | etcd 拓扑 & Admin 批操作基准 | 1024 slot `SlotMappings` / `SlotsAssignGroup` / `Rebalance` / `--config-dump` / `--config-restore` | **分开记录 etcd 阶段耗时与含 Proxy 下发的端到端耗时**：S1a 同存量数据对照稀疏槽位/嵌套深层键（`group/group-0001/legacy`）/坏 JSON/etcd 错误全一致且单 product etcd 读 ≥50x；etcd 批写 ≥30x；D2a 序号计算 ≥100x（原型 256x）且端到端单独记录 |
| **V6** | Slot 迁移、ACL 发布与 PITR 基准 | 百万 key semi-async 迁移；多节点多用户 ACL 发布；大 AOF PITR 快照 | 迁移速率显著提升且 Dashboard `/api/topom/stats` 延迟 <50ms；ACL 发布 ≥10x；reflink FS 下 PITR `stepSnapshot` 降至毫秒级 |
| **V7** | `codis-shake` 迁移与内存基准 | 矩阵对照：**单分片 vs 多分片 × 有/无 `StatusPort` × 小值 vs 大 `RESTORE` 载荷**；SCAN 分开记录游标往返、`DUMP/PTTL` 写入次数与端到端耗时 | `scan` 模式 ≥50x；每分片队列堆内存缩减 >100x（1.6GB → MB 级）；量化 `StatusPort` 统计与大载荷日志各自贡献，源/目标 100% 一致 |
| **V8** | `codis-fe` / `codis-ha` 压测与演练 | `wrk`/`hey` 压测 FE 并发代理（叠 etcd 延迟注入）；HA 多节点 SIGKILL + 黑洞 IP 注入 | FE 并发吞吐 ≥10x 且 etcd 抖动零阻塞；HA 联动快速探活切换 <1s、多故障并行恢复、黑洞 IP 不阻塞主循环 |
