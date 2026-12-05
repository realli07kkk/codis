# Proxy 命令镜像（Mirror）一期 · Linux 真机验证记录（2026-12-04，ENV-03）

本文记录 [Proxy 命令镜像使用手册](../proxy_mirror_zh.md) 与 [设计方案 §7.2](../proxy_mirror_design_zh.md) 在 Linux 真机环境上的脚本化验证结果。主路径 P50/P99 延迟对比压测不在本轮范围（按要求暂不执行性能测试）。

**结论先行：功能、故障隔离与 ACL 联动全部通过（2026-12-04，ENV-03）。** `scripts/validation/mirror/run_mirror.py` 6/6 用例全部通过（总耗时 6.9s），零丢失基线、`SIGKILL`/`SIGSTOP` 故障隔离与恢复、`codis_acl_enabled` 下的 `NOPERM` 防越权与 `ForcedDB` 多库路由均已取证闭环。

---

## 1. 环境字段（ENV-03）

| 项 | 值 |
| --- | --- |
| 主机与 OS | 华为云 `cn-east-3a` `s7.xlarge.2`（4 vCPU / 8 GiB，Intel Xeon Platinum 8378C），Ubuntu 22.04.5 LTS x86_64，kernel `5.15.0-186-generic` |
| 工具链与依赖 | Go `go1.27.4 linux/amd64`（`CGO_ENABLED=1`）、Python `3.10.12`、`redis-py 8.1.0` |
| 被测组件 | `bin/codis-proxy`（`cgo_jemalloc`）、`bin/codis-server`（Valkey `9.2.1`，`jemalloc-5.3.0`）、etcd `3.7.4` |
| 布局 | 单机验证集群（2 group × 1 master + 1 replica、2 proxy）+ 脚本按 case 启动的独立 standalone Valkey 9.2.1（`codis-enabled no`）作为镜像目标 |
| 执行时 HEAD | `c667a50432de4a0cf18c3861fbdfc14e8e3c4ff5` + 本轮修复与脚本工作树（两处产品修复在执行时尚未提交，入库后须回填实际 commit） |
| 脚本路径 | `scripts/validation/mirror/run_mirror.py`（通过 `scripts/validation/suite/run_suite.py` 的 `mirror` 步骤执行） |
| 环境状态 | **已销毁**（核销记录见本地 `.runtime/codis-val-1204/RELEASED.md`，证据已完整保全于 `released/realmachine/`） |

> 真实 EIP、私网 IP、云资源 ID 仅保留在本地 `.runtime/codis-val-1204/`，不写入本文。

---

## 2. 执行命令与结果（6/6 passed，6.9s）

```bash
# 独立执行
python3 scripts/validation/mirror/run_mirror.py --cluster <cluster.json>
# 本次通过整轮套件执行
PATH="$HOME/go/bin:$PATH" python3 scripts/validation/suite/run_suite.py --skip browser --skip benchmark
```

本地证据：`.runtime/codis-val-1204/round4/suite/mirror-20261204T152914Z.json`（及快速复验 `mirror-20261204T152757Z.json`）。

