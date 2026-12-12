# Codis 文档索引

Codis 是基于代理的高性能 Redis 集群方案。本目录是项目的全部文档，按主题分组如下。

用法：按任务在下面找主题，打开对应文档，再沿文档内的链接到达相关文档或代码锚点。不要在仓库里模糊搜索关键字来定位文档。新增或移动文档时，同步更新本索引或对应子索引。

## 入门与使用

- [tutorial_zh.md](tutorial_zh.md) / [tutorial_en.md](tutorial_en.md)：主线构建、etcd 3.7 前置准备与连接文件、四条启动命令、两 group 建群、拓扑锁与人工恢复、Proxy 在线注册与 CLUSTER NODES、HA；中文教程附 Codis 2.x 元数据迁移历史说明（仅旧线）
- [FAQ_zh.md](FAQ_zh.md) / [FAQ_en.md](FAQ_en.md)：常见问题
- [unsupported_cmds.md](unsupported_cmds.md)：Proxy 不支持与半支持的命令清单

## 架构与能力边界

- [architecture_zh.md](architecture_zh.md)：系统架构总览（组件交互、数据与状态、代码地图、已知约束）
- [capability_boundaries_zh.md](capability_boundaries_zh.md)：各能力域的明确边界（支持什么、不做什么）
- [etcd_3_7_coordinator_contract_zh.md](etcd_3_7_coordinator_contract_zh.md)：新建集群采用 etcd 3.7 单后端的实施交接契约，含实施前 Go/gRPC 依赖调研、配置、锁恢复、Proxy 在线发现和验收用例
- [etcd_3_7_implementation_record_zh.md](etcd_3_7_implementation_record_zh.md)：etcd 3.7 coordinator 实施交付记录（P0 依赖/构建/运行行为调研结论、决策 D1–D10、契约修订建议、实施进度与 A0–A7 验收状态）
- [etcd_3_7_release_notes_zh.md](etcd_3_7_release_notes_zh.md)：etcd 3.7 新线首个版本的发布说明（版本分界与旧线 SHA、新线能力、不兼容变更、升级须知、未适配项与验证状态）

## Codis Server（内嵌引擎）

- [valkey_codis_server_zh.md](valkey_codis_server_zh.md)：**当前引擎的行为与运维文档**：内嵌 Valkey 9.2.1（`extern/valkey-9.2.1/`）的配置面、1024 slot 模型、tag 索引、25 条 `SLOTS*` 命令、同步/异步迁移、ACL、RDB HTTP 导出、线程约束、与 Redis 8 的差异清单与运维提示
- [valkey9_codis_server_contract_zh.md](valkey9_codis_server_contract_zh.md)：Valkey 9.2.1 引擎替换实施契约（基线与范围、决策 D1–D15、补丁移植矩阵、proxy 新命令接入、实施顺序、验收表 A0–A9、未兼容清单）
- [valkey9_implementation_record_zh.md](valkey9_implementation_record_zh.md)：Valkey 9.2 引擎替换实施记录（进度总览与闭环状态、各阶段提交、验证命令与结果、偏差、验收表状态；Linux 真机功能与集成 A0–A8 已于 ENV-03 登记）
- [valkey9_release_notes_zh.md](valkey9_release_notes_zh.md) 说明内嵌 Redis 8 停用后的构建、部署、数据边界与验证入口。
- [redis8_codis_server_zh.md](redis8_codis_server_zh.md) 记录已停用的 Redis 8 内嵌引擎及 Codis 扩展，仅供历史查阅。
- [rdb_analysis_zh.md](rdb_analysis_zh.md)：Dashboard RDB 分析（本地/远程拉取、RDB 解析器 fork）

## 历史背景

- [redis_change_zh.md](redis_change_zh.md)：项目早期曾基于 Redis 3.2 内核，当前版本已移除 Redis 3 支持

## Proxy 能力

- [proxy_protocol_extensions_zh.md](proxy_protocol_extensions_zh.md)：协议扩展（CLIENT LIST / INFO、本地回复背压、SLOTSMAPPING 与指定后端查询、CLUSTER NODES 兼容、Stream 命令路由、已知路由缺口）
- [proxy_hot_key_cache_zh.md](proxy_hot_key_cache_zh.md)：热 key 缓存
- [proxy_qps_rate_limit_zh.md](proxy_qps_rate_limit_zh.md)：QPS 限流
- [proxy_session_auth_bruteforce_zh.md](proxy_session_auth_bruteforce_zh.md)：AUTH 防暴力破解
- [proxy_mirror_design_zh.md](proxy_mirror_design_zh.md)：命令镜像（Mirror）技术设计方案（设计稿；含 Envoy 对照、触发时机与 ACL 边界、有界队列与防死锁传输层、分期与验证方案）
- [proxy_mirror_zh.md](proxy_mirror_zh.md)：命令镜像（Mirror）使用手册（一期已实现：配置项、触发时机与过滤口径、统计字段与排障、使用禁忌与上线步骤；Linux 真机功能与 ACL 联动已于 ENV-03 通过）

## 管理与运维

- [codis_acl_zh.md](codis_acl_zh.md)：Codis 统一 ACL 管理（配置、revision 同步、用户绑定 db、运维恢复手顺）
- [pitr_flashback_zh.md](pitr_flashback_zh.md)：PITR 数据闪回（AOF 时间点恢复、9 步状态机、切换手顺与运维须知）
- [data_migration_zh.md](data_migration_zh.md)：数据集成控制台 / 数据迁移（内嵌 RedisShake 内核、三种源/目标、任务状态与安全边界）

## 构建与验证

