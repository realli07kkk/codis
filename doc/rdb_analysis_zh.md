# Codis RDB Analysis

Codis Dashboard 支持在浏览器中启动 RDB 文件分析任务，用于查看 RDB 中的内存占用概览、DB/类型分布、big keys、hot keys 和 prefix 聚合结果。

## 使用方式

1. 启动 `codis-dashboard` 和 `codis-fe`。
2. 在 FE 页面左侧选择 Codis product。
3. 在 `RDB Analysis` 区域选择一种输入：
   - `Upload`：从浏览器上传一个 RDB 文件。
   - `Workspace`：填写 dashboard 主机上 `rdb_analysis_workspace` 目录内的相对路径。
   - `Remote Server`：从当前 product 内某个 Codis Server（Valkey 9.2.1） 拉取该 server 本机已有的 RDB（见下文“远程拉取”）。
4. 设置 `TopN`、`Depth`、`Sep`、`Regex` 和是否包含已过期 key。
5. 启动任务后，页面会轮询 dashboard API 并展示进度和分析结果。

## Dashboard 配置

配置项在 `dashboard.toml`：

```toml
rdb_analysis_workspace = "/tmp/codis-rdb-analysis"
rdb_analysis_max_upload_size = "1gb"
rdb_analysis_max_concurrent_jobs = 1
rdb_analysis_max_jobs_retained = 16
rdb_analysis_max_top_n = 100
```

`Workspace` 输入只能读取 `rdb_analysis_workspace` 下的文件。API 返回中只展示安全摘要，不暴露 dashboard 主机上的绝对路径。

## 远程拉取

`Remote Server` 通过 [Codis Server 的 RDB HTTP 导出接口](valkey_codis_server_zh.md)拉取快照。dashboard 向当前 product 内目标节点的服务端口发送 `GET /codis/rdb/latest`，将响应体直接交给后台解析任务。

```toml
rdb_analysis_remote_fetch_enabled = false
rdb_analysis_remote_fetch_auth = ""
rdb_analysis_remote_fetch_timeout = "30m"
rdb_analysis_remote_fetch_max_concurrent = 1
```

- `rdb_analysis_remote_fetch_enabled`：默认关闭。FE 仍显示 `Remote Server` 选项，dashboard 会拒绝远程拉取请求；`Upload` 和 `Workspace` 可继续使用。
- `rdb_analysis_remote_fetch_auth`：dashboard 持久化的导出密钥，用于生成发往 Codis Server 的 `X-Codis-RDB-Auth` header。开启远程拉取时必须非空，否则 dashboard 配置校验失败；该字段不出现在 dashboard 配置的 JSON 输出中。
- `rdb_analysis_remote_fetch_timeout`：整个 HTTP 请求的超时，包含建连、等待响应和读取响应 body。
- `rdb_analysis_remote_fetch_max_concurrent`：并发拉取上限，与 `rdb_analysis_max_concurrent_jobs` 控制的解析并发相互独立。
- 文件大小上限复用 `rdb_analysis_max_upload_size`。

远程拉取的边界：

- `server_addr` 必须精确匹配当前 product 拓扑中的 server 地址，不接受任意 URL、scheme、path 或跨 product 目标。
- 目标 server 必须已开启 RDB HTTP 导出并配置了同样的密钥；导出返回 `403` 表示密钥不匹配或缺失，`404` 表示导出未开启或没有有效的 `dbfilename` 文件。
- dashboard 不跟随 redirect，避免把 `X-Codis-RDB-Auth` 发给其他 host；失败、取消或删除时关闭输入流并释放拉取名额。
- 不执行 `SAVE`、`BGSAVE`，也不使用 `scp`、`rsync`、tus 或断点续传；需要新快照时先在 Codis Server 侧完成备份流程。
- 任务 `source` 记为 `remote-http:<server>/<filename>` 形式的安全摘要，不包含密钥和 dashboard 本地路径。
- `codis-admin --dashboard=ADDR --rdb-analysis-remote-fetch --server=ADDR` 是同一 dashboard API 的命令行入口，密钥同样只来自 dashboard 配置。

