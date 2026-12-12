# Codis ACL 管理

Codis 支持由 dashboard/topom 统一管理 Valkey 的 ACL 用户与规则，并让客户端继续连接 `codis-proxy`、使用多账号认证（`AUTH password` 或 `AUTH username password`）。该能力默认关闭；未启用时沿用 `session_auth` 单密码行为。

## 配置

proxy 与 dashboard 的配置项：

```toml
# codis-proxy
codis_acl_enabled = false
backend_auth_username = ""
backend_auth_password = ""

# codis-dashboard
backend_auth_username = ""
backend_auth_password = ""
```

Codis Server 的迁移认证配置在 `config/valkey.conf`（当前引擎 Valkey 9.2.1，见 [valkey_codis_server_zh.md](valkey_codis_server_zh.md)）：

```text
codis-migration-auth-user ""
codis-migration-auth-pass ""
```

配置含义：

- `codis_acl_enabled`：proxy 是否启用 Codis ACL 客户端认证，默认 `false`。为 `false` 时完全走 `session_auth`；该键只在 proxy 侧生效，修改后需要重启 proxy。
- `backend_auth_username` / `backend_auth_password`：dashboard 和 proxy 连接 Codis Server 时使用的服务身份。两者都为空时沿用 `product_auth`（发送单参数 `AUTH <product_auth>`）；只配 password 时按 `default` 用户发送 `AUTH <password>`；两者都配时发送 `AUTH <username> <password>`；只配 username 时配置校验失败。该身份用于 `INFO`、slot 迁移、`ACL SETUSER`、`ACL DRYRUN`、stats 等内部动作，不等同于业务账号。
- `backend_number_databases`：proxy 允许的后端 db 数量。绑定 db 的 ACL 用户认证时用它做上限校验，越界时 fail-closed。
- `codis-migration-auth-user` / `codis-migration-auth-pass`：Codis Server 同步/异步迁移连接目标时使用的认证。两者都为空时保持 `requirepass` 兼容；只配 password 时按 `default` 用户认证；两者都配时使用 `AUTH user pass` 或 `SLOTSRESTORE-ASYNC-AUTH2 user pass`。
- coordinator 没有额外的 ACL 配置键；ACL 目标状态保存在 `/codis3/{product}/acl`。

topom 会拒绝与 `backend_auth_username` 同名的业务 ACL 用户。

## 架构与数据流

| 组件 | 职责 |
| --- | --- |
| coordinator | 保存 ACL 目标状态和单调递增的 revision，路径为 `/codis3/{product}/acl`。 |
| dashboard/topom | ACL 的唯一配置源：校验用户、同步 Redis Server、写 coordinator、下发 proxy。 |
| codis-proxy | 用本地 snapshot 校验客户端 `AUTH`，按用户身份选择后端连接并执行 `ACL DRYRUN`。 |
| Codis Server | 保存 runtime ACL 用户，执行期按 Redis ACL 规则判断命令和 key 权限。 |
| Codis FE / codis-admin | 只调用 dashboard/topom ACL API 的配置界面和脚本入口，不直连 proxy 或 Redis。 |

ACL 模型：

| 字段 | 含义 |
| --- | --- |
| `revision` | ACL 单调版本号，每次成功写入 coordinator 时递增。Redis 逐条应用 ACL 命令，proxy 在目标 revision 写入后接收 snapshot。 |
| `enabled` | 是否启用 ACL 认证。关闭后用户和规则仍保留，但 proxy 不再用 ACL 校验客户端。 |
| `users[].name` / `enabled` | 用户名和启用状态；禁用用户认证统一返回 `WRONGPASS`。 |
| `users[].password_hashes` | Redis ACL SHA-256 十六进制 hash 列表，不保存明文。 |
| `users[].rules` / `db` | Redis ACL rule token 列表；`db` 为可选的固定 db 绑定，`nil` 表示未绑定。 |

下发与同步：

