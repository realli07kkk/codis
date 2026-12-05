# Codis 真机脚本验证清单与执行顺序

> **执行状态**：本清单已于 **2026-12-04 在 ENV-03 执行完毕**（Valkey 9.2.1 + Proxy 命令镜像一期，4 轮收敛）。结果：单机套件 105 passed / 1 failed（既有 Linux flaky `TestACLDBUnboundUserSelectTakesEffect`）/ 4 skipped，`valkey` 10/10、`mirror` 6/6，FE 远端直连 10 passed / 4 `@serverOnly` skipped。完整记录见 [functional_regression_zh.md §6.7](functional_regression_zh.md#67-linux-2026-12-04-env-03valkey-921--proxy-命令镜像一期全量回归4-轮收敛)、[valkey9_codis_server_zh.md](valkey9_codis_server_zh.md) 与 [proxy_mirror_zh.md](proxy_mirror_zh.md)。本文保留为可重复执行的清单与命令参考；性能测试、Mirror 延迟对比、A6 30 分钟长稳按当轮要求未执行。

本文整理当前仓库（基线 `master`，含 **Valkey 9.2.1 引擎切换** 与 **Proxy 命令镜像 Mirror 一期**）的真机脚本验证范围，并给出单次真机验证的推荐执行顺序与可直接执行的命令。

> **本次明确排除范围**：
> 1. **性能测试全部跳过**：不跑 `perf/run_benchmark.py`、不做 Mirror P50/P99 延迟对比、不做 A6 30 分钟长稳压测；
> 2. **已签收 / 已移除项不重复跑**：etcd 3.7 coordinator A6 故障注入已于 ENV-02（2026-11-28）签收通过（见 [etcd_3_7_coordinator_a6_zh.md](etcd_3_7_coordinator_a6_zh.md)）；Consul / ZooKeeper / filesystem 后端已在新线移除。

---

## 1. 现状盘点（ENV-03 执行前基线）

上一轮 Linux 套件跑通（`LINUX-2026-11-28-host1`，HEAD `75069dca`）运行在 **Redis 8.6.3** 上；此后合入的 **Valkey 9.2.1 引擎替换** 与 **Proxy 命令镜像一期** 在 2026-12-04 之前只做过 macOS 预检/单测，本次 ENV-03 已补齐 Linux 真机验证（结果见文首状态与 §6.7）。

### 1.1 P0：全新能力（ENV-03 前从未在 Linux 真机运行；现已验证）

| 能力域 | 未验证范围 | 验证脚本 | 依赖 | 对应契约 / 文档 |
|---|---|---|---|---|
| **Valkey 9.2.1 引擎专项（A0–A8）** | `extern/valkey-9.2.1` 无旧 Tcl 套件，原 gate 会跳过 `tcl-codis`。新脚本补齐 10 个 case：A0 配置与互斥守卫、A1 1000-key `SLOTSHASHKEY` 对拍 + DB15 + `SWAPDB`/`RELOAD` + `repl-diskless-load swapdb` 全量同步、A2 同步迁移与 `EXEC-WRAPPER`(-1/0/2)、A3 异步迁移 + `-DUMP` + key-aware 围栏(1/2) + ACK 中断保源、A4 `SLOTSRESTORE` 7 种类型（含 HFE / `btree` zset / Path Hash）与 AOF 绝对 TTL、A5 `VALKEY081` 导出限速与混合 v81 RDB 分析、A6 `io-threads 4` 功能并发共存、A7 Proxy 14 条 Valkey 新命令与 `MSETEX` 拒绝、A8 裸 Valkey 准入拒绝与 `valkey_version` 展示 | `scripts/validation/valkey/run_valkey_engine.py`（**本次补齐**） | `redis>=5.0`（Python SDK） | [valkey_codis_server_zh.md](../valkey_codis_server_zh.md)、[valkey9_codis_server_contract_zh.md](../valkey9_codis_server_contract_zh.md) |
| **Proxy 命令镜像（Mirror 一期）** | `proxy.toml` 静态配置镜像从未上真机。新脚本覆盖 6 个 case：未启用隐身 + 自回环启动拒绝 + `mirror_password` 脱敏、`mode=write`+`trigger=success`+AUTH+多 DB 零丢失基线与 `ResetStats`、denylist/本地拒绝/`WRONGTYPE`（`success` vs `dispatch`）/`mode=all`+热 key 缓存过滤、`SIGKILL` 故障隔离与陈旧队列排空/重连、`SIGSTOP` 背压丢弃与 `mirror_io_timeout`、`codis_acl_enabled` 下 `NOPERM` 不镜像与 `ForcedDB` 路由 | `scripts/validation/mirror/run_mirror.py`（**本次补齐**） | `redis>=5.0`（Python SDK） | [proxy_mirror_zh.md](../proxy_mirror_zh.md)、[proxy_mirror_design_zh.md](../proxy_mirror_design_zh.md) |

### 1.2 P1：既有能力在 Valkey 9.2.1 + etcd 3.7 主线上的全量复验（同时清零索引中"未验证 / 待确认"项）

| 能力域 | 原索引状态 | 本次复验重点 | 验证脚本 / 用例 |
|---|---|---|---|
| 构建、CLI 契约与 Go 现代化改造 | 未验证（Go 现代化未签收） | Linux 原生 `make build-all`（cgo/jemalloc、工作树零污染）、Valkey 9.2.1 二进制版本、`--default-config` 逐行一致、旧 coordinator 选项拒绝、host 平台 `build-no-redis-platform` | `build/run_build_contract.py` |
| Valkey 功能 Gate | 未验证（仅 macOS 预检） | `make gotest`（Linux 全量单测）、Valkey 产物检查、`e2e-local`（semi-async + sync） | `redis8/run_functional_gate.py --gate valkey` |
| 依赖与供应链安全 | 需在当前 HEAD 复验 | `govulncheck`、`go build`/`go test`、`npm audit`（官方源）、Redis 3 移除断言、Valkey 9.2.1 断言 | `security/run_dependency_audit.py` |
| 集群基础功能 | 仅 Redis 8 跑过 | 拓扑视图、hash tag/多库路由、单 slot 与 32-slot 范围迁移（带持续负载）、rebalance、proxy 在线注册与重上线（Valkey 9.2.1 后端） | `cluster/run_cluster_functions.py` |
| Proxy 能力 5 项 | 索引仍标"待确认" | `CLUSTER NODES`(all/self/disabled)、`CLIENT LIST`、Stream 路由、热 key 缓存 + 跨 proxy 广播失效、AUTH 防暴力破解 | `proxy/run_proxy_functions.py` |
| Codis ACL | 仅 Redis 8 跑过 | 18 case：Valkey 9.2.1 运行时 ACL、多账号、db 绑定、管理命令拒绝、revision 切换、`--acl-sync`、重启重同步 | `acl/run_acl.py` + `browser/tests/acl.spec.js` |
| Proxy QPS 限流 | 仅 Redis 8 跑过 | 11 case：双 proxy 限流、reinit 重放、AUTH/QUIT 豁免 | `qps/run_qps_limit.py` + `browser/tests/qps-limit.spec.js` |
| PITR 数据闪回 | 仅 Redis 8 跑过 | `valkey-check-aof` 真机截断、11 case（1 固定 skip S17） | `pitr/run_pitr.py` + `browser/tests/pitr.spec.js` |
| RDB Analysis + RDB HTTP 导出 | 仅 Redis 8 跑过 | `VALKEY081` 导出直连、remote fetch、upload、workspace、拒绝类（7 case） | `rdb/run_rdb_analysis.py` + `browser/tests/rdb-analysis.spec.js` |
| 数据迁移控制台 | 索引仍标"未验证" | standalone / cluster / codis × scan / rdb / sync（8 case，Valkey 9.2.1 源与目标） | `migration/run_migration.py` + `browser/tests/migration.spec.js` |
| `codis-ha` | 索引仍标"未验证" | 4 case：SIGKILL Valkey master 后副本自动提升与拓扑恢复 | `ha/run_ha.py` |
| FE 控制台（远端直连） | 需在新引擎复验 | 本地 Playwright 直连 `EIP:端口`（10 passed / 4 `@serverOnly` skipped），确认 5 页零报错及 Valkey 9.2.1 版本展示 | `scripts/validation/browser` |

### 1.3 P2：可选扩展项（视本次机器条件决定）

| 项 | 说明 | 命令 / 方式 |
|---|---|---|
| 完整平台发布目录（`linux/amd64`） | 校验含 `codis-server` 的完整发布打包目录结构（`build` 步骤默认只跑 `build-no-redis-platform`） | `make build-platform-artifact`（若有 `linux/arm64` 机器再另验 arm64） |
| 遗留基线对照（仅排障需要） | 仅当 Valkey 某项行为需与 Redis 8.6.3 对比时再执行，不作为主线必需项 | `make codis-server-redis8 && python3 scripts/validation/redis8/run_functional_gate.py --baseline redis8` |
| 多机跨网段布局 | 现有脚本均为单机集群；若本次只有 1 台 Linux 机，多机部署/跨机网络迁移在结论中标注为"单机覆盖，多机未测" | 手工或后续多机窗口 |

---

## 2. 本次真机验证执行顺序

原则：**先装依赖与校验构建 → 一次性拉起验证集群跑完所有非破坏性/引擎/新功能脚本 → `ha` 破坏性收尾 → 单独拉起对外监听集群做本地 Playwright 真实用户访问验证 → 清理与文档签收**。

### Phase 0：Linux 主机前置准备（约 2–3 分钟）

在 Linux 真机仓库根目录执行：

```bash
# 1. 核对基础工具链（Go / gcc / g++ / autoconf / automake / libtool / python3 / etcd / govulncheck）
go version && gcc --version | head -n1 && g++ --version | head -n1 && autoconf --version | head -n1
python3 --version && which etcd || ls .runtime/tools/etcd*/etcd
export PATH="$HOME/go/bin:$PATH"
which govulncheck

# 2. 安装验证脚本 Python SDK 依赖（官方 redis-py，供 valkey 与 mirror 脚本使用）
pip3 install -r scripts/validation/requirements.txt

# 3. 预览一键套件计划（不执行，仅核对步骤顺序与默认 Valkey gate 产物）
python3 scripts/validation/suite/run_suite.py --skip browser --skip benchmark --list
```

确认 `--list` 输出里 `gate` 为 `valkey`，且包含新增的 `valkey` 与 `mirror` 两个步骤。

---

### Phase 1：运行一键功能回归套件（不含性能测试，约 5–8 分钟）

```bash
PATH="$HOME/go/bin:$PATH" python3 scripts/validation/suite/run_suite.py --skip browser --skip benchmark
```

套件内部按以下固定顺序执行（共 17 个实质步骤，自动拆集群并输出 `.runtime/realmachine/suite-<run-id>.{json,md}`）：

| 顺序 | Step ID | 脚本 | 验证目标 | 预期状态 |
|---:|---|---|---|---|
| 1 | `env-host` | `env/collect_env.py` | 采集 Linux 主机 8 类环境字段 | `passed` |
| 2 | `build` | `build/run_build_contract.py` | `make build-all`（jemalloc/cgo）、版本断言、默认配置逐行一致、CLI 契约、host no-redis 产物 | `passed`（7/0/0/1） |
| 3 | `gate` | `redis8/run_functional_gate.py --gate valkey` | `make gotest` + Valkey 产物检查 + `e2e-local`（semi-async / sync）；`tcl-codis` 预期跳过且不降级 | `passed`（3/0/0/2） |
| 4 | `security` | `security/run_dependency_audit.py` | `govulncheck`、`go build`/`test`、`npm audit`（官方源）、Redis 3 移除、Valkey 9.2.1 断言 | `passed`（6/0/0/0） |
| 5 | `setup` | `env/setup_cluster.py` | 本地单成员 etcd 3.7 拉起 2 group × (1 master + 1 replica)、2 proxy、FE | `passed` |
| 6 | `env-cluster` | `env/collect_env.py --cluster ...` | 采集集群运行配置与 etcd 状态 | `passed` |
| 7 | **`valkey`** | **`valkey/run_valkey_engine.py`** | **Valkey 9.2.1 引擎专项验收 A0–A8（10 个 case）** | **`passed`（10/0/0/0）** |
| 8 | `cluster` | `cluster/run_cluster_functions.py` | 拓扑 / 路由 / 单 slot 与 32-slot 带负载迁移 / rebalance / 在线注册 | `passed`（8/0/0/0） |
| 9 | `proxy` | `proxy/run_proxy_functions.py` | `CLUSTER NODES` / `CLIENT LIST` / Stream / 热 key 广播 / AUTH 防暴破 | `passed`（7/0/0/0） |
| 10 | `acl` | `acl/run_acl.py` | Codis ACL 全流程（18 case，起始 revision=0） | `passed`（18/0/0/0） |
| 11 | `qps` | `qps/run_qps_limit.py` | Proxy QPS 限流（11 case） | `passed`（11/0/0/0） |
| 12 | **`mirror`** | **`mirror/run_mirror.py`** | **Proxy 命令镜像一期：基线、过滤/触发、SIGKILL/SIGSTOP、ACL 联动（6 个 case）** | **`passed`（6/0/0/0）** |
| 13 | `pitr` | `pitr/run_pitr.py` | PITR 数据闪回（`valkey-check-aof`；11 passed + 1 固定 skip S17） | `skipped`（11/0/0/1，正常） |
| 14 | `rdb` | `rdb/run_rdb_analysis.py` | `VALKEY081` RDB 导出 + remote fetch / upload / workspace（7 case） | `passed`（7/0/0/0） |
| 15 | `migration` | `migration/run_migration.py` | 数据迁移控制台 standalone/cluster/codis × scan/rdb/sync（8 case） | `passed`（8/0/0/0） |
| 16 | `ha` | `ha/run_ha.py` | 套件自动按需 `resync-group --all` 后，SIGKILL master 验自动提升与拓扑恢复 | `passed`（4/0/0/0） |
| 17 | `teardown` | `env/teardown_cluster.py` | 停进程、验端口释放、清 workdir、写 `cleanup.json` | `passed` |

> **快速单项重跑提示**：若 Phase 1 中某单个脚本失败并修复，可不必重跑整套构建：
> ```bash
> # 仅重跑新增的 valkey 与 mirror（复用已有 bin/）
> python3 scripts/validation/suite/run_suite.py --fast --only valkey --only mirror
> ```
> 检查构建后工作树卫生：`git status --porcelain` 应为空（确认 `jemalloc-source-restore` 在 Linux 仍生效）。

---

### Phase 2：FE 浏览器远端直连验证（本地 Playwright → `EIP:端口`，约 3 分钟）

按 [functional_regression_zh.md §2.5](functional_regression_zh.md#25-浏览器验证本地-playwright-直连远端真实地址) 规则：**禁止在服务器装 Playwright 或做 SSH 端口转发**，从本机直连服务器 EIP：

1. **Linux 真机**：拉起对外监听的临时集群（保留不拆）：
   ```bash
   python3 scripts/validation/env/setup_cluster.py \
     --product codis-val-fe --groups 2 --replicas 1 --proxies 2 \
     --fe --listen 0.0.0.0 --dashboard-port 18080 --fe-port 8080
   # 核对监听：ss -ltnp | grep -E ':(8080|18080)\b'
   ```
2. **云安全组**：先在本机 `curl -s https://ipinfo.io/what-is-my-ip` 取当次出口 IP，对 `<当前出口IP>/32` 临时开放 TCP `8080` 与 `18080`（记录规则 ID）。
3. **本机（macOS）**：把真机产出的 `cluster.json` 拷到本地并改写 `fe.url` / `fe.addr` / `dashboard.addr` 为 `<EIP>:8080` / `<EIP>:18080`，执行：
   ```bash
   cd scripts/validation/browser
   CODIS_CLUSTER=/path/to/cluster.remote.json npx playwright test --reporter=list,json
   ```
   - 预期：**10 passed / 4 skipped**（4 个 skipped 均为 `@serverOnly`：`pitr` marker-window、`rdb` upload/remote-fetch、`migration`）。
   - 顺手确认：`http://<EIP>:8080/` 总览页各 server 显示引擎为 Valkey、版本为 `9.2.1`。
4. **收尾**：Linux 真机运行 `python3 scripts/validation/env/teardown_cluster.py --cluster <cluster.json>`，然后按规则 ID **撤销本次新增的安全组放行规则**。

---

### Phase 3（可选）：发布产物目录验证（约 2 分钟）

若本次顺带核对 `linux/amd64` 完整发布产物（含 `codis-server`）：

```bash
make build-platform-artifact
ls -la bin/linux-amd64/
```

---

### Phase 4：证据归档与文档签收

所有步骤通过后，保留本地 `.runtime/realmachine/` 证据，并按仓库约定更新以下入库文档：

1. **新建** `doc/validation/valkey9_codis_server_zh.md`：记录 ENV 字段、HEAD、`run_valkey_engine.py`（A0–A8）与套件结果、证据路径、偏差与遗留（如性能与 30 分钟长稳延后）。
2. **新建** `doc/validation/proxy_mirror_zh.md`：记录 `run_mirror.py` 6 个 case 结果与证据路径（注明延迟对比未执行）。
3. **更新** [doc/validation/README.md](README.md)：登记新 ENV 编号；把 Valkey A0–A8、Proxy 命令镜像一期、数据迁移控制台、Go 现代化改造、Proxy 能力 5 项、`codis-ha` 的状态改为实测结果并挂上详细文档链接。
4. **更新** [doc/validation/functional_regression_zh.md](functional_regression_zh.md) 第 6 节：追加本次 Linux 套件 Markdown 表格与远端 Playwright 结果。
5. **更新** [doc/valkey9_implementation_record_zh.md](../valkey9_implementation_record_zh.md)：回填「验收表状态」A0–A8；确认 A0–A8（含后续是否补长稳）满足条件后，方可进入删除 `extern/redis-8.6.3/` 的 P3 验收后收尾。
