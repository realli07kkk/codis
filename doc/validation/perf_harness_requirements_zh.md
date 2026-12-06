# Codis 性能压测脚本需求（自研 Python 压测器）

> 用途：替换 `scripts/validation/perf/run_benchmark.py` 对 `valkey-benchmark` / `memtier_benchmark` 的依赖。
> 背景：第 1 轮真机验证（ENV-04）暴露出外部压测工具导致的**负载退化**与**噪声失控**，详见 §2。
> 交付形态：仓库内 Python 脚本，Python 3.10+，仅依赖 stdlib + `redis-py`（已在 `scripts/validation/requirements.txt`）。

---

## 1. 目标

为 `doc/performance_10x_optimization_design_zh.md` §9 的 **V0-Pre（基线 A/B）** 与 **V3（Proxy 吞吐/尾延迟）** 提供可信测量能力，并支撑 **V4–V8** 中需要吞吐/延迟的组件项。核心要求只有一条：

> **每一个输出的数字，脚本都必须能自证它是有效的**——负载真实、样本有效、干扰已排除、压测端不是瓶颈。

---

## 2. 必须解决的已知缺陷（第 1 轮实测得出）

新脚本必须从根本上避免以下 4 项，并在自检用例中覆盖。

| 编号 | 缺陷 | 第 1 轮实测证据 |
| --- | --- | --- |
| **P-02** | `valkey-benchmark` 未带 `-r` 时把全部 SET 写到**同一个字面量键 `key:__rand_int__`**（占位符未替换） | 临时实例 `-t set -n 20` → `dbsize=1`；8 个 master 扫库无任何基准键；`key:000000000` 等 `EXISTS=0`。后果：GET 恒读同一值（始终在 CPU cache）、经 proxy 时所有键落同一 slot、4 分片只压到 1 个后端 |
| **P-03** | 同一二进制两轮之间离散度 **20–40%**（`proxy-single SET` 40.6%、`direct GET` 26.0%），与 head/base 差异（±20%）同量级 | 2 轮中位数无法区分；未预热、未重复采样、AOF `everysec` 后台 fsync 抖动、两套集群共存抢核 |
| **P-04** | A/B 两侧持久化状态发散：head master AOF 22.9MB vs baseline 66.9MB，各 master 分布不同 | `valkey-cli info persistence` |
| **P-05** | 聚合/并发 case 的证据缺 `command` 字段，无法核对实际 argv | 正是这点让 P-02 没在首轮被立刻发现 |

---

## 3. 负载真实性（最高优先级）

1. **真实键空间**：可配置 `keyspace`（默认 ≥ 1,000,000）。键名必须**均匀分散到全部 1024 个 slot**。
2. **必须自证 slot 覆盖**：测量前后统计每个 slot / 每个分片的键数与请求数，输出覆盖率。**任一分片请求占比低于期望值的 50%（4 分片时期望 25%）则该样本作废**。
3. **值大小**可配置（默认 32 B），支持固定值与随机值。
4. **读写比例**可配置（如 `get:set = 9:1`）。
5. **多键命令**：`MGET` / `MSET` 的每命令键数可配置（默认 100），键必须**跨 slot**，以真正压到 Proxy 的多键聚合路径。
6. **键分布**：默认均匀；可选 zipf（用于热 key 场景，参数可配）。
7. **禁止任何形式的"占位符未替换"**：键名生成必须由脚本完全控制，输出前校验实际写入的键名样本。

---

## 4. 样本有效性（脚本必须自证）

| 要求 | 判据 |
| --- | --- |
| **0 错误** | 任何错误（连接、超时、协议错误、非 OK 响应）> 0 的样本**作废并自动重跑**；错误数与错误类型必须记录 |
| **预热** | 可配置预热时长/请求数（默认 5 s），**不计入统计** |
| **重复采样** | 每个测量项至少 N 次（默认 5），报告中位数 + **全部样本** + 离散度（min/max/相对离散/CV） |
| **噪声门限** | 同侧相对离散超过阈值（默认 CV > 5%）时标记 `noisy`，**不产出结论**，并自动追加采样 |
| **干扰检测** | 测量窗口内若检测到 `aof_rewrite_in_progress` / `rdb_bgsave_in_progress` / `aof_last_bgrewrite_status != ok`，该样本**作废**；窗口内被测进程 CPU/内存异常同样记录 |
| **压测端自证** | 必须记录压测端自身的 CPU 使用率（`os.times()` / `/proc`）。压测端 CPU 饱和（默认 > 80%）时标记 `generator_limited`，该样本**不得用于"被测系统极限吞吐"结论** |
| **样本留痕** | 作废/失败的样本必须保留在证据中并写明原因，**禁止静默丢弃** |

---

## 5. 状态确定性

1. 每次测量前把数据集重置到**确定状态**：`FLUSHALL`（可配置是否允许）+ 按 `keyspace` 预填充固定数量的键。
2. **预填充耗时单独记录**，不计入测量窗口。
3. 预填充后**校验** `dbsize` 与 slot 分布，不符则中止。
4. A/B 两侧必须使用**完全相同的键名规则与预填充参数**（键名不得含时间戳/随机数/机器标识）。
5. 提供 `--persistence` 选项：可要求测量窗口内关闭 AOF/RDB（`CONFIG SET`），或在证据中明确记录"持久化开启 + 已做干扰检测"。

---

## 6. 压测端性能要求

Python 单进程无法达到百万级 rps，因此：