1. FE 或 `codis-admin` 提交完整用户列表。topom 校验后生成 `revision = 当前 revision + 1`。新增业务账号时，Dashboard 先在各节点执行 `ACL USERS`，将此前不存在的用户名按地址写入 coordinator 的 `/codis3/{product}/pending-acl-users`。该记录不含密码和规则。读取账号或写入记录失败会阻止后端变更。
2. topom 用服务身份连接当前 product 的所有 Redis Server，执行 `ACL SETUSER <name> reset on|off #<hash> <rules...>`；配置了服务身份时，服务账号由 `ensureBackendServiceUser` 每轮重设为 `+@all ~*`；被移除的用户执行 `ACL DELUSER`，被移除的 `default` 用户改为 `off nopass`。
3. 所有 Redis Server 成功后，topom 才通过 `storeUpdateACL` 写 coordinator，再通过 `syncACLToProxies` 调用每个 online proxy 的 `PUT /api/proxy/acl/:xauth`。
4. proxy 的 `Router.SetACL` 以 copy-on-write 方式安装新 snapshot，关闭旧 user-bound backend pool，并把旧 revision 的已认证 session 标记为 stale。
5. Redis 同步遇错即停止，coordinator 和 proxy 保持旧 revision。此前已成功执行的 ACL 命令会留在 Redis 上，同一实例也可能只更新了部分用户。若 Redis 全部更新后 coordinator 写入失败，Redis 同样保留已执行的修改。若失败发生在 proxy 下发阶段，coordinator 已保存新 revision，`sync_status` 显示 `proxy_sync_failed:<token,...>`。
6. 新增 Redis Server 时 `GroupAddServer` 会先同步当前 ACL；proxy online/reinit 时会先收到当前 ACL snapshot，再开始接受 ACL 认证。

回滚时可将旧 ACL 内容作为新 revision 重新提交。发生部分失败后，`--acl-sync` 按已提交版本重放配置，并在当前受管节点清理待核对记录中该版本不再需要的新增账号。记录跨 Dashboard 重启保留，首次发布失败时也能按空版本恢复。后端和配置存储均确认成功后清除记录。

proxy 不实现 Redis ACL 规则解释器，授权判断分两路：

| 路径 | 连接身份 | 授权方式 |
| --- | --- | --- |
| 稳定 slot 普通客户端命令 | user pool，key 为 `addr + db + username + credential hash + revision` | Redis 后端按该用户 ACL 执行期判断。 |
| 未绑定 db 的 `SELECT`、`CLIENT LIST`、`CLIENT INFO`、`CLUSTER NODES` 与迁移包装 | service pool | 对原始命令执行 `ACL DRYRUN <username> <command> <args...>`，通过后本地返回或用服务身份执行包装命令。 |
| `SLOTSMAPPING [slot]` | service pool | Valkey 未注册此 Proxy 专属命令。两种形式均用 `ACL DRYRUN <username> CLUSTER SLOTS` 检查拓扑读取权限，通过后由 Proxy 返回真实的 Codis 路由。 |

**升级时请核对拓扑权限。** 已拥有 `CLUSTER SLOTS` 权限的用户可以通过 `SLOTSMAPPING` 看到后端和迁移源地址。最小授权为 `+cluster|slots`。若用户通过 `+@all` 等规则获得该权限，可在授权规则后追加 `-cluster|slots` 撤销。此检查独立于 `cluster_nodes_compat`，客户端仍不能通过 Proxy 执行 `CLUSTER SLOTS`。

无 key 的本地权限检查轮转选择主库，跳过锁定的 slot，优先选择稳定且队列未满的后端。收到拒绝后直接返回，不会换节点重试。Valkey 9.2.1 的 `ACL DRYRUN` 拒绝原因以 bulk string 返回，Proxy 将其转为单行 `NOPERM` 错误。只有 `+OK` 放行。

hot key cache 命中前同样先做 `ACL DRYRUN`，未授权用户不能从 proxy 本地缓存读到 value。业务用户不需要 `SLOTSMGRT*`、`SLOTSRESTORE*`、`ACL SETUSER`、`CONFIG` 等内部权限，但需要拥有被执行的原始命令权限。

## 用户管理与 API/FE

