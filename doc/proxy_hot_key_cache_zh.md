# Codis Proxy 热 key 缓存

Codis Proxy 支持对显式配置的 string 热 key 做进程内短 TTL 读缓存。该能力默认关闭，用于缓解少量高频 `GET` / `MGET` 请求对后端 Redis 的读放大。

## 配置

在 proxy 配置中开启：

```toml
hot_key_cache_enabled = true
hot_key_cache_ttl = "1s"
hot_key_cache_max_entries = 1024
hot_key_cache_max_value_size = "64kb"
hot_key_cache_keys = ["hot-key-1", "hot-key-2"]
hot_key_cache_broadcast_enabled = false
hot_key_cache_broadcast_timeout = "100ms"
hot_key_cache_broadcast_queue_size = 1024
```

配置含义：

- `hot_key_cache_enabled`：是否开启本 proxy 进程内缓存，默认 `false`。
- `hot_key_cache_ttl`：缓存值可被返回的最长时间，也是跨 proxy 或直连后端写入后的最大收敛窗口。
- `hot_key_cache_max_entries`：单个 proxy 进程最多保留的缓存条目数。
- `hot_key_cache_max_value_size`：单个 string value 的最大缓存大小，超过后直通返回但不缓存。
- `hot_key_cache_keys`：允许缓存的 exact key 列表，不支持通配符、prefix 或正则。
- `hot_key_cache_broadcast_enabled`：是否启用跨 proxy 写后失效广播，默认 `false`。
- `hot_key_cache_broadcast_timeout` 控制来源 Proxy 上报的超时。Dashboard 将请求预算限制在 10 毫秒至 1 秒之间，使用其中 80% 向下游发送。按目标和 DB 在 1 毫秒内合并去重，单批最多 1024 个 key、64 KiB 原始键名，最多 256 批待处理或在途，最多 16 个并发 HTTP 请求。过载记录失败并依靠 TTL 收敛。
- 手动纳管、自动上线和重新初始化都会设置回调地址。广播开启时 Proxy 统计字段 `broadcast_dashboard` 显示当前地址，空值表示尚未设置。Dashboard 在周期采样发现地址不一致时补发。
- `hot_key_cache_broadcast_queue_size`：source proxy 内部异步广播队列大小；队列满时丢弃本次广播事件，写命令响应不受影响。

## 行为边界

- 只缓存 Redis string 的完整 `GET` / `MGET` bulk value。
- 不缓存 nil bulk、Redis error、超过大小限制的 value。
- 不缓存 hash、list、set、zset、stream 或 module value。
- 不缓存 `GETRANGE`、`GETBIT`、`STRLEN`、`TTL`、`PTTL` 等派生读结果。
- 不自动发现热 key，不维护 per-key QPS 排行。

## 一致性模型

缓存只存在于单个 proxy 进程内。通过同一个 proxy 执行 `SET`、`MSET`、`DEL`、`EXPIRE`、`PERSIST` 等写命令时，本地缓存会被失效；下一次读取会访问后端 Redis 并重新填充。

如果开启 `hot_key_cache_broadcast_enabled`，写命令经过某个 proxy 并成功返回后，该 source proxy 会把可精确枚举的 DB+key 失效事件放入本地有界队列；短窗口内相同 DB+key 会合并，然后异步上报给 dashboard/topom 管理面。dashboard/topom 再调用其余 online proxy 的 admin HTTP API，让目标 proxy 检查本地 allowlist 并删除对应缓存条目。这里的“刷新”是删除旧 entry 后等待下一次读请求从后端 Redis 重新加载，不会把新 value 主动写入所有 proxy。广播 API 使用 `keys_base64` 承载 Redis key 原始字节，避免非 UTF-8 key 被 JSON string 改写。

广播链路是 best-effort：广播队列满、dashboard/topom 不可达、目标 proxy admin API 超时、部分 proxy 下线或返回错误，都不会改变客户端写命令的响应；未收到通知的 proxy 仍靠 `hot_key_cache_ttl` 收敛。客户端直连后端 Redis Server 的写入也不会触发广播。因此该能力适合能接受短时间旧值的热点读场景，不适合要求跨 proxy 强一致的 key。

如果 proxy 通过 `--fillslots` 离线方式运行，没有 dashboard/topom 管理面地址，广播会自动退化为本 proxy 本地失效 + TTL 收敛。本文中的 admin 指 dashboard/topom 管理面和 proxy admin HTTP API，不指 `codis-admin` 命令行工具。

slot 处于迁移或锁定状态时，proxy 不从热 key 缓存返回结果；slot 映射更新后，该 slot 的本地缓存条目会被清理。

## 观测

开启热 key 缓存或已有缓存统计时，proxy stats JSON 中包含 `hot_key_cache` 字段，可查看：

- `enabled`
- `entries`
- `hits`
- `misses`
- `stores`
- `invalidations`
- `evictions`
- `broadcast_attempts`
- `broadcast_failures`
- `broadcast_dropped`
- `broadcast_coalesced`
- `remote_invalidations`

## 真机验证脚本

本能力没有独立脚本，由 [`../scripts/validation/proxy/run_proxy_functions.py`](../scripts/validation/proxy/run_proxy_functions.py) 的 `proxy-hot-key-cache` case 覆盖（该脚本共 7 个 case，其余属 `CLUSTER NODES` / `CLIENT LIST` / Stream 与 AUTH 防暴破）：allowlist 上的 key 在 proxy 1 命中缓存并记入 `hits`，随后经 proxy 0 写入，proxy 1 在 `hot_key_cache_ttl` 内读到新值（广播失效生效），同时核对 stats 的 `hot_key_cache` 字段。配置由 case 自己写入（`hot_key_cache_enabled` / `hot_key_cache_ttl` / `hot_key_cache_keys` / `hot_key_cache_broadcast_enabled`），结束时把 proxy TOML 原文件全文写回并重启 proxy。不覆盖客户端直连后端 Redis 的写入（那条路径只靠 TTL 收敛）。

```bash
python3 scripts/validation/env/setup_cluster.py --product codis-validation --groups 2 --replicas 1 --proxies 2
python3 scripts/validation/proxy/run_proxy_functions.py --cluster <cluster.json>
```

- 证据：`run_proxy_functions-<run-id>.json`（默认 `.runtime/realmachine/`）；退出码 0 = 全部 case passed、1 = 有 failed、2 = 仅 blocked / skipped。
- 当前状态：2026-12-04 ENV-03 Linux 真机通过（`proxy/run_proxy_functions.py`，Valkey 9.2.1，含跨 proxy 广播失效）；2026-11-28 macOS 冒烟只作预检。记录见 [validation/functional_regression_zh.md](validation/functional_regression_zh.md) §6.7。