- [build_and_release_zh.md](build_and_release_zh.md)：构建与发布指南（常用命令、Go modules 约定、codis-server 编译排障、多平台发布、测试约定）
- [go_modernization_zh.md](go_modernization_zh.md)：历史文档。Go 现代化改造计划、行为兼容边界与逐项回归矩阵（含 etcd 移除前的历史约束）；etcd 3.7 新线以 [发布说明](etcd_3_7_release_notes_zh.md) 与新线文档为准
- [redis8_validation_zh.md](redis8_validation_zh.md) 保留已停用的 Redis 8 验证流程与切换记录。现行流程见[验证脚本索引](../scripts/validation/README.md)。
- [zookeeper_sdk_migration_zh.md](zookeeper_sdk_migration_zh.md)：历史文档（仅旧线 ≤ `c635ade0424a1448fb251f32b88d64ca7cf9a555` 适用）。ZooKeeper Go SDK 迁移说明

## 真机验证

- [validation/deployment_contract_zh.md](validation/deployment_contract_zh.md)：Linux 真机验证部署契约（开机前选型、单机与三机角色和端口、建群顺序、验收与回收），后续部署按此执行。
- [validation/README.md](validation/README.md)：真机验证进度索引（各能力在 Linux 真机上的验证状态、环境记录与遗留项；每个能力的详细验证记录在 `validation/` 下单独开文档）。真机验证脚本索引见 [scripts/validation/README.md](../scripts/validation/README.md)。
- [validation/functional_regression_zh.md](validation/functional_regression_zh.md)：真机整体功能回归手册：模块↔脚本总表、一键套件、验证记录（长期维护）。
- [validation/realmachine_checklist_zh.md](validation/realmachine_checklist_zh.md)：2026-12-04 轮次真机脚本验证清单与执行顺序（已于 ENV-03 执行完毕，结果见 6.7 节；不含性能测试），保留为可重复执行的参考。
- [validation/performance_10x_zh.md](validation/performance_10x_zh.md)：10x 性能优化（M1–M4，基线 `21f0b174` → 待测 `284f016e`）的 Linux 真机验证方案与**第 1 轮执行记录**（P0–P8 阶段、V0-Pre–V8 判据、A/B 对照设计、第 1 轮「只记录不修改」纪律、行为变化观察清单、门禁）。**第 1 轮已部分执行**（2026-12-06，ENV-04 候选）：P0/P1/P2 通过、P3 产出可信结论、P4 判据 4/5 MET、P6 V4/V5 中止、V6–V8 未开始；20 条问题记录见其 §13。
- [validation/perf_harness_requirements_zh.md](validation/perf_harness_requirements_zh.md)：自研性能压测工具的需求文档（「每个数字都必须能自证有效」的硬要求、负载真实性/样本有效性/状态确定性/压测端性能四类需求）；最终以 Go 实现交付为 `tools/codis-bench`。
- [validation/valkey9_codis_server_zh.md](validation/valkey9_codis_server_zh.md)：Valkey 9.2.1 Codis Server A0–A8 的 Linux 真机验证记录（ENV-03，含两处真机发现并修复的产品缺陷与遗留边界）。
- [validation/proxy_mirror_zh.md](validation/proxy_mirror_zh.md)：Proxy 命令镜像（Mirror）一期的 Linux 真机验证记录（ENV-03，含零丢失基线、故障隔离与 ACL 联动）。
- [validation/etcd_3_7_coordinator_a6_zh.md](validation/etcd_3_7_coordinator_a6_zh.md)：etcd 3.7 coordinator A6 三成员 Linux 真机故障注入验收记录（ENV-02）。

## 性能

- [performance_10x_optimization_design_zh.md](performance_10x_optimization_design_zh.md)：除 `codis-server` 外全组件（`codis-proxy` / `codis-dashboard` / `codis-shake` / `codis-fe` / `codis-ha` / `codis-admin` 及共享层）10x 性能优化技术方案（源码锚点、S1–S5 / P1–P9 / D1–D7 / K1–K6 / O1–O3 详细设计、M1–M4 实施路线与 V0-Pre–V8 验收矩阵）
- [benchmark.md](benchmark.md)：2015–2016 年的历史基准测试（图表源文件在 [bench1/](bench1/)、[bench2/](bench2/)）。Linux 性能数字只有 Redis 8.6.3 切换期记录（见[回归手册](validation/functional_regression_zh.md) §6.5/§6.6）；Valkey 9.2.1 性能基线尚未执行，状态见[真机验证索引](validation/README.md)

## 仓库内的其他 README

不在 `doc/` 下但承载专项知识的文档：

- [../extern/README.md](../extern/README.md) 说明内嵌引擎目录和构建入口。
- [../pkg/shake/README.md](../pkg/shake/README.md)：内嵌 RedisShake 内核的来源版本、与上游的差异、为什么每个迁移任务一个进程、升级上游的流程
- [../third_party/rdb/README.md](../third_party/rdb/README.md) 说明 RDB 解析器对 Valkey v81 与 Redis v13 文件的支持。
- [../cmd/fe/assets/README.md](../cmd/fe/assets/README.md)：codis-fe 前端的结构、部署到真实集群、内置 Mock 预览、状态与监控数据
- [../scripts/validation/README.md](../scripts/validation/README.md)：真机验证脚本总索引（环境搭建 / 采集 / 清理、各能力场景脚本、Playwright 浏览器用例、证据约定）
- [../tools/codis-bench/README.md](../tools/codis-bench/README.md)：独立 Go 性能压测组件（`codis-bench`）：零依赖跨平台编译、1024-slot 覆盖自证、噪声与持久化干扰检测、11 个测量项与 ABAB 交替对比