| Case ID | 场景 | 结果 | 关键实测数据 |
| --- | --- | --- | --- |
| `mirror-precheck` | 未启用隐身、自回环启动拒绝、`mirror_password` 脱敏 | **通过** | 默认关闭时 `/proxy/stats` 无 `mirror` 块；`mirror_addr == proxy_addr` 启动退出 `rc=1` 并匹配 `points at this proxy`；启用带密码镜像后 `/proxy` 概览 JSON 不泄露明文密码（`password_redacted=true`） |
| `mirror-baseline-write` | `mode=write` + `trigger=success` + AUTH + DB 0 / DB 2 零丢失基线与 `ResetStats` | **通过** | 写入 243 条命令（含 `SET`/`MSET`/`DEL`/`INCRBY`/`HSET`/`RPUSH`/`SADD`/`ZADD` 及 Valkey `PHSET`/`INCREX`，另穿插 50 条 `GET`）；DB 0 新增 215 key、DB 2 新增 30 key，主库增量与镜像端 `DBSIZE` 及各类型值完全一致；`commands=243`、`dropped=0`、`lost=0`、`redis_errors=0`；`GET` 未进入 `mirror.cmd`；`Stats(0)` 不含 `mirror.cmd`；`PUT /api/proxy/stats/reset/{xauth}` 清零累计计数并保留连接快照 |
| `mirror-filter-and-trigger` | denylist / 本地拒绝、`WRONGTYPE`（`success` vs `dispatch`）、`mode=all` + 热 key 缓存 | **通过** | 错参 `MSET`、`XREAD BLOCK`、`PING`、`SLOTSMAPPING` 及 `trigger=success` 下的 `WRONGTYPE` 均不镜像（`success_mode_commands=0`）；切 `trigger=dispatch` 后 `WRONGTYPE` 被镜像且 `dispatch_mode_redis_errors=1`；`mode=all` 下 5 次热 key 缓存命中（`hot_key_cache_hits=5`）均未镜像，仅 2 次未缓存 `GET` 镜像（`all_mode_uncached_gets=2`） |
| `mirror-fault-kill-recover` | 写入期间 `SIGKILL` 镜像目标与重启恢复 | **通过** | 客户端 60 次写入 `client_errors=0`；断连期间 `connect_errors=3`、`dropped=59`、`lost=1`、陈旧队列排空；重启空镜像后 `reconnects=1`、故障期旧写入零重放（`stale_replayed=0`）、新写入恢复镜像 |
| `mirror-fault-stop-backpressure` | `SIGSTOP` 冻结镜像 + 小队列背压 + `mirror_io_timeout` + `SIGCONT` 恢复 | **通过** | `mirror_queue_size=4`、`mirror_io_timeout=1s` 下冻结镜像，客户端 100 次写入 0 失败且总耗时 `16.3ms`；观测到 `dropped=90`、`lost=5`、`last_error="... i/o timeout"`；`SIGCONT` 解冻后新写入恢复 |
| `mirror-acl-linkage` | `codis_acl_enabled=true` + `trigger=success` 的 `NOPERM` 与 `ForcedDB` 联动 | **通过** | `acl_revision=7`；只读用户 `mir_reader` 发 `SET` 触发 `NoPermissionError`（`User mir_reader has no permissions to run the 'set' command`），镜像端 `DBSIZE == 0`、`commands_after_noperm=0`；绑定 DB 2 用户 `mir_db2` 执行 `SELECT 0` + `SET` 后，镜像端 DB 0 无 key、DB 2 精确落盘 `forced_db_mirror_db2="forced-db2-val"` |

---

## 3. 实测差异与未覆盖项

- **实测客户端差异（非产品缺陷）**：`redis-py 8.1.0` 会把服务端返回的 `-NOPERM ...` 映射为 `NoPermissionError` 子类并从异常消息文本中去掉 `NOPERM` 前缀，脚本已同时兼容异常类名与旧版消息文本；`GET /api/proxy/stats/{xauth}` 与 `PUT /api/proxy/stats/reset/{xauth}` 使用的是 proxy 三元组 xauth（`NewXAuth(product, auth, token)`），不同于 dashboard 的单参数 xauth。
- **未覆盖项**：
  1. 主路径 P50/P99 延迟与吞吐对比（设计稿 §7.2 场景 2）：本轮按要求跳过性能测试，待后续性能专项窗口补测；
  2. 镜像目标为另一台 Codis Proxy（Proxy → Proxy 链路）与跨机网络抖动：本轮使用同机 standalone Valkey 9.2.1 目标；
  3. Mirror 二期动态控制（dashboard / coordinator / FE 开关）：尚未立项实现。