1. **必须用 `multiprocessing`**（不是 threading，避开 GIL）：N 个 worker 进程 × 每进程 M 条连接 × pipeline 深度 P。
2. **延迟采集不得拖慢吞吐**：全量计数 + 采样延迟（如每 100 个请求采 1 个）或使用固定桶直方图；不得为每个请求记录完整时间戳。
3. **自校准**：提供 `--calibrate` 模式，先对后端 direct 压测，测出压测端自身的 rps 上限；正式测量时若目标 rps > 压测端上限的 70%，标记 `generator_limited`。
4. N / M / P 必须可配，并在证据中**完整记录实际取值**。
5. **绑核**：支持 `os.sched_setaffinity` 或外部 `taskset`，并把绑核结果记录进证据。
6. 目标能力：在 32 核机器上对 4 分片集群打到 **≥ 500k rps**；达不到必须报告 `generator_limited` 而不是降低目标。

---

## 7. 测量项

| 项 | 内容 |
| --- | --- |
| `direct-master` | 直连单个 group master（参照基线，不经过 Proxy） |
| `direct-shards` | 直连全部 group master，逐分片 + 汇总 |
| `proxy-single` | 单个 Proxy 独立容量（其余 Proxy 空闲），记录 `capacity_mode` |
| `proxy-multi` | 全部 Proxy 并发（集群端到端容量），记录 `capacity_mode` 与总客户端数 |
| `multikey` | N 键 `MGET`/`MSET`（默认 100 键，跨 slot） |
| `scenario-qps` | 开启产品 QPS 限流（dashboard API 动态设置，`finally` 复位），记录 `rejected_delta` |
| `scenario-acl` | 开启 Codis ACL（dashboard API，`finally` 复位） |
| `scenario-hotkey` | 开启 HotKeyCache（静态配置，需重启 Proxy，`finally` 还原原 TOML） |
| `scenario-mirror` | 开启 Mirror（静态配置，需重启 Proxy，`finally` 还原） |
| `soak` | 30 分钟浸泡：吞吐稳定性、错误率、被测进程内存增长、连接数 |
| `pprof` | `cpu.pprof` + `allocs.pprof`，**采集窗口必须与测量窗口对齐**（可指定相对起止），落盘并记录路径/大小/pid/admin addr |

每个测量项输出：rps、p50 / p90 / p99 / p99.9 / max、错误数、样本列表、离散度、干扰检测结果、压测端 CPU。

---

## 8. 证据与可审计性

1. 输出 **JSON 证据**（沿用 `scripts/validation/vlib.py` 的 Evidence/case 形状：`id` / `title` / `status` / `steps` / `data` / `error` / `reason` / `duration_sec`）+ **人类可读摘要**。
2. **每个 case 必须记录**：
   - 完整配置与**实际使用的全部参数**（含 N/M/P、keyspace、值大小、读写比、预热、采样次数）
   - 目标地址（host:port）与被测组件标识
   - 被测二进制 `sha256` + `bin_dir` + git HEAD + dirty 标志
   - 机器指纹：CPU 型号、逻辑/物理核数、绑核结果、内核版本
   - 预填充参数与校验结果、slot 覆盖分布
   - 全部样本（含作废样本及原因）
3. **不设 pass/fail 阈值**——脚本只测量与记录，结论由人判定（与现有脚本口径一致）。
4. 退出码：`0` 全部有效 / `1` 存在失败 / `2` 存在 blocked 或全部样本作废。

---

## 9. A/B 支持

1. 同一脚本、同一参数、两个 `bin_dir`（如 `/root/codis` vs `/root/codis-baseline`）。
2. 支持 **ABAB 交替**编排（脚本可自行编排或接受外部编排），避免顺序偏差与热漂移。
3. 输出 head/base 比值，并**基于两侧离散度给出显著性判断**（例如：两侧区间重叠则标记 `inconclusive`）。
4. 必须能用 `bin_dir` + 二进制 `sha256` 证明两侧是预期构建。

---

## 10. 硬约束

- Python 3.10+，**仅 stdlib + `redis-py`**；不得引入任何外部压测工具或 C 扩展。
- **不得依赖** `valkey-benchmark` / `memtier_benchmark` / `redis-benchmark`。
- 不得在服务器上安装 Node.js / Playwright（浏览器用例从本地开发机直连 EIP）。
- **不得修改被测产品代码**；除场景 case 明确要求的临时配置变更外不得改配置，且必须在 `finally` 还原。
- 必须能在 Linux（Ubuntu 22.04）与 macOS 上运行。
- 压测端与被测集群同机时必须支持绑核，避免互相抢核。

---

## 11. 自检与验收标准

交付时必须包含：

1. **自检用例**（可用 `unittest`/`pytest`，不依赖真实集群或用临时实例）：
   - slot 覆盖统计正确性（含跨分片分布断言）
   - 错误率统计与样本作废逻辑
   - 离散度/CV 计算与 `noisy` 判定
   - 干扰检测（模拟 `aof_rewrite_in_progress`）
   - `generator_limited` 判定
   - 键名生成不出现占位符残留
2. **端到端跑通**：用 `scripts/validation/env/setup_cluster.py` 起一个小集群，全部测量项跑通并产出证据。
3. **能力验证**：在 32 核机器上对 4 分片集群 `proxy-single` 打到 ≥ 500k rps；达不到必须报告 `generator_limited` 并说明瓶颈。
4. **回归验证**：证明新脚本**不会**重现 P-02（写入后扫库，键数 ≈ keyspace 且跨 slot 分布均匀）。
5. **文档**：用法、参数、每个测量项的语义、证据字段说明、已知限制。
6. `--help` 与 `--list`（列出测量项 id）可用。

---

## 12. 明确不做的事

- 不做"压测端自动调参搜索最优吞吐"——参数由人给定，脚本只执行与记录。
- 不做跨机器分布式压测（当前口径是压测端与集群同机 + 绑核）。
- 不做图表/HTML 报告（JSON + 文本摘要即可）。
- 不替代 Go 微基准（V2 仍用 `go test -bench`）。