整量更新必须提交一个完整的 JSON 对象，包含 `enabled` 和 `users`，每个用户都要显式给出 `name` 与 `enabled`。清空用户需明确传 `users: []`，关闭认证传 `enabled: false` 并给出要保留的列表。可省略 `expected_revision`，提供时必须为整数。直接下发 Proxy 还需要 `revision`。缺失必填值、重复字段、必填值为 null、类型错误或多段 JSON 均拒绝写入。混合版本升级时先升级发起写入的 Dashboard，确保空用户列表编码为 `[]`。

`GET` 返回的 `last_apply` 分别记录最近一次后端、存储、Proxy 阶段的结果。`backend_pending` 提示尚有账号需要恢复。`proxy_synced` 统计具有当前版本确认或有效采样的实例，`proxy_total` 为总数。`proxy_reported` 统计已上报当前版本认证状态的实例，其中 `proxy_enforcing` 台实际启用 ACL。刚下发成功或旧版 Proxy 未上报时，启用数可能尚不完整。仅在确认或采样仍有效时判断已同步，无法确认时显示 `unknown`。

管理 API（全部要求 `xauth`）：

| 接口 | 用途 |
| --- | --- |
| `GET /api/topom/acl/:xauth` | 读取 ACL view：revision、enabled、sync status 和 redacted 用户列表。 |
| `PUT /api/topom/acl/:xauth` | 整量提交 enabled 和用户列表。可选字段 `expected_revision` 必须与当前版本一致，首次写入可传 0。省略时沿用旧行为。 |
| `PUT /api/topom/acl/sync/:xauth` | 按 coordinator 中已保存的期望状态重新同步 Redis Server 和 online proxy。 |
| `PUT /api/proxy/acl/:xauth` | topom 向单个 proxy 下发 ACL snapshot；不应由 FE 或业务客户端直接调用。 |

命令行入口：

```text
codis-admin --dashboard=ADDR --acl
codis-admin --dashboard=ADDR --acl-set=FILE [--confirm]
codis-admin --dashboard=ADDR --acl-sync
```

`--acl-set` 不带 `--confirm` 时只打印 redacted 预览，密码和新密码字段会被清空；确认后再提交。`--acl-sync` 是幂等的重推操作，用于 Redis 重启、节点新增或 proxy 下发失败后的恢复。

FE 入口位于 `安全与限流 / 访问控制` 页面，由 `cmd/fe/assets/index.html` 加载 `cmd/fe/assets/acl.js`。页面展示 revision、enabled、sync status 和用户表（用户名、状态、密码数量、规则、db 绑定），提交时整量提交用户列表；新密码只作为写入字段短暂存在，页面不会回显已保存的密码或完整 hash。ACL view 包含 `revision`、`enabled`、`sync_status`、`updated_at`（有记录时） 和每个用户的 `name`、`enabled`、`db`、`password_count`、`rules`、`last_error`（如有）。

FE 会在打开编辑器时记录版本。提交时 Dashboard 在写锁内核对版本，发现冲突会在向 Redis 下发前拒绝请求。保存失败后 FE 会回读配置并保留草稿。若当前版本有 Proxy 下发失败，可用“重新同步当前版本”重推，版本号保持不变。回读无法验证每个 Redis 节点实际应用的状态。

输入校验：

| 输入 | 规则 |
| --- | --- |
| 用户名 | 匹配 `^[A-Za-z0-9_][A-Za-z0-9_.@-]*$`，且不能与服务身份同名。 |
| 规则 | 至少 1 条；`on` / `off` 由 enabled 字段管理，提交时忽略；`reset` / `resetpass` 由 Codis 管理，拒绝；`>明文密码` 拒绝；`#<hash>` 作为密码 hash 接收。 |
| 密码 | 64 位十六进制 SHA-256；没有 hash 时必须包含 `nopass`，否则拒绝。 |
| db | 非负整数或留空；topom 只校验 `db >= 0`。 |
| 重名 | 同一份提交中重复用户名直接拒绝。 |

`sync_status` 取值：

