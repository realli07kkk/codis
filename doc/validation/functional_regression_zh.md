# Codis 真机整体功能回归手册

本文是 Codis 新线（etcd 3.7）**整体功能验证**的长期手册：一次功能迭代做完后，在真实 Linux 环境把集群拉起来，把各功能跑一遍，确认迭代后整体集群仍然 OK。模块内部验证不在本文范围。

文档链：本索引 [doc/README.md](../README.md) → [真机验证进度索引](README.md) → **本手册** → 各能力的详细文档（各自带 `## 真机验证脚本` 一节）。

## 1. 目的与口径

- **整体功能验证，不是模块内部验证。** 目标是"做完一次功能迭代后，在真实 Linux 环境把集群拉起来、把各功能跑一遍、确认迭代后整体集群 OK"。判据是端到端行为：集群能建、拓扑对、路由对、迁移对、各功能页面对。
- **不做模块级故障注入。** etcd 内部故障（leader 切换、隔离成员、失去/恢复多数派、正常退出）属于 `doc/etcd_3_7_release_notes_zh.md` 的 A6 验收记录（[etcd_3_7_coordinator_a6_zh.md](etcd_3_7_coordinator_a6_zh.md)），由模块级临时脚本执行，不在本手册的套件里，也不提供仓库内脚本。
- **真机 = Linux**（Ubuntu 22.04、Rocky 等），最好与发布目标同发行版、同架构。**macOS 只算"脚本流程冒烟"**：编排、参数、证据格式、浏览器用例可以验证，但不能作为真机结论。按 [进度索引的口径](README.md#口径)，macOS 结果不计入真机验证。
- **当前状态**：全部能力目前只有 macOS 脚本冒烟（etcd 3.7 新线，2026-11-28）。Linux 真机脚本运行记录待用户下次提供机器后追加到第 6 节。
- **本手册长期维护**：每完成一次迭代验证，就在第 6 节追加一条记录；新增功能必须同步第 3 节总表与 [scripts/validation/README.md](../../scripts/validation/README.md) 的总表。

## 2. 验证流程

### 2.1 前置条件

| 依赖 | 要求 | 说明 |
| --- | --- | --- |
| etcd | 3.7.x | 按 `--etcd-bin` / 环境变量 `ETCD_BIN` / `PATH` / `<repo>/.runtime/tools/etcd-v3.7.x-linux-<arch>/etcd` 的顺序发现（`vlib.find_etcd_binary`，`setup_cluster.py` 自动发现）；也可用 `--etcd-endpoints` / `--etcd-config` 接已有 etcd |
| Go 工具链 + gcc/make | 能跑 `make build-all`（含 codis-server） | Linux 构建依赖（jemalloc autogen 需要 `autoconf`/`automake`/`libtool`/`gawk`）见 [build_and_release_zh.md](../build_and_release_zh.md) |
| `tclsh` | Redis Tcl gate（`extern/redis-8.6.3/runtest`） | `redis8/run_functional_gate.py` 的 `tcl-codis` case |
| node + Playwright chromium | `scripts/validation/browser` 下 `npm install` + `npx playwright install chromium`，只需一次 | 浏览器用例 |
| `govulncheck` | 在 `PATH` 中 | 安全审计步骤；本机实测安装在 `~/go/bin`，需要 `PATH=$HOME/go/bin:$PATH` |
| python3 | ≥ 3.10 | 脚本纯标准库，不引入 pytest 等依赖 |

### 2.2 一键运行（推荐）

```bash
PATH=$HOME/go/bin:$PATH python3 scripts/validation/suite/run_suite.py
```

默认行为：自建一次性 product `codis-validation-suite`，2 group ×（1 master + 1 replica）、2 proxy、带 FE；步骤顺序 `build → redis8-gate → security → setup → env-cluster → cluster → proxy → acl → qps → pitr → rdb → migration → [browser] → [benchmark] → ha → teardown`；产物是 `.runtime/realmachine/suite-<run-id>.json` 与 `suite-<run-id>.md`，其中 Markdown 表格可直接贴进第 6 节。

常用开关（完整参数用 `--help` 看）：

| 开关 | 作用 |
| --- | --- |
| `--fast` | 复用已有 `bin/`：build 步骤加 `--skip-build --skip-platform`，gate 只跑 `--only e2e` |
| `--with-browser` | 跑 Playwright 全部 spec |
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

python3 scripts/validation/cluster/run_cluster_functions.py --cluster <cluster.json>
python3 scripts/validation/proxy/run_proxy_functions.py   --cluster <cluster.json>
python3 scripts/validation/acl/run_acl.py                 --cluster <cluster.json>
python3 scripts/validation/qps/run_qps_limit.py           --cluster <cluster.json>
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

## 3. 验证模块 ↔ 脚本总表

脚本路径相对 `scripts/validation/`；"默认证据"是脚本默认写入的证据文件（相对 `.runtime/realmachine/`；套件内统一改为 `<step>-<suite-run-id>.json`）。

| 模块 | 整体验证内容 | 脚本（相对 scripts/validation/） | 浏览器用例 | 默认证据 | 不覆盖什么 |
| --- | --- | --- | --- | --- | --- |
| 环境与集群生命周期 | 8 类环境字段采集（etcd 版本 / 健康 / 命名空间 / 拓扑锁探测）；本地单成员 etcd 或外部 etcd 拉起集群、proxy 在线注册 + CLUSTER NODES compat=all、`sync-action` + `resync-group` 收尾；按 pid/pidfile 停进程（etcd 本地模式一并停）并写 cleanup.json | `env/collect_env.py`、`env/setup_cluster.py`、`env/teardown_cluster.py` | — | `env-<run-id>.json`、`<run-id>/cluster.json`、`<run-id>/cleanup.json` | 多机部署布局；etcd 三成员运维（TLS / 鉴权轮换 / 备份） |
| 构建与 CLI 契约 | `make build-all`、各二进制 `--version`、`--default-config` 与 `config/*.toml` 逐行一致、`--help` 无旧 coordinator 选项 token、`--filesystem` / `--zookeeper` 被拒、host 平台 no-redis 产物清单、可选 `make gotest` | `build/run_build_contract.py` | — | `build-contract-<run-id>.json`（套件内 `build-<suite-run-id>.json`） | 运行时行为、性能、交叉 C 工具链构建 |
| Redis 8 功能 gate | `make build-all`（可 `--skip-build`）、`make gotest`、Redis 8 Codis Tcl 四组套件、e2e（semi-async + sync） | `redis8/run_functional_gate.py` | — | `redis8-gate-<run-id>.json` | 性能 gate；Linux fork/RDB、复制、部署包装 |
| 安全依赖审计 | `govulncheck`、`go build`、`go test`、`npm audit`、Redis 3 移除断言、codis-server 版本 | `security/run_dependency_audit.py` | — | `security-audit-<run-id>.json` | 供应链以外的运行安全；AngularJS 1.8.3 high 为已知残留 |
| 集群基础功能 | 8 case：precheck（dashboard 应答、各组 synced、1024 slot 已分配、proxy 在线）、拓扑视图、hash tag / 多库路由与 key 落点（master + replica）、单 slot 迁移、32 slot 范围迁移 + 持续负载零错误、rebalance、proxy 在线注册 + CLUSTER NODES all、proxy 删除 / 重上线（`--dashboard` 重启自动上线） | `cluster/run_cluster_functions.py` | — | `run_cluster_functions-<run-id>.json` | coordinator 故障注入（属 A6）；ACL / QPS / PITR / RDB / 迁移（各有脚本） |
| proxy 能力 | 7 case：CLUSTER NODES all / self / disabled、CLUSTER 其它子命令拒绝、CLIENT LIST、Stream 单 key / 同 tag 多 key / 跨 tag CROSSSLOT 与 BLOCK 拒绝、热 key 缓存 + 跨 proxy 广播失效、AUTH 防暴破锁定 / 解锁 | `proxy/run_proxy_functions.py` | — | `run_proxy_functions-<run-id>.json` | ACL、QPS 限流、slot 路由（各自脚本） |
| ACL | 18 case：多账号、db 绑定、管理命令拒绝、revision 切换、`--acl-sync`、Redis 重启后重同步、明文密码拒绝等 | `acl/run_acl.py` | `browser/tests/acl.spec.js`（新增 + 删除用户） | `run_acl-<run-id>.json` | 浏览器只覆盖部分交互；proxy 认证路径的其它分支 |
| QPS 限流 | 11 case：两 proxy 各 5/20 accepted、reinit 重放、负值拒绝、AUTH/QUIT 豁免与本地命令消耗预算 | `qps/run_qps_limit.py` | `browser/tests/qps-limit.spec.js`（0 → 3 → 0） | `run_qps_limit-<run-id>.json` | 被拒请求的后端 commandstats delta |
| PITR | 12 case（1 固定 skip）：happy path、并发锁、cancel-before、非 master / 未知 server / 非法 ts / 超出区间拒绝、AOF 关闭拒绝、xauth 守卫、清理 | `pitr/run_pitr.py` | `browser/tests/pitr.spec.js`（非法 ts、成功 9 步、未知 server、删除） | `run_pitr-<run-id>.json` | `pitr-cancel-in-truncate`（S17 语义未定稿，固定 skipped）；`stepResync` 复制结果核对 |
| RDB 分析 | 7 case：导出端直连、remote fetch、upload、workspace、拒绝类、清理 | `rdb/run_rdb_analysis.py` | `browser/tests/rdb-analysis.spec.js`（upload + remote fetch） | `run_rdb_analysis-<run-id>.json` | 大文件 / 异常 RDB 变体 |
| 数据迁移控制台 | 8 case：precheck 与 `validation-*` 残留清理、参数拒绝、standalone → codis（scan / rdb / sync）、codis → standalone scan、cluster-mode → codis scan、任务生命周期（stop / remove / log / 并发上限 2） | `migration/run_migration.py` | `browser/tests/migration.spec.js`（列表反映任务终态） | `run_migration-<run-id>.json` | FE 表单交互（浏览器用例只验证列表反映任务）；大数据量、增量同步失败恢复 |
| codis-ha | 4 case：precheck（各组 synced、有副本）、进程启动并发现 dashboard、SIGKILL master 后副本提升、停 ha 后恢复拓扑为副本 | `ha/run_ha.py` | — | `run_ha-<run-id>.json` | 多副本选择策略；dashboard 的 proxy/server 修复路径；coordinator 故障注入 |
| 性能基线 | 4 case：precheck、直连 master、经 proxy、汇总（吞吐与 p99 比值），**只记录不判阈值** | `perf/run_benchmark.py` | — | `run_benchmark-<run-id>.json`（另有 `run_benchmark-<run-id>/` 日志目录） | 阈值判定与正式 Linux 基线；长稳 / 容量 |
| FE 浏览器 | 6 个 spec 共 14 用例：`fe-smoke.spec.js`（5 页：overview / security / analysis / recovery / migration 加载无 console error 或 HTTP ≥ 400） + acl 2 + qps 1 + pitr 3 + rdb 2 + migration 1 | `browser/tests/*.spec.js`（`helpers.js` 解析 `CODIS_CLUSTER`） | 同左，共 14 用例 | `browser-<run-id>.json`（套件内） | 需要真实集群与 FE；会真实改 ACL / 限流 / 建任务，只能对一次性验证集群跑 |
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

`env-host → build → redis8-gate → security → setup → env-cluster → cluster → proxy → acl → qps → pitr → rdb → migration → [browser] → [benchmark] → ha → teardown`

- `build` 先跑，`redis8-gate` 复用它的产物（套件给 gate 传 `--skip-build`）；`security` 不依赖集群，放在 setup 之前。
- 场景步骤按"改拓扑的在前、改配置的居中、破坏性的最后"排：`cluster` 会做 slot 迁移 / rebalance，`proxy` 会改 TOML 重启 proxy，`acl` / `qps` / `pitr` / `rdb` 各自在 `finally` 复位状态，`migration` 会起临时 Redis。
- `browser` 在 `ha` 之前：Playwright 用例会在一次性集群里真实种数据再删掉。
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
| Redis 8 内核接入（codis 模式、slot、同步 / 异步迁移、slotsrestore） | 已通过（功能）：`make gotest`、4 组 Tcl、e2e semi-async / sync、跨版本 3→8 成功 / 8→3 可观测失败（源 key 保留）、fork/RDB、复制断连恢复 PASS |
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
- 结论：脚本流程全部跑通，**Linux 真机结论待记录**。

### 6.5 下次 Linux 真机记录

（等用户提供机器后，按 6.1 模板追加；至少记录：发行版与内核、CPU / 内存、Go 版本、etcd 部署形态与版本、HEAD、`run_suite.py` 参数与整份步骤表、证据路径、与 LOCAL 冒烟的差异。）

## 7. 维护规则

1. 新增 / 修改功能 → 加脚本或 case，并在第 3 节总表补行或改行。
2. 同步三处索引：本手册第 3 节、[scripts/validation/README.md](../../scripts/validation/README.md) 的"能力 ↔ 文档 ↔ 脚本总表"、[doc/validation/README.md](README.md) 的"脚本索引"。
3. 对应能力文档补 / 更新 `## 真机验证脚本` 一节（环境、命令、case 清单、实测差异）。
4. 每次真机运行后在第 6 节追加一条记录，不要改写历史记录；状态与遗留变化写进新记录。
5. 修改 `setup_cluster.py` 的 `cluster.json` 字段要同步 `env/teardown_cluster.py` 与 `env/collect_env.py`，否则拆除与采集会读到旧字段。
6. 改 case id 要谨慎：详细文档与 ENV 记录会引用 case id；改名时同步所有引用。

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
