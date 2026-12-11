# Codis Linux 真机验证部署契约

普通功能回归默认开 **1 台 Linux 主机**。需要验证跨机复制、跨机 slot 迁移、整机故障或 etcd 多数派时，固定开 **3 台 Linux 主机**。用户指定三机时直接采用三机表。专项性能测试按其验证方案固定机器和负载位置，A/B 对照始终使用同一台机器和同一拓扑。[10x 性能验证方案](performance_10x_zh.md)

## 历史记录

| 轮次 | 实际部署 |
| --- | --- |
| ENV-01 | 双机分放 Dashboard、Proxy 与 Server，使用旧 `filesystem` coordinator。[环境记录](README.md#真机环境记录) |
| ENV-02 | 三台各跑一个 etcd 成员。host1 运行 Dashboard 并发起负载，host2/host3 各跑一个 Proxy 和一个 group 的 master。本轮验证 etcd A6。[三机 A6 记录](etcd_3_7_coordinator_a6_zh.md#2-拓扑) |
| ENV-03 | 共创建三台 ECS。全量套件使用其中一台，跑单成员 etcd、Dashboard、FE、两个 Proxy、两组主从。[Valkey 真机记录](valkey9_codis_server_zh.md#1-环境字段env-03) |
| ENV-04 | 性能专项用两台 ECS。有效 A/B 在 `ecs-a` 同机运行并划分 CPU 核，`ecs-b` 用于并行回归和微基准。[性能执行记录](performance_10x_zh.md#13-执行记录) |

本契约沿用 ENV-03 的单机布局。三机以 ENV-02 的角色分工为基础，增加 FE 和两组跨机副本。三机完整布局首次使用时须按下文验收，已有记录只证明各轮实际执行的场景。

## 开机前锁定部署参数

- 记录本轮 `run-id`、拓扑、用例、主机数量、逐台角色、云区域和私网、安全组入口、待测 commit、构建方式及环境保留要求。复用机器时也按同一张角色表检查现有进程、端口和数据目录。
- 功能验证默认 Ubuntu 22.04 LTS `linux/amd64`，每台 `4 vCPU / 8 GiB`。三机默认同规格、同可用区、同私网，使用三台独立 ECS。可用区故障和专项性能由对应方案另行定义。
- 主线使用内嵌 Valkey 9.2.1 的 `bin/codis-server`，`codis-enabled yes`、`cluster-enabled no`，以及 etcd 3.7.x，复现基准用 3.7.4。三机在 host1 原生执行 `make build-all`，将对应产物分发到 host2/host3，按 SHA256 核对。每轮使用独立的配置、日志、数据目录和 `product_name`，建群前确认 `/codis3/<product>/` 为空。已有同轮环境需要恢复时先核对原拓扑与 etcd 数据，再按原角色续跑。[构建指南](../build_and_release_zh.md#依赖工具链)
- 角色、实例数、主从位置和三机端口按下表落地。任务明确要求其他布局时，在创建资源前记录差异、原因及影响的验收项。遇到容量、端口或连通性问题，先修复同拓扑的环境条件。仍无法满足契约且没有授权改用其他布局时，将受影响场景记为 `blocked`。

## 单机部署

| 主机 | 常驻组件与职责 | 按场景运行 |
| --- | --- | --- |
| `host1` | 1 个本地 etcd 成员，1 个 `codis-dashboard`，1 个 `codis-fe`，2 个 `codis-proxy`，4 个 `codis-server`（group 1 和 2 各 1 master + 1 replica） | `codis-admin`、`valkey-cli`、验证脚本均在本机执行。HA 用例在本机启动 `codis-ha`，迁移用例由 Dashboard 启动 `codis-shake` worker |

在 `host1` 执行功能套件，由脚本分配端口并生成 `cluster.json`。默认监听 loopback，两个 group 分配 `0–511` 和 `512–1023`。AOF/PITR、RDB HTTP 导出及两台 Proxy 的 etcd 在线注册使用建群脚本的默认配置。集群地址与进程清单以本轮 `cluster.json` 为准。

```bash
python3 scripts/validation/suite/run_suite.py --product "codis-val-${RUN_ID}" \
  --skip browser --skip benchmark
```

`RUN_ID` 由本轮执行者预先设置为唯一的目录与 product 后缀，例如 `20261211t080000z`。单机故障用例报告进程级结果。

需要浏览器验证时，在 `host1` 用以下命令拉起一套同布局集群。本地 Playwright 按手册直连远端，仅向执行者当前公网出口 `/32` 开放 FE 与 Dashboard 两个 TCP 端口。[功能回归手册](functional_regression_zh.md#25-浏览器验证本地-playwright-直连远端真实地址)

```bash
python3 scripts/validation/env/setup_cluster.py --product "codis-val-${RUN_ID}-fe" \
  --groups 2 --replicas 1 --proxies 2 --fe --listen 0.0.0.0 \
  --bind 127.0.0.1 --fe-port 8080 --dashboard-port 18080
```

## 三机部署

| 主机 | 职责 | 常驻进程与 TCP 端口 | 按场景运行 |
| --- | --- | --- | --- |
| `host1` | 控制面、构建、执行验证与采证 | etcd `2379/2380`，`codis-dashboard :18080`，`codis-fe :8080` | `codis-admin`、`valkey-cli`、采集与负载工具。HA 场景启动一个 `codis-ha`，迁移场景由 Dashboard 拉起 `codis-shake` |
| `host2` | Proxy 1、group 1 主、group 2 从 | etcd `2379/2380`，`codis-proxy :19000`（业务）/ `:11080`（管理），`codis-server :6379`（group 1 master），`codis-server :6380`（group 2 replica） | 本机 `valkey-cli`、进程与主机指标采集 |
| `host3` | Proxy 2、group 2 主、group 1 从 | etcd `2379/2380`，`codis-proxy :19000`（业务）/ `:11080`（管理），`codis-server :6379`（group 2 master），`codis-server :6380`（group 1 replica） | 本机 `valkey-cli`、进程与主机指标采集 |

group 1 占 `0–511`，复制方向 `host2:6379 → host3:6380`。group 2 占 `512–1023`，复制方向 `host3:6379 → host2:6380`。这是初始布局。故障验证结束后，恢复该布局并重新验收。

### 内网与访问入口

| 入站目标 | 允许来源 |
| --- | --- |
| 三台 `2380`（etcd peer）与 `2379`（etcd client） | 本轮三台主机的私网地址。etcd 的监听和通告均使用私网地址 |
| `host1:18080` | FE、本轮运维及 host2/host3 的 Proxy。验证浏览器时临时向执行者当前公网出口 `/32` 开放 |
| `host1:8080` | 本轮运维及浏览器。走公网直连时临时向执行者当前公网出口 `/32` 开放 |
| `host2/host3:11080` | `host1` 的 Dashboard 与运维工具 |
| `host2/host3:19000` | `host1` 上的验证客户端。测试 host1 整机故障时，临时允许 `host2` 上的探针访问两端 Proxy |
| `host2/host3:6379,6380` | 本轮三台主机，用于 Dashboard、Proxy、主从复制、双向 slot 迁移和取证 |
| `22`（SSH） | 优先用已有私网运维入口。需公网时只为 host1 配置 EIP，SSH 限执行者当前出口 `/32`，从 host1 跳转至 host2/host3 |

`2379/2380`、`11080`、`19000`、`6379/6380` 仅走私网。etcd、Codis 组件和复制链路的业务地址均使用私网 IP。跑远端浏览器时只在本地测试配置里替换 FE/Dashboard 的访问地址，集群通告地址继续使用私网 IP。[浏览器远端模式](../../scripts/validation/browser/README.md#运行)

### 启动及建群顺序

1. **etcd**。每机一个成员，成员名分别为 `host1`、`host2`、`host3`，各有独立数据目录。三份配置使用相同的 `initial-cluster`（三组 `成员名=http://私网IP:2380`）和本轮唯一的 `initial-cluster-token`。仅在全新集群、三个数据目录均为空时以 `initial-cluster-state=new` 引导。默认沿用 ENV-02 的隔离私网 HTTP、`--auth-token simple` 和 RBAC。组件按角色使用 `--etcd-config`，文件列全三个 `2379` endpoint，凭据只保存在权限受限的文件。`etcdctl member list`、`endpoint health`、`endpoint status` 确认三成员都健康且只有一个 leader 后，再启动 Codis。[etcd 配置与权限](../etcd_3_7_coordinator_contract_zh.md#3-etcd-连接配置与组件入口)
2. **Server 与 Dashboard**。在 host2/host3 先起 master，再起 replica。每个实例使用独立的配置、数据、PID 和日志位置，运行账号须能执行 `CONFIG REWRITE`。Server 绑定本机私网地址，四实例配置同一轮的 `requirepass` 和 `masterauth`，Dashboard 和 Proxy 的 `backend_auth_password` 与之匹配。两端 `:6380` 分别用对侧的私网 `:6379` 配置 `replicaof`。用认证连接检查四个实例的 `PING`，副本 `INFO replication` 须显示预期 master 且 `master_link_status:up`。在 host1 启动唯一 Dashboard，`--host-admin` 通告 host1 私网 `:18080`，Dashboard 与后续 Proxy 使用同一 `product_name` 和匹配的 `product_auth`。
3. **建群与 slot 分配**。在 host1 运行下列命令，`H1`、`H2`、`H3` 分别取三台私网 IP。组内先添加 master。同步动作完成后，确认两组已同步、slot 分配正确且无迁移或锁定中的 slot。

   ```bash
   admin() { bin/codis-admin --dashboard="$H1:18080" "$@"; }
   admin --create-group --gid=1
   admin --group-add --gid=1 --addr="$H2:6379"
   admin --group-add --gid=1 --addr="$H3:6380"
   admin --create-group --gid=2
   admin --group-add --gid=2 --addr="$H3:6379"
   admin --group-add --gid=2 --addr="$H2:6380"
   admin --slots-assign --beg=0 --end=511 --gid=1 --confirm
   admin --slots-assign --beg=512 --end=1023 --gid=2 --confirm
   for addr in "$H2:6379" "$H3:6380" "$H3:6379" "$H2:6380"; do
     admin --sync-action --create --addr="$addr"
   done
   admin --resync-group --all
   admin --group-status
   admin --slots-status
   ```

4. **Proxy 与 FE**。两个 Proxy 分别通告本机私网 `--host-admin=<IP>:11080` 与 `--host-proxy=<IP>:19000`，用 `--dashboard=<host1-IP>:18080` 纳管，用含三端点的 `--etcd-config` 注册。设置 `etcd_register_online = true`、`cluster_nodes_compat = "all"`。host1 启动 FE，监听 `:8080`，使用 `--etcd-config` 动态发现 Dashboard，前端资源使用同一构建的 `bin/assets`。[Codis 启动参数](../tutorial_zh.md#12-连接文件与组件启动)
5. **按场景启动附加组件**。基础布局只使用上表的常驻进程。`codis-ha` 只在 failover 用例开始时在 host1 启动，恢复拓扑前停掉。跨机部署的进程管理由 systemd 承担，每个实例单独一个 unit。故障注入前按用例设置目标 unit 的重启行为，预留观测窗口，避免被自动拉起掩盖；恢复时还原原设置。

现有 `setup_cluster.py` 和 `teardown_cluster.py` 管理单机的目录与 PID。接外部 etcd 只改变 coordinator 的位置，部署三机时按本节逐主机执行和回收。使用已有场景脚本前，确认该脚本支持远端地址与目标操作，涉及本机 PID、配置重写或路径的操作到组件所在主机执行。PITR 默认在单机跑，三机专项须事先具备 Dashboard 可直接访问的目标 AOF 目录和已验证的远端重启机制。[验证脚本边界](../../scripts/validation/README.md#用途与边界) · [PITR 运行前提](../capability_boundaries_zh.md#pitr-与高可用)

## 部署验收与回收

1. **核对实况**。逐台记录组件、监听与通告地址、配置、产物版本和校验和。执行 `collect_env.py`，保留 etcd 成员健康、Dashboard group/slot 状态、四个后端角色与复制链路的探测结果。核对 1024 个 slot 完整且各组 512 个，两端 Proxy 均纳管、各自的 `CLUSTER NODES` 均可见两个节点，etcd 有两条带 lease 的在线记录，FE `/list` 返回本轮 product。
2. **业务冒烟**。从验证主机通过两端 Proxy 各写读两个分属不同 group 的测试 key，用 `SLOTSHASHKEY` 和 slot 映射确认落点。直连对应 master 和 replica 验证读回及复制。三机执行方从 host1 访问 host2/host3 的私网业务端口，留存探测结果。通过后才开始专项用例。
3. **故障范围单独记账**。三机失去一个 etcd 成员时还剩两个成员。host2 或 host3 故障时，存活数据主机上同时有一个初始 master 和另一组的 replica。验证整机切换时须测两个 group 的读写及存活 Proxy，记录副本提升耗时和客户端切换方式。host1 是 Dashboard、FE 与 `codis-ha` 的单点。测试 host1 下线前在 host2 启动探针并就地留证，记录控制面不可用、etcd 多数派与已有 Proxy 数据面的实测表现，host1 恢复后取回证据。跨机、整机和 etcd A6 各按实际执行场景签收。[etcd A6 场景](etcd_3_7_coordinator_a6_zh.md#3-场景与观察)
4. **留证与清理**。归档各机的角色/地址/端口映射、`cluster.json` 或三机清单、环境与故障记录，再按运行中组件的逆序停机，etcd 最后停。单机用 `teardown_cluster.py`，三机按 unit 逐机核对，随后撤销临时安全组规则。按本轮授权释放或保留 ECS、云盘、EIP、带宽、安全组、密钥对，逐项记录结果。原始证据和资源 ID 放本地 `.runtime/`，回填[真机验证进度索引](README.md#真机环境记录)及专项记录，标明执行时 HEAD、覆盖范围、跳过与阻塞项。