- `not_configured`：coordinator 中还没有 ACL 状态，或状态为 revision 0、disabled 且没有用户。
- `ready` 表示当前版本的下发已确认，或所有 Proxy 近期上报的 `acl_revision` 一致。
- `unknown` 表示 Dashboard 暂无当前版本下发记录且缺少有效的 Proxy 确认。周期采样只向明确落后的 Proxy 补发。已应用正版本的 Proxy 拒绝更低版本和同版本不同内容，相同配置重发是幂等的。恢复旧备份时应以更高 revision 发布核对后的配置。
- `proxy_sync_failed:<token,...>`：ACL 已写入 coordinator，但部分 proxy 下发失败；按 token 排查 proxy admin 连通性后重试。

`sync_status` 只反映 proxy 下发结果，不表示每台 Redis Server 上不存在人工漂移用户。

## Proxy 认证行为

- `AUTH password` 映射到 `default` 用户；`AUTH username password` 映射到指定用户。认证成功返回 `OK`，session 保存 username、credential hash、短期明文 password、revision 和可选 ForcedDB；明文只用于后端重连，不写日志、stats、coordinator 或 API 响应。
- 未知用户、禁用用户、错误密码统一返回 `WRONGPASS invalid username-password pair or user is disabled`，不写入新身份；未认证或 revision stale 时，非 `AUTH` 命令返回 `NOAUTH Authentication required`。ACL 关闭后回到 `session_auth` 路径。
- `ACL WHOAMI` 由 proxy 本地返回当前用户名；其他 ACL 子命令（包括 `ACL SETUSER`、`ACL DELUSER`、`ACL DRYRUN`）返回 `ERR unsupported ACL subcommand '<subcommand>'`，不会透传到后端。
- revision 切换后旧 user pool 被关闭，旧 session 下一条非 `AUTH` 命令返回 `NOAUTH`，客户端必须重新认证；关闭 ACL 时会清空所有 session 的 ACL 授权并回到 `session_auth` 路径，`session_auth` 为空时不要求认证。
- 失败的 re-AUTH 不会替换已有有效身份：如果 session 原本已认证成功，错误密码只返回 `WRONGPASS`，`ACL WHOAMI` 仍返回旧用户。
- 如果启用了 `session_auth_bruteforce_enabled`，ACL 认证失败同样进入按来源 IP 计数的 guard，成功认证会清理该 IP 的失败记录，详见 [Codis Proxy AUTH 防暴力破解](proxy_session_auth_bruteforce_zh.md)。

DB 绑定（DB-bound ACL user / Forced DB）：

| 用户配置 | AUTH 后行为 |
| --- | --- |
| `db` 未设置 | 首次认证、切换身份、解除绑定或跨 revision 重新认证均从 DB0 开始。同一版本的同一未绑定用户重复认证保留显式 `SELECT`。 |
| `db = n` 且 `n < backend_number_databases` | session 记录 `ForcedDB=n` 并切到 db n；后续 `SELECT` 一律返回 `OK` 但不改变路由。 |
| `db = n` 且 `n >= backend_number_databases` | AUTH fail-closed，返回 `ERR acl user ... bound db ... exceeds backend db count ...`，不写身份、不落任何命令。 |

Forced DB 是 proxy 的路由属性，不会渲染进 Redis `ACL SETUSER`；迁移、`ACL DRYRUN`、stats 等内部路径使用各自构造的 db，不受 Forced DB 影响。`default` 用户只能绑定一个 db，所有 `AUTH password` 共享该绑定；不支持“同一用户不同密码绑不同 db”。

## 行为边界

- 不实现 Redis Cluster ACL、`MOVED` / `ASK`、Pub/Sub channel ACL 或 Redis module / Redis Stack 命令的完整 key-spec。
- 首版只支持 RESP2 下的 `AUTH [username] password`；不承诺 `HELLO 3` / RESP3 的完整 reply parity。
- ACL 允许不会扩大 proxy 的命令边界：原本不支持的命令、`CONFIG` / `SUBSCRIBE` / `MONITOR` 等危险命令仍按既有规则拒绝。
- 普通客户端不能通过 proxy 执行 ACL 管理命令；ACL 管理只走 dashboard/topom、`codis-admin` 和 FE。
- 不在 coordinator、日志、stats、API 响应或 FE 中保存或回显客户端明文密码，只保存 SHA-256 hash。
- 当前后端为 Valkey 9.2.1。`codis_acl_enabled=false` 时保留旧 `session_auth` 与 `product_auth` 语义。
- 同一 product 由持有拓扑锁的 dashboard 管理。ACL 更新依次写入 Redis、coordinator，再下发 proxy，各阶段可能分别失败。
- 直连 Redis Server 手工执行 `ACL SETUSER` 会在下一次 topom 同步时被覆盖。proxy 管理面的下发模式与 [Codis Proxy QPS 限流](proxy_qps_rate_limit_zh.md) 类似：coordinator 保存目标状态，topom 负责 fan-out 和重放。

