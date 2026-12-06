# Codis 真机整体功能回归手册

本文是 Codis 新线（etcd 3.7）**整体功能验证**的长期手册：一次功能迭代做完后，在真实 Linux 环境把集群拉起来，把各功能跑一遍，确认迭代后整体集群仍然 OK。模块内部验证不在本文范围。

文档链：本索引 [doc/README.md](../README.md) → [真机验证进度索引](README.md) → **本手册** → 各能力的详细文档（各自带 `## 真机验证脚本` 一节）。

## 1. 目的与口径

- **整体功能验证，不是模块内部验证。** 目标是"做完一次功能迭代后，在真实 Linux 环境把集群拉起来、把各功能跑一遍、确认迭代后整体集群 OK"。判据是端到端行为：集群能建、拓扑对、路由对、迁移对、各功能页面对。
- **不做模块级故障注入。** etcd 内部故障（leader 切换、隔离成员、失去/恢复多数派、正常退出）属于 `doc/etcd_3_7_release_notes_zh.md` 的 A6 验收记录（[etcd_3_7_coordinator_a6_zh.md](etcd_3_7_coordinator_a6_zh.md)），由模块级临时脚本执行，不在本手册的套件里，也不提供仓库内脚本。
- **真机 = Linux**（Ubuntu 22.04、Rocky 等），最好与发布目标同发行版、同架构。**macOS 只算"脚本流程冒烟"**：编排、参数、证据格式、浏览器用例可以验证，但不能作为真机结论。按 [进度索引的口径](README.md#口径)，macOS 结果不计入真机验证。
- **当前状态**：已完成 2026-12-04 ENV-03 Linux 真机全量功能脚本回归（Valkey 9.2.1 + Proxy 命令镜像一期 + etcd 3.7，记录见第 6.7 节）。
- **本手册长期维护**：每完成一次迭代验证，就在第 6 节追加一条记录；新增功能必须同步第 3 节总表与 [scripts/validation/README.md](../../scripts/validation/README.md) 的总表。
- **浏览器验证从本地发起、直连真实地址**：Linux 真机上的 FE 用本地（开发机）的 Playwright 驱动，直接访问 `http://<EIP>:<fe_port>`，**不使用 SSH 端口转发**，安全组对本机出口 IP 的 `/32` 开放 FE 与 dashboard 的真实端口，模拟真实用户从外部访问；**服务器内不安装、不运行 Playwright/chromium**（见 2.5）。本地验证同样优先用 Playwright，不做手工点页。

## 2. 验证流程

### 2.1 前置条件

| 依赖 | 要求 | 说明 |
| --- | --- | --- |
| etcd | 3.7.x | 按 `--etcd-bin` / 环境变量 `ETCD_BIN` / `PATH` / `<repo>/.runtime/tools/etcd-v3.7.x-linux-<arch>/etcd` 的顺序发现（`vlib.find_etcd_binary`，`setup_cluster.py` 自动发现）；也可用 `--etcd-endpoints` / `--etcd-config` 接已有 etcd |
| Go 工具链 + gcc/make | 能跑 `make build-all`（含 codis-server） | Linux 构建依赖（jemalloc autogen 需要 `autoconf`/`automake`/`libtool`/`gawk`）见 [build_and_release_zh.md](../build_and_release_zh.md) |
| `tclsh` | Redis Tcl gate（`extern/redis-8.6.3/runtest`） | `redis8/run_functional_gate.py` 的 `tcl-codis` case |
| node + Playwright chromium | **只装在本地开发机**：`scripts/validation/browser` 下 `npm install` + `npx playwright install chromium`，只需一次 | 浏览器用例从本地发起、直连 EIP（2.5）；服务器不需要 node/playwright |
| 安全组规则（仅远端真机） | 对本机出口 IP `/32` 开放 FE 端口与 dashboard 端口 | 本地 Playwright 直连真实地址（2.5）；验证结束撤销 |
| `govulncheck` | 在 `PATH` 中 | 安全审计步骤；本机实测安装在 `~/go/bin`，需要 `PATH=$HOME/go/bin:$PATH` |
| python3 | ≥ 3.10 + `scripts/validation/requirements.txt` | 既有脚本纯标准库；新增脚本（`valkey` / `mirror`）使用官方 `redis` Python SDK，Linux 上运行 `pip3 install -r scripts/validation/requirements.txt` 即可 |

### 2.2 一键运行（推荐）

```bash
PATH=$HOME/go/bin:$PATH python3 scripts/validation/suite/run_suite.py
```

默认行为：自建一次性 product `codis-validation-suite`，2 group ×（1 master + 1 replica）、2 proxy、带 FE；步骤顺序 `env-host → build → gate → security → setup → env-cluster → valkey → cluster → proxy → acl → qps → mirror → pitr → rdb → migration → [browser] → [benchmark] → ha → teardown`；产物是 `.runtime/realmachine/suite-<run-id>.json` 与 `suite-<run-id>.md`，其中 Markdown 表格可直接贴进第 6 节。

常用开关（完整参数用 `--help` 看）：

| 开关 | 作用 |
| --- | --- |
| `--fast` | 复用已有 `bin/`：build 步骤加 `--skip-build --skip-platform`，gate 只跑 `--only e2e` |
| `--with-browser` | 在**本机**跑 Playwright 全部 spec（仅适用于集群与 Playwright 同机的情况）；远端 Linux 真机不要开，改走 2.5 |
| `--with-benchmark` | 跑 `perf/run_benchmark.py` |
| `--with-gotest` | build 步骤额外跑 `make gotest`（默认套件已经由 `redis8-gate` 跑过一次 gotest，只有 `--fast` 才需要它） |
| `--skip <step>` / `--only <step>` | 按步骤裁剪（可重复） |
| `--stop-on-failure` | 首个 failed 之后剩余步骤标记 skipped |
| `--cluster <cluster.json>` | 复用已有集群，跳过 setup / teardown，也不拆集群 |
| `--keep-cluster` | 跑完不拆集群 |
| `--etcd-endpoints` / `--etcd-config` | 接入外部 etcd（例如 ENV-02 的三成员 etcd），或统一传连接文件 |
| `--no-fe` | 不起 codis-fe |
| `--benchmark-n / --benchmark-c / --benchmark-pipeline` | 传给 `run_benchmark.py`（默认 100000 / 50 / 16） |

### 2.3 分步运行（手动逐项）

```bash
python3 scripts/validation/env/setup_cluster.py --product <name> --groups 2 --replicas 1 --proxies 2
# stderr 会打印 cluster.json 路径，例如 .runtime/realmachine/<run-id>/cluster.json

python3 scripts/validation/valkey/run_valkey_engine.py    --cluster <cluster.json>
python3 scripts/validation/cluster/run_cluster_functions.py --cluster <cluster.json>
python3 scripts/validation/proxy/run_proxy_functions.py   --cluster <cluster.json>
python3 scripts/validation/acl/run_acl.py                 --cluster <cluster.json>
python3 scripts/validation/qps/run_qps_limit.py           --cluster <cluster.json>
python3 scripts/validation/mirror/run_mirror.py           --cluster <cluster.json>
python3 scripts/validation/pitr/run_pitr.py               --cluster <cluster.json>
python3 scripts/validation/rdb/run_rdb_analysis.py        --cluster <cluster.json>
python3 scripts/validation/migration/run_migration.py     --cluster <cluster.json>
# 可选：browser / perf
python3 scripts/validation/ha/run_ha.py                   --cluster <cluster.json>   # ha 必须最后

python3 scripts/validation/env/teardown_cluster.py --cluster <cluster.json>
```

场景脚本顺序与套件一致，`ha` 最后（它会 SIGKILL master 并恢复拓扑）。不依赖集群的脚本（`env/collect_env.py`、`build/run_build_contract.py`、`redis8/run_functional_gate.py`、`security/run_dependency_audit.py`）可以先单独跑。

### 2.4 退出码语义

- Evidence 类脚本：`0` = 全部 case passed；`1` = 有 failed；`2` = 没有 failed，但有 blocked / skipped。
- `build/run_build_contract.py` 特例：操作者主动跳过（`--skip-build` / `--skip-platform` / 未给 `--with-gotest`）的 case **不降级**；只有 failed / blocked 才影响退出码。套件默认给 gate 传 `--skip-build`（build 步骤已跑过 `make build-all`），所以 gate 的 `build-all` case 是 skipped。
- 套件汇总：**skipped 不降级**，任一 failed → 套件 failed（退出 1），blocked → 退出 2，否则 0。
- 已知固定 skip：`pitr-cancel-in-truncate`（S17 取消语义未定稿，`run_pitr.py` 自带 skip）。因此 `pitr` 步骤在套件里显示 `skipped`，但 11 个 case passed。看到 `skipped` 先查 notes 里的原因，不要当成回归失败。

### 2.5 浏览器验证：本地 Playwright 直连远端真实地址

浏览器验证一律从本地开发机发起，像真实用户一样直连 `EIP:端口`；服务器只运行 codis-fe / dashboard，不装 node/playwright，也不做端口转发。步骤：

1. 服务器上的集群用 `setup_cluster.py --fe`（或套件 `--keep-cluster`）拉起并保留，拿到 `cluster.json`；FE 与 dashboard 必须监听 `0.0.0.0`（或私网 IP），而不是只监听 `127.0.0.1`。
2. 安全组对本机出口 IP 的 `/32` 开放 FE 端口与 dashboard 端口（TCP，入方向）。扩大访问范围前回显命令、记录规则 ID；验证结束按 ID 撤销。先 `curl -s https://ipinfo.io/what-is-my-ip` 取当前出口 IP（会变，不要复用历史 IP）。
3. 本地复制一份 `cluster.json`，把 `fe.addr`、`dashboard.addr`（及 `port`）改成 `EIP:端口`（浏览器用例会直接调用 dashboard API，所以 dashboard 端口也要开放），其余字段原样保留。
4. 本地运行：`cd scripts/validation/browser && CODIS_CLUSTER=<本地改写后的 cluster.json> npx playwright test --reporter=list,json`（JSON 报告固定写到 `test-results/results.json`；`--reporter=list,json` 覆盖 config 时不会丢 JSON）。
5. 跑完在服务器 `teardown_cluster.py --cluster <cluster.json>`，然后撤销本次新增的安全组规则。

`@serverOnly` 约定：需要服务器侧工具（集群机上的 `redis-cli`、`127.0.0.1:<server port>` 直连）的用例在标题里带 `@serverOnly`（目前是 `pitr.spec.js` 的 marker-window、`rdb-analysis.spec.js` 的 upload 与 remote-fetch、`migration.spec.js`），用例内检测到远端模式（`cluster.listen == "0.0.0.0"` 或 `CODIS_REMOTE=1`）时自动 `skip` 并给出原因（`server-only: needs redis-cli and server ports on the cluster host; run with --grep-invert @serverOnly`）。因此远端默认命令不需要任何 `--grep-invert`；只想跑远端可用的用例时仍可显式 `--grep-invert @serverOnly`。

## 3. 验证模块 ↔ 脚本总表

脚本路径相对 `scripts/validation/`；"默认证据"是脚本默认写入的证据文件（相对 `.runtime/realmachine/`；套件内统一改为 `<step>-<suite-run-id>.json`）。

| 模块 | 整体验证内容 | 脚本（相对 scripts/validation/） | 浏览器用例 | 默认证据 | 不覆盖什么 |
| --- | --- | --- | --- | --- | --- |
| 环境与集群生命周期 | 8 类环境字段采集（etcd 版本 / 健康 / 命名空间 / 拓扑锁探测）；本地单成员 etcd 或外部 etcd 拉起集群、proxy 在线注册 + CLUSTER NODES compat=all、`sync-action` + `resync-group` 收尾；按 pid/pidfile 停进程（etcd 本地模式一并停）并写 cleanup.json | `env/collect_env.py`、`env/setup_cluster.py`、`env/teardown_cluster.py` | — | `env-<run-id>.json`、`<run-id>/cluster.json`、`<run-id>/cleanup.json` | 多机部署布局；etcd 三成员运维（TLS / 鉴权轮换 / 备份） |
| 构建与 CLI 契约 | `make build-all`、各二进制 `--version`、`--default-config` 与 `config/*.toml` 逐行一致、`--help` 无旧 coordinator 选项 token、`--filesystem` / `--zookeeper` 被拒、host 平台 no-redis 产物清单、可选 `make gotest` | `build/run_build_contract.py` | — | `build-contract-<run-id>.json`（套件内 `build-<suite-run-id>.json`） | 运行时行为、性能、交叉 C 工具链构建 |
| Redis 8 功能 gate | `make build-all`（可 `--skip-build`）、`make gotest`、Redis 8 Codis Tcl 五组套件（codis / codis_migration / codis_slotsrestore / codis_async_migration / codis_rdb_export）、e2e（semi-async + sync） | `redis8/run_functional_gate.py` | — | `redis8-gate-<run-id>.json` | 性能 gate；Linux fork/RDB、复制、部署包装 |
| 安全依赖审计 | `govulncheck`、`go build`、`go test`、`npm audit`、Redis 3 移除断言、codis-server 版本 | `security/run_dependency_audit.py` | — | `security-audit-<run-id>.json` | 供应链以外的运行安全；AngularJS 1.8.3 high 为已知残留 |
| Valkey 9.2 引擎专项（A0–A8） | 10 case（使用 `redis-py` SDK）：A0 配置与启动互斥守卫、A1 1000-key `SLOTSHASHKEY` 对拍 + DB15 + `SWAPDB`/`RELOAD` + `repl-diskless-load swapdb` 全量同步、A2 同步迁移与 `EXEC-WRAPPER`、A3 异步迁移 + `-DUMP` + key-aware 围栏 + ACK 失败保源、A4 `SLOTSRESTORE` 7 类型（含 HFE / `btree` zset / Path Hash）与 AOF 绝对 TTL、A5 `VALKEY081` 导出限速与混合 v81 RDB 分析、A6 `io-threads 4` 功能并发共存、A7 Proxy 14 条 Valkey 新命令与 `MSETEX` 拒绝、A8 裸 Valkey 准入拒绝 | `valkey/run_valkey_engine.py` | — | `run_valkey_engine-<run-id>.json` | 性能基线与 30 分钟长稳压测；`--gate redis8` 时自动跳过 |
| 集群基础功能 | 8 case：precheck（dashboard 应答、各组 synced、1024 slot 已分配、proxy 在线）、拓扑视图、hash tag / 多库路由与 key 落点（master + replica）、单 slot 迁移、32 slot 范围迁移 + 持续负载零错误、rebalance、proxy 在线注册 + CLUSTER NODES all、proxy 删除 / 重上线（`--dashboard` 重启自动上线） | `cluster/run_cluster_functions.py` | — | `run_cluster_functions-<run-id>.json` | coordinator 故障注入（属 A6）；ACL / QPS / PITR / RDB / 迁移（各有脚本） |
| proxy 能力 | 7 case：CLUSTER NODES all / self / disabled、CLUSTER 其它子命令拒绝、CLIENT LIST、Stream 单 key / 同 tag 多 key / 跨 tag CROSSSLOT 与 BLOCK 拒绝、热 key 缓存 + 跨 proxy 广播失效、AUTH 防暴破锁定 / 解锁 | `proxy/run_proxy_functions.py` | — | `run_proxy_functions-<run-id>.json` | ACL、QPS 限流、命令镜像、slot 路由（各自脚本） |
| ACL | 18 case：多账号、db 绑定、管理命令拒绝、revision 切换、`--acl-sync`、Redis 重启后重同步、明文密码拒绝等 | `acl/run_acl.py` | `browser/tests/acl.spec.js`（新增 + 删除用户） | `run_acl-<run-id>.json` | 浏览器只覆盖部分交互；proxy 认证路径的其它分支 |
| QPS 限流 | 11 case：两 proxy 各 5/20 accepted、reinit 重放、负值拒绝、AUTH/QUIT 豁免与本地命令消耗预算 | `qps/run_qps_limit.py` | `browser/tests/qps-limit.spec.js`（0 → 3 → 0） | `run_qps_limit-<run-id>.json` | 被拒请求的后端 commandstats delta |
| Proxy 命令镜像（Mirror 一期） | 6 case（使用 `redis-py` SDK）：未启用隐身 + 自回环启动拒绝 + 密码脱敏、`mode=write`+`trigger=success`+AUTH+多 DB 零丢失基线与 `ResetStats`、denylist/本地拒绝/`WRONGTYPE`（`success` vs `dispatch`）/`mode=all`+热 key 缓存过滤、`SIGKILL` 故障隔离与陈旧队列排空/重连、`SIGSTOP` 背压与 `mirror_io_timeout`、`codis_acl_enabled` 下 `NOPERM` 不镜像与 `ForcedDB` 路由 | `mirror/run_mirror.py` | — | `run_mirror-<run-id>.json` | P50/P99 主路径延迟对比压测；二期动态开关 |
| PITR | 12 case（1 固定 skip）：happy path、并发锁、cancel-before、非 master / 未知 server / 非法 ts / 超出区间拒绝、AOF 关闭拒绝、xauth 守卫、清理 | `pitr/run_pitr.py` | `browser/tests/pitr.spec.js`（非法 ts、成功 9 步、未知 server、删除） | `run_pitr-<run-id>.json` | `pitr-cancel-in-truncate`（S17 语义未定稿，固定 skipped）；`stepResync` 复制结果核对 |
| RDB 分析 | 7 case：导出端直连、remote fetch、upload、workspace、拒绝类、清理 | `rdb/run_rdb_analysis.py` | `browser/tests/rdb-analysis.spec.js`（upload + remote fetch） | `run_rdb_analysis-<run-id>.json` | 大文件 / 异常 RDB 变体 |
| 数据迁移控制台 | 8 case：precheck 与 `validation-*` 残留清理、参数拒绝、standalone → codis（scan / rdb / sync）、codis → standalone scan、cluster-mode → codis scan、任务生命周期（stop / remove / log / 并发上限 2） | `migration/run_migration.py` | `browser/tests/migration.spec.js`（列表反映任务终态） | `run_migration-<run-id>.json` | FE 表单交互（浏览器用例只验证列表反映任务）；大数据量、增量同步失败恢复 |
| codis-ha | 4 case：precheck（各组 synced、有副本）、进程启动并发现 dashboard、SIGKILL master 后副本提升、停 ha 后恢复拓扑为副本 | `ha/run_ha.py` | — | `run_ha-<run-id>.json` | 多副本选择策略；dashboard 的 proxy/server 修复路径；coordinator 故障注入 |
| 性能基线 | 4 个基础 case：precheck、直连 group 1 master、经 proxy、汇总（吞吐与 p99 比值）；`--extended` 追加 11 个 opt-in case：多分片直连 + 聚合、单/多 Proxy 独立容量（`capacity_mode`）、proxy `cpu.pprof`/`allocs.pprof` + `go tool pprof -top`、100-key MGET/MSET（redis-py，含预热成本）、QPS/ACL 动态场景（topom API，`finally` 复位）、HotKeyCache/Mirror 静态场景（重启 proxy 0，`finally` 写回原配置）、可选 `memtier_benchmark` 与场景汇总表。**只记录不判阈值** | `perf/run_benchmark.py` | — | `run_benchmark-<run-id>.json`（另有 `run_benchmark-<run-id>/` 日志目录；`--extended` 内含 `proxy-<i>-cpu.pprof` / `proxy-<i>-allocs.pprof`） | 阈值判定与正式 Linux 基线；ABAB 交替编排、`taskset` 绑核、长稳 / 容量；`perf-memtier` 需 `memtier_benchmark`、`perf-multikey-100` 需 redis-py，缺失即 blocked |
| FE 浏览器 | 6 个 spec 共 14 用例：`fe-smoke.spec.js`（5 页：overview / security / analysis / recovery / migration 加载无 console error 或 HTTP ≥ 400） + acl 2 + qps 1 + pitr 3 + rdb 2 + migration 1。**一律从本地用 Playwright 发起、直连 EIP:端口**（见 2.5），服务器内不运行 | `browser/tests/*.spec.js`（`helpers.js` 解析 `CODIS_CLUSTER`） | 同左，共 14 用例 | `browser-<run-id>.json`（套件内）或本地 Playwright 报告 | 需要真实集群与 FE；会真实改 ACL / 限流 / 建任务，只能对一次性验证集群跑；依赖服务器侧 `redis-cli` / `127.0.0.1:<server port>` 的 4 个用例打 `@serverOnly`，远端自动 skip（2.5） |
| 一键套件 | 按固定顺序编排上述步骤，产出单一 JSON + Markdown 报告 | `suite/run_suite.py` | 经 `--with-browser` 触发 | `suite-<run-id>.json` / `suite-<run-id>.md` | 编排本身不做断言；模块级故障注入与正式切换裁决仍在各能力脚本 / A6 记录 |

## 4. 一键套件说明

### 4.1 参数

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `--repo` | 自动探测 | 仓库根 |
| `--output` / `--markdown` | `.runtime/realmachine/suite-<run-id>.json` / `.md` | 套件报告路径 |
| `--product` | `codis-validation-suite` | 自建集群的 product（`--cluster` 时取 cluster.json 的 product） |
| `--groups` / `--replicas` / `--proxies` | 2 / 1 / 2 | 集群规格 |
| `--no-fe` | 起 FE | 关掉 FE 会让 browser 步骤 skipped |
| `--etcd-bin` / `--etcd-endpoints` / `--etcd-config` | 本地单成员 etcd | 外部 etcd 与连接文件 |
| `--cluster` | — | 复用已有集群：`setup` / `teardown` 记为 skipped，不拆 |
| `--keep-cluster` | — | 跑完保留集群 |
| `--fast` / `--with-build` | 默认跑 `make build-all`（`--with-build` 只是显式声明） | `--fast` 复用 `bin/`：build 加 `--skip-build --skip-platform`，gate 只跑 e2e |
| `--with-gotest` / `--with-browser` / `--with-benchmark` | 关 | 逐个开启 |
| `--skip` / `--only` / `--stop-on-failure` | — | 步骤裁剪 / 首错即停 |

### 4.2 步骤顺序与原因

`env-host → build → gate → security → setup → env-cluster → valkey → cluster → proxy → acl → qps → mirror → pitr → rdb → migration → [browser] → [benchmark] → ha → teardown`

- `build` 先跑，`gate` 复用它的产物（套件给 gate 传 `--skip-build`）；`security` 不依赖集群，放在 setup 之前。
- 场景步骤按"引擎专项与改拓扑的在前、改配置的居中、破坏性的最后"排：`valkey` 在集群就绪后先验 A0–A8 引擎与准入，`cluster` 做 slot 迁移 / rebalance，`proxy` 改 TOML 重启 proxy，`acl` 在 pristine revision=0 下验证，`qps` 与 `mirror` 各自在 `finally` 复位配置与 ACL 状态，`pitr` / `rdb` 复位任务，`migration` 起临时实例。
- `browser` 在 `ha` 之前：Playwright 用例会在一次性集群里真实种数据再删掉。该步骤只在集群与 Playwright 同机时开启；远端 Linux 真机的浏览器验证按 2.5 从本地直连真实地址单独发起，套件里用 `--skip browser`。
- `ha` 最后，因为它会 SIGKILL 一个 Group Master 并恢复拓扑。
- 迁移 / rebalance 会把接收组标 `out_of_sync`，只有显式 resync 才清除；`run_ha.py` 的 precheck 要求各组 synced。所以套件在 `ha` 前按需执行一次 `codis-admin --resync-group --all`（仅当检测到 `out_of_sync` 时），并记录到 `pre_steps` 与 notes。

### 4.3 汇总 JSON / Markdown 字段

- 顶层：`suite`、`run_id`、`feature`、`scope`、`generated_at`、`host`、`head`（commit / branch / dirty）、`product`、`cluster`、`etcd`（mode / endpoints / version）、`fast`、`with_gotest`、`with_browser`、`with_benchmark`、`benchmark`、`keep_cluster`、`stop_on_failure`、`selection`、`pre_steps`、`steps[]`、`status`、`totals`、`duration_sec`、`notes[]`、`error`，以及 `--with-browser` 时的 `browser`（passed / failed / skipped / source）。
- `steps[]` 元素：`id`、`title`、`script`、`status`、`cases{passed,failed,blocked,skipped}`、`duration_sec`、`evidence`、`log`、`command`、`reason` / `error`。
- `totals` 是各步骤 case 计数之和；`status` 由步骤状态推导（任一 failed → failed，否则任一 blocked → blocked，否则 passed）；退出码与 `status` 一一对应（0 / 1 / 2）。
- Markdown 就是同一份数据的人读版：头部元信息 + 步骤表 + `## notes`（skipped / blocked / failed 原因、`pre-ha settle` 结果、browser stats、fast 模式说明、外部集群说明）。

### 4.4 如何读结果

1. 先看 `状态` 与 `用例合计`：`failed` 出现在 totals 里就是真回归；`blocked` 说明环境缺件（例如没有 FE、没有 node_modules）。
2. 再逐行看步骤表：`skipped` 有三种来源——操作者选择（`--skip` / 未开开关）、脚本自身固定 skip（pitr 的 S17）、以及环境缺失（FE 不可用 / `node_modules` 缺失）。只有第三种需要补环境后重跑。
3. 任何 failed 步骤都去对应 `<step>-<suite-run-id>.json` 看 `cases[].error`，日志在 `<workdir>/logs/`。
4. `pre_steps` 里有 `resync-group --all before ha` 是正常现象（说明前面步骤改过 slot 归属），`problems_after` 为空即已同步。

## 5. 脚本约定与已实测行为（维护者必读）

### 5.1 `vlib.py` 共享 API

| 类别 | API |
| --- | --- |
| 证据与入口 | `Evidence(script, feature, scope, cluster_path)`、`Evidence.case(id, title)`、`Case`（`step` / `set` / `fail` / `blocked` / `skip`）、`main_guard(evidence, fn, output_path)`、`ValidationError` / `RedisError` |
| 拓扑与管理面 | `admin_cmd(repo, admin_port, *args)`（`check` / `etcd_config`）、`topom_json(cluster, method, path, body)`、`topom_stats(cluster)`、`slots_status(repo, admin_port)` |
| slot 时序 | `wait_slot_actions_drained(repo, admin_port, timeout, expect=...)`（settle 1.5s）、`group_problems(stats)`、`wait_groups_synced(cluster)` |
| proxy | `proxy_stats(admin_addr)`、`wait_proxy_online(admin_addr)`、`restart_proxy(cluster, cluster_path, index, repo)`、`rewrite_toml(path, set_values, append_lines)`、`restart_proxy_with_config(...)` |
| etcd | `find_etcd_binary`、`etcd_version`、`local_etcd_command`、`render_etcd_config`、`etcdctl`、`etcdctl_keys`、`etcd_health`、`etcd_endpoint_status` |
| 进程与网络 | `ManagedProcess`、`stop_pid`、`read_pidfile`、`wait_tcp` / `wait_port_closed` / `wait_http_ok`、`free_port`、`Resp`（RESP 客户端）、`redis_cli` |
| 配置生成 | `render_redis_conf`、`render_dashboard_conf`、`render_proxy_conf` |

### 5.2 etcd 接入

- 所有组件统一用 `--etcd-config <conf/etcd.toml>` 传入连接信息（凭据 / TLS）。proxy 的 `--dashboard` 与 `--etcd` 互斥，`--etcd-config` 可以和 `--dashboard` 同用。
- `setup_cluster.py` 会做 product 命名空间空检查：`etcdctl get --prefix --keys-only /codis3/<product>/` 非空就拒绝启动，避免和已有 product 撞名；`--no-namespace-check` 可关。`--etcd-user` 只给这次预检用，不写进 cluster.json。

### 5.3 slot action 时序

- `--slot-action` / `--slots-assign` / `--rebalance --confirm` **返回时 executor 尚未开始**；`--slots-status` 的 `action` / `locked` 字段在开始前可能根本不存在。必须用 `wait_slot_actions_drained(expect=...)`（内置 settle 1.5s）等 action 队列排空。
- 迁移会把接收组标 `out_of_sync`，需 `codis-admin --resync-group --all` 清除，否则 `codis-ha` 的 precheck 拒绝。`setup_cluster.py`、`cluster/run_cluster_functions.py`（rebalance 之后）与 `ha/run_ha.py`（拓扑恢复之后）都会自己做这一步；套件在 `ha` 前仍会按需兜底一次。

### 5.4 proxy 行为

- `--remove-proxy` 会让 proxy 进程退出，RPC 可能先超时报 `shutdown failed`；用 `--force` 并确认 `/api/topom/stats` 的 `proxy.models` 已不含它。
- 已注册但失联的 proxy 会卡住所有 slot action；场景脚本的 precheck 会指出。
- proxy 带 `--dashboard` 重启会自动重新上线（无需手工注册）。
- 配置文件级 proxy 功能（`hot_key_cache_*`、`session_auth_bruteforce_*`、`cluster_nodes_compat`、`codis_acl_enabled`、`session_auth`）通过改 TOML + `restart_proxy` 生效；case 结束时必须把原文件全文写回。

### 5.5 CLUSTER NODES / 拓扑视图

- CLUSTER NODES 视图按 `cluster_nodes_refresh_period` 刷新（验证集群 1s），断言前要轮询。
- 2 个节点时逻辑 slot 均分（`0-8191` / `8192-16383`），不要断言字面 `0-16383`。
- `/api/topom/model` 只是 dashboard 的描述符，不是集群视图：集群视图用 `/api/topom/stats/{xauth}`（字段 `group_id`）或 `codis-admin --slots-status`（字段 `backend_addr_group_id`）。

### 5.6 子进程 zombie

- `vlib.restart_proxy` 会 reap 自己启动的进程；`stop_pid` 把 `<defunct>` 视为已退出。手工排查时不要把 defunct 当成仍在运行。

### 5.7 数据迁移

- cluster-mode 源必须 `codis-enabled no` + 显式 `cluster-port`（macOS 临时端口 > 55535 时 bus 端口越界）。
- `ADDSLOTS` 之后 `cluster_state:ok` 需要轮询。
- 脚本 precheck 会清理 `validation-*` 残留任务；并发上限为 2。

### 5.8 codis-ha

- SIGKILL master → 副本提升，实测 2.6–3.6s。
- HA 会在副本重同步期间把它 `group-del`，所以恢复拓扑前必须先停 codis-ha（`run_ha.py` 就是这么做的）。

### 5.9 证据目录

- `.runtime/realmachine/`（已 gitignore）；套件内子证据为 `<step>-<suite-run-id>.json`；日志在 `<workdir>/logs/`。

## 6. 验证记录（长期追加）

### 6.1 记录模板

```text
### <编号>（<日期>，<环境一句话>）

- 环境：<机器 / OS / Go / Redis / etcd / 布局；公网 IP、私网 IP、云资源 ID、安全组规则 ID 一律用占位符，真实值只保留在本地证据>
- 执行时 HEAD：<commit>（是否 dirty）
- 命令：<一键套件或逐项脚本命令>
- 结果：<步骤表或结果摘要>
- 证据路径：<本地 .runtime/ 路径；注明是本地证据>
- 实测差异 / 遗留：<与脚本或文档不一致处；未闭环项>
- 结论：<通过 / 部分通过 / 不可用>
```

### 6.2 ENV-01（2026-11-21，Linux 双机，filesystem coordinator）

- 环境：华为云 cn-east-3：ECS-A（4C/8G）/ ECS-B（2C/4G），Ubuntu 22.04 x86_64，Go 1.27.4，Redis 8.6.3。A：dashboard 18080、fe 8080、group1 master 6379、group2 replica 6382、group3 6383；B：proxy 19000/19001、group2 master 6380、group1 replica 6381。
- 执行时 HEAD：`c99592b1`。
- 命令：手工命令 + 手工 Playwright，未使用本套件（当时脚本尚未入库，非脚本结果）。
- 结果：

| 能力 | 结果 |
| --- | --- |
| Redis 8 内核接入（codis 模式、slot、同步 / 异步迁移、slotsrestore） | 已通过（功能）：`make gotest`、5 组 Tcl、e2e semi-async / sync、跨版本 3→8 成功 / 8→3 可观测失败（源 key 保留）、fork/RDB、复制断连恢复 PASS |
| RDB HTTP 导出 + 限速 | 已通过：Tcl `codis_rdb_export` 13 项 PASS；dashboard remote fetch PASS |
| RDB Analysis | 已通过：RDB v13 解析修复后 PASS |
| Codis ACL | 已通过：多账号、db 绑定、管理命令拒绝、revision 切换、`--acl-sync`；Playwright 新增 / 删除用户 |
| Proxy QPS 限流 | 已通过：两 proxy 各 5/20 accepted、reinit 重放、负值拒绝；Playwright 0→3→0 |
| PITR | 部分通过：happy path、并发锁、cancel-before、systemd `Restart=on-failure` PASS；truncate 中 cancel 终态为 `failed`（S17 未闭环） |
| Redis 3 移除 + 依赖安全扫描 | 已通过：govulncheck 无漏洞；go build / test PASS；npm audit 2→1 |
| FE 控制台（浏览器冒烟） | 已通过：总览 / 安全与限流 / RDB / PITR 四页加载无 console error |

- 证据路径：本地 `.runtime/state.md` 与各 `REPORT.md`（本地证据，不入库）。
- 实测差异 / 遗留：性能基线 SKIPPED；跨版本只有单向成功；`stepResync` 待核对；数据迁移页后加未覆盖；未跑 codis-ha。
- 结论：功能面已通过（当时脚本尚未入库，非脚本结果）。

### 6.3 ENV-02（2026-11-28，Linux 3 台 ECS，三成员 etcd 3.7 故障场景）

- 环境：华为云 cn-east-3a，3 台 ECS `c7.xlarge.2`（4C/8G），Ubuntu 22.04.5 x86_64（kernel 5.15.0-186），Go 1.27.4（host1 Linux 原生 `make`），etcd 3.7.4 官方 release 包三成员（HTTP + `--auth-token simple` + RBAC），Redis 8.6.3。host1：dashboard 18080；host2 / host3：codis-server 6379（slots 0–511 / 512–1023）+ codis-proxy 19000 / 11080（`etcd_register_online=true`、`cluster_nodes_compat=all`）。
- 执行时 HEAD：`3a5890d4` + 未提交工作树。
- 命令：A6 多机故障场景临时脚本（不在仓库内）。
- 结果：S-A leader 切换端到端 9.18s；S-B 隔离单成员 108s，负载 0 失败；S-C 失去 / 恢复多数派，错误返回不挂死、恢复 19.2s；S-D 正常退出，在线记录 ~0.2s 消失、锁 76ms 释放。
- 证据路径：本地 `.runtime/codis-a6/a6/`（`report.md` + `ev/`）；入库记录见 [etcd_3_7_coordinator_a6_zh.md](etcd_3_7_coordinator_a6_zh.md)。
- 实测差异 / 遗留：启动期建连 / 鉴权失败的非零退出、全隔离变体下 lease 按 TTL 过期，均按契约 v1.3 判为预期；**无仓库内真机脚本**。
- 结论：etcd 3.7 coordinator 的 A6 模块级验收通过（**非本套件**，属模块内部验证）。

### 6.4 LOCAL-2026-11-28（macOS arm64，脚本流程冒烟）

- 环境：macOS（arm64，python 3.14.10），etcd 3.7.4 darwin-arm64 单成员（本地临时端口）；product `codis-validation-suite`。
- 执行时 HEAD：`bcfc31e97eb8` + 未提交的脚本改动（`dirty`）。
- 命令：`python3 scripts/validation/suite/run_suite.py`（默认参数），退出码 0，总耗时 189.9s（约 3 分钟）。
- 结果（原文粘贴 `.runtime/realmachine/local-20261128-suite.md`）：

| 步骤 | 脚本 | 结果 | passed/failed/blocked/skipped | 耗时(s) | 证据 |
| --- | --- | --- | --- | --- | --- |
| env-host | `env/collect_env.py` | passed | 0/0/0/0 | 0.6 | `.runtime/realmachine/env-host-20261128T142003Z.json` |
| build | `build/run_build_contract.py` | passed | 7/0/0/1 | 42.0 | `.runtime/realmachine/build-20261128T142003Z.json` |
| redis8-gate | `redis8/run_functional_gate.py` | skipped | 3/0/0/1 | 45.5 | `.runtime/realmachine/redis8-gate-20261128T142003Z.json` |
| security | `security/run_dependency_audit.py` | passed | 6/0/0/0 | 12.3 | `.runtime/realmachine/security-20261128T142003Z.json` |
| setup | `env/setup_cluster.py` | passed | 0/0/0/0 | 16.4 | `.runtime/realmachine/setup-20261128T142003Z.json` |
| env-cluster | `env/collect_env.py` | passed | 0/0/0/0 | 0.5 | `.runtime/realmachine/env-cluster-20261128T142003Z.json` |
| cluster | `cluster/run_cluster_functions.py` | passed | 8/0/0/0 | 9.1 | `.runtime/realmachine/cluster-20261128T142003Z.json` |
| proxy | `proxy/run_proxy_functions.py` | passed | 7/0/0/0 | 6.2 | `.runtime/realmachine/proxy-20261128T142003Z.json` |
| acl | `acl/run_acl.py` | passed | 18/0/0/0 | 8.5 | `.runtime/realmachine/acl-20261128T142003Z.json` |
| qps | `qps/run_qps_limit.py` | passed | 11/0/0/0 | 3.0 | `.runtime/realmachine/qps-20261128T142003Z.json` |
| pitr | `pitr/run_pitr.py` | skipped | 11/0/0/1 | 12.1 | `.runtime/realmachine/pitr-20261128T142003Z.json` |
| rdb | `rdb/run_rdb_analysis.py` | passed | 7/0/0/0 | 1.1 | `.runtime/realmachine/rdb-20261128T142003Z.json` |
| migration | `migration/run_migration.py` | passed | 8/0/0/0 | 17.9 | `.runtime/realmachine/migration-20261128T142003Z.json` |
| browser | `browser/playwright` | skipped | 0/0/0/0 | 0.0 | `—` |
| benchmark | `perf/run_benchmark.py` | skipped | 0/0/0/0 | 0.0 | `—` |
| ha | `ha/run_ha.py` | passed | 4/0/0/0 | 13.4 | `.runtime/realmachine/ha-20261128T142003Z.json` |
| teardown | `env/teardown_cluster.py` | passed | 0/0/0/0 | 1.2 | `.runtime/realmachine/teardown-20261128T142003Z.json` |

- 补充：同一天另一轮 `--fast --with-browser --with-benchmark` 套件（`.runtime/realmachine/smoke-suite-fast.md`，product `codis-validation-suite2`）browser 14 用例全部通过、benchmark 4 case 通过；单次手工 `run_benchmark.py`（`.runtime/realmachine/smoke-perf.json`）GET 直连 909090 rps / 经 proxy 625000 rps（p99 0.151 ms / 0.415 ms）。这些数字只证明链路与编排可用，**不作为性能结论**。
- 证据路径：`.runtime/realmachine/local-20261128-suite.json` 与 `local-20261128-suite.md`（本地证据；子证据为同目录 `<step>-20261128T142003Z.json`）。
- 实测差异 / 遗留：`redis8-gate` 的 `build-all` 因套件传 `--skip-build` 而 skipped（预期）；`pitr` 因 S17 固定 skip 而整步显示 skipped；browser / benchmark 未开启；macOS 不走 Linux 的 cgo/jemalloc 构建，也没有 Linux 的 fork/RDB 与复制行为。
- 结论：脚本流程全部跑通；当时的 Linux 真机结论待记录，后续已在 §6.5–§6.7 补齐。

### 6.5 LINUX-2026-11-28-host1（阶段一：Linux 单机套件，浏览器待本地直连）

- 环境：华为云 cn-east-3 / AZ cn-east-3a，3 台按需 ECS `s7.xlarge.2`（4C/8G，Ubuntu 22.04.5，kernel 5.15.0-186，x86_64），EIP 按流量 300 Mbit/s 独享、随实例释放；本次只用 host1（`<host1-eip>`，私网 <host1-private-ip>），host2/host3 留给多机阶段。Go 1.27.4、gcc 11.4、tcl 8.6、python 3.10.12、govulncheck v1.10.0、etcd 3.7.4（OBS 包 `etcd-v3.7.4-linux-amd64.tar.gz`，sha256 `a0d47d07…` 与 GitHub 官方 v3.7.4 资产一致）。系统源 / Go proxy / npm 均为阿里云镜像（npm 为 `registry.npmmirror.com`）。
- 执行时 HEAD：`347748e0`（`git bundle` 上云，`rev-parse` 一致；`make build-all` 后工作树变脏，见问题 6）。
- 命令：`make build-all`（107s，jemalloc 启用，`codis-server v=8.6.3 sha=347748e0:0`）→ `PATH=$HOME/go/bin:$PATH python3 scripts/validation/suite/run_suite.py --skip browser --with-benchmark`，退出码 1，总耗时 231.5s（build 69.6s / gate 42.6s / benchmark 0.7s）。
- 结果（passed=92 failed=2 blocked=0 skipped=3）：

| 步骤 | 结果 | passed/failed/blocked/skipped | 耗时(s) |
| --- | --- | --- | --- |
| env-host | passed | 0/0/0/0 | 0.3 |
| build | passed | 7/0/0/1 | 69.6 |
| redis8-gate | skipped（3 个真实 case 全部 passed，见问题 1） | 3/0/0/1 | 42.6 |
| security | **failed**（npm-audit，见问题 2/4） | 5/1/0/0 | 33.1 |
| setup / env-cluster | passed | — | 15.0 |
| cluster | passed | 8/0/0/0 | 9.5 |
| proxy | passed | 7/0/0/0 | 6.0 |
| acl | passed | 18/0/0/0 | 7.0 |
| qps | passed | 11/0/0/0 | 2.8 |
| pitr | **failed**（pitr-lock-until-remove，见问题 3；1 固定 skip） | 10/1/0/1 | 13.3 |
| rdb | passed | 7/0/0/0 | 1.0 |
| migration | passed | 8/0/0/0 | 17.5 |
| browser | skipped（按规则从本地直连发起，阶段二） | — | — |
| benchmark | passed | 4/0/0/0 | 0.7 |
| ha | passed | 4/0/0/0 | 12.2 |
| teardown | passed | 0/0/0/0 | 0.9 |

- benchmark（loopback，`-n 100000 -c 50 -P 16`，只记录）：GET direct 1,428,571 rps / p99 1.079 ms，proxy 699,301 rps / p99 2.383 ms（比 0.490）；SET direct 552,486 rps / p99 2.079 ms，proxy 421,941 rps / p99 3.463 ms（比 0.764）。
- 证据路径（本地，不入库）：`.runtime/codis-val-1128/host1/`（`linux-20261128-host1-suite.{json,md,log}`、16 个步骤证据、`linux-20261128-host1-issues/`、`build-all.log`、`build-dirty-tree.txt`、`facts/`）。
- **问题清单（阶段一只记录，统一修复后在此追加修复记录）**：
  1. 【脚本】`redis8/run_functional_gate.py --skip-build` 时 `build-all` 为 skipped → exit 2 → 套件把整步标成 skipped，3 个真实 case 全 passed 却读作"跳过"。应与 `build/run_build_contract.py` 一致：操作者主动跳过不降级。
  2. 【脚本】`security/run_dependency_audit.py` 的 npm-audit 失败摘取只取 registry JSON 的 `summary/detail`，为空时显示 `<unknown>`，丢掉 npm stderr。
  3. 【脚本/产品语义】`pitr/run_pitr.py` 的 `pitr-lock-until-remove`：cancel 终态 `cancelled` 后 server 处于 shutdown、尚未被重启（`restart_kicked=null`）时立即断言 PING，2/2 失败；cleanup 阶段才拉起。属 S17（cancel 窗口语义未定稿）同一竞态，断言应等待重启或按 S17 处理，不能静默失败。
  4. 【环境】`registry.npmmirror.com` 未实现 audit 端点（`-/npm/v1/security/audits/quick` → 404 NOT_IMPLEMENTED），security 的 `npm-audit` 必然失败。audit 应显式走官方 registry，不可达时 blocked 而非 failed。
  5. 【环境】服务器残留 `scripts/validation/browser/node_modules` 与被中断的 `playwright install chromium` 进程（来自被中断的上一个子代理），违反"服务器不装 node/playwright"；已 kill 进程，node_modules 待清理。
  6. 【仓库卫生】`make build-all` 原地 configure in-tree jemalloc，污染工作树：15 个 `M third_party/jemalloc-go/jemalloc-5.2.1/**`（`configure~`、`jemalloc_internal_defs.h`、`private_namespace*.h` 等）+ `D third_party/jemalloc-go/je_zone_darwin.c`。构建产物未被 .gitignore 覆盖；darwin 专用源被构建脚本删除需查明。
  7. 【环境】安全组只放本机 /32 的 22 端口，FE/dashboard 端口未开放（阶段二按 2.5 开放并记录规则 ID）。
  8. 【脚本】`env/setup_cluster.py` 把 dashboard `admin_addr`、FE `--listen`、proxy `proxy_addr`/`admin_addr` 全部写成 `127.0.0.1`（产品默认配置是 `0.0.0.0:18080` / `0.0.0.0:19000`），`ss -ltnp` 无任何 0.0.0.0 监听，本地直连 `EIP:端口` 5s 超时——与 §7 规则 7 冲突，是阶段二的阻塞项。
  9. 【文档】`redis8_validation_zh.md` 只写"gate 的 build-all case 记 skipped"，未写整步会降级为 skipped（随问题 1 修复后更正）。
  10. 【真实用户访问】在当前产物下本地无法像真实用户访问 `EIP:端口`（问题 7 + 8 叠加）；不得用端口转发（规则），只能先修 8。
- 结论：Linux 单机功能面基本通过（cluster/proxy/ACL/QPS/RDB/迁移/HA/构建契约全绿），2 个失败均为脚本/环境问题而非产品回归（问题 2–4）；浏览器验证待阶段二。
- **修复记录（2026-11-28，统一修复后本地 macOS 验证，Linux 复验见下一条记录）**：
  - 问题 1：`redis8/run_functional_gate.py` 操作者主动跳过（`--skip-build`、`--only` 未选组）不再降级退出码，顶层 status=passed 并写 note。
  - 问题 2/4：`security/run_dependency_audit.py` 的 npm audit 显式走官方 registry；错误信息包含 npm stderr 与 JSON code/message；官方源不可达或镜像未实现 audit 端点 → blocked（不再是 failed / `<unknown>`）。
  - 问题 3：`pitr/run_pitr.py` 的 `pitr-lock-until-remove` 在 cancel 终态后等待 master 被 `pitr_restart_command` 拉起（≤120s）再断言；超时才 fail 并标明 S17 窗口。
  - 问题 5：host1 残留 node_modules 与 playwright 进程已清理。
  - 问题 6：根因是 Linux 专有的 `jemalloc-config` 目标原地 configure 覆盖 15 个已跟踪生成物，且 `third_party/jemalloc-go/help.mk` 的 `unlink` 顺带删除已跟踪的 `je_zone_darwin.c`（Linux 上该文件必须不存在，否则 `zone.c` 直接 `#error`）。修法：`help.mk` 按 `C_SRCS` 条件化删除，`Makefile` 新增 `jemalloc-source-restore` 在 cgo 编译完成后 `git checkout --` 还原这三个路径（`build-all`、`build-platform-artifact`、`build-no-redis-platform` 均挂载）；host1 复验构建后除待提交改动外零污染，`codis-server --version` 仍为 `malloc=jemalloc-5.3.0`，`go tool nm` 见 34 个 `je_malloc` 符号。
  - 问题 8：`env/setup_cluster.py` 新增 `--listen`（默认 `127.0.0.1`）、`--dashboard-port`、`--fe-port`；dashboard/FE/proxy 的监听地址随之配置，cluster.json 记录 `listen`；`vlib.connect_addr` 在连接侧把 `0.0.0.0` 解析为 `127.0.0.1`；`--listen 0.0.0.0 --dashboard-port 38080 --fe-port 38090` 本地验证 `*:38080/*:38090` 监听、FE 200；默认参数行为不变（browser 14 用例通过）。
  - 问题 7/9/10：7 与 10 在阶段二按 2.5 开放安全组后验证；9 随问题 1 修复更正文档。

### 6.6 LINUX-2026-11-28-host1（阶段二：复验修复 + 真实用户场景浏览器验证）

- 环境：同 6.5（host1）。执行时 HEAD：`92d01859`（含 6.5 修复记录的提交）。`make build-all` 后 `git status --porcelain` 为空（问题 6 修复生效），`codis-server v=8.6.3 sha=92d01859:0 malloc=jemalloc-5.3.0`。
- 套件（`run_suite.py --skip browser --with-benchmark`）：总耗时 225.9s，passed=92 failed=2 blocked=0 skipped=3。`redis8-gate` **passed**（3/0/0/1，问题 1 生效）、`security` **passed**（6/0/0/0，npm audit 走官方 registry；AngularJS 1.8.3 high 为已知残留）、`pitr` **failed**（见问题 11），其余与 6.5 一致全绿。
- 真实用户场景：`setup_cluster.py --product codis-val-real --groups 2 --replicas 1 --proxies 2 --fe --listen 0.0.0.0 --dashboard-port 18080 --fe-port 8080` → `ss -ltnp` 显示 `*:8080`（codis-fe）与 `*:18080`（dashboard，`admin_addr = "0.0.0.0:18080"`）。安全组新增 TCP 8080 / 18080 ← `<operator-egress-ip>/32`（规则 ID 见本地证据；验证后已撤销，复查仅剩 22 规则）。本地直连：`http://<host1-eip>:8080/` → 200；`http://<host1-eip>:18080/api/topom/xping/<xauth>` → `OK`。
- 本地 Playwright 直连（`CODIS_CLUSTER=<fe.url/dashboard.addr 改为 EIP 的 cluster.json> npx playwright test --grep-invert migration --reporter=list`）：`Running 12 tests`，8 passed / 2 failed / 1 skipped / 1 did not run（35s）。通过：acl 2、fe-smoke 4 页、pitr 非法 ts、qps 0→3→0。失败：`pitr.spec.js:169`（marker window）与 `rdb-analysis.spec.js:224`（remote fetch）→ `spawnSync <cluster-repo>/bin/redis-cli ENOENT`，补本地 redis-cli 后仍 `Could not connect to Redis at 127.0.0.1:<server port>`；`rdb-analysis.spec.js:177`（upload）skip：无本机 RDB 样本。
- 证据（本地，不入库）：`.runtime/codis-val-1128/host1/linux-20261128-host1-suite2.*`、`linux-20261128-host1-suite2-issues/`、`.runtime/codis-val-1128/real/`（cluster.remote/local.json、playwright.log、ss、curl、SG 建撤回显）。
- **问题清单（阶段二，待统一修复）**：
  11. 【脚本/竞态】`pitr/run_pitr.py` 的 `pitr-cancel-before`：cancel 落地时 job 已进入 `shutdown` 步骤（`shutdown ran before the cancel landed`），断言失败并级联 `pitr-lock-until-remove`（`produced no job to lock`）；同命令换集群复现全过（11 passed）。事实：cancel 与异步步骤推进存在时间窗；推断：断言把"cancel 一定早于 shutdown"当作前提。修法方向：cancel 的语义只断言终态 `cancelled` 与 server 最终可用，把到达的步骤列表作为数据记录；`pitr-lock-until-remove` 自建 job，不依赖前一个 case。
  12. 【浏览器用例】`pitr.spec.js`（marker window）与 `rdb-analysis.spec.js`（remote fetch）依赖服务器侧 `cluster.repo/bin/redis-cli` 与 `127.0.0.1:<server port>` 直连，本地直连模式必然失败（`helpers.js:173` 用 `cluster.repo` 拼 redis-cli 绝对路径；cluster.json 的 servers/proxies 是 127.0.0.1）。修法方向：这类用例打 `@serverOnly` 标签，远端模式（`cluster.listen == 0.0.0.0` 或 `CODIS_REMOTE=1`）显式 skip 并写明原因，本地直连只跑 FE/dashboard HTTP 可完成的用例。
  13. 【浏览器用例/命令】`--grep-invert migration` 把 `fe-smoke.spec.js` 的"migration page"用例一并排除（标题含 migration），实跑 12 而非 13。修法方向：用标签（`@serverOnly`）而不是标题关键字排除；手册 2.5 命令同步更正。
  14. 【浏览器用例/证据】命令行 `--reporter=list` 覆盖了 playwright.config 的 json reporter，`test-results/results.json` 未生成。修法方向：远端运行用 `--reporter=list,json`（或 `PLAYWRIGHT_JSON_OUTPUT_NAME`），套件的 browser 步骤读取该文件。
  15. 【浏览器用例】`rdb-analysis.spec.js` upload 用例在远端模式因无本机 RDB 样本而静默 skip；修法方向：提供一个仓库内的小样本 RDB（或 `CODIS_RDB_FILE` 指引）并在文档写明。
- 结论：真实用户场景（本地直连 EIP:端口）**已打通**，FE 与 dashboard API 流程类用例可从本地验证；依赖服务器侧工具的 3 个用例需按 12–15 调整后才能在本地直连模式下给出明确结论。

- **修复记录（11–15）**（本地修复后在 host1 复验；HEAD `75069dca` + 本地工作区改动，未提交）：
  - 11. `pitr/run_pitr.py`：`pitr-cancel-before` 不再断言"cancel 一定早于 shutdown"——cancel 后只要求终态 `cancelled`、失败步骤为空、master 重新可用（复用 `wait_master_restart_after_cancel`，即 cancel 落到 `shutdown` 之后时由 `pitr_restart_command` 拉起），到达的步骤列表写入 `case.data.steps` 作为数据；`pitr-lock-until-remove` 改为自建 job（create → 立即 cancel → 等终态 → 断言 800 `is locked by pitr job` 且点名该 job → remove → 再 create 成功），不再依赖前一个 case，且对 cancel 落在 `shutdown` 窗口产生的 `cancelled/succeeded/failed` 终态都容忍（该 case 只验锁），随后同样等待 master 可用/副本 resync。
  - 12/13. `browser/tests/helpers.js` 新增远端判定（`cluster.listen == "0.0.0.0"` 或 `CODIS_REMOTE=1` → `ctx.remote`）与 `CODIS_REDIS_CLI` 覆盖；`pitr.spec.js`（marker-window）、`rdb-analysis.spec.js`（upload、remote-fetch）、`migration.spec.js` 标题加 `@serverOnly`，用例内在远端模式 `test.skip(true, "server-only: needs redis-cli and server ports on the cluster host; run with --grep-invert @serverOnly")`；本地命令恢复为 `npx playwright test`（不再 `--grep-invert migration`，`fe-smoke` 的 migration page 用例回到运行）。
  - 14. `browser/playwright.config.js` 里 `PLAYWRIGHT_JSON_OUTPUT_NAME` 默认指向 `test-results/results.json`（`--reporter=list,json` 会整体替换 config 的 reporter，CLI 版 json reporter 默认写 stdout），因此远端命令 `npx playwright test --reporter=list,json` 一定落盘。
  - 15. 新增 `browser/fixtures/sample.rdb`（`bin/codis-server` 在临时目录 `SAVE` 产生，5 个 key、RDB 版本 `REDIS0013`、404 字节；原生 Redis 8.4+ 会写 version 15，dashboard 的 `third_party/rdb` 解析器只到 13，不能用它生成）。`helpers.js` 在 `CODIS_RDB_FILE` 未设且拿不到 master RDB（远端模式或被删了 `dir`/`conf`）时回退到该样本；`scripts/validation/.gitignore` 用 `!browser/fixtures/*.rdb` 放行（仓库根 `.gitignore` 忽略所有 `*.rdb`）。
  - 本地复验（macOS，`setup_cluster.py --groups 2 --replicas 1 --proxies 2 --fe` 新集群）：`run_pitr.py` 连续 3 次均 **11 passed / 1 skipped（固定 S17）**，exit 2；`npx playwright test --reporter=list,json` **14 passed / 0 skipped**，`test-results/results.json` 生成；teardown 后无残留进程。
  - host1 复验（`setup_cluster.py --product codis-val-pitr3 --groups 2 --replicas 1 --proxies 1 --no-fe` 新集群）：`run_pitr.py` 连续 3 次均 **11 passed / 1 skipped**（其中 2 次的 `pitr-cancel-before` 实际到达了 `shutdown` 步骤却仍判定通过，正对应问题 11）。中途曾出现（既有竞态，非本次改动引入）：cancel 落在 `shutdown` 时 dashboard 的 `SHUTDOWN` 读超时（5s）导致 job `failed` 且 master 短暂下线，紧接着的下一次 run 会在 precheck 里 `Connection refused`；复验时在每次 run 前等待 4 个 server `PING` 就绪即可稳定 3/3。
  - 远端浏览器复验（`setup_cluster.py --product codis-val-real2 ... --fe --listen 0.0.0.0 --dashboard-port 18080 --fe-port 8080`，`ss -ltnp` 显示 `*:8080` / `*:18080`）：本地 `npx playwright test --reporter=list,json` → **10 passed / 4 skipped**（skipped 全是 `@serverOnly`，`results.json` 里带原因文案）；pass 的 10 个含 fe-smoke 5 页（含 migration page）、acl 2、qps、pitr 非法 ts、pitr 不存在的 server。证据：`.runtime/codis-val-1128/real2/`（cluster.remote/local.json、playwright.log、results.json、sg_rule_*.json、sg_after_revoke.json）。
  - 安全组：本次出口 IP 与 6.6 记录时不同（以 `curl https://ipinfo.io/what-is-my-ip` 的当次结果为准，不要复用历史 IP），故新增规则按当次 IP：TCP 8080 与 TCP 18080 ← 当次出口 /32；另外原 TCP/22 规则只放行旧出口 /32，为进入 host1 临时开放 TCP/22 ← 当次出口 /32，用完即撤。全部验证后均已撤销，`ShowSecurityGroup` 复查只剩原 22 规则 + 同组规则 + 出方向规则；所有规则 ID 只记录在本地证据（`.runtime/codis-val-1128/real2/sg_rule_*.json`）。

### 6.7 LINUX-2026-12-04-ENV-03（Valkey 9.2.1 + Proxy 命令镜像一期全量回归，4 轮收敛）

- 环境：华为云 `cn-east-3a` `s7.xlarge.2`（4C/8G，Intel Xeon Platinum 8378C @ 2.80GHz），Ubuntu 22.04.5 LTS x86_64（kernel `5.15.0-186-generic`），Go 1.27.4（`CGO_ENABLED=1`），gcc 11.4.0，Python 3.10.12，`redis-py 8.1.0`，etcd 3.7.4，Valkey 9.2.1（`bin/codis-server`，`malloc=jemalloc-5.3.0`）。单机验证集群（product `codis-validation-suite`，2 group × 1 master + 1 replica、2 proxy、FE + 本地单成员 etcd）；真实 IP / 云资源 ID / 安全组规则 ID 仅保留在本地证据。
- 执行时 HEAD：`c667a50432de` + 本轮修复与脚本工作树（含 `extern/valkey-9.2.1/src/slots_async.c`、`pkg/proxy/mapper.go`、`scripts/validation/{valkey,mirror}`）；两处产品修复在执行时尚未提交，入库后须回填实际 commit。
- 命令：`PATH="$HOME/go/bin:$PATH" python3 scripts/validation/suite/run_suite.py --skip browser --skip benchmark`（第 4 轮整轮耗时 222.8s；按要求跳过性能测试）。
- 四轮收敛与关键修复：
  - 第 1 轮（57 passed / 49 failed，1094.9s）：暴露 2 处真实产品缺陷——① `extern/valkey-9.2.1/src/slots_async.c` 事件回调内 `alsoPropagate` 未刷出导致 `blocked.c:431 'server.also_propagate.numops == 0'` 断言中止，引发 `cluster` 及后续步骤连锁失败；② `pkg/proxy/mapper.go` 未禁止 `HELLO`，导致 `redis-py 8.1.0` 透传 `HELLO 3` 切换共享后端连接为 RESP3（`bad resp type <unknown-0x25>`）。另暴露新增 `valkey`/`mirror` 脚本漏调 `ManagedProcess.start()`。
  - 第 2 轮（97 passed / 9 failed，337.7s）：两处产品修复在真机全部确认生效——`codis-server` 0 崩溃，`cluster`/`proxy`/`acl`/`qps`/`migration`/`ha` 全绿，FE 远端直连 Playwright 10 passed / 4 `@serverOnly` skipped / 0 failed；剩余 8 处为新脚本断言细节（A2 密码探测、A3 二进制 `-DUMP`、A5 不可压缩载荷限速、A6 `INFO server` 段、A7 `expect` callable、`mirror` proxy 三元组 xauth 与 ACL 同步判定）+ 1 处既有 Linux flaky。
  - 第 3–4 轮（103/3 → **105 passed / 1 failed / 4 skipped**，222.8s）：补齐 A3 同 tag 种子键 `{fence}:other` 与 `mirror-acl-linkage` 对 `redis-py 8.x` `NoPermissionError` 兼容后，`valkey` 10/10、`mirror` 6/6 全绿；快速复验（`--fast --only valkey --only mirror`）16/16 `EXIT=0`。
- 第 4 轮整轮结果（原文自 `.runtime/codis-val-1204/round4/suite/suite-20261204T152914Z.md`）：

| 步骤 | 脚本 | 结果 | passed/failed/blocked/skipped | 耗时(s) |
| --- | --- | --- | --- | --- |
| env-host | `env/collect_env.py` | passed | 0/0/0/0 | 0.3 |
| build | `build/run_build_contract.py` | passed | 7/0/0/1 | 66.6 |
| gate | `redis8/run_functional_gate.py` | failed（既有 Linux flaky） | 2/1/0/2 | 29.6 |
| security | `security/run_dependency_audit.py` | passed | 6/0/0/0 | 23.5 |
| setup / env-cluster | `env/setup_cluster.py` / `collect_env.py` | passed | 0/0/0/0 | 13.8 |
| valkey | `valkey/run_valkey_engine.py` | passed | 10/0/0/0 | 11.7 |
| cluster | `cluster/run_cluster_functions.py` | passed | 8/0/0/0 | 9.5 |
| proxy | `proxy/run_proxy_functions.py` | passed | 7/0/0/0 | 6.0 |
| acl | `acl/run_acl.py` | passed | 18/0/0/0 | 7.9 |
| qps | `qps/run_qps_limit.py` | passed | 11/0/0/0 | 2.8 |
| mirror | `mirror/run_mirror.py` | passed | 6/0/0/0 | 6.9 |
| pitr | `pitr/run_pitr.py` | skipped（S17 固定 skip） | 11/0/0/1 | 14.9 |
| rdb | `rdb/run_rdb_analysis.py` | passed | 7/0/0/0 | 1.0 |
| migration | `migration/run_migration.py` | passed | 8/0/0/0 | 14.5 |
| browser | `browser/playwright` | skipped（Round 2 本地直连 10/0/0/4 已验） | 0/0/0/0 | 0.0 |
| benchmark | `perf/run_benchmark.py` | skipped（按要求不测性能） | 0/0/0/0 | 0.0 |
| ha | `ha/run_ha.py` | passed | 4/0/0/0 | 12.7 |
| teardown | `env/teardown_cluster.py` | passed | 0/0/0/0 | 1.1 |

- 浏览器与发布产物：第 2 轮（已含全部产品修复）本地 Playwright 直连 `EIP:8080/18080` **10 passed / 4 `@serverOnly` skipped / 0 failed**，`fe-remote-stats.txt` 确认显示 `server_name=valkey valkey=9.2.1`，临时安全组规则已撤销；`make build-platform-artifact` 已校验 `bin/linux-amd64/` 完整目录结构（第一轮留证 `phase3-artifact.txt`）。
- 证据路径（本地，不入库）：`.runtime/codis-val-1204/ROUND4.md`、`round4/suite/`（46 个证据与日志）、`round2/browser/`、`phase3-artifact.txt`、`fe-remote-stats.txt`、`RELEASED.md`（环境已销毁，远端 187 个文件已保全至 `released/realmachine/`）。详细专项记录见 [valkey9_codis_server_zh.md](valkey9_codis_server_zh.md) 与 [proxy_mirror_zh.md](proxy_mirror_zh.md)。
- 实测差异 / 遗留：
  - 唯一失败为 `gate` → `make gotest` → `TestACLDBUnboundUserSelectTakesEffect`（`pkg/proxy/acl_db_routing_test.go:226`），对照实验在同机纯 HEAD 与修复树各跑 10 次均 7 过 3 败（macOS 20/20 全过），确认系既有 Linux flaky，单开 issue 追踪；
  - 性能测试、Mirror 延迟对比、A6 30 分钟长稳压测本轮按要求未执行；`linux/arm64` 与多机跨网段布局未覆盖。
- 结论：**功能与集成面通过**（产品零崩溃，所有功能脚本与远端浏览器均通过）。

### 6.8 下次 Linux 真机记录

（按 6.1 模板追加；至少记录：机器与网络（EIP/私网/安全组）、发行版与内核、CPU / 内存、Go / Node 版本、etcd 来源与 sha256、HEAD、`run_suite.py` 参数与整份步骤表、本地 Playwright 驱动远端 FE 的结果（2.5）、证据路径、与 LOCAL 冒烟的差异、问题清单。规则：真机过程中出现的问题先记录到本节，再统一修复。）

## 7. 维护规则

1. 新增 / 修改功能 → 加脚本或 case，并在第 3 节总表补行或改行。
2. 同步三处索引：本手册第 3 节、[scripts/validation/README.md](../../scripts/validation/README.md) 的"能力 ↔ 文档 ↔ 脚本总表"、[doc/validation/README.md](README.md) 的"脚本索引"。
3. 对应能力文档补 / 更新 `## 真机验证脚本` 一节（环境、命令、case 清单、实测差异）。
4. 每次真机运行后在第 6 节追加一条记录，不要改写历史记录；状态与遗留变化写进新记录。
5. 修改 `setup_cluster.py` 的 `cluster.json` 字段要同步 `env/teardown_cluster.py` 与 `env/collect_env.py`，否则拆除与采集会读到旧字段。
6. 改 case id 要谨慎：详细文档与 ENV 记录会引用 case id；改名时同步所有引用。
7. 浏览器用例**不得在服务器内运行，也不走 SSH 端口转发**：新增 spec 必须保证本地 Playwright 直连 `EIP:端口` 可跑通（只依赖 FE/dashboard 的 HTTP 端口，安全组对本机 `/32` 开放）；若 spec 需要一个 dashboard 可达的一次性实例（如迁移源）或依赖集群机上的 `redis-cli` / `127.0.0.1:<server port>`，必须在标题打 `@serverOnly` 标签，并在用例内对远端模式（`cluster.listen == "0.0.0.0"` 或 `CODIS_REMOTE=1`）显式 `test.skip` 写清原因，且在 2.5 登记。验证集群脚本必须支持 FE/dashboard 监听 `0.0.0.0`，否则真实用户无法访问。

## 8. 与 `doc/redis8_validation_zh.md` 验证 Gate 的关系

[redis8_validation_zh.md](../redis8_validation_zh.md) 的验证 Gate 是 Redis 8 迁移的**模块级**门禁；本手册是**整体回归**，覆盖其中可在单机验证集群上复现的部分：

| Gate 项 | 本手册覆盖情况 | 说明 |
| --- | --- | --- |
| default-build | 覆盖 | `build/run_build_contract.py` 的 `build-all` / `binaries-version` / 默认配置逐行一致 |
| go-regression | 覆盖 | 默认经 `redis8-gate` 的 `gotest` case 跑 `make gotest`（`--fast` 时跳过）；build 步骤的 `--with-gotest` 只是重复的可选项 |
| redis-tcl-codis-suite | 覆盖 | `redis8/run_functional_gate.py` 的 `tcl-codis` |
| e2e-local-codis-cluster | 覆盖 | 同脚本的 `e2e-local`（semi-async + sync） |
| linux-formal-handoff | **不覆盖** | 多机部署、Linux fork/RDB 与复制、部署包装要单独记录 |
| cutover-runbook-draft | **不覆盖** | 文档评审项，不在脚本范围 |
| （Gate 之外）A6 故障注入 | **不覆盖** | 见 [etcd_3_7_coordinator_a6_zh.md](etcd_3_7_coordinator_a6_zh.md) |
| （Gate 之外）Linux 性能基线阈值 | **不覆盖** | `perf/run_benchmark.py` 只记录不判阈值 |
