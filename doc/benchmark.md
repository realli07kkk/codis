
## Performance (Benchmark)

Historical results from 2015–2016. For the Redis 8 Linux performance
baseline status, see the [validation index](validation/README.md); for the
script that collects a current baseline on a validation cluster, see
[真机验证脚本](#真机验证脚本) below.

#### Intel(R) Core(TM) i7-4770 CPU @ 3.40GHz x 1 + 16G RAM
+ Archlinux: 4.0.5-1-ARCH #1 SMP PREEMPT Sat Jun 6 18:37:49 CEST 2015 x86\_64 GNU/Linux

+ Go: go version go1.4.2 linux/amd64

+ Redis x 4:

```bash
  for i in {6380..6383}; do
    nohup codis-server ${i}.conf &
  done
```

+ Twemproxy - 1CPU:
  - nutcracker -c nutcracker.yml

```yml
alpha:
  listen: 127.0.0.1:22120
  hash: crc32a
  hash_tag: "{}"
  distribution: ketama
  auto_eject_hosts: false
  timeout: 400
  redis: true
  servers:
   - 127.0.0.1:6380:1
   - 127.0.0.1:6381:1
   - 127.0.0.1:6382:1
   - 127.0.0.1:6383:1
```

+ Codis - 4CPU:

```bash
codis-proxy --ncpu=4 -c config.toml -L proxy.log \
  --host-proxy=0.0.0.0:19000 --host-admin=0.0.0.0:10000 &
```

+ RedisBenchmark - 1CPU:

```bash
for clients in {1,2,4,8,16,32,64,100,200,300,500,800}; do
  redis-benchmark -p $target -c $clients -n 5000000 -P 100 \
    -r 1048576 -d 256 -t get,set,mset
done
```

+ Benchmark Results:

![main](bench1/bench.png)

#### Intel(R) Xeon(R) CPU E5-2620 v2 @ 2.10GHz x 2 + 64G RAM
+ CentOS: 2.6.32-279.el6.x86\_64 #1 SMP Fri Jun 22 12:19:21 UTC 2012 x86\_64 x86\_64 x86\_64 GNU/Linux

+ Go: go version go1.3.3 linux/amd64

+ Redis x 8:

```bash
  for i in {6380..6387}; do
    nohup codis-server ${i}.conf &
  done
```

+ Twemproxy - 1CPU:
  - nutcracker -c nutcracker.yml

```yml
alpha:
  listen: 127.0.0.1:22120
  hash: crc32a
  hash_tag: "{}"
  distribution: ketama
  auto_eject_hosts: false
  timeout: 400
  redis: true
  servers:
   - 127.0.0.1:6380:1
   - 127.0.0.1:6381:1
   - 127.0.0.1:6382:1
   - 127.0.0.1:6383:1
   - 127.0.0.1:6384:1
   - 127.0.0.1:6385:1
   - 127.0.0.1:6386:1
   - 127.0.0.1:6387:1
```

+ Codis - 4CPU or 8CPU:

```bash
codis-proxy --ncpu=4 -c config.toml -L proxy.log \
  --host-proxy=0.0.0.0:19000 --host-admin=0.0.0.0:10000 &
```

```bash
codis-proxy --ncpu=8 -c config.toml -L proxy.log \
  --host-proxy=0.0.0.0:19000 --host-admin=0.0.0.0:10000 &
```

+ RedisBenchmark - 1CPU:

```bash
for clients in {1,2,4,8,16,32,64,100,200,300,500,800}; do
  redis-benchmark -p $target -c $clients -n 5000000 -P 100 \
    -r 1048576 -d 256 -t get,set,mset
done
```

+ MemtierBenchmark - 4CPU:

```bash
for i in {1,2,4,8,16,32,64,100,200,300,500,800}; do
  nthread=4
  if [ $i -lt 4 ]; then
    nthread=1
  fi
  let nclient="$i/$nthread"
  memtier_benchmark -p $target -t $nthread -c $nclient \
    --ratio=1:1 --test-time 30 -d 256 --key-pattern=S:S --pipeline=100
done
```

+ Benchmark Results:

![main](bench2/bench.png)

## 真机验证脚本

`scripts/validation/perf/run_benchmark.py` 是本文历史数字之外、可在**当前**代码上复现的采集入口：它连一个由 `scripts/validation/env/setup_cluster.py` 拉起的一次性集群，用 `bin/valkey-benchmark` 压测并把结果写成 Evidence JSON。**脚本只记录，不判阈值**——上面那种 2015 年的绝对值没有可比性，结论只能来自同机、同拓扑、同负载的 A/B 对照（见 [performance_10x_zh.md](validation/performance_10x_zh.md) §3）。

```bash
python3 scripts/validation/perf/run_benchmark.py --cluster <cluster.json>
python3 scripts/validation/perf/run_benchmark.py --cluster <cluster.json> --extended --pprof-seconds 30
python3 scripts/validation/perf/run_benchmark.py --list        # 只打印解析后的 case 列表
```

`-n` / `-c` / `-P` / `-t` 对应 `valkey-benchmark` 的请求数 / 连接数 / pipeline 深度 / 命令集，`--data-size`（`-d`）控制 payload（默认不传，保持 `valkey-benchmark` 自己的 3 字节）；**脚本只记录不判阈值**。

默认 4 个 case（与历史脚本一致，不加任何新开关时行为不变）：

| case | 内容 |
| --- | --- |
| `perf-precheck` | `bin/valkey-benchmark` 存在、集群 ready、proxy 与 group 1 master 应答 PING |
| `perf-direct` | 直连 group 1 master 的 `-t <tests>` 吞吐 / p50 / p99 |
| `perf-proxy` | 经 proxy 的同一组负载 |
| `perf-summary` | proxy/direct 的吞吐与 p99 比值（`>1.0` 表示 proxy 更快 / p99 更差） |

`--extended` 追加 11 个 opt-in case，覆盖 `performance_10x_zh.md` 的 V0-Pre / V3：

| case | 内容 |
| --- | --- |
| `perf-direct-shards` | 对 `cluster.json` 里**每个** group master 各跑一次，记录逐分片与聚合（聚合 = 顺序求和 + 最差分片 p99） |
| `perf-proxy-single` / `perf-proxy-multi` | 单 proxy（其余 idle）与**全部 proxy 并发**两档，`capacity_mode` 字段区分「Proxy 自身极限吞吐」与「集群端到端吞吐」 |
| `perf-pprof` | 压测期间从 proxy admin 抓 `cpu.pprof`（`/debug/pprof/profile?seconds=N` 定时窗口，与 benchmark 重叠）与 `allocs.pprof`，并记录 `go tool pprof -top` 摘要 |
| `perf-multikey-100` | 用 redis-py 小负载发生器发 100-key `MGET` / `MSET`（固定 keyspace、含预热成本、p50/p99） |
| `perf-scenario-qps` / `perf-scenario-acl` | 经 topom API 动态开关限流 / ACL，测完在 `finally` 复位 |
| `perf-scenario-hotkey` / `perf-scenario-mirror` | 改 proxy 0 的 TOML 并重启（HotKeyCache / Mirror），`finally` 写回原配置再重启 |
| `perf-memtier` | `memtier_benchmark` 在 `PATH` 时跑一档，否则 `blocked` 并给安装提示 |
| `perf-extended-summary` | 场景矩阵的 baseline / scenario / ratio 表（仍不判阈值） |

产物：`.runtime/realmachine/run_benchmark-<run-id>.json`（证据）与同名前缀目录（每条 benchmark 日志、`proxy-<i>-cpu.pprof`、`proxy-<i>-allocs.pprof`）。

两点硬约束：

- **pprof 只能从 loopback 取**：`/debug/pprof/*` 由 proxy admin HTTP 服务提供，但 `utils.ServeDebugHTTP` 对非 loopback 客户端返回 HTTP 403。`cluster.listen=0.0.0.0` 的远端集群必须在集群机上执行本脚本，不能从开发机直连抓 profile；`perf-pprof` 探测失败时记 `blocked` 并写出确切状态码与响应体。
- **静态配置场景会重启 proxy 0**：`perf-scenario-hotkey` / `perf-scenario-mirror` 只对一次性验证集群运行；Mirror 场景会在工作目录里起一个一次性 `codis-server` 作为镜像目标。

脚本**不做**的事：ABAB 交替测量编排、`taskset` 绑核与 `GOMAXPROCS` 固定、误差剔除、30 分钟长稳、阈值判定。这些按 [performance_10x_zh.md](validation/performance_10x_zh.md) §5 人工执行；macOS 上的数字只证明采集链路可用，不计入真机结论。