## 运维须知

**启用顺序**：

1. 在 dashboard 和所有 proxy 配置一致的服务身份；确认 dashboard 能连接所有 Redis Server。
2. 通过 FE 或 `--acl-set=FILE --confirm` 提交 ACL 用户和 `enabled=true`，确认 `sync_status=ready`。
3. 在所有 proxy 置 `codis_acl_enabled=true` 并重启 proxy（该配置只在启动时读取）。
4. 客户端改用 `AUTH username password`，用 `ACL WHOAMI` 验证身份，观察 `NOAUTH` / `NOPERM`。

回退时先提交 `enabled=false` 的 ACL（保留用户和规则），再把 proxy 的 `codis_acl_enabled` 改回 `false` 并重启，恢复到 `session_auth` 路径。

**Redis 重启后的恢复**：Redis 的 runtime ACL 默认只存在内存中。Redis 进程重启后，已同步的用户会消失；此时 proxy 仍能凭 snapshot 让客户端 `AUTH` 成功，但后端没有对应用户，命令会返回 `NOPERM`。如果关闭了 `default` 用户而依赖服务账号，重启后服务账号也会消失，dashboard/proxy 可能连不上后端。出现任一情况时，尽快执行 `codis-admin --dashboard=ADDR --acl-sync`。该命令按 coordinator 中保存的 revision 重推所有 Redis Server 和 online proxy，不依赖 Redis 侧状态，可重复执行。新增 Redis Server 会在加入 group 时自动同步，新 proxy 会在 reinit 时自动收到 snapshot。

**漂移用户清理**：`--acl-sync` 只按期望用户重推，不会枚举 Redis 侧的 `ACL LIST`。如果某台 Redis 在包含 `ACL DELUSER` 的 revision 中失联，后续 `--acl-sync` 不会删掉该 server 上已删除的用户。需要在对应 server 上手工执行 `ACL DELUSER <name>`，或重启该 Redis（runtime ACL 清空）后再执行 `--acl-sync`。

**密码轮换**：提交 `new_password` 或新的 `password_hashes` 会生成新 revision，旧 session 随即 stale，客户端需要重新 `AUTH`。密码不可读取，丢失后只能设置新密码。

**故障排查**：提交失败时检查 dashboard 返回的错误和当前 revision，并核查失败前已更新的 Redis 实例。修复故障后可重新提交目标 ACL，或用 `--acl-sync` 重推已保存的 revision。重同步后确认 `backend_pending` 已清除，再核对各节点用户与 Proxy 实际启用数。`sync_status=proxy_sync_failed:<token>` 时检查对应 proxy 的 admin 地址和 xauth，再执行 `--acl-sync`。

**服务账号**：`backend_auth_username` 每轮同步都会被重设为 `reset on #<hash> +@all ~*`，以保证迁移和内部命令可用。不要把该账号用作业务账号，也不要把它写进 ACL 用户列表；妥善保护 dashboard/proxy 配置中的服务密码。

## 已知限制

