# Codis 全组件（除 Codis Server）10x 性能优化技术方案

> **文档状态**：v6（定稿：已完成五轮源码复核与同行评审，M1 第一批 4 项与 D4 第二批均已按最终签字口径收口，待用户确认后开始实施，2026-12-05）。本文覆盖当前仓库除内嵌 `codis-server`（Valkey 9.2.1）外的全部 Go 组件：`codis-proxy`、`codis-dashboard`、`codis-shake`、`codis-fe`、`codis-ha`、`codis-admin` 及共享基础包（`pkg/models`、`pkg/models/etcd`、`pkg/utils/{rpc,httpx,redis,bufio2,unsafe2}`）与构建/运行时层。所有瓶颈与代码锚点均来自仓库源码逐行审计；实施不触碰 `extern/valkey-9.2.1/` 与 `extern/redis-8.6.3/`，并严格遵守 [能力边界](capability_boundaries_zh.md) 与 [架构总览](architecture_zh.md) 的协议、安全与状态不变量。性能验收严格以 Linux 真机 Valkey 9.2.1 基线与端到端压测为准（遵循 [真机验证进度索引](validation/README.md) 口径）。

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
  - 仅目标为原生 Redis Cluster 时计算 CRC16 `CalcSlots`。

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

### Milestone 2（M2）：`codis-shake` 全量提速包
- **优先落地序列**：
  1. **K2（SCAN 批处理 + 有界类型队列）**：`SCAN COUNT=2000` + `UniqueQueue` 从 1.6GB/分片缩至有界队列 + `DUMP/PTTL` 批量 Flush + 多连接并行 dump
  2. **K1 + K3 + K4**：无锁分片统计替换 `chan func()` + `IsDebugEnabled()` 守卫消灭 `e.String()` + 去重 `Parse()` + 零拷贝直写序列化 + 256KB 缓冲
  3. **K5 + K6**：保序多连接写（含跨 key/全局/RDB→AOF 栅栏 + 分片共享限速，不含 `OffReply`）+ 可选流式 RDB

### Milestone 3（M3）：`codis-proxy` 热路径重构与零拷贝直通
- **落地内容**：P1（无锁 Session + 1ms 时钟 + 惰性 Deadline）、P2（Striped-RCU 强一致路由栅栏）、P3（SPSC RequestChan + MPSC 批量 BackendConn + 按 DB 懒建连 + 默认 `ncpu=NumCPU()`）、P4（稳定槽位同后端多 key 聚合，带兼容开关）、P5（HotKeyCache 分片无锁 + QPS generation 降额失效 + ACL/Mirror 无锁化）、P6（Raw RESP 帧直通）、P7（显式生命周期/refcount 对象池）、PGO。
- **M3 → M4 决策门禁（Go/No-Go Gate）**：完成 M3 后必须在 Linux 真机（Valkey 9.2.1 多分片集群）跑完 V0-Pre 对标压测并采集 `cpu.pprof` / `allocs.pprof`；根据实测瓶颈分布决定是否启动 M4。

### Milestone 4（M4，由 M3 Profile 门控）：`codis-proxy` Sharded Reactor 引擎
- **落地内容**：P8（`proxy_engine = "reactor"`，Per-Core epoll + 核内独占后端池 + `pendingRing` 跨后端 FIFO 重排 + 慢客户端 `EPOLLIN` 背压与超时隔离 + 慢路径卸载）。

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