## RDB 解析器

分析任务使用 `third_party/rdb`：这是 `github.com/hdt3213/rdb v1.3.2` 的最小 fork，由根 `go.mod` 的 `replace` 指向本地目录，包路径保持 `github.com/hdt3213/rdb/parser` 和 `github.com/hdt3213/rdb/model`。

本地 fork 支持当前引擎生成的 `VALKEY081` 和历史 `REDIS0013` 文件。主要扩展如下。

- 识别 Valkey 的 `VALKEY` 文件头、v81 格式、带字段过期的 Hash 和 Path Hash，也接受 Redis RDB v13。
- 解码 `RDB_TYPE_STREAM_LISTPACKS_4`（类型 26）并消费 Redis 8.6 追加的 IDMP 元数据；
- 跳过 Redis 8 的 `RDB_OPCODE_KEY_META`（243）和 `RDB_OPCODE_SLOT_INFO`（244）；
- 为 stream 补齐 `GetElemCount()`，big key 表中的 stream 元素数不再显示为 0。

升级上游时需保留这些解析能力，并用两种格式的样本回归。`Upload` 和 `Workspace` 仍可分析旧文件。当前内嵌引擎的远程导出只提供 `VALKEY081`。

解析器检查 AUX、RESIZEDB 和文件尾完整性。Redis RDB 5 及以上和 Valkey 文件必须带 8 字节校验字段。非零时校验 CRC64，全零表示生成端关闭校验。任务为 `error` 时结果可能只包含出错前的对象。

## 边界

- 解析并发检查和任务登记同时完成。取消会关闭流式输入，删除运行中任务会等解析退出再归还名额。Workspace 只接受普通文件。
- 每任务最多保留 16,384 个前缀和 4 MiB 前缀名称。火焰图含根节点最多 1,024 个节点，分支名称最多 256 KiB。超出预算后继续累计已有分组，省略的分支计入父节点 `other_size`。前缀排名只覆盖已保留分组。超过 1,024 字节的键名只在大键或热键列表显示截断名称，不参与按名称分组。发生上述省略时返回 `truncated=true`，总对象数和总大小仍按所有匹配对象统计。这些上限只约束聚合明细，解码单个大对象仍需额外内存。

- 该能力只分析已有 RDB 文件，不会自动对后端 Redis 执行 `BGSAVE`；`Remote Server` 入口同样只下载本机已存在的 `dbfilename`，不生成新快照。
- 分析任务状态保存在当前 dashboard 进程内，不写入 coordinator；dashboard 重启后任务消失。
- 分析结果可能包含 key 名，因此 RDB analysis API 都要求 `xauth`。
- 首版不导出完整 JSON/AOF，也不把完整 key 列表返回给浏览器。

## 真机验证脚本

- API 级：[`../scripts/validation/rdb/run_rdb_analysis.py`](../scripts/validation/rdb/run_rdb_analysis.py)，7 个 case：导出端 200 / 403、remote-fetch、upload、workspace、4 类拒绝、清理。
- 浏览器：[`../scripts/validation/browser/tests/rdb-analysis.spec.js`](../scripts/validation/browser/tests/rdb-analysis.spec.js)，覆盖 upload 与 remote fetch 两条 FE 入口。
- 证据：`run_rdb_analysis-<run-id>.json`（默认 `.runtime/realmachine/`），退出码 0 = passed、1 = failed、2 = 仅 blocked / skipped。
- 实测差异：非法 regex 不是 create 阶段 800，而是 job `status=error`、`error="illegal regex expression: ..."`；导出端在首次 `SAVE` 之前返回 404。
- 当前状态：2026-12-04 ENV-03 Linux 真机通过（`rdb/run_rdb_analysis.py` 7/7，`VALKEY081` 导出与 dashboard 远程拉取，Valkey 9.2.1）；2026-11-28 macOS 冒烟只作预检。记录见 [validation/functional_regression_zh.md](validation/functional_regression_zh.md) §6.7。
- 脚本总索引见 [`../scripts/validation/README.md`](../scripts/validation/README.md)。