- **Redis 重启不自动恢复**：runtime ACL 没有接入 `aclfile` 持久化，也没有后台周期对账；必须显式执行 `--acl-sync` 恢复。Redis 重启后到同步完成前，proxy 侧认证与后端权限可能不一致。
- **补偿范围有限**。恢复只处理已提交的受管账号和有待核对记录的新增账号。发布前已有的同名非受管账号不会被自动删除，也无法恢复其旧规则。旧版本遗留账号、已离开产品的节点和手工修改仍需人工核对。恢复完成前避免复用节点地址或账号名。
- **brute-force 可被规避**：guard 按来源 IP 计数，且任意成功 `AUTH` 会清空该 IP 的失败记录。持有有效账号的客户端可以用“失败 N-1 次 + 成功 1 次”的方式规避锁定；当前没有按 `(ip, username)` 维度计数或成功衰减机制。该能力只用于降低高频尝试风险，不是强认证防护。
- **user-bound backend pool 不在 KeepAlive 周期内**：`Router.KeepAlive` 只保活 service pool，ACL 用户的空闲后端连接依赖请求路径上的 `BackendConn` 自动重连；当前也没有 user pool 容量上限或 idle 淘汰。
- **db 上限只由 proxy 兜底**：topom 只能校验 `db >= 0`，拿不到各 proxy 的 `backend_number_databases`。提交 `db=99` 这类配置会成功，直到客户端 `AUTH` 时才被 proxy fail-closed 拒绝；部署时应保持所有 proxy 的 db 数量一致。
- **`AUTH password` 的报错与旧模式不同**：ACL 模式下 `default` 用户没有密码时，单参数 `AUTH password` 返回 `WRONGPASS`，而不是旧 `session_auth` 风格的 `ERR invalid password`；迁移客户端时需要识别新错误文本。
- **失败的 re-AUTH 保留旧身份**：已认证 session 再次 `AUTH` 失败不会清除原身份，`ACL WHOAMI` 仍返回旧用户。客户端不能用 `WHOAMI` 判断最近一次 `AUTH` 是否失败。
- **`SELECT` 的 OK 不代表切换生效**：绑定 db 的用户收到 `SELECT` 一律返回 `OK`，但实际仍路由到绑定 db；客户端不能靠 `SELECT` 的返回值判断当前 db。
- **`sync_status` 不覆盖 Redis 侧漂移**：它只表示当前 topom 进程记录的 proxy 下发结果；Redis Server 上的人工 `ACL SETUSER` / `ACL DELUSER` 不会被该字段发现，topom 重启后失败缓存也会清空并先显示 `ready`，需要结合 `--acl-sync` 返回和实际 `ACL LIST` 判断。
- **其它未纳入的能力**：`ACL DRYRUN` 热路径优化、user pool 容量与 idle 淘汰、`sync_status` 漂移观测细化、FE 的 ACL 规则 DSL 编辑器均未实现；FE 只提供结构化字段和 raw rule token 输入。

## 真机验证脚本

- API 级：[`../scripts/validation/acl/run_acl.py`](../scripts/validation/acl/run_acl.py)，18 个 case：启用、后端 Redis 同步、`NOAUTH` / 权限拒绝、`db` 绑定、改密、`db=99` fail-closed、`--acl-sync`、master 重启后重同步、清理（`acl-cleanup` 在 `finally` 中执行）。
- 浏览器：[`../scripts/validation/browser/tests/acl.spec.js`](../scripts/validation/browser/tests/acl.spec.js)，覆盖新增 / 删除用户的 FE 交互，并与 `GET /api/topom/acl/<xauth>` 交叉核对。
- 证据：`run_acl-<run-id>.json`（默认 `.runtime/realmachine/`），退出码 0 = passed、1 = failed、2 = 仅 blocked / skipped。
- 实测差异：明文密码规则被拒的实际文案是 `acl user <name>: plain password token is not allowed`，不是 `plaintext ...`。
- 实测差异：Redis master 重启后 runtime ACL 丢失，proxy 上以该用户 `AUTH` 仍成功，但后续命令实际返回 `ERR handle response, backend conn failure, EOF`（proxy 为 ACL 用户单独建后端连接并以该用户认证，连 Redis 的 AUTH 就失败），并非上文所述 `NOPERM`；`codis-admin --acl-sync` 后恢复。
- 当前状态：2026-12-04 ENV-03 Linux 真机通过（`acl/run_acl.py` 18/18，Valkey 9.2.1）；2026-11-28 macOS 冒烟 18/18 只作预检。记录见 [validation/functional_regression_zh.md](validation/functional_regression_zh.md) §6.7。
- 脚本总索引见 [`../scripts/validation/README.md`](../scripts/validation/README.md)。
