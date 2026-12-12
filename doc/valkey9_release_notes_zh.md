# Codis Server 已停用内嵌 Redis 8

2026-12-12 起，仓库只提供 **Valkey 9.2.1** 内嵌引擎。默认构建已在 `4252699b` 切换到 Valkey，本次移除了切换期保留的 Redis 8 源码、构建配方、配置生成和验证步骤。需要查阅旧版实现时可参考清理前的 `35e26dcd`。

## 构建与部署

- 使用 `make codis-server` 或 `make build-all`。旧工作区可先运行 `make clean` 清理构建产物。服务端和 Sentinel 使用 `config/valkey.conf`、`config/sentinel.conf`。发布脚本应显式选取这两份配置，避免将旧工作区中未跟踪的配置打包。
- 可执行文件为 `bin/codis-server` 和 `bin/valkey-*`。`bin/codis-server --version` 应显示 `Valkey server v=9.2.1`。`COMMAND DOCS SLOTSRESTORE-ASYNC-AUTH2` 的 `since` 按 Valkey 分支标为 `9.2.1`，命令参数和回复保持原样。
- 同一集群只使用带 Codis 补丁的 Valkey。已有 Redis 数据请先备份，在独立集群中验证[数据迁移](data_migration_zh.md)与数据一致性。两种引擎不能混用 slot 迁移、复制和持久化文件。Dashboard 仍可离线分析 Redis RDB v13 文件。

## 验证入口

项目的集成测试、迁移测试和可选吞吐测量只启动 Valkey。外部服务端选择开关和从系统 PATH 自动查找的路径已移除。旧构建目录中的同名服务端若未通过版本检查，请在当前源码下执行 `make codis-server`。

| 用途 | 当前命令 |
| --- | --- |
| 本地半异步和同步迁移 | `python3 scripts/valkey9_local_validation.py` |
| 构建、Go 测试、产物和端到端验证 | `python3 scripts/validation/valkey/run_functional_gate.py` |
| 查看完整套件计划 | `python3 scripts/validation/suite/run_suite.py --list` |

请从调用脚本中去掉旧基线选择参数和 Tcl 步骤。独立功能验证报告改为 `valkey-gate-<run-id>.json`，套件内仍为 `gate-<suite-run-id>.json`。环境采集只报告当前 `codis-server`。详见[验证脚本索引](../scripts/validation/README.md)和 [Linux 真机验证记录](validation/README.md)。
