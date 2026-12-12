# Codis Proxy QPS 限流

Codis Proxy 支持按 QPS 对普通 Redis 请求做进程级限流。该能力默认关闭，用于在突发流量或误用场景下保护单个 proxy 进程和后端 Redis。

## 配置

proxy 本地配置项：

```toml
proxy_qps_limit = 0
```

配置含义：

- `proxy_qps_limit = 0`：不限流，默认值。
- `proxy_qps_limit > 0`：限制当前单个 proxy 进程每秒接受的普通请求数量。
- `proxy_qps_limit < 0`：proxy 配置校验失败。

该阈值是 per-proxy 语义。假设同一个 product 下有 3 个 proxy，并设置 `proxy_qps_limit = 10000`，则每个 proxy 各自最多接受约 10000 QPS，整体上限约为 30000 QPS，不是 3 个 proxy 共享 10000 QPS。

## Dashboard 管理

proxy 本地配置只决定启动时的初始运行态。proxy 加入 dashboard 管理后，可以通过 codis-fe 页面中的 `Proxy QPS Limit` 区域修改 product 级目标配置。dashboard/topom 会把目标配置写入 coordinator：

```text
/codis3/{product}/proxy_qps_limit
```

然后向当前 Proxy 并发下发，最多 8 个并发请求，单实例预算 1 秒，整轮预算 3 秒。新 Proxy 纳管或重新初始化时会重放目标配置，周期采样会向落后实例补发。查询优先使用近期采样，缺少有效采样时并发查询共用 1 秒内的补查结果。Proxy 接收正 revision 后拒绝旧版本或同版本不同限额，重复发送相同版本与限额不会重置令牌。

管理 API：

```text
GET /api/topom/proxy/qps-limit/:xauth
PUT /api/topom/proxy/qps-limit/:xauth
```

PUT body 示例：

```json
{
    "limit": 20000
}
```

返回字段包含 `revision`、`limit`、`enabled` 和 `sync_status`。`sync_status` 可能是：

- `not_configured`：coordinator 里还没有 dashboard 管理的目标配置。
- `ready`：目标 revision 已成功下发给当前 online proxy，或当前没有 online proxy。
- `proxy_sync_failed:<token>`：目标配置已保存，但部分 proxy 下发失败。可以排查对应 proxy admin 地址连通性后重新提交或 reinit。

Dashboard 更新必须在单个 JSON 对象中明确提交整数 `limit`，直接更新 Proxy 还需提交 `revision`。空请求、缺失字段、null、重复字段和无效 JSON 都会返回错误。关闭限流请显式传 `{"limit":0}`。

## 请求行为

所有非零限额使用一个共享令牌桶，容量与每秒补充速率均为 `limit`。首次启用时桶为满，空闲后最多积累一桶，降额时截断超出新容量的余额。并发申请和调额串行更新余额，关闭限流时请求直接放行。

QPS 限流只作用于普通 Redis 请求。`AUTH`、`QUIT` 和 proxy admin HTTP API 不被 QPS limit 阻断，避免错误配置后无法认证、退出或恢复。

超过当前 proxy 进程预算的请求会立即返回：

```text
ERR proxy qps limit exceeded
```

被拒绝的请求不会访问后端 Redis，也不会等待 token。pipeline 中每条命令独立消耗一次 budget，accepted 和 rejected response 按原始请求顺序写回。

## 运行期调整

dashboard/topom 下发配置时会调用单个 proxy 的 admin API：

```text
PUT /api/proxy/qps-limit/:xauth
```

该接口只负责修改当前 proxy 进程运行态，不写 coordinator。运维应优先通过 codis-fe 或 dashboard/topom API 修改 product 级配置，避免单 proxy 临时值在下一次 dashboard sync 或 reinit 后被覆盖。

业务客户端的 Redis 协议 `CONFIG` 命令仍不开放。当前版本不支持通过业务 Redis 连接执行 `CONFIG SET proxy_qps_limit ...` 修改限流阈值。

## 观测

开启 QPS limit 或 dashboard 下发过 revision 后，proxy stats JSON 中包含 `qps_limit` 字段：

```json
{
    "qps_limit": {
        "revision": 1,
        "limit": 20000,
        "enabled": true,
        "accepted": 123456,
        "rejected": 89
    }
}
```

其中 `accepted` 和 `rejected` 是当前 proxy 进程内累计计数。`rejected` 只表示 QPS limiter 拒绝的请求数量，不等同于后端 Redis error 数。

## 真机验证脚本

- API 级：[`../scripts/validation/qps/run_qps_limit.py`](../scripts/validation/qps/run_qps_limit.py)，11 个 case：`limit=5` 下 burst 5/15、token refill、负数拒绝、`limit=0` 关闭、proxy 重启后重放、`AUTH` / `QUIT` 豁免、`limit=1` 下 1/9、清理。
- 浏览器：[`../scripts/validation/browser/tests/qps-limit.spec.js`](../scripts/validation/browser/tests/qps-limit.spec.js)，覆盖 0 -> 3 -> 0 的 FE 编辑与回读。
- 证据：`run_qps_limit-<run-id>.json`（默认 `.runtime/realmachine/`），退出码 0 = passed、1 = failed、2 = 仅 blocked / skipped。
- 实测差异：`PUT /api/topom/proxy/qps-limit/{xauth}` 成功时一律返回 `sync_status="ready"`，`proxy_sync_failed:<token>` 只能通过随后的 GET 观测；proxy stats 无 xauth 路径是 `GET /proxy/stats`（带 xauth 为 `/api/proxy/stats/{xauth}`）。
- 实测差异：`AUTH` / `QUIT` 不限流，但 `PING`、`ACL WHOAMI`、`INFO`、`SELECT`、`CLIENT LIST` 等本地命令会被限流（上文只提了前者）。
- 当前状态：2026-12-04 ENV-03 Linux 真机通过（`qps/run_qps_limit.py` 11/11，Valkey 9.2.1）；2026-11-28 macOS 冒烟只作预检。记录见 [validation/functional_regression_zh.md](validation/functional_regression_zh.md) §6.7。
- 脚本总索引见 [`../scripts/validation/README.md`](../scripts/validation/README.md)。
