# Codis 真机验证脚本索引

`scripts/validation/` 存放 Codis 真机验证的可执行部分：环境采集、单机验证集群的搭建与清理、各能力场景脚本、Playwright 浏览器用例。它们与 [真机验证进度索引](../../doc/validation/README.md) 配套使用：脚本负责跑场景、留证据，结论和遗留项仍写回 `doc/validation/`。开机前按[真机验证部署契约](../../doc/validation/deployment_contract_zh.md)选择单机或三机。

约束：Python 3.10+ 兼容，Linux 真机（Ubuntu 22.04）与本地 macOS 都能直接运行，不修改被测代码。既有脚本仅依赖 Python 标准库；新增脚本（`valkey/run_valkey_engine.py`、`mirror/run_mirror.py`）按需使用官方 Python Redis SDK（`requirements.txt`：`pip3 install -r scripts/validation/requirements.txt`），缺失时以 `blocked`（退出码 2）显式提示安装命令。

## 用途与边界

- 覆盖：环境采集与集群生命周期、构建与 CLI 契约、功能 gate（默认 Valkey 9.2.1，Redis 8.6.3 基线可选）、依赖与供应链安全扫描、集群基础功能（拓扑 / 路由 / slot 迁移 / rebalance / 在线注册）、Proxy 能力（CLUSTER NODES / CLIENT LIST / Stream / 热 key 缓存 / AUTH 防暴破）、Codis ACL、Proxy QPS 限流、PITR 数据闪回、RDB Analysis、数据迁移控制台、codis-ha、性能基线（`valkey-benchmark` 基础 4 case，`--extended` 追加多分片直连 / 单·多 Proxy 容量 / pprof / 100-key MGET·MSET / QPS·ACL·HotKeyCache·Mirror 场景矩阵，只记录不判阈值）、FE 浏览器用例，以及把它们串起来的一键套件。
- 不覆盖：多机部署、coordinator 故障注入、性能阈值判定、Linux 专属行为（fork/RDB、复制）、多平台交叉构建与发布目录结构。完整清单见[限制](#限制)。
- 脚本只做单机布局：dashboard、fe、proxy、codis-server、etcd（本地模式时）全部同机，coordinator 统一为 etcd 3.7（也可以用 `--etcd-endpoints` / `--etcd-config` 接外部 etcd）。ENV-01 那种双机布局没有脚本化。
- 证据是本地 JSON 文件，默认落在 `.runtime/`（已 gitignore）；入库的只有文档，以及文档里引用的证据路径。

## 目录结构

```text
scripts/validation/
├── README.md                    # 本文件：脚本总索引
├── requirements.txt             # Python SDK 依赖（官方 redis-py，供 valkey / mirror 使用）
├── vlib.py                      # 共享库（进程/RESP/HTTP/证据/配置生成），不直接运行
├── env/
│   ├── collect_env.py           # 采集 8 类环境字段 -> env-<run-id>.json
│   ├── setup_cluster.py         # 拉起单机验证集群（本地或外部 etcd）-> <workdir>/cluster.json
│   └── teardown_cluster.py      # 停进程（pidfile 兜底）、等端口释放、删 workdir -> cleanup.json
├── build/
│   └── run_build_contract.py    # build-all / 二进制 --version / 默认配置逐行一致 / CLI 契约 / 可选 gotest
├── redis8/
│   └── run_functional_gate.py   # build / gotest / gate-artifacts / Tcl / e2e；默认 Valkey gate，--gate redis8 走基线
├── security/
│   └── run_dependency_audit.py  # govulncheck / go build / go test / npm audit / Redis 3 移除断言
├── valkey/
│   └── run_valkey_engine.py     # Valkey 9.2 引擎专项验收 A0-A8（使用 redis-py），11 个 case
├── cluster/
│   └── run_cluster_functions.py # 拓扑 / 路由 / slot 迁移（含负载）/ rebalance / 在线注册，8 个 case
├── proxy/
│   └── run_proxy_functions.py   # CLUSTER NODES / CLIENT LIST / Stream / 热 key / AUTH 防暴破，7 个 case
├── acl/
│   └── run_acl.py               # Codis ACL，18 个 case
├── qps/
│   └── run_qps_limit.py         # Proxy QPS 限流，11 个 case
├── mirror/
│   └── run_mirror.py            # Proxy 命令镜像（Mirror 一期，使用 redis-py），6 个 case
├── pitr/
│   └── run_pitr.py              # PITR 数据闪回，12 个 case
├── rdb/
│   └── run_rdb_analysis.py      # RDB Analysis，7 个 case
├── migration/
│   └── run_migration.py         # 数据迁移控制台，8 个 case
├── ha/
│   └── run_ha.py                # codis-ha 故障切换与拓扑恢复，4 个 case
├── perf/
│   └── run_benchmark.py         # valkey-benchmark 性能基线（只记录不判阈值）：4 个基础 case + 11 个 --extended 扩展 case
├── suite/
│   └── run_suite.py             # 一键套件：起集群 -> 按序跑全部脚本 -> 汇总 JSON + Markdown
└── browser/
    ├── README.md                # Playwright 工程说明（中文）
    ├── package.json             # @playwright/test 固定 1.65.1
    ├── playwright.config.js     # 串行 chromium，list + json reporter
    └── tests/
        ├── helpers.js           # 上下文/环境变量解析、FE 导航、dashboard API、页面错误采集
        ├── fe-smoke.spec.js     # 5 个页面（overview/security/analysis/recovery/migration）无 console error / HTTP >= 400
        ├── acl.spec.js          # 新增 + 删除 ACL 用户
        ├── qps-limit.spec.js    # 限流 0 -> 3 -> 0
        ├── pitr.spec.js         # 非法 ts、成功任务 9 步、不存在 server、删除
        ├── rdb-analysis.spec.js # upload + remote fetch
        └── migration.spec.js    # 数据迁移列表反映任务终态
```

共 6 个 spec、14 个用例。`vlib.py` 被所有脚本 import，提供进程启停、RESP 客户端、HTTP、Evidence 文档、集群/配置生成等公共能力；单独执行没有意义，改动它等于改动全部脚本。

## 快速开始

建群前需要重新构建 `bin/codis-admin`。脚本通过 `--etcd-preflight` 复用组件的 TOML、认证和 mTLS 解析，对每个端点检查可达性、cluster ID 和 3.7.x 版本。首次建群需成功查到空的 product 前缀。`--no-namespace-check` 仅跳过键数检查，并在 `cluster.json` 记录。缺失工具、权限错误、超时、配置冲突和已有数据都将阻止启动业务服务。

仅传 `--etcd-endpoints` 时为全部组件生成统一地址文件。仅传 `--etcd-config` 时使用文件中的外部地址。若两者同时给出，文件中的非空地址必须与命令行一致。文件仅含认证或证书时，配合 `--etcd-endpoints` 使用，此时 Proxy 用 `--etcd` 上线，需要读本 product 的 `topom`。优先在连接文件中配置账号，临时预检身份可由环境变量 `CODIS_ETCDCTL_USER` 提供。避免在命令行中传入密码。

前置：Python ≥ 3.10、git、Go 工具链与 make（`make build-all`）、`gcc`、`tclsh`（Redis Tcl gate）、`govulncheck` 在 `PATH`（本机实测在 `~/go/bin`，用 `PATH=$HOME/go/bin:$PATH`）；etcd 3.7.x 可通过 `--etcd-bin` / `ETCD_BIN` / `PATH` / `.runtime/tools/etcd-v3.7.x-linux-<arch>/etcd` 自动发现。浏览器用例另需 Node.js 20+（Playwright 1.65.1 的 `engines` 要求）与 Chromium。

### 一键套件（推荐）

```bash
cd <repo>
PATH=$HOME/go/bin:$PATH python3 scripts/validation/suite/run_suite.py
```

默认自建一次性集群（product `codis-validation-suite`，2 group × 1 master + 1 replica、2 proxy、带 FE），按固定顺序跑全部场景脚本，最后自动拆集群，产物 `.runtime/realmachine/suite-<run-id>.json` 与 `suite-<run-id>.md`。常用开关：`--fast`、`--with-browser`、`--with-benchmark`、`--with-gotest`、`--skip/--only <step>`、`--stop-on-failure`、`--cluster <cluster.json>`、`--keep-cluster`、`--etcd-endpoints`/`--etcd-config`、`--no-fe`、`--gate`/`--baseline`、`--list`。步骤顺序、参数与结果解读见[真机整体功能回归手册](../../doc/validation/functional_regression_zh.md)第 4 节。

#### 功能 gate：默认 Valkey，Redis 8 仅作显式基线

| gate | 入口 | 服务端 | CLI / 压测 | 服务端配置（e2e 的 base conf） | Tcl |
| --- | --- | --- | --- | --- | --- |
| `valkey`（默认） | `--gate valkey`（缺省即此值） | `bin/codis-server`（Valkey 9.2.1） | `bin/valkey-cli` / `bin/valkey-benchmark` | `config/valkey.conf` | 不适用（`extern/valkey-9.2.1` 没有 Codis Tcl 套件，case 记为 skipped 并注明） |
| `redis8`（基线） | `--gate redis8` 或 `--baseline redis8` | `bin/codis-server-redis8` | `bin/redis-cli-redis8` / `bin/redis-benchmark-redis8` | `config/redis8.conf` | `extern/redis-8.6.3` 的 5 组 `unit/codis*` |

基线 gate 不会自动构建遗留产物：先跑 `make codis-server-redis8`（`bin/` 里会出现 `codis-server-redis8` / `redis-cli-redis8` / `redis-benchmark-redis8` 与 `config/redis8.conf`），再执行 `run_suite.py --baseline redis8`。gate 的 `gate-artifacts` case 会逐项检查所选 gate 的二进制与配置，缺项直接 failed。`run_suite.py --list` 不执行任何步骤，只打印所选 gate 的 artifacts、prepare 提示与每个步骤的命令，用来核对默认计划只引用 Valkey 产物、redis8 计划只引用遗留产物。

### 真机（Linux），分步执行

```bash
cd <repo>
make build-all   # 产出 bin/codis-*、bin/valkey-cli、bin/valkey-check-aof；Linux 构建依赖见 doc/build_and_release_zh.md

python3 scripts/validation/env/collect_env.py
python3 scripts/validation/env/setup_cluster.py --groups 2 --replicas 1 --proxies 2 --fe
# setup_cluster.py 在 stderr 打印 cluster.json 路径，例如
#   /path/to/codis/.runtime/realmachine/20261124T120000Z/cluster.json

python3 scripts/validation/cluster/run_cluster_functions.py --cluster <cluster.json>
python3 scripts/validation/proxy/run_proxy_functions.py   --cluster <cluster.json>
python3 scripts/validation/acl/run_acl.py                 --cluster <cluster.json>
python3 scripts/validation/qps/run_qps_limit.py           --cluster <cluster.json>
python3 scripts/validation/pitr/run_pitr.py               --cluster <cluster.json>
python3 scripts/validation/rdb/run_rdb_analysis.py        --cluster <cluster.json>
python3 scripts/validation/migration/run_migration.py     --cluster <cluster.json>

# 性能基线：默认只跑 4 个基础 case；--extended 追加 V0-Pre/V3 矩阵
# （会临时开关 ACL / QPS、重启 proxy 0 注入 HotKeyCache / Mirror 配置，故放在功能步骤之后、ha 之前）
python3 scripts/validation/perf/run_benchmark.py          --cluster <cluster.json>
python3 scripts/validation/perf/run_benchmark.py          --cluster <cluster.json> --extended --pprof-seconds 30

python3 scripts/validation/ha/run_ha.py                   --cluster <cluster.json>   # 必须最后

python3 scripts/validation/env/teardown_cluster.py --cluster <cluster.json>
```

不依赖验证集群、可以单独执行的脚本：

```bash
python3 scripts/validation/build/run_build_contract.py      # build-all / 二进制版本 / 默认配置 / CLI 契约
python3 scripts/validation/redis8/run_functional_gate.py              # 默认 Valkey gate：build / gotest / artifacts / e2e（Tcl skipped）
python3 scripts/validation/redis8/run_functional_gate.py --baseline redis8  # Redis 8.6.3 基线：legacy 二进制 + Tcl
python3 scripts/validation/security/run_dependency_audit.py # govulncheck / go build+test / npm audit / Redis 3 移除断言
```

`run_functional_gate.py` 默认驱动 `bin/codis-server`（Valkey 9.2.1）+ `bin/valkey-cli` + `config/valkey.conf`，自己会跑 `make build-all`，并复用 [`../redis8_local_validation.py`](../redis8_local_validation.py)（默认 `--gate valkey`）跑 e2e；`--gate redis8` / `--baseline redis8` 时才切到 `bin/codis-server-redis8` + `bin/redis-cli-redis8` + `config/redis8.conf` 和 `extern/redis-8.6.3` 的 Tcl 套件。它的输出可以作为"构建 + 回归"的完整记录，需要复用已有 `bin/` 时加 `--skip-build`。

### 本地 macOS 冒烟

命令与上面完全一致（etcd 用 darwin 包，放 `PATH` 或 `.runtime/tools/` 即可）。`make build-all` 在 macOS 产出 darwin 二进制，e2e 与各场景脚本同样可跑；但按[口径](../../doc/validation/README.md#口径)，macOS 结果只是本地回归，不能计入真机验证结论。2026-11-28 的本地记录见[手册第 6 节](../../doc/validation/functional_regression_zh.md#6-验证记录长期追加)。

### 浏览器用例（Playwright）

规则：浏览器验证一律从**本地开发机**用 Playwright 发起，直连集群的真实地址（远端真机用 `EIP:端口`，安全组对本机 `/32` 开放 FE 与 dashboard 端口），**不在服务器内运行、不走 SSH 端口转发**；详见 [手册 2.5](../../doc/validation/functional_regression_zh.md)。

```bash
cd scripts/validation/browser
npm install
npx playwright install chromium
CODIS_CLUSTER=<cluster.json> npx playwright test
# 远端（本地直连 EIP）带 JSON 证据：
CODIS_CLUSTER=<本地改写为 EIP 的 cluster.json> npx playwright test --reporter=list,json
```

`CODIS_CLUSTER` 会推导 FE URL、product、dashboard 地址、xauth、RDB 文件与 PITR master，只需对 `setup_cluster.py` 拉起的集群执行。远端（`cluster.listen == "0.0.0.0"` 或 `CODIS_REMOTE=1`）时，标题带 `@serverOnly` 的 4 个用例（`pitr` marker-window、`rdb-analysis` upload / remote-fetch、`migration`）自动 `skip` 并给出原因，不需要 `--grep-invert migration`；需要显式排除时可用 `--grep-invert @serverOnly`。JSON 报告写入 `test-results/results.json`。工程细节、环境变量与每个 spec 的行为见 [browser/README.md](browser/README.md)。

## 运行约定

| 约定 | 内容 |
| --- | --- |
| 工作目录 | 默认 `<repo>/.runtime/realmachine/<run-id>/`；`<run-id>` 是 UTC 时间戳，形如 `20261124T120000Z`（`vlib.new_run_id()`）。`setup_cluster.py --workdir` 可覆盖 |
| 证据文件 | 默认 `<repo>/.runtime/realmachine/<脚本名>-<run-id>.json`，`--output` 可覆盖；各脚本默认名见下表 |
| 场景脚本参数 | `--cluster <cluster.json>` 必填（唯一的例外是 `perf/run_benchmark.py --list`，只打印解析后的 case 列表）；`--output <evidence.json>` 可选；`--repo` 只在仓库根自动探测失败时需要 |
| 完整参数 | 每个脚本都支持 `--help`，以它为准；例如 `run_acl.py --skip-restart`、`run_pitr.py --timeout`、`run_functional_gate.py --gate / --baseline / --only / --skip-build`、`perf/run_benchmark.py --extended / --list` |
| 退出码 | 0 = 全部 case `passed`；1 = 有 `failed`（含脚本未捕获异常）；2 = 没有 failed，但有 `blocked` / `skipped`。`build/run_build_contract.py` 特例：操作者主动跳过（`--skip-build` / `--skip-platform` / 未给 `--with-gotest`）的 case 不降级，只有 failed / blocked 影响退出码 |
| 证据结构 | 顶层 `script` / `feature` / `scope` / `cluster` / `generated_at` / `host` / `head` / `status` / `notes` / `cases[]`；每个 case 有 `id` / `title` / `status` / `steps` / `data` / `error` / `reason` / `duration_sec` |
| 状态复位 | 场景脚本在 `finally` 中复位自己改动的状态（ACL 关闭、QPS 限流归 0、PITR/RDB 任务删除）；集群进程由 `teardown_cluster.py` 收尾 |

默认证据文件名：

| 脚本 | 默认路径（相对 `.runtime/realmachine/`） |
| --- | --- |
| `env/collect_env.py` | `env-<run-id>.json` |
| `env/setup_cluster.py` | `<run-id>/cluster.json`（工作目录内） |
| `env/teardown_cluster.py` | `<run-id>/cleanup.json` |
| `build/run_build_contract.py` | `build-contract-<run-id>.json`（套件内为 `build-<suite-run-id>.json`） |
| `redis8/run_functional_gate.py` | `redis8-gate-<run-id>.json`（文件名沿用历史命名，`--gate` 决定内容；套件内为 `gate-<suite-run-id>.json`） |
| `security/run_dependency_audit.py` | `security-audit-<run-id>.json` |
| `valkey/run_valkey_engine.py` | `run_valkey_engine-<run-id>.json` |
| `cluster/run_cluster_functions.py` | `run_cluster_functions-<run-id>.json` |
| `proxy/run_proxy_functions.py` | `run_proxy_functions-<run-id>.json` |
| `acl/run_acl.py` | `run_acl-<run-id>.json` |
| `qps/run_qps_limit.py` | `run_qps_limit-<run-id>.json` |
| `mirror/run_mirror.py` | `run_mirror-<run-id>.json` |
| `pitr/run_pitr.py` | `run_pitr-<run-id>.json` |
| `rdb/run_rdb_analysis.py` | `run_rdb_analysis-<run-id>.json` |
| `migration/run_migration.py` | `run_migration-<run-id>.json` |
| `ha/run_ha.py` | `run_ha-<run-id>.json` |
| `perf/run_benchmark.py` | `run_benchmark-<run-id>.json`（工作目录 `run_benchmark-<run-id>/` 存每条 benchmark 日志；`--extended` 另存 `proxy-<i>-cpu.pprof` / `proxy-<i>-allocs.pprof`） |
| `suite/run_suite.py` | `suite-<run-id>.json` + `suite-<run-id>.md`（子证据为 `<step>-<suite-run-id>.json`） |

`cluster.json` 的关键字段：`product`、`workdir`、`xauth`、`bin_dir`、`coordinator`、`dashboard`、`fe`、`proxies[]`、`groups[].servers[]`、`features{aof, rdb_export, pitr}`。`cleanup.json` 记录每个进程的停止结果、端口是否释放、workdir 是否删除，用于回填 ENV 的"已销毁"状态。场景脚本按 `features` 做整体前置检查：`--no-aof` 会让 PITR 脚本整体 blocked，`--no-rdb-export` 会让 RDB 脚本整体 blocked。

## 能力 ↔ 文档 ↔ 脚本总表

| 能力域 | 对应文档 | 真机脚本 | 浏览器用例 | 备注 |
| --- | --- | --- | --- | --- |
| 环境采集 · 集群搭建 · 清理 | [redis8_validation_zh.md](../../doc/redis8_validation_zh.md)（"必须记录的环境字段"）、[validation/README.md](../../doc/validation/README.md)（ENV 登记） | `env/collect_env.py`、`env/setup_cluster.py`、`env/teardown_cluster.py` | — | collect_env 覆盖 8 类字段（含 etcd 版本 / 健康 / 命名空间 / 拓扑锁探测）；setup 默认开启 aof / rdb-export / pitr，起本地单成员 etcd 或接 `--etcd-endpoints` / `--etcd-config` |
| 构建与 CLI 契约 | [build_and_release_zh.md](../../doc/build_and_release_zh.md) | `build/run_build_contract.py` | — | build-all / 各二进制 `--version` / `--default-config` 与 `config/*.toml` 逐行一致 / `--help` 无旧 coordinator 选项 token / `--filesystem`、`--zookeeper` 等已移除选项被拒 / host 平台 no-redis 产物；`gotest` 需 `--with-gotest` |
| 功能 gate（默认 Valkey 9，Redis 8 基线可选） | [redis8_validation_zh.md](../../doc/redis8_validation_zh.md)（验证 Gate、必跑命令） | `redis8/run_functional_gate.py` | — | build / gotest / gate-artifacts / Tcl / e2e；默认 `--gate valkey` 用 `bin/codis-server` + `bin/valkey-cli` + `config/valkey.conf`（Valkey 树无 Codis Tcl，记为 skipped），Python gate |
| 依赖与供应链安全 | [redis8_validation_zh.md](../../doc/redis8_validation_zh.md)（Redis 3 移除）、[build_and_release_zh.md](../../doc/build_and_release_zh.md) | `security/run_dependency_audit.py` | — | govulncheck / go build / go test / npm audit / Redis 3 移除断言 / codis-server 版本 |
| Valkey 9.2 引擎专项（A0–A8） | [valkey_codis_server_zh.md](../../doc/valkey_codis_server_zh.md)、[valkey9_codis_server_contract_zh.md](../../doc/valkey9_codis_server_contract_zh.md) | `valkey/run_valkey_engine.py` | — | `redis-py` 驱动的 11 项用例包括 A0 配置与互斥、A1 1000-key 对拍 / DB15 / SWAPDB / swapdb 全量同步、A2 同步迁移与 wrapper、A3 异步迁移、围栏、ACK 拆包与断连恢复、A4 `SLOTSRESTORE` 7 类型与 AOF 绝对 TTL、A5 混合 v81 RDB 导出分析、A6 `io-threads 4` 功能共存、A7 14 条 Valkey 新命令与 `MSETEX` 拒绝、A8 裸 Valkey 准入拒绝 |
| 集群基础功能 | [architecture_zh.md](../../doc/architecture_zh.md)、[tutorial_zh.md](../../doc/tutorial_zh.md) | `cluster/run_cluster_functions.py` | — | 8 个 case：拓扑视图、路由与落点、单 slot / 32 slot 范围迁移（带负载）、rebalance、在线注册、proxy 删除 / 重上线；不做 coordinator 故障注入 |
| Proxy 能力 | [proxy_protocol_extensions_zh.md](../../doc/proxy_protocol_extensions_zh.md)、[proxy_hot_key_cache_zh.md](../../doc/proxy_hot_key_cache_zh.md)、[proxy_session_auth_bruteforce_zh.md](../../doc/proxy_session_auth_bruteforce_zh.md) | `proxy/run_proxy_functions.py` | — | 7 个 case：CLUSTER NODES all/self/disabled、CLUSTER 其它子命令拒绝、CLIENT LIST、Stream 路由、热 key + 跨 proxy 失效、AUTH 防暴破 |
| Codis ACL | [codis_acl_zh.md](../../doc/codis_acl_zh.md) | `acl/run_acl.py` | [tests/acl.spec.js](browser/tests/acl.spec.js) | 18 个 case；浏览器覆盖新增 / 删除用户 |
| Proxy QPS 限流 | [proxy_qps_rate_limit_zh.md](../../doc/proxy_qps_rate_limit_zh.md) | `qps/run_qps_limit.py` | [tests/qps-limit.spec.js](browser/tests/qps-limit.spec.js) | 11 个 case；浏览器 0 -> 3 -> 0 |
| Proxy 命令镜像（Mirror 一期） | [proxy_mirror_zh.md](../../doc/proxy_mirror_zh.md)、[proxy_mirror_design_zh.md](../../doc/proxy_mirror_design_zh.md) | `mirror/run_mirror.py` | — | 6 个 case（使用 `redis-py`）：未启用隐身 / 自回环拒绝 / 密码脱敏、零丢失写入与多 DB 基线、过滤/触发模式与热 key 缓存、`SIGKILL` 故障隔离与恢复、`SIGSTOP` 背压与超时、ACL `NOPERM` 与 `ForcedDB` 联动 |
| PITR 数据闪回 | [pitr_flashback_zh.md](../../doc/pitr_flashback_zh.md) | `pitr/run_pitr.py` | [tests/pitr.spec.js](browser/tests/pitr.spec.js) | 12 个 case；`pitr-cancel-in-truncate` 固定 skipped（S17） |
| RDB Analysis | [rdb_analysis_zh.md](../../doc/rdb_analysis_zh.md) | `rdb/run_rdb_analysis.py` | [tests/rdb-analysis.spec.js](browser/tests/rdb-analysis.spec.js) | 7 个 case；覆盖导出端、remote fetch、upload、workspace、拒绝类 |
| 数据迁移控制台 | [data_migration_zh.md](../../doc/data_migration_zh.md) | `migration/run_migration.py` | [tests/migration.spec.js](browser/tests/migration.spec.js) | 8 个 case：precheck / 残留清理、参数拒绝、standalone → codis（scan/rdb/sync）、codis → standalone、cluster-mode → codis、任务生命周期与并发上限 |
| codis-ha | [tutorial_zh.md](../../doc/tutorial_zh.md)（HA）、[architecture_zh.md](../../doc/architecture_zh.md) | `ha/run_ha.py` | — | 4 个 case：precheck、进程启动、SIGKILL master 后副本提升、拓扑恢复；必须最后跑 |
| 性能基线 | [benchmark.md](../../doc/benchmark.md)、[redis8_validation_zh.md](../../doc/redis8_validation_zh.md)、[performance_10x_zh.md](performance_10x_zh.md) | `perf/run_benchmark.py` | — | 4 个基础 case（`perf-precheck` / `perf-direct` / `perf-proxy` / `perf-summary`）默认即跑，只记录吞吐与 p99 不判阈值；`--extended` 追加 11 个 opt-in case：`perf-direct-shards`（逐 group master + 聚合）、`perf-proxy-single` / `perf-proxy-multi`（`capacity_mode` 区分 Proxy 自身极限与集群端到端）、`perf-pprof`（proxy admin 的 `cpu.pprof` / `allocs.pprof` + `go tool pprof -top`）、`perf-multikey-100`（redis-py 的 100-key MGET/MSET，含预热成本）、`perf-scenario-qps` / `perf-scenario-acl`（topom API 动态开关并复位）、`perf-scenario-hotkey` / `perf-scenario-mirror`（静态配置 + 重启 proxy 0，`finally` 还原）、`perf-memtier`、`perf-extended-summary` |
| FE 浏览器冒烟 | [validation/README.md](../../doc/validation/README.md)（ENV-01 "FE 控制台重设计"）、[cmd/fe/assets/README.md](../../cmd/fe/assets/README.md) | —（环境由 `env/setup_cluster.py --fe` 提供） | [tests/fe-smoke.spec.js](browser/tests/fe-smoke.spec.js) | 5 个页面（overview / security / analysis / recovery / migration）加载无 console error / HTTP >= 400 |
| 一键套件 | [validation/functional_regression_zh.md](../../doc/validation/functional_regression_zh.md) | `suite/run_suite.py` | 经 `--with-browser` 触发 | 起一次性集群按序跑上述脚本，产出 `suite-<run-id>.json` + `.md` |

## 环境字段与证据

- `env/collect_env.py` 输出的 8 个顶层 section 与 `doc/redis8_validation_zh.md` 的"必须记录的环境字段"一一对应：`repo`（仓库版本）、`os`（操作系统）、`hardware`（硬件）、`toolchain`（构建工具链）、`backend_binary`（后端二进制）、`runtime_config`（运行配置）、`test_resources`（测试资源）、`cleanup`（清理结果）。
- `collect_env.py` 始终以 0 退出：单条探测失败只降级为 `unsupported-on-<platform>` 或 `error` 字段，不会中断采集；采完再判断缺哪些字段，缺项按"未验证"处理。
- 在 `doc/validation/README.md` 登记 ENV-xx 时，把 `env-<run-id>.json` 的路径（本地 `.runtime/` 证据）和关键字段写进"真机环境记录"；环境销毁后由 `cleanup.json` 的 `stopped` / `ports_released` / `workdir_removed` 支撑"已销毁"状态。
- 场景脚本的 evidence 里同时带 `head`（commit / branch / dirty）和 `host`（hostname / OS / arch 等），详细文档引用时把这两项和 `cluster.json` 路径一起写出，避免"结论对哪次 HEAD 负责"说不清。

## 实测与文档差异

下表是脚本在真机上实测到、与现有能力文档不一致或文档未写的行为。脚本按实测实现；对应能力文档的"真机验证脚本"一节也标注了这些差异。

| # | 能力 | 文档说法 | 实测行为 | 出现位置 |
| --- | --- | --- | --- | --- |
| 1 | ACL | 规则表只写 `>明文密码` 会被拒绝，未给文案 | 实际文案是 `acl user <name>: plain password token is not allowed`（不是 `plaintext ...`） | `acl/run_acl.py` 的 `acl-reject-plaintext` |
| 2 | ACL | 文档写 Redis 重启后命令返回 `NOPERM` | 重启后 runtime ACL 丢失，proxy 上该用户 `AUTH` 仍成功，但后续命令返回 `ERR handle response, backend conn failure, EOF`：proxy 为 ACL 用户单独建后端连接并以该用户认证，连 Redis 的 AUTH 就失败；`codis-admin --acl-sync` 后恢复 | `acl/run_acl.py` 的 `acl-redis-restart-resync` |
| 3 | QPS | 文档把 `proxy_sync_failed:<token>` 列为 `sync_status` 的取值之一 | `PUT /api/topom/proxy/qps-limit/{xauth}` 成功时一律返回 `sync_status="ready"`；`proxy_sync_failed:<token>` 只能通过随后的 GET 观测。另：proxy stats 无 xauth 路径是 `GET /proxy/stats`，带 xauth 才是 `/api/proxy/stats/{xauth}` | `qps/run_qps_limit.py` |
| 4 | QPS | 文档只列 `AUTH`、`QUIT`（和 admin HTTP API）不限流 | `AUTH` / `QUIT` 确实豁免，但 `PING`、`ACL WHOAMI`、`INFO`、`SELECT`、`CLIENT LIST` 等本地命令都会消耗预算并被限流 | `qps/run_qps_limit.py` 的 `qps-auth-quit-exempt`、`qps-burst-*` |
| 5 | PITR | 文档只写 `pitr_enabled=false` 时 `/api/topom/pitr/*` 返回 `pitr is disabled` | 实际是 HTTP 800 + `{"Cause":"pitr is disabled"}`，不是 503 | `pitr/run_pitr.py` 的 `pitr-precheck` 前置检查 |
| 6 | PITR | 文档未写 create 的返回码 | 非 master / 不存在的 server 不是 create 阶段 800：create 返回 200 + job_id，随后在 `validate` 步失败、`state=failed`。同步拒绝只有 `truncate_ts<=0`、锁冲突、并发上限、`valkey-check-aof` 缺失 | `pitr/run_pitr.py` 的 `pitr-reject-non-master`、`pitr-reject-unknown-server` |
| 7 | PITR | 文档只要求 `truncate_ts` 落在最后一个 segment 的 `#TS:` 范围内 | `#TS:` 注解只在该秒有写入时才产生，`truncate_ts=int(time.time())` 在空闲 ≥ 1s 后会落在区间之外；脚本用 before → marker → ts → after → marker 构造合法点，或取扫描区间的 max | `pitr/run_pitr.py` 的 `pitr-happy-path` |
| 8 | RDB | 文档未说明非法 regex 的报错阶段 | 不是 create 阶段 800，而是 job `status=error`、`error="illegal regex expression: ..."`；导出端在首次 `SAVE` 之前返回 404 | `rdb/run_rdb_analysis.py` 的 `rdb-rejects`、`rdb-export-direct` |
| 9 | 性能 / pprof | 文档只说明 proxy / dashboard 用 `_ "net/http/pprof"` 注册了 pprof | 路由由 `r.Any("/debug/{rest...}", utils.ServeDebugHTTP)` 提供，但 `ServeDebugHTTP` 只放行 loopback：非 loopback 客户端统一 HTTP 403 + `debug endpoints are only available from loopback`。`cluster.listen=0.0.0.0` 时从远端直连取不到 profile，必须在集群机上跑 `perf/run_benchmark.py --extended`；`perf-pprof` 会先探测 `/debug/pprof/`，非 200 时记 `blocked` 并写出确切状态码与响应体 | `perf/run_benchmark.py` 的 `perf-pprof` |

## 限制

- 只覆盖单机布局（所有组件同机）；ENV-01 那种多机 / 双机布局未脚本化，多机结论要单独记录。
- 不做 coordinator 故障注入：etcd 3.7 的 leader 切换、隔离成员、失去 / 恢复多数派、正常退出属于模块级验收（A6），见 [etcd 3.7 发布说明](../../doc/etcd_3_7_release_notes_zh.md) 与 [A6 真机验证](../../doc/validation/etcd_3_7_coordinator_a6_zh.md)，不在本目录脚本里。
- 不判性能阈值：`perf/run_benchmark.py` 只记录吞吐、p50/p99 与场景前后比值，没有 pass/fail 门槛；正式 Linux 性能基线需要固定机器与基线另行记录。`--extended` 补齐了 V0-Pre/V3 的测量面（多分片直连、单/多 Proxy 容量、pprof、100-key MGET/MSET、QPS/ACL/HotKeyCache/Mirror 场景），但**不包含** ABAB 交替编排、`taskset` 绑核、30 分钟长稳与误差剔除，这些仍靠人工按 [performance_10x_zh.md](performance_10x_zh.md) §3/§5 执行。
- `--extended` 的静态配置场景（`perf-scenario-hotkey`、`perf-scenario-mirror`）会改 `cluster.json` 里 proxy 0 的 TOML 并重启它，`finally` 里写回原始 TOML 再重启；`perf-scenario-mirror` 还会在 run 工作目录里起一个一次性 `codis-server` 作为镜像目标。只对一次性验证集群运行。
- `perf-memtier` / `perf-multikey-100` 依赖外部能力：`memtier_benchmark` 不在 `PATH`（或 `MEMTIER_BENCHMARK`）时记 `blocked`；`redis-py` 缺失时 `perf-multikey-100` 记 `blocked` 并给安装命令。`perf-proxy-multi` 需要 ≥ 2 个 proxy，否则记 `blocked`。
- 不覆盖 Linux 专属行为：fork/RDB、复制断连恢复与部署包装仍需在 Linux 真机确认（cgo/jemalloc 构建与发布目录结构已由 ENV-03 的 `build` 步骤和 `make build-platform-artifact` 覆盖）；多平台交叉构建（`linux/arm64`）不在脚本里。macOS 结果只证明脚本流程。
- `pitr-cancel-in-truncate` 固定 skipped：S17 的取消语义未定稿，脚本不把"failed"当成稳定契约。
- 场景脚本与浏览器用例会真实改状态：浏览器用例真实创建 / 删除 ACL 用户、改限流、创建 PITR 任务（真实 `SHUTDOWN NOSAVE` 并截断 AOF）、创建 RDB 与数据迁移任务；`perf/run_benchmark.py --extended` 会临时开关 ACL / QPS 限流、重启 proxy 0 注入 HotKeyCache / Mirror 配置并写回原配置。只能对一次性验证集群运行，不能指向业务集群。
- 脚本只验证"功能与契约"，不做容量、稳定性或长稳压测；`head.dirty` 为 true 时证据只对工作区状态负责。

## 一键套件

`suite/run_suite.py` 把上面所有步骤串成一条命令：起一次性 etcd 3.7 验证集群（默认 product `codis-validation-suite`、2 group × 1 master + 1 replica、2 proxy、带 FE）→ 按固定顺序跑 `env-host / build / gate / security / env-cluster / valkey / cluster / proxy / acl / qps / mirror / pitr / rdb / migration / [browser] / [benchmark] / ha` → 拆集群，产出 `suite-<run-id>.json` 与 `suite-<run-id>.md`。其中 `gate` 默认是 Valkey gate（`--gate valkey`），Redis 8.6.3 只通过 `--gate redis8` / `--baseline redis8` 显式进入（此时 `valkey` 步骤自动跳过）；`--list` 打印计划（含 gate artifacts）但不执行。

```bash
PATH=$HOME/go/bin:$PATH python3 scripts/validation/suite/run_suite.py [--fast] [--with-browser] [--with-benchmark] [--with-gotest] [--gate valkey|redis8] [--baseline redis8] [--list] [--skip <step>] [--only <step>] [--cluster <cluster.json>]
```

`ha` 固定在最后（会 SIGKILL 一个 Group Master）；`browser` 在 `ha` 之前（用例会在集群里种数据）。迁移 / rebalance 会把接收组标 `out_of_sync`，套件在 `ha` 前按需执行 `codis-admin --resync-group --all` 并记录在 `pre_steps`。完整参数、步骤原因与结果解读见[真机整体功能回归手册](../../doc/validation/functional_regression_zh.md)，每次真机运行的记录也追加在那份手册的第 6 节。

## 维护规则

1. 新增脚本必须同时改四处：本 README 的"能力 ↔ 文档 ↔ 脚本总表"加一行；对应能力文档加/更新 `## 真机验证脚本` 一节；`doc/validation/README.md` 的"脚本索引"同步；[真机整体功能回归手册](../../doc/validation/functional_regression_zh.md) 第 3 节总表同步。
2. 修改 `vlib.py` 后，先跑全部脚本的 `--help`（确认参数与 import 没坏），再完整跑一次 e2e（`setup_cluster.py` -> 任一场景脚本 -> `teardown_cluster.py`）。
3. 新增或改名 case 时保持 case id 稳定（详细文档和 ENV 记录会引用 case id）；默认证据文件名跟随脚本名，改名脚本要同步本 README 的默认证据文件表。
4. 浏览器 spec 变更时同步 [browser/README.md](browser/README.md) 的"每个 spec 做什么"和本 README 总表。
5. 脚本实测行为与文档冲突时以实测为准：在能力文档写实测值，并更新本 README 的"实测与文档差异"表；不要让脚本为迁就旧文案而断言错误行为。
6. 每次真机回归运行后，在[真机整体功能回归手册](../../doc/validation/functional_regression_zh.md) 第 6 节追加一条记录；新增能力时同时更新该手册第 3 节总表。
